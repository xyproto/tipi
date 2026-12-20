package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xyproto/tipi/abi"
	"github.com/xyproto/tipi/alpm"
	"github.com/xyproto/tipi/depdb"
	"github.com/xyproto/tipi/repo"
)

const version = "0.4.2"

const usage = `tipi ` + version + `, the Tiny Hat package manager

usage: tipi [OPTION]... COMMAND [ARG]...

Packages:
  install NAME|FILE...  install packages (and what they need) from the repositories, or package files;
                        a name with a TINYBUILD in /usr/share/tinyhat/tinybuilds is built from source,
                        alpine/NAME comes from Alpine Linux (also when no repository has NAME),
                        arch/NAME only from the Arch Linux repositories, REPO/NAME only from REPO;
                        packages from a source repository (like main) are built here, as your user,
                        and then installed as root (tinyhat-root or doas asks for the password)
  remove NAME...        remove packages (-s: also dependencies nothing else needs, --cascade: also what needs them)
  autoremove            remove the dependencies that no installed package needs anymore
  update                download the repository databases (only those that changed), and the package lists of
                        source repositories (git); ranks the mirrors once a week
  upgrade               upgrade the installed packages (also downloads the databases first), Alpine Linux
                        packages, and TINYBUILD packages with newer TINYBUILDs (also: dist-upgrade, full-upgrade)
  clean                 remove the cached package files of versions that are not installed
  downgrade NAME=VER... install an older version from the cache or the Arch archive, and hold it
  hold NAME... | unhold NAME... | holds
  build [DIR]...        build a TINYBUILD (makep) or PKGBUILD (makepkg), --on HOST over ssh; --install
  build NAME...         build packages from their Arch Linux PKGBUILD (or the AUR) and install them, with
                        an estimate of the time and disk space first (-n: only the estimate); on 32-bit x86,
                        install offers this by itself when a package is missing or needs SSE2
  search WORD...        search TINYBUILDs, the repositories and Alpine Linux
  mirrors               choose the fastest package mirrors (update does this once a week)
  online                tell if the package servers can be reached
  repos                 list the repositories, and if they are enabled
  repo enable|disable NAME  turn a repository in /etc/tipi.conf on or off; [main] is the main branch of
                        Tiny Hat on GitHub, experimental packages built from source (off by default)
  generations           list the transactions that can be rolled back
  rollback [N]          go back to generation N (default: the one before the last)
  recover               undo a transaction that was interrupted

Queries:
  list [-q] | info NAME... (also: show) | files NAME... | owner PATH...
  outdated [NAME...]    list the installed packages that have newer versions (also: -Qu)
  scan [NAME...]        record the libraries, symbols and interpreters of installed packages
  needs PATH...         what a program or library needs, and where each need resolves
  why NAME|SONAME|PATH  which files use it, and how many symbols
  breaks NAME...        what would stop working if the packages were removed
  check [NAME...]       find files whose libraries, symbols or interpreter are missing
  keys                   list the trusted keys and the repositories they are trusted for
  key add REPO FPR|FILE  trust a key (fetched by its full fingerprint) for one repository only
  key remove FPR         stop trusting a key added with tipi key add
  reconcile [OLD_UPPER]  after a base upgrade: reinstall, remove and hold again what was changed before it
  abisig PKGDIR NAME    write the function signature table of the libraries in PKGDIR (for makep);
                        --headers makes it from the installed headers instead of debug info
  abidiff OLD NEW       compare two signature tables

Base system:

pacman style:
  -S NAME... | -Sy | -Syu | -Ss WORD | -Si NAME | -Sc | -U FILE...
  -R NAME... | -Rs | -Rns | -Rc | -Q | -Qq | -Qi NAME | -Ql NAME | -Qo PATH | -Qu | -Qdt | -Qdtt

Options:
  -r ROOT        work on the system in ROOT instead of /
  --config FILE  configuration to read, in pacman.conf format (default ROOT/etc/tipi.conf, else ROOT/etc/pacman.conf)
  --db DIR       the dependency database (default ROOT/var/lib/tipi/deps)
  -y, --yes      do not ask before changing anything (also: --assume-yes, --noconfirm)
  -n, --dry-run  show the plan and stop (also: --simulate)
  --asdeps       mark installed packages as dependencies
  --needed       skip named packages that are installed and up to date
  --nodeps       skip dependency resolution (the ABI check still runs)
  --ignore-abi   apply a plan even when the ABI check finds breakage
  --overwrite GLOB  allow overwriting files that belong to no package
  --repo NAME    use the repository NAME for this command, also when it is disabled, and take the named
                 packages and the upgrades only from it (also: --repo main,other)
  --ignore NAME  do not upgrade or install NAME in this command (also: --ignore a,b)
  --format tsv   tab-separated output for scripts: outdated (name, installed version, new version,
                 repository, package base, installed size, description) and repos (name, kind, state,
                 location, revision)
  --work DIR     where source repositories are checked out and built (default /var/cache/tipi as root,
                 else ~/.cache/tipi)
  --noscriptlet  do not run install scripts; --nohooks: do not run hooks
  --keep N       generations to keep for rollback (default 10)
`

