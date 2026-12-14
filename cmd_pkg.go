package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"github.com/xyproto/tipi/abi"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xyproto/tipi/alpm"
	"github.com/xyproto/tipi/depdb"
	"github.com/xyproto/tipi/repo"
	"github.com/xyproto/tipi/solve"
	"github.com/xyproto/tipi/txn"
)

func (a *app) sys() *txn.System {
	s := txn.Open(a.root)
	s.NoScripts = a.noScripts
	s.NoHooks = a.noHooks
	s.KeepGenerations = a.keep
	return s
}

func (a *app) cfg() *repo.Config {
	c, err := repo.LoadConfig(a.root, a.config)
	if err != nil {
		fail("can not read the configuration: %v", err)
	}
	return c
}

func (a *app) localDB() *alpm.DB {
	db, err := alpm.Open(a.root)
	if errors.Is(err, fs.ErrNotExist) {
		return alpm.Empty()
	}
	if err != nil {
		fail("can not read the package database: %v", err)
	}
	return db
}

func ctx() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt)
}

func mib(n int64) string {
	if n < 0 {
		return "-" + mib(-n)
	}
	switch {
	case n >= 10<<20:
		return fmt.Sprintf("%d MiB", n>>20)
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	default:
		return fmt.Sprintf("%d KiB", (n+1023)>>10)
	}
}

func (a *app) sources(c *repo.Config, update bool) *repo.Sources {
	src := repo.NewSources(c)
	if err := src.Load(); err != nil {
		fail("%v", err)
	}
	if update || len(src.Missing) > 0 {
		a.runUpdate(src)
		if err := src.Load(); err != nil {
			fail("%v", err)
		}
	}
	return src
}

func (a *app) runUpdate(src *repo.Sources) bool {
	c, cancel := ctx()
	defer cancel()
	ok := true
	for _, r := range src.Update(c) {
		switch {
		case r.Err != nil:
			fmt.Fprintf(os.Stderr, "tipi: %s: %v\n", r.Repo, r.Err)
			ok = false
		case r.Changed && !a.quiet:
			fmt.Printf("%s: updated\n", r.Repo)
		case !a.quiet:
			fmt.Printf("%s: up to date\n", r.Repo)
		}
	}
	if !a.quiet {
		fmt.Printf("downloaded %s\n", mib(src.Fetcher.Bytes))
	}
	return ok
}

func (a *app) holdsPath() string {
	return filepath.Join(a.root, "var", "lib", "tipi", "holds")
}

func (a *app) holds(c *repo.Config) map[string]bool {
	out := make(map[string]bool)
	for _, n := range c.IgnorePkg {
		out[n] = true
	}
	data, _ := os.ReadFile(a.holdsPath())
	for n := range strings.FieldsSeq(string(data)) {
		out[n] = true
	}
	return out
}

func (a *app) writeHolds(names map[string]bool) {
	var list []string
	for n := range names {
		list = append(list, n)
	}
	sort.Strings(list)
	if err := os.MkdirAll(filepath.Dir(a.holdsPath()), 0o755); err != nil {
		fail("%v", err)
	}
	text := strings.Join(list, "\n")
	if text != "" {
		text += "\n"
	}
	if err := os.WriteFile(a.holdsPath(), []byte(text), 0o644); err != nil {
		fail("%v", err)
	}
}

func (a *app) confirm(question string) bool {
	if a.yes {
		return true
	}
	if !isTerminal(os.Stdin) {
		fail("not asking on a non-interactive input; use --yes")
	}
	fmt.Printf("%s [Y/n] ", question)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	line = strings.TrimSpace(strings.ToLower(line))
	return line == "" || line == "y" || line == "yes" || line == "j" || line == "ja"
}

func isPkgFile(arg string) bool {
	return strings.Contains(arg, ".pkg.tar")
}

