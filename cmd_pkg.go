package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"github.com/xyproto/tipi/abi"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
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
	s.LockWait = 10 * time.Minute
	if !a.quiet {
		s.Progress = (&stepper{color: a.color(), tty: isTerminal(os.Stdout)}).Step
	}
	return s
}

func (a *app) cfg() *repo.Config {
	c, err := repo.LoadConfig(a.root, a.config)
	if err != nil {
		fail("can not read the configuration: %v", err)
	}
	c.WorkDir = a.workDir()
	if len(a.repos) > 0 {
		if err := c.Use(a.repos); err != nil {
			fail("%v", err)
		}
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
	src.ReadOnly = !a.canWrite()
	if err := src.Load(); err != nil {
		fail("%v", err)
	}
	missing := slices.ContainsFunc(src.Missing, func(n string) bool { return !src.ReadOnly || src.IsSource(n) })
	if update || missing {
		if update {
			a.runUpdate(src)
		} else {
			only := *c
			only.Repos = nil
			for _, r := range c.Repos {
				if slices.Contains(src.Missing, r.Name) {
					only.Repos = append(only.Repos, r)
				}
			}
			part := repo.NewSources(&only)
			part.ReadOnly = src.ReadOnly
			a.runUpdate(part)
		}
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
	var m *meter
	if a.bars() {
		fmt.Println(":: Synchronizing package databases...")
		m = newMeter(src.BinaryCount(), 0, a.color())
		src.Fetcher.Watch = m.Watch
	}
	results := src.Update(c)
	if m != nil {
		m.Close()
		src.Fetcher.Watch = nil
	}
	failed := 0
	for _, r := range results {
		if r.Err != nil {
			failed++
		}
	}
	if len(results) > 0 && failed == len(results) && a.root == "/" && os.Geteuid() == 0 && !a.reranked {
		a.reranked = true
		fmt.Println(":: No package mirror could be reached, looking for others...")
		if a.rankMirrors() {
			*src = *repo.NewSources(a.cfg())
			return a.runUpdate(src)
		}
	}
	for _, r := range results {
		at := ""
		if rp := src.Config.Repo(r.Repo); rp != nil && rp.IsSource() {
			if rev := repo.Revision(src.Config.SourceDir(rp)); rev != "" {
				at = " (" + rev + ")"
			}
		}
		switch {
		case r.Err != nil:
			fmt.Fprintf(os.Stderr, "tipi: %s: %v\n", r.Repo, r.Err)
			ok = false
		case r.Changed && !a.quiet:
			fmt.Printf("%s: updated%s\n", r.Repo, at)
		case !a.quiet:
			fmt.Printf("%s: up to date%s\n", r.Repo, at)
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
	if a.refresh {
		a.prepareUpdate()
		a.sources(c, true)
	}
	var names, apks, tbs []string
	for _, arg := range args {
		switch {
		case isPkgFile(arg):
			pf, err := alpm.OpenPkgFile(arg)
			if err != nil {
				fail("%v", err)
			}
			a.verifyLocalFile(c, arg)
			req.Files = append(req.Files, pf)
		case strings.HasPrefix(arg, "alpine/"):
			apks = append(apks, strings.TrimPrefix(arg, "alpine/"))
		case strings.HasPrefix(arg, "arch/"):
			names = append(names, strings.TrimPrefix(arg, "arch/"))
		case strings.HasPrefix(arg, "tinybuild/"):
			tbs = append(tbs, strings.TrimPrefix(arg, "tinybuild/"))
		case !a.inSource && !a.targetsIn && a.tinybuildDir(arg) != "" && !a.repoHas(c, arg):
			tbs = append(tbs, arg)
		default:
			names = append(names, arg)
		}
	}
	for _, n := range names {
		if n == "pacman" {
			if fi, err := os.Lstat(a.host("/usr/bin/pacman")); err == nil && fi.Mode()&os.ModeSymlink != 0 {
				a.overwrite = append(a.overwrite, "/usr/bin/pacman")
			}
		}
	}
	rc := 0
	if len(names) > 0 || len(req.Files) > 0 {
		rc = a.installFromRepos(c, req, names, &apks)
	}
	if rc == 0 {
		rc = a.buildTinybuilds(tbs)
	}
	if rc == 0 {
		rc = a.alpineAdd(apks)
	}
	return rc
}

func (a *app) installFromRepos(c *repo.Config, req *solve.Request, names []string, apks *[]string) int {
	if len(names) > 0 {
		if _, err := os.Stat(a.host(filepath.Join(c.DBPath, "sync"))); err != nil && a.root == "/" {
			a.needOnline()
		}
	}
	src := a.sources(c, false)
	var missing []string
	for _, n := range names {
		if a.targetsIn && !strings.Contains(n, "/") {
			t := a.inRepos(src, n)
			if t == "" {
				fmt.Fprintf(os.Stderr, "tipi: %s has no package named %s\n", strings.Join(a.repos, ", "), n)
				return 1
			}
			req.Install = append(req.Install, t)
			continue
		}
		if src.Get(n) != nil || len(src.Providers(alpm.ParseDep(n))) > 0 || a.localDB().Get(n) != nil {
			req.Install = append(req.Install, n)
			continue
		}
		if r, _, ok := strings.Cut(n, "/"); ok && c.Repo(r) == nil && slices.ContainsFunc(c.AllRepos, func(x *repo.Repo) bool { return x.Name == r }) {
			fmt.Fprintf(os.Stderr, "tipi: the %s repository is disabled (tipi --repo %s install ..., or tipi repo enable %s)\n", r, r, r)
			return 1
		}
		if a.alpineHas(n) {
			*apks = append(*apks, n)
			continue
		}
		missing = append(missing, n)
	}
	if len(missing) > 0 {
		if is32x86(c.Arch) && !a.inSource {
			fmt.Printf("%s: not in the package repositories for this computer; it can be built from source.\n", strings.Join(missing, ", "))
			if rc := a.sourceBuild(missing, false, false); rc != 0 {
				return rc
			}
		} else {
			for _, n := range missing {
				fmt.Fprintf(os.Stderr, "tipi: there is no package named %s (tipi search %s; tipi build %s builds it from the AUR)\n", n, n, n)
			}
			return 1
		}
	}
	if len(req.Install) == 0 && len(req.Files) == 0 {
		return 0
	}
	req.Needed = a.needed
	req.Prefer, req.Only = a.preference(c)
	req.Holds = a.holdsFor(c, src, req.Prefer, req.Only)
	user := a.userHolds()
	for _, n := range a.ignore {
		user[n] = true
	}
	for _, n := range req.Install {
		if i := strings.LastIndexByte(n, '/'); i >= 0 {
			n = n[i+1:]
		}
		if req.Holds[n] && !user[n] {
			delete(req.Holds, n)
		}
	}
	for _, f := range req.Files {
		if req.Holds[f.Info.Name] && !user[f.Info.Name] {
			delete(req.Holds, f.Info.Name)
		}
	}
	return a.execute(c, src, req, "install "+strings.Join(append(append([]string{}, names...), fileNames(req.Files)...), " "))
}

func fileNames(files []*alpm.PkgFile) []string {
	var out []string
	for _, f := range files {
		out = append(out, f.Info.Name)
	}
	return out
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
	local := a.localDB()
	var names, apks []string
	for _, arg := range args {
		switch {
		case strings.HasPrefix(arg, "alpine/"):
			apks = append(apks, strings.TrimPrefix(arg, "alpine/"))
		case strings.HasPrefix(arg, "arch/"):
			names = append(names, strings.TrimPrefix(arg, "arch/"))
		case local.Get(arg) == nil && a.alpineInstalled(arg):
			apks = append(apks, arg)
		default:
			names = append(names, arg)
		}
	}
	rc := 0
	if len(names) > 0 {
		req := &solve.Request{Remove: names, Recursive: a.recursive, Cascade: a.cascade, HoldPkg: c.HoldPkg, Force: a.force}
		rc = a.execute(c, emptySources{}, req, "remove "+strings.Join(names, " "))
	}
	if r := a.alpineDel(apks); r != 0 {
		rc = r
	}
	return rc
}

type emptySources struct{}

func (emptySources) Get(string) *alpm.Package           { return nil }
func (emptySources) Providers(alpm.Dep) []*alpm.Package { return nil }
func (emptySources) All() []*alpm.Package               { return nil }

func (a *app) prepareUpdate() {
	if a.root != "/" {
		return
	}
	a.needOnline()
	if os.Geteuid() == 0 && !a.rankedRecently() {
		a.rankMirrors()
	}
}

func (a *app) updateCmd(args []string) int {
	c := a.cfg()
	if !a.canWrite() {
		for _, r := range c.Repos {
			if !r.IsSource() && (!a.targetsIn || slices.Contains(a.repos, r.Name)) {
				a.needRoot("update")
			}
		}
	}
	a.prepareUpdate()
	if a.targetsIn {
		only := *c
		only.Repos = nil
		for _, r := range c.Repos {
			if slices.Contains(a.repos, r.Name) {
				only.Repos = append(only.Repos, r)
			}
		}
		c = &only
	}
	src := repo.NewSources(c)
	src.ReadOnly = !a.canWrite()
	rc := 0
	if !a.runUpdate(src) {
		rc = 1
	}
	if len(a.alpineWorld()) > 0 && os.Geteuid() == 0 {
		if exec.Command(alpineTool, "--apk", "update").Run() != nil {
			rc = 1
		}
	}
	return rc
}

func (a *app) upgradeCmd(args []string) int {
	a.prepareUpdate()
	c := a.cfg()
	src := a.sources(c, true)
	req := &solve.Request{Upgrade: true, Install: args, HoldPkg: c.HoldPkg, NoDeps: a.noDeps, Force: a.force}
	req.Prefer, req.Only = a.preference(c)
	req.Holds = a.holdsFor(c, src, req.Prefer, req.Only)
	if a.targetsIn {
		for i, n := range req.Install {
			if t := a.inRepos(src, n); t != "" && !strings.Contains(n, "/") {
				req.Install[i] = t
			}
		}
	}
	rc := a.execute(c, src, req, "upgrade")
	if rc != 0 || a.dryRun && len(args) > 0 {
		return rc
	}
	if a.targetsIn {
		return rc
	}
	if len(a.alpineWorld()) > 0 && os.Geteuid() == 0 && !a.dryRun {
		fmt.Println(":: upgrading the Alpine Linux packages")
		if alpineRun("upgrade", "--update-cache") != nil {
			rc = 1
		}
	}
	if old := a.outdatedTinybuilds(); len(old) > 0 {
		fmt.Printf("These TINYBUILD packages have newer versions and are built from source: %s\n", strings.Join(old, " "))
		if a.dryRun || !a.confirm("Build them now?") {
			return rc
		}
		if r := a.buildTinybuilds(old); r != 0 {
			rc = r
		}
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
	yes := a.yes
	defer func() { a.yes = yes }()
	for round := 0; ; round++ {
		rc, again := a.executeOnce(c, src, req, command, round < 4)
		if !again {
			if rc == 0 && a.partial {
				rc = 1
			}
			return rc
		}
	}
}

func (a *app) executeOnce(c *repo.Config, src solve.Repos, req *solve.Request, command string, retry bool) (int, bool) {
	local := a.localDB()
	if err := local.LoadFiles(); err != nil {
		fail("%v", err)
	}
	plan, err := solve.Solve(local, src, req)
	if err != nil {
		if retry && a.resolveBlocks(err, req, src) {
			return 0, true
		}
		fmt.Fprintf(os.Stderr, "tipi: the request can not be met:\n%v\n", err)
		return 1, false
	}
	if len(plan.Install) == 0 && len(plan.Remove) == 0 {
		for _, n := range plan.Notes {
			fmt.Printf("note: %s\n", n)
		}
		fmt.Println("Nothing to do.")
		return 0, false
	}
	sources, _ := src.(*repo.Sources)
	var fromRepo []*alpm.Package
	var fromSource []*solve.Item
	for _, it := range plan.Install {
		switch {
		case it.File != nil:
		case sources != nil && sources.IsSource(it.Pkg.Repo):
			fromSource = append(fromSource, it)
		default:
			fromRepo = append(fromRepo, it.Pkg)
		}
	}
	if !a.canWrite() && len(fromSource) == 0 && !a.nested && !a.dryRun {
		a.needRoot(strings.Fields(command)[0])
	}
	var downloads []repo.Download
	if sources != nil {
		downloads = sources.Plan(fromRepo)
	}
	a.printPlan(plan, downloads)
	a.printSourceNote(c, fromSource)
	if a.dryRun {
		return 0, false
	}
	if !a.confirm("Go ahead?") {
		return 1, false
	}
	a.yes = true
	var built map[string]*alpm.PkgFile
	if len(fromSource) > 0 {
		again, ok := a.buildSources(c, sources, plan, fromSource, req)
		if !ok {
			return 1, false
		}
		if again {
			return 0, true
		}
		built = a.builtFiles(c)
		for _, it := range fromSource {
			if built[it.Pkg.Name+" "+it.Pkg.Version] == nil {
				fmt.Fprintf(os.Stderr, "tipi: %s %s was not built\nNothing was changed.\n", it.Pkg.Name, it.Pkg.Version)
				return 1, false
			}
		}
	}
	if !a.canWrite() {
		return a.escalate(c, sources, req, plan), false
	}
	if err := a.spaceBefore(c, plan, downloads); err != nil {
		fmt.Fprintf(os.Stderr, "tipi: %v\nNothing was changed.\n", err)
		return 1, false
	}
	if sources != nil && len(downloads) > 0 {
		cx, cancel := ctx()
		var m *meter
		if a.bars() {
			var total int64
			n := 0
			for _, d := range downloads {
				if !d.Cache {
					total += d.Size
					n++
				}
			}
			if n > 0 {
				fmt.Println(":: Retrieving packages...")
				m = newMeter(n, total, a.color())
				sources.Fetcher.Watch = m.Watch
			}
		}
		err := sources.Fetch(cx, downloads)
		if m != nil {
			m.Close()
			sources.Fetcher.Watch = nil
		}
		cancel()
		if err != nil {
			fmt.Fprintf(os.Stderr, "tipi: %v\nNothing was changed.\n", err)
			return 1, false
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
	for _, it := range fromSource {
		files[it.Pkg.Name] = built[it.Pkg.Name+" "+it.Pkg.Version]
	}
	if is32x86(c.Arch) && !a.inSource {
		var bad []string
		for _, d := range downloads {
			if r := unfitFile(files[d.Pkg.Name]); r != "" {
				bad = append(bad, d.Pkg.Name)
			}
		}
		if len(bad) > 0 {
			fmt.Printf("These packages need a newer CPU than this one (SSE2, or CX8 for Go and Rust): %s\n", strings.Join(bad, " "))
			if len(req.Install) == 0 || req.Upgrade {
				fmt.Println("Nothing was changed.")
				return 1, false
			}
			return a.sourceBuild(req.Install, false, false), false
		}
	}
	added, ok, breaks := a.abiCheck(local, plan, files)
	if !ok {
		if sources != nil && retry && a.abiFix(breaks, plan, local, sources, req) {
			return 0, true
		}
		fmt.Println("Nothing was changed. Upgrade or rebuild the packages above together with this change, or use --ignore-abi.")
		return 1, false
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
	if !a.quiet {
		fmt.Println(":: Processing package changes...")
	}
	g, err := sys.Apply(tp)
	if err != nil {
		fmt.Fprintf(os.Stderr, "tipi: %v\n", err)
		return 1, false
	}
	for _, p := range added {
		depdb.Save(a.dbDir, p)
	}
	for _, it := range plan.Install {
		if it.Pkg.Name == "pacman" && it.Old == nil && a.root == "/" {
			a.initPacmanKeys()
		}
	}
	for _, r := range plan.Remove {
		depdb.Remove(a.dbDir, r.Pkg.Name)
	}
	a.cleanBuilt(built, fromSource)
	fmt.Printf("Done in %.1fs. This is generation %d (tipi rollback %d goes back).\n", time.Since(start).Seconds(), g.Number, g.Number-1)
	return 0, false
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

func (a *app) abiCheck(local *alpm.DB, plan *solve.Plan, files map[string]*alpm.PkgFile) ([]*depdb.Package, bool, []depdb.Break) {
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
		return added, true, nil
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
		return added, true, nil
	}
	return nil, false, breaks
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
		fmt.Printf("%d more are held by IgnorePkg in /etc/tipi.conf.\n", ignored)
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
	for _, t := range a.allTinybuilds() {
		if !matchesAll(t.name+" "+t.desc, args) || src.Get(t.name) != nil {
			continue
		}
		found++
		if a.quiet {
			fmt.Println(t.name)
			continue
		}
		mark := ""
		if l := local.Get(t.name); l != nil {
			mark = " [installed: " + l.Version + "]"
		}
		fmt.Printf("tinybuild/%s %s%s\n    %s\n", t.name, t.version, mark, t.desc)
	}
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
	lines, noIndex := a.alpineSearch(args)
	for _, l := range lines {
		found++
		if a.quiet {
			l, _, _ = strings.Cut(l, " ")
		}
		fmt.Println(l)
	}
	if found == 0 {
		if noIndex {
			fmt.Fprintln(os.Stderr, "tipi: nothing found; the Alpine Linux package list is missing, so doas tipi update may find more")
		}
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

func (a *app) bars() bool {
	return !a.quiet && isTerminal(os.Stdout)
}

func (a *app) color() bool {
	if os.Getenv("NO_COLOR") != "" || !isTerminal(os.Stdout) {
		return false
	}
	c, err := repo.LoadConfig(a.root, a.config)
	return err == nil && c.Color
}

func (a *app) initPacmanKeys() {
	if conf, err := os.ReadFile("/etc/tipi.conf"); err == nil {
		conf = pacmanConf(conf)
		if old, err := os.ReadFile("/etc/pacman.conf"); err == nil && string(old) != string(conf) {
			os.WriteFile("/etc/pacman.conf.pacnew", old, 0o644)
		}
		if os.WriteFile("/etc/pacman.conf", conf, 0o644) == nil {
			fmt.Println(":: pacman uses the repositories in /etc/tipi.conf (its own file is /etc/pacman.conf.pacnew)")
		}
	}
	if _, err := exec.LookPath("pacman-key"); err != nil {
		return
	}
	local := a.localDB()
	var keyrings []string
	for _, k := range []string{"archlinux32", "archlinux", "archlinuxarm", "tinyhat"} {
		if local.Get(k+"-keyring") != nil {
			keyrings = append(keyrings, k)
		}
	}
	if len(keyrings) == 0 {
		return
	}
	run := func(args ...string) bool {
		cmd := exec.Command("pacman-key", args...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		return cmd.Run() == nil
	}
	fmt.Println(":: setting up pacman's keyring")
	if !exists("/etc/pacman.d/gnupg/trustdb.gpg") && !run("--init") {
		return
	}
	if run(append([]string{"--populate"}, keyrings...)...) && slices.Contains(keyrings, "archlinux32") {
		run("--lsign-key", "80EC18799E8BCD375C6E64ABE4D41569196B1160")
	}
}

func (a *app) spaceBefore(c *repo.Config, plan *solve.Plan, downloads []repo.Download) error {
	var dl, inst int64
	for _, d := range downloads {
		if !d.Cache {
			dl += d.Size
		}
	}
	for _, it := range plan.Install {
		inst += it.Pkg.Size
	}
	var st syscall.Statfs_t
	cache := c.CacheDir()
	os.MkdirAll(cache, 0o755)
	if syscall.Statfs(cache, &st) != nil {
		return nil
	}
	free := int64(st.Bavail) * int64(st.Bsize)
	need := dl + 16<<20
	var rst syscall.Statfs_t
	if syscall.Statfs(a.root, &rst) == nil && rst.Fsid == st.Fsid {
		need += inst
	}
	if need > free {
		return fmt.Errorf("not enough free space: about %d MiB are needed (%d MiB to download), and %d MiB are free", need>>20, dl>>20, free>>20)
	}
	return nil
}

func (a *app) repoHas(c *repo.Config, name string) bool {
	if a.repoSrc == nil {
		s := repo.NewSources(c)
		if s.Load() != nil {
			return false
		}
		a.repoSrc = s
	}
	return a.repoSrc.Get(name) != nil
}

func pacmanConf(conf []byte) []byte {
	conf = withoutTipiRepos(conf)
	lines := strings.Split(string(conf), "\n")
	for _, l := range lines {
		if strings.TrimSpace(l) == "ILoveCandy" {
			return conf
		}
	}
	for i, l := range lines {
		if strings.TrimSpace(l) == "[options]" {
			lines = slices.Insert(lines, i+1, "ILoveCandy")
			return []byte(strings.Join(lines, "\n"))
		}
	}
	return conf
}