type app struct {
	root      string
	dbDir     string
	config    string
	yes       bool
	dryRun    bool
	asDeps    bool
	needed    bool
	refresh   bool
	reranked  bool
	repoSrc   *repo.Sources
	noDeps    bool
	ignoreABI bool
	noScripts bool
	noHooks   bool
	recursive bool
	cascade   bool
	force     bool
	install   bool
	quiet     bool
	headers   bool
	on        string
	keep      int
	overwrite []string
	seeds     []string
	out       string
	inSource  bool
	repos     []string
	targetsIn bool
	format    string
	work      string
	ignore    []string
	failed    map[string]bool
	building  map[string]bool
	partial   bool
	nested    bool
}

func main() {
	debug.SetMemoryLimit(96 << 20)
	a := &app{root: "/", keep: 10, failed: map[string]bool{}, building: map[string]bool{}}
	var args []string
	raw := os.Args[1:]
	need := func(i int) string {
		if i+1 >= len(raw) {
			fail("%s needs a value", raw[i])
		}
		return raw[i+1]
	}
	if filepath.Base(os.Args[0]) == "apk" {
		raw = a.apkArgs(raw)
	}
	valued := map[string]bool{"-r": true, "--root": true, "--db": true, "--config": true, "--on": true,
		"--overwrite": true, "--keep": true, "-i": true, "-o": true, "--repo": true, "--format": true, "--work": true, "--ignore": true}
	operands := func(from int) []string {
		var out []string
		for i := from; i < len(raw); i++ {
			if valued[raw[i]] {
				i++
			} else if !strings.HasPrefix(raw[i], "-") || raw[i] == "-" {
				out = append(out, raw[i])
			}
		}
		return out
	}
	for j := 0; j < len(raw); j++ {
		if valued[raw[j]] {
			j++
			continue
		}
		if !strings.HasPrefix(raw[j], "-") || raw[j] == "-" {
			break
		}
		if cmd, ok := a.pacmanOp(raw[j], operands(j+1)); ok {
			raw = append(append(append([]string{}, raw[:j]...), cmd), raw[j+1:]...)
			break
		}
	}
	for i := 0; i < len(raw); i++ {
		switch arg := raw[i]; arg {
		case "-r", "--root":
			a.root = need(i)
			i++
		case "--db":
			a.dbDir = need(i)
			i++
		case "--config":
			a.config = need(i)
			i++
		case "--on":
			a.on = need(i)
			i++
		case "--overwrite":
			a.overwrite = append(a.overwrite, need(i))
			i++
		case "--repo":
			for n := range strings.SplitSeq(need(i), ",") {
				if n != "" && !slices.Contains(a.repos, n) {
					a.repos = append(a.repos, n)
				}
			}
			a.targetsIn = len(a.repos) > 0
			i++
		case "--ignore":
			for n := range strings.SplitSeq(need(i), ",") {
				if n != "" {
					a.ignore = append(a.ignore, n)
				}
			}
			i++
		case "--format":
			a.format = need(i)
			if a.format != "tsv" {
				fail("--format only knows tsv")
			}
			i++
		case "--work":
			a.work = need(i)
			i++
		case "--keep":
			n, err := strconv.Atoi(need(i))
			if err != nil || n < 1 {
				fail("--keep needs a number above 0")
			}
			a.keep = n
			i++
		case "-i":
			a.seeds = append(a.seeds, need(i))
			i++
		case "-o":
			a.out = need(i)
			i++
		case "-y", "--yes", "--assume-yes", "--noconfirm":
			a.yes = true
		case "-n", "--dry-run", "--simulate":
			a.dryRun = true
		case "--asdeps":
			a.asDeps = true
		case "--needed":
			a.needed = true
		case "--nodeps":
			a.noDeps = true
		case "--ignore-abi":
			a.ignoreABI = true
		case "--noscriptlet":
			a.noScripts = true
		case "--nohooks":
			a.noHooks = true
		case "-s", "--recursive":
			a.recursive = true
		case "-c", "--cascade":
			a.cascade = true
		case "--force":
			a.force = true
		case "--install":
			a.install = true
		case "-q", "--quiet":
			a.quiet = true
		case "--headers":
			a.headers = true
		case "-h", "--help":
			fmt.Print(usage)
			return
		case "--version":
			fmt.Println(version)
			return
		default:
			if strings.HasPrefix(arg, "-") && arg != "-" {
				fail("unknown option: %s (see tipi --help)", arg)
			}
			args = append(args, arg)
		}
	}
	root, err := filepath.Abs(a.root)
	if err != nil {
		fail("%v", err)
	}
	a.root = root
	if a.work != "" {
		if a.work, err = filepath.Abs(a.work); err != nil {
			fail("%v", err)
		}
	}
	if a.dbDir == "" {
		a.dbDir = depdb.DefaultDir(a.root)
	}
	if len(args) == 0 {
		fmt.Print(usage)
		os.Exit(2)
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "remove", "rm", "autoremove", "clean", "downgrade", "hold", "unhold", "rollback", "recover", "mirrors", "key", "repo":
		if !a.canWrite() && !a.dryRun {
			a.needRoot(cmd)
		}
	}
	var rc int
	switch cmd {
	case "list":
		rc = a.list(rest)
	case "info", "show":
		rc = a.info(rest)
	case "files":
		rc = a.files(rest)
	case "owner":
		rc = a.owner(rest)
	case "scan":
		rc = a.scan(rest)
	case "needs":
		rc = a.needs(rest)
	case "why":
		rc = a.why(rest)
	case "breaks":
		rc = a.breaks(rest)
	case "check":
		rc = a.check(rest)
	case "online":
		rc = a.onlineCmd()
	case "mirrors":
		rc = a.mirrorsCmd()
	case "install", "add":
		rc = a.installCmd(rest)
	case "remove", "rm":
		rc = a.removeCmd(rest)
	case "update":
		rc = a.updateCmd(rest)
	case "upgrade", "dist-upgrade", "full-upgrade":
		rc = a.upgradeCmd(rest)
	case "outdated":
		rc = a.outdatedCmd(rest)
	case "repos":
		rc = a.reposCmd()
	case "repo":
		rc = a.repoCmd(rest)
	case "autoremove":
		rc = a.autoremoveCmd()
	case "orphans":
		rc = a.orphansCmd(true)
	case "orphans-all":
		rc = a.orphansCmd(false)
	case "clean":
		rc = a.cleanCmd()
	case "downgrade":
		rc = a.downgradeCmd(rest)
	case "hold":
		rc = a.holdCmd(rest, true)
	case "unhold":
		rc = a.holdCmd(rest, false)
	case "holds":
		rc = a.holdsCmd()
	case "search":
		rc = a.searchCmd(rest)
	case "generations":
		rc = a.generationsCmd()
	case "rollback":
		rc = a.rollbackCmd(rest)
	case "recover":
		rc = a.recoverCmd()
	case "build":
		rc = a.buildCmd(rest)
	case "keys":
		rc = a.keysCmd()
	case "key":
		rc = a.keyCmd(rest)
	case "reconcile":
		rc = a.reconcileCmd(rest)
	case "abisig":
		rc = a.abisigCmd(rest)
	case "abidiff":
		rc = a.abidiffCmd(rest)
	case "version":
		fmt.Println(version)
	case "help":
		fmt.Print(usage)
	default:
		fail("unknown command: %s (see tipi --help)", cmd)
	}
	os.Exit(rc)
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "tipi: "+format+"\n", args...)
	os.Exit(1)
}