func (a *app) installCmd(args []string) int {
	if len(args) == 0 {
		fail("usage: tipi install NAME|FILE...")
	}
	c := a.cfg()
	req := &solve.Request{AsDeps: a.asDeps, NoDeps: a.noDeps, HoldPkg: c.HoldPkg, Force: a.force}
	for _, arg := range args {
		if isPkgFile(arg) {
			pf, err := alpm.OpenPkgFile(arg)
			if err != nil {
				fail("%v", err)
			}
			a.verifyLocalFile(c, arg)
			req.Files = append(req.Files, pf)
			continue
		}
		req.Install = append(req.Install, arg)
	}
	src := a.sources(c, false)
	req.Needed = a.needed
	req.Holds = a.holds(c)
	user := a.userHolds()
	for _, n := range req.Install {
		if req.Holds[n] && !user[n] {
			delete(req.Holds, n)
		}
	}
	for _, f := range req.Files {
		if req.Holds[f.Info.Name] && !user[f.Info.Name] {
			delete(req.Holds, f.Info.Name)
		}
	}
	return a.execute(c, src, req, "install "+strings.Join(args, " "))
}

func (a *app) verifyLocalFile(c *repo.Config, path string) {
	sig, err := os.ReadFile(path + ".sig")
	if err != nil {
		return
	}
	k, err := repo.NewSources(c).Keyring()
	if err != nil {
		fmt.Fprintf(os.Stderr, "tipi: warning: %s has a signature, but there is no keyring to check it with\n", path)
		return
	}
	who, err := k.VerifyFile(path, sig, "")
	if err != nil {
		fail("%v", err)
	}
	if !a.quiet {
		fmt.Printf("%s is signed by %s\n", filepath.Base(path), who)
	}
}

func (a *app) removeCmd(args []string) int {
	if len(args) == 0 {
		fail("usage: tipi remove NAME...")
	}
	c := a.cfg()
	req := &solve.Request{Remove: args, Recursive: a.recursive, Cascade: a.cascade, HoldPkg: c.HoldPkg, Force: a.force}
	return a.execute(c, emptySources{}, req, "remove "+strings.Join(args, " "))
}

type emptySources struct{}

func (emptySources) Get(string) *alpm.Package           { return nil }
func (emptySources) Providers(alpm.Dep) []*alpm.Package { return nil }
func (emptySources) All() []*alpm.Package               { return nil }

func (a *app) updateCmd(args []string) int {
	src := repo.NewSources(a.cfg())
	if !a.runUpdate(src) {
		return 1
	}
	return 0
}

func (a *app) upgradeCmd(args []string) int {
	rc := 0
	if !a.packages {
		rc = a.baseUpgrade()
		if a.base {
			return rc
		}
	}
	c := a.cfg()
	src := a.sources(c, true)
	req := &solve.Request{Upgrade: true, Install: args, Holds: a.holds(c), HoldPkg: c.HoldPkg, NoDeps: a.noDeps, Force: a.force}
	if r := a.execute(c, src, req, "upgrade"); r != 0 {
		return r
	}
	return rc
}

func (a *app) printPlan(plan *solve.Plan, downloads []repo.Download) {
	var dl, delta int64
	cached := 0
	for _, d := range downloads {
		if d.Cache {
			cached++
		} else {
			dl += d.Size
		}
	}
	if len(plan.Install) > 0 {
		fmt.Printf("Install (%d):\n", len(plan.Install))
		w := 0
		for _, it := range plan.Install {
			w = max(w, len(it.Pkg.Name))
		}
		for _, it := range plan.Install {
			ver := it.Pkg.Version
			if it.Old != nil {
				ver = it.Old.Version + " -> " + ver
				delta -= it.Old.Size
			}
			delta += it.Pkg.Size
			from := it.Pkg.Repo
			if it.File != nil {
				from = "file"
			}
			fmt.Printf("  %-*s  %-28s %-9s %s\n", w, it.Pkg.Name, ver, from, it.Why)
		}
	}
	if len(plan.Remove) > 0 {
		fmt.Printf("Remove (%d):\n", len(plan.Remove))
		for _, r := range plan.Remove {
			delta -= r.Pkg.Size
			fmt.Printf("  %s %s  (%s)\n", r.Pkg.Name, r.Pkg.Version, r.Why)
		}
	}
	for _, n := range plan.Notes {
		fmt.Printf("note: %s\n", n)
	}
	fmt.Printf("Download: %s", mib(dl))
	if cached > 0 {
		fmt.Printf(" (%d packages already in the cache)", cached)
	}
	fmt.Printf(". Installed size: %s.\n", mib(delta))
}