func (a *app) alpm() *alpm.DB {
	db, err := alpm.Open(a.root)
	if err != nil {
		fail("can not read the package database: %v", err)
	}
	return db
}

func (a *app) deps() *depdb.DB {
	db, err := depdb.Open(a.root, a.dbDir)
	if err != nil {
		fail("%v", err)
	}
	return db
}

func (a *app) list(args []string) int {
	quiet := a.quiet
	if len(args) > 0 {
		db := a.alpm()
		rc := 0
		for _, name := range args {
			p := db.Get(name)
			if p == nil {
				fmt.Fprintf(os.Stderr, "error: package '%s' was not found\n", name)
				rc = 1
				continue
			}
			if quiet {
				fmt.Println(p.Name)
			} else {
				fmt.Println(p.Name, p.Version)
			}
		}
		return rc
	}
	for _, p := range a.alpm().Packages() {
		if quiet {
			fmt.Println(p.Name)
		} else {
			fmt.Println(p.Name, p.Version)
		}
	}
	for _, n := range a.alpineWorld() {
		if quiet {
			fmt.Println("alpine/" + n)
		} else if out, err := alpineOut("info", "-e", "-v", n); err == nil {
			fmt.Println("alpine/" + strings.TrimSpace(string(out)))
		}
	}
	return 0
}

func (a *app) alpineInfo(name string) bool {
	if !a.alpineReady() {
		return false
	}
	cmd := exec.Command(alpineTool, "apk", "info", "-a", name)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run() == nil
}

func (a *app) otherInfo(name string) bool {
	c := a.cfg()
	src := repo.NewSources(c)
	if src.Load() == nil {
		if p := src.Get(name); p != nil {
			from := p.Repo
			if src.IsSource(p.Repo) {
				from += " (built from source when installed, not signed: " + c.Repo(p.Repo).Location() + ")"
			}
			fields := [][2]string{
				{"Repository", from}, {"Name", p.Name}, {"Version", p.Version}, {"Description", p.Desc}, {"URL", p.URL},
				{"Architecture", p.Arch}, {"Licenses", joined(p.Licenses)}, {"Provides", joined(p.Provides)},
				{"Depends On", joined(p.Depends)}, {"Optional Deps", joined(p.OptDepends)},
				{"Conflicts With", joined(p.Conflicts)}, {"Replaces", joined(p.Replaces)},
				{"Download Size", mib(p.CSize)}, {"Installed Size", mib(p.Size)}, {"Packager", p.Packager},
				{"Build Date", dateOf(p.BuildDate)},
			}
			for _, f := range fields {
				fmt.Printf("%-15s: %s\n", f[0], f[1])
			}
			fmt.Println()
			return true
		}
	}
	if t := a.readTinybuild(name); t != nil {
		fmt.Printf("%-15s: %s\n%-15s: %s\n%-15s: %s\n%-15s: %s\n%-15s: %s\n\n", "Repository", "TINYBUILD (built from source when installed)",
			"Name", t.name, "Version", t.version, "Description", t.desc, "Depends On", joined(t.deps))
		return true
	}
	return a.alpineHas(name) && a.alpineInfo(name)
}

func joined(list []string) string {
	if len(list) == 0 {
		return "None"
	}
	return strings.Join(list, "  ")
}

func dateOf(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format("2006-01-02 15:04")
}

func (a *app) info(args []string) int {
	db := a.alpm()
	rc := 0
	for _, name := range args {
		name = strings.TrimPrefix(name, "arch/")
		if n, ok := strings.CutPrefix(name, "alpine/"); ok {
			if a.alpineInfo(n) {
				continue
			}
			rc = 1
			continue
		}
		p := db.Get(name)
		if p == nil {
			if a.otherInfo(name) {
				continue
			}
			fmt.Fprintf(os.Stderr, "tipi: package '%s' was not found\n", name)
			rc = 1
			continue
		}
		reason := "Installed as a dependency"
		if p.Explicit() {
			reason = "Explicitly installed"
		}
		fields := [][2]string{
			{"Name", p.Name}, {"Version", p.Version}, {"Description", p.Desc}, {"URL", p.URL},
			{"Architecture", p.Arch}, {"Licenses", joined(p.Licenses)}, {"Provides", joined(p.Provides)},
			{"Depends On", joined(p.Depends)}, {"Optional Deps", joined(p.OptDepends)},
			{"Conflicts With", joined(p.Conflicts)}, {"Replaces", joined(p.Replaces)},
			{"Installed Size", fmt.Sprintf("%.1f MiB", float64(p.Size)/1048576)}, {"Packager", p.Packager},
			{"Build Date", dateOf(p.BuildDate)}, {"Install Date", dateOf(p.InstallDate)}, {"Install Reason", reason},
		}
		for _, f := range fields {
			fmt.Printf("%-15s: %s\n", f[0], f[1])
		}
		fmt.Println()
	}
	return rc
}

func (a *app) files(args []string) int {
	db := a.alpm()
	rc := 0
	for _, name := range args {
		p := db.Get(name)
		if p == nil {
			fmt.Fprintf(os.Stderr, "tipi: %s is not installed\n", name)
			rc = 1
			continue
		}
		if err := p.LoadFiles(); err != nil {
			fail("%v", err)
		}
		for _, f := range p.Files {
			if a.quiet {
				fmt.Printf("/%s\n", f)
			} else {
				fmt.Printf("%s /%s\n", p.Name, f)
			}
		}
	}
	return rc
}