func (a *app) execute(c *repo.Config, src solve.Repos, req *solve.Request, command string) int {
	local := a.localDB()
	if err := local.LoadFiles(); err != nil {
		fail("%v", err)
	}
	plan, err := solve.Solve(local, src, req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "tipi: the request can not be met:\n%v\n", err)
		return 1
	}
	if len(plan.Install) == 0 && len(plan.Remove) == 0 {
		for _, n := range plan.Notes {
			fmt.Printf("note: %s\n", n)
		}
		fmt.Println("Nothing to do.")
		return 0
	}
	var fromRepo []*alpm.Package
	for _, it := range plan.Install {
		if it.File == nil {
			fromRepo = append(fromRepo, it.Pkg)
		}
	}
	var downloads []repo.Download
	sources, _ := src.(*repo.Sources)
	if sources != nil {
		downloads = sources.Plan(fromRepo)
	}
	a.printPlan(plan, downloads)
	if a.dryRun {
		return 0
	}
	if !a.confirm("Go ahead?") {
		return 1
	}
	if sources != nil && len(downloads) > 0 {
		cx, cancel := ctx()
		err := sources.Fetch(cx, downloads)
		cancel()
		if err != nil {
			fmt.Fprintf(os.Stderr, "tipi: %v\nNothing was changed.\n", err)
			return 1
		}
	}
	files := make(map[string]*alpm.PkgFile)
	for _, d := range downloads {
		pf, err := alpm.OpenPkgFile(d.Path)
		if err != nil {
			fail("%v", err)
		}
		if pf.Info.Name != d.Pkg.Name || pf.Info.Version != d.Pkg.Version {
			fail("%s contains %s %s, not %s %s", d.Path, pf.Info.Name, pf.Info.Version, d.Pkg.Name, d.Pkg.Version)
		}
		files[d.Pkg.Name] = pf
	}
	for _, it := range plan.Install {
		if it.File != nil {
			files[it.Pkg.Name] = it.File
		}
	}
	added, ok := a.abiCheck(local, plan, files)
	if !ok {
		return 1
	}
	tp := &txn.Plan{Command: command, Overwrite: a.overwrite}
	for _, r := range plan.Remove {
		r.Pkg.LoadFiles()
		tp.Remove = append(tp.Remove, r.Pkg)
	}
	for _, it := range plan.Install {
		tp.Install = append(tp.Install, &txn.Install{File: files[it.Pkg.Name], Reason: it.Reason})
	}
	sys := a.sys()
	start := time.Now()
	g, err := sys.Apply(tp)
	if err != nil {
		fmt.Fprintf(os.Stderr, "tipi: %v\n", err)
		return 1
	}
	for _, p := range added {
		depdb.Save(a.dbDir, p)
	}
	for _, r := range plan.Remove {
		depdb.Remove(a.dbDir, r.Pkg.Name)
	}
	fmt.Printf("Done in %.1fs. This is generation %d (tipi rollback %d goes back).\n", time.Since(start).Seconds(), g.Number, g.Number-1)
	return 0
}

func (a *app) depsDB(local *alpm.DB) *depdb.DB {
	db, err := depdb.Open(a.root, a.dbDir)
	installed := make(map[string]bool)
	var keep []*depdb.Package
	var stale []*alpm.Package
	for _, p := range local.Packages() {
		installed[p.Name] = true
		if err == nil {
			if rec := db.Package(p.Name); rec != nil && rec.Version == p.Version {
				keep = append(keep, rec)
				continue
			}
		}
		stale = append(stale, p)
	}
	entries, _ := os.ReadDir(a.dbDir)
	for _, e := range entries {
		if n, ok := strings.CutSuffix(e.Name(), ".gob.gz"); ok && !installed[n] {
			depdb.Remove(a.dbDir, n)
		}
	}
	if len(stale) > 0 {
		if !a.quiet && len(stale) > 20 {
			fmt.Printf("Recording what %d installed packages need and provide...\n", len(stale))
		}
		scanned, errs := depdb.ScanAll(a.root, stale, nil)
		for _, e := range errs {
			fmt.Fprintf(os.Stderr, "tipi: warning: %v\n", e)
		}
		for _, p := range scanned {
			depdb.Save(a.dbDir, p)
		}
		keep = append(keep, scanned...)
	}
	return depdb.New(a.root, keep)
}