func (a *app) systemPath(arg string) string {
	if !filepath.IsAbs(arg) {
		if abs, err := filepath.Abs(arg); err == nil {
			arg = abs
		}
	}
	if a.root != "/" {
		if rel, err := filepath.Rel(a.root, arg); err == nil && !strings.HasPrefix(rel, "..") {
			return "/" + filepath.ToSlash(rel)
		}
	}
	return filepath.Clean(arg)
}

func (a *app) owner(args []string) int {
	db := a.alpm()
	rc := 0
	for _, arg := range args {
		path := a.systemPath(arg)
		p := db.Owner(path)
		if p == nil {
			fmt.Fprintf(os.Stderr, "tipi: no installed package owns %s\n", path)
			rc = 1
			continue
		}
		if a.quiet {
			fmt.Println(p.Name)
		} else {
			fmt.Printf("%s is owned by %s %s\n", path, p.Name, p.Version)
		}
	}
	return rc
}

func (a *app) scan(args []string) int {
	db := a.alpm()
	var pkgs []*alpm.Package
	if len(args) == 0 {
		pkgs = db.Packages()
	} else {
		for _, name := range args {
			p := db.Get(name)
			if p == nil {
				fail("%s is not installed", name)
			}
			pkgs = append(pkgs, p)
		}
	}
	tty := isTerminal(os.Stderr)
	start := time.Now()
	scanned, errs := depdb.ScanAll(a.root, pkgs, func(done, total int) {
		if tty && (done%25 == 0 || done == total) {
			fmt.Fprintf(os.Stderr, "\rscanning %d/%d packages", done, total)
		}
	})
	if tty {
		fmt.Fprintln(os.Stderr)
	}
	for _, err := range errs {
		fmt.Fprintf(os.Stderr, "tipi: %v\n", err)
	}
	files := 0
	for _, p := range scanned {
		if err := depdb.Save(a.dbDir, p); err != nil {
			fail("%v", err)
		}
		files += len(p.Files)
	}
	if len(args) == 0 {
		installed := make(map[string]bool)
		for _, p := range pkgs {
			installed[p.Name] = true
		}
		entries, _ := os.ReadDir(a.dbDir)
		for _, e := range entries {
			name, ok := strings.CutSuffix(e.Name(), ".gob.gz")
			if ok && !installed[name] {
				depdb.Remove(a.dbDir, name)
			}
		}
	}
	fmt.Printf("%d packages, %d ELF files recorded in %s (%.1fs)\n", len(scanned), files, a.dbDir, time.Since(start).Seconds())
	if len(errs) > 0 {
		return 1
	}
	return 0
}

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func (a *app) fileFor(db *depdb.DB, arg string) *abi.File {
	path := a.systemPath(arg)
	f := db.FileAt(path)
	if f == nil {
		fail("%s is not an ELF program or library", path)
	}
	return f
}

func (a *app) names(f *abi.File) map[uint64]string {
	_, names, err := abi.ScanNames(filepath.Join(a.root, filepath.FromSlash(f.Path)))
	if err != nil {
		return nil
	}
	return names
}

func symbolList(imps []abi.Import, names map[uint64]string, limit int) string {
	var out []string
	for _, imp := range imps {
		n := names[imp.Hash]
		if n == "" {
			n = fmt.Sprintf("#%016x", imp.Hash)
		}
		if imp.Library != "" {
			n += " (" + imp.Library + ")"
		}
		out = append(out, n)
	}
	sort.Strings(out)
	if limit > 0 && len(out) > limit {
		return strings.Join(out[:limit], ", ") + fmt.Sprintf(" and %d more", len(out)-limit)
	}
	return strings.Join(out, ", ")
}

func (a *app) ownerOf(db *depdb.DB, path string) string {
	if o := db.Owner(path); o != "" {
		return o
	}
	return "not owned by a package"
}