func (a *app) abiCheck(local *alpm.DB, plan *solve.Plan, files map[string]*alpm.PkgFile) ([]*depdb.Package, bool) {
	db := a.depsDB(local)
	tmp := filepath.Join(a.root, "var", "cache", "tipi")
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		tmp = os.TempDir()
	}
	var added []*depdb.Package
	for _, it := range plan.Install {
		p, err := depdb.ScanPkgFile(files[it.Pkg.Name], tmp)
		if err != nil {
			fail("%s: %v", it.Pkg.Name, err)
		}
		added = append(added, p)
	}
	a.fillHeaderSigs(db, local, added, files, tmp)
	var removed []string
	for _, r := range plan.Remove {
		removed = append(removed, r.Pkg.Name)
	}
	all := db.CheckChange(removed, added)
	var breaks []depdb.Break
	optional := make(map[string][]string)
	for _, b := range all {
		if b.Optional {
			for _, m := range b.Result.MissingLibs {
				optional[b.Owner] = appendUnique(optional[b.Owner], m.Soname)
			}
			continue
		}
		breaks = append(breaks, b)
	}
	if !a.quiet {
		var owners []string
		for o := range optional {
			owners = append(owners, o)
		}
		sort.Strings(owners)
		for _, o := range owners {
			fmt.Printf("note: parts of %s also need %s (optional; install them to use those parts)\n", o, strings.Join(optional[o], ", "))
		}
	}
	if len(breaks) == 0 {
		if !a.quiet {
			fmt.Println("ABI check: every library and symbol the changed and remaining programs need is there.")
		}
		return added, true
	}
	fmt.Println("ABI check: this change would break:")
	for _, b := range breaks {
		owner := b.Owner
		if owner == "" {
			owner = "(no package)"
		}
		var why []string
		for _, m := range b.Result.MissingLibs {
			why = append(why, "needs "+m.Soname)
		}
		if b.Result.MissingInterp {
			why = append(why, "needs the interpreter "+b.File.Interp)
		}
		if len(b.Result.Missing) > 0 && len(b.Result.MissingLibs) == 0 {
			names := a.missingNames(b)
			why = append(why, "lacks "+names)
		}
		if len(b.Changed) > 0 {
			why = append(why, "uses functions whose parameters or types changed: "+a.changedNames(b))
		}
		fmt.Printf("  %s: %s %s\n", owner, b.File.Path, strings.Join(why, "; "))
	}
	if a.ignoreABI {
		fmt.Println("Going ahead anyway (--ignore-abi).")
		return added, true
	}
	fmt.Println("Nothing was changed. Upgrade or rebuild the packages above together with this change, or use --ignore-abi.")
	return nil, false
}

func appendUnique(list []string, s string) []string {
	if slices.Contains(list, s) {
		return list
	}
	return append(list, s)
}

func (a *app) changedNames(b depdb.Break) string {
	var imps []abi.Import
	for _, k := range b.Changed {
		imps = append(imps, abi.Import{Hash: k})
	}
	names := a.names(b.File)
	if names == nil {
		return fmt.Sprintf("%d symbols", len(imps))
	}
	return symbolList(imps, names, 5)
}

func (a *app) missingNames(b depdb.Break) string {
	names := a.names(b.File)
	if names == nil {
		return fmt.Sprintf("%d symbols", len(b.Result.Missing))
	}
	return symbolList(b.Result.Missing, names, 5)
}

func (a *app) holdCmd(args []string, hold bool) int {
	if len(args) == 0 {
		fail("usage: tipi hold|unhold NAME...")
	}
	names := a.userHolds()
	for _, n := range args {
		if hold {
			names[n] = true
		} else {
			delete(names, n)
		}
	}
	a.writeHolds(names)
	return a.holdsCmd()
}

func (a *app) userHolds() map[string]bool {
	out := make(map[string]bool)
	data, _ := os.ReadFile(a.holdsPath())
	for n := range strings.FieldsSeq(string(data)) {
		out[n] = true
	}
	return out
}

func (a *app) holdsCmd() int {
	c := a.cfg()
	user := a.userHolds()
	var list []string
	for n := range user {
		list = append(list, n)
	}
	sort.Strings(list)
	ignored := 0
	for _, n := range c.IgnorePkg {
		if !user[n] {
			ignored++
		}
	}
	if len(list) == 0 {
		fmt.Println("No packages are held.")
	} else {
		fmt.Println("Held: " + strings.Join(list, " "))
	}
	if ignored > 0 {
		fmt.Printf("%d more are held by IgnorePkg in pacman.conf.\n", ignored)
	}
	return 0
}

func (a *app) searchCmd(args []string) int {
	if len(args) == 0 {
		fail("usage: tipi search WORD...")
	}
	c := a.cfg()
	src := a.sources(c, false)
	local := a.localDB()
	found := 0
	for _, db := range src.DBs {
		for _, p := range db.Packages() {
			text := strings.ToLower(p.Name + " " + p.Desc)
			ok := true
			for _, w := range args {
				if !strings.Contains(text, strings.ToLower(w)) {
					ok = false
					break
				}
			}
			if !ok {
				continue
			}
			found++
			mark := ""
			if l := local.Get(p.Name); l != nil {
				mark = " [installed]"
				if l.Version != p.Version {
					mark = " [installed: " + l.Version + "]"
				}
			}
			if a.quiet {
				fmt.Println(p.Name)
				continue
			}
			fmt.Printf("%s/%s %s%s\n    %s\n", db.Name, p.Name, p.Version, mark, p.Desc)
		}
	}
	if found == 0 {
		return 1
	}
	return 0
}

func (a *app) generationsCmd() int {
	gens, err := a.sys().Generations()
	if err != nil {
		fail("%v", err)
	}
	if len(gens) == 0 {
		fmt.Println("No generations yet (they are made by tipi install, remove, upgrade and rollback).")
		return 0
	}
	for _, g := range gens {
		var parts []string
		for _, ch := range g.Changes {
			switch ch.Action {
			case '+':
				if ch.Old != "" {
					parts = append(parts, fmt.Sprintf("%s %s->%s", ch.Name, ch.Old, ch.New))
				} else {
					parts = append(parts, fmt.Sprintf("+%s %s", ch.Name, ch.New))
				}
			case '-':
				parts = append(parts, fmt.Sprintf("-%s %s", ch.Name, ch.Old))
			default:
				parts = append(parts, fmt.Sprintf("%s %s->%s", ch.Name, ch.Old, ch.New))
			}
		}
		summary := strings.Join(parts, ", ")
		if len(summary) > 110 {
			summary = summary[:107] + "..."
		}
		fmt.Printf("%4d  %s  %-24s %s\n", g.Number, g.Time.Format("2006-01-02 15:04"), g.Command, summary)
	}
	return 0
}

func (a *app) rollbackCmd(args []string) int {
	if a.base {
		return a.baseRollback()
	}
	sys := a.sys()
	to := -1
	if len(args) == 1 {
		n, err := strconv.Atoi(args[0])
		if err != nil {
			fail("usage: tipi rollback [GENERATION]")
		}
		to = n
	} else {
		gens, err := sys.Generations()
		if err != nil {
			fail("%v", err)
		}
		if len(gens) == 0 {
			fail("there is nothing to roll back")
		}
		to = gens[len(gens)-1].Number - 1
	}
	fmt.Printf("Rolling back to generation %d.\n", to)
	if a.dryRun || !a.confirm("Go ahead?") {
		return 0
	}
	g, err := sys.Rollback(to, "rollback "+strconv.Itoa(to))
	if err != nil {
		fmt.Fprintf(os.Stderr, "tipi: %v\n", err)
		return 1
	}
	a.depsDB(a.localDB())
	fmt.Printf("Done. This is generation %d (tipi rollback %d undoes the rollback).\n", g.Number, g.Number-1)
	return 0
}

func (a *app) recoverCmd() int {
	if err := a.sys().Recover(); err != nil {
		fmt.Fprintf(os.Stderr, "tipi: %v\n", err)
		return 1
	}
	fmt.Println("No interrupted transaction is left.")
	return 0
}