func (a *app) needs(args []string) int {
	db := a.deps()
	rc := 0
	for _, arg := range args {
		f := a.fileFor(db, arg)
		r := db.Resolve(f, nil)
		kind := "library"
		if r.Program {
			kind = "program"
		}
		fmt.Printf("%s (%s, %s)\n", f.Path, kind, a.ownerOf(db, f.Path))
		if f.Interp != "" {
			state := "ok"
			if r.MissingInterp {
				state = "MISSING"
			}
			fmt.Printf("  interpreter %s: %s\n", f.Interp, state)
		}
		for _, l := range r.Libs {
			via := ""
			if l.NeededBy != f.Path {
				via = ", needed by " + l.NeededBy
			}
			fmt.Printf("  %s => %s (%s; %d symbols%s)\n", l.Soname, l.File.Path, a.ownerOf(db, l.File.Path), r.SymbolsFrom[l.File.Path], via)
		}
		for _, m := range r.MissingLibs {
			fmt.Printf("  %s => MISSING (needed by %s)\n", m.Soname, m.NeededBy)
		}
		if len(r.Missing) > 0 || len(r.Unbound) > 0 {
			names := a.names(f)
			if len(r.Missing) > 0 {
				fmt.Printf("  missing symbols: %s\n", symbolList(r.Missing, names, 0))
			}
			if len(r.Unbound) > 0 {
				fmt.Printf("  left for the loading program: %s\n", symbolList(r.Unbound, names, 10))
			}
		}
		if !r.OK() {
			rc = 1
		}
	}
	return rc
}

func (a *app) why(args []string) int {
	if len(args) != 1 {
		fail("usage: tipi why PACKAGE|SONAME|PATH")
	}
	db := a.deps()
	arg := args[0]
	var targets []*abi.File
	switch {
	case db.Package(arg) != nil:
		for _, f := range db.Package(arg).Files {
			if f.Soname != "" {
				targets = append(targets, f)
			}
		}
		if len(targets) == 0 {
			fmt.Printf("%s has no shared libraries, so no program links to it\n", arg)
			return 0
		}
	case strings.Contains(arg, "/"):
		targets = append(targets, a.fileFor(db, arg))
	default:
		targets = db.Providers(arg)
		if len(targets) == 0 {
			fail("no installed package provides %s, and %s is not an installed package", arg, arg)
		}
	}
	uses := db.Users(targets)
	if len(uses) == 0 {
		fmt.Println("nothing installed links directly to it")
		return 0
	}
	sort.Slice(uses, func(i, j int) bool {
		if uses[i].Owner != uses[j].Owner {
			return uses[i].Owner < uses[j].Owner
		}
		return uses[i].Consumer.Path < uses[j].Consumer.Path
	})
	owners := make(map[string]bool)
	for _, u := range uses {
		owners[u.Owner] = true
		owner := u.Owner
		if owner == "" {
			owner = "(no package)"
		}
		fmt.Printf("%s: %s uses %d symbols from %s\n", owner, u.Consumer.Path, u.Symbols, u.Lib.Path)
	}
	fmt.Printf("%d files in %d packages link directly to it\n", len(uses), len(owners))
	return 0
}

func (a *app) report(db *depdb.DB, breaks []depdb.Break) {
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
			why = append(why, "lacks "+symbolList(b.Result.Missing, a.names(b.File), 5))
		}
		fmt.Printf("%s: %s %s\n", owner, b.File.Path, strings.Join(why, "; "))
	}
}

func (a *app) breaks(args []string) int {
	if len(args) == 0 {
		fail("usage: tipi breaks PACKAGE...")
	}
	db := a.deps()
	for _, name := range args {
		if db.Package(name) == nil {
			fail("%s is not in the dependency database (is it installed? run tipi scan)", name)
		}
	}
	breaks := db.Breaks(args)
	if len(breaks) == 0 {
		fmt.Printf("removing %s breaks no installed program or library\n", strings.Join(args, ", "))
		return 0
	}
	a.report(db, breaks)
	pkgs := make(map[string]bool)
	for _, b := range breaks {
		pkgs[b.Owner] = true
	}
	fmt.Printf("removing %s breaks %d files in %d packages\n", strings.Join(args, ", "), len(breaks), len(pkgs))
	return 1
}

func (a *app) check(args []string) int {
	db := a.depsDB(a.alpm())
	for _, name := range args {
		if db.Package(name) == nil {
			fail("%s is not in the dependency database (is it installed? run tipi scan)", name)
		}
	}
	breaks := db.Check(args)
	if len(breaks) == 0 {
		fmt.Println("every library, symbol and interpreter resolves")
		return 0
	}
	a.report(db, breaks)
	pkgs := make(map[string]bool)
	for _, b := range breaks {
		pkgs[b.Owner] = true
	}
	fmt.Printf("%d files in %d packages have unresolved needs\n", len(breaks), len(pkgs))
	return 1
}
