package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/xyproto/tipi/alpm"
	"github.com/xyproto/tipi/depdb"
	"github.com/xyproto/tipi/repo"
	"github.com/xyproto/tipi/solve"
)

func (a *app) canWrite() bool {
	return os.Geteuid() == 0 || a.root != "/"
}

func (a *app) needRoot(cmd string) {
	fail("%s changes the system, so it needs root: doas %s %s", cmd, filepath.Base(os.Args[0]), strings.Join(os.Args[1:], " "))
}

func (a *app) workDir() string {
	if a.work != "" {
		return a.work
	}
	if a.canWrite() {
		return a.host("/var/cache/tipi")
	}
	dir := os.Getenv("XDG_CACHE_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			fail("%v", err)
		}
		dir = filepath.Join(home, ".cache")
	}
	return filepath.Join(dir, "tipi")
}

func (a *app) preference(c *repo.Config) ([]string, bool) {
	if a.targetsIn {
		return a.repos, true
	}
	var out []string
	for _, r := range c.Repos {
		if r.IsSource() {
			out = append(out, r.Name)
		}
	}
	return out, false
}

func (a *app) inRepos(src *repo.Sources, name string) string {
	for _, r := range a.repos {
		if p := src.Get(r + "/" + name); p != nil {
			return r + "/" + p.Name
		}
	}
	for _, p := range src.Providers(alpm.ParseDep(name)) {
		if slices.Contains(a.repos, p.Repo) {
			return p.Repo + "/" + p.Name
		}
	}
	return ""
}

func (a *app) holdsFor(c *repo.Config, src *repo.Sources, prefer []string, only bool) map[string]bool {
	h := a.holds(c)
	user := a.userHolds()
	for n := range h {
		if user[n] {
			continue
		}
		if p := solve.Candidate(src, n, prefer, only); p != nil && src.IsSource(p.Repo) {
			delete(h, n)
		}
	}
	for _, n := range a.ignore {
		h[n] = true
	}
	return h
}

func tsvField(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return ' '
		}
		return r
	}, s)
}

func (a *app) outdatedCmd(args []string) int {
	c := a.cfg()
	src := a.sources(c, false)
	local := a.localDB()
	prefer, only := a.preference(c)
	holds := a.holdsFor(c, src, prefer, only)
	for _, p := range local.Packages() {
		if len(args) > 0 && !slices.Contains(args, p.Name) {
			continue
		}
		cand := solve.Candidate(src, p.Name, prefer, only)
		if cand == nil || alpm.Vercmp(cand.Version, p.Version) <= 0 {
			continue
		}
		held := holds[p.Name]
		switch {
		case a.format == "tsv":
			if held {
				continue
			}
			base := cand.Base
			if base == "" {
				base = cand.Name
			}
			fmt.Printf("%s\t%s\t%s\t%s\t%s\t%d\t%s\n", p.Name, p.Version, cand.Version, cand.Repo, base, p.Size, tsvField(cand.Desc))
		case a.quiet:
			if !held {
				fmt.Println(p.Name)
			}
		default:
			mark := ""
			if src.IsSource(cand.Repo) {
				mark = " (" + cand.Repo + ", built from source)"
			}
			if held {
				mark += " [held]"
			}
			fmt.Printf("%s %s -> %s%s\n", p.Name, p.Version, cand.Version, mark)
		}
	}
	return 0
}

func (a *app) reposCmd() int {
	c := a.cfg()
	off := ""
	for _, r := range c.AllRepos {
		kind, state, rev := "binary", "enabled", ""
		if r.IsSource() {
			kind = "source"
			rev = repo.Revision(c.SourceDir(r))
		}
		if c.Repo(r.Name) == nil {
			state = "disabled"
			off = r.Name
		}
		if a.format == "tsv" {
			fmt.Printf("%s\t%s\t%s\t%s\t%s\n", r.Name, kind, state, r.Location(), rev)
			continue
		}
		line := fmt.Sprintf("%-12s %-8s %-8s %s", r.Name, kind, state, r.Location())
		if r.IsSource() {
			line += ", built from source here, not signed"
			if rev != "" {
				line += ", last fetched at " + rev
			}
		}
		fmt.Println(line)
	}
	if off != "" && a.format == "" && !a.quiet {
		fmt.Printf("\ntipi repo enable %s turns a repository on, and tipi --repo %s ... uses it for one command.\n", off, off)
	}
	return 0
}

func setDisabled(text, name string, disable bool) (string, bool, bool) {
	lines := strings.Split(text, "\n")
	var out []string
	in, found, changed, already := false, false, false, false
	header := -1
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]") {
			in = t == "["+name+"]"
			if in && !found {
				found = true
				out = append(out, l)
				header = len(out)
				continue
			}
		}
		if in && t == "Disabled" {
			already = true
			if !disable {
				changed = true
				continue
			}
		}
		out = append(out, l)
	}
	if disable && found && !already {
		out = slices.Insert(out, header, "Disabled")
		changed = true
	}
	return strings.Join(out, "\n"), found, changed
}

func (a *app) repoCmd(args []string) int {
	if len(args) != 2 || (args[0] != "enable" && args[0] != "disable") {
		fail("usage: tipi repo enable|disable NAME")
	}
	path := a.config
	if path == "" {
		path = a.host("/etc/tipi.conf")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		fail("%v", err)
	}
	text, found, changed := setDisabled(string(data), args[1], args[0] == "disable")
	if !found {
		fail("%s has no [%s] repository", path, args[1])
	}
	if !changed {
		fmt.Printf("%s is already %sd.\n", args[1], args[0])
		return 0
	}
	if a.dryRun {
		fmt.Printf("Would %s %s in %s.\n", args[0], args[1], path)
		return 0
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		fail("%v", err)
	}
	fmt.Printf("%s is %sd in %s.\n", args[1], args[0], path)
	return 0
}

func withoutTipiRepos(conf []byte) []byte {
	lines := strings.Split(string(conf), "\n")
	var out, section []string
	drop := false
	flush := func() {
		if !drop {
			out = append(out, section...)
		}
		section, drop = nil, false
	}
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]") {
			flush()
		}
		k, v, _ := strings.Cut(t, "=")
		if t == "Disabled" || strings.TrimSpace(k) == "Server" && strings.HasPrefix(strings.TrimSpace(v), "git+") {
			drop = true
		}
		section = append(section, l)
	}
	flush()
	return []byte(strings.Join(out, "\n"))
}

func (a *app) printSourceNote(c *repo.Config, items []*solve.Item) {
	byRepo := map[string][]string{}
	var order []string
	for _, it := range items {
		if byRepo[it.Pkg.Repo] == nil {
			order = append(order, it.Pkg.Repo)
		}
		byRepo[it.Pkg.Repo] = append(byRepo[it.Pkg.Repo], it.Pkg.Name)
	}
	for _, r := range order {
		where := r
		if rp := c.Repo(r); rp != nil {
			where = r + ": " + rp.Location()
		}
		fmt.Printf("Built from source here first (%s, not signed): %s\n", where, strings.Join(byRepo[r], " "))
	}
}

func (a *app) builtDir(c *repo.Config) string {
	return filepath.Join(c.WorkDir, "packages")
}

func (a *app) builtFiles(c *repo.Config) map[string]*alpm.PkgFile {
	out := make(map[string]*alpm.PkgFile)
	for _, f := range newPackages(a.builtDir(c), time.Time{}) {
		if pf, err := alpm.OpenPkgFile(f); err == nil {
			out[pf.Info.Name+" "+pf.Info.Version] = pf
		}
	}
	return out
}

func (a *app) cleanBuilt(built map[string]*alpm.PkgFile, items []*solve.Item) {
	bases := make(map[string]bool)
	for _, it := range items {
		bases[it.Pkg.Base] = true
		bases[it.Pkg.Name] = true
	}
	for _, pf := range built {
		if bases[pf.Info.Base] || bases[pf.Info.Name] {
			os.Remove(pf.Path)
		}
	}
}

type sourceJob struct {
	sb    *repo.SourceBase
	items []*solve.Item
}

func (a *app) buildSources(c *repo.Config, src *repo.Sources, plan *solve.Plan, items []*solve.Item, req *solve.Request) (bool, bool) {
	built := a.builtFiles(c)
	var jobs []*sourceJob
	byBase := map[*repo.SourceBase]*sourceJob{}
	for _, it := range items {
		sb := src.Base(it.Pkg)
		if sb == nil {
			fmt.Fprintf(os.Stderr, "tipi: %s has no TINYBUILD in %s\n", it.Pkg.Name, it.Pkg.Repo)
			return false, false
		}
		if built[it.Pkg.Name+" "+it.Pkg.Version] != nil {
			continue
		}
		j := byBase[sb]
		if j == nil {
			j = &sourceJob{sb: sb}
			byBase[sb] = j
			jobs = append(jobs, j)
		}
		j.items = append(j.items, it)
	}
	failed := map[string]bool{}
	depsChanged := false
	for i, j := range jobs {
		sb := j.sb
		if a.building[sb.Base] {
			fmt.Fprintf(os.Stderr, "tipi: %s needs itself to be built (a dependency cycle)\n", sb.Base)
			return false, false
		}
		fmt.Printf(":: building %s %s from %s (%d of %d)\n", sb.Base, sb.Version, sb.Repo, i+1, len(jobs))
		a.building[sb.Base] = true
		changed, ok := a.ensureBuildDeps(src, sb)
		depsChanged = depsChanged || changed
		if ok {
			ok = a.makeSource(c, src, sb)
		}
		delete(a.building, sb.Base)
		if !ok {
			fmt.Fprintf(os.Stderr, "tipi: building %s failed\n", sb.Base)
			for _, n := range sb.Names {
				failed[n] = true
				a.failed[n] = true
			}
		}
	}
	if len(failed) == 0 {
		return depsChanged, true
	}
	local := a.localDB()
	for changed := true; changed; {
		changed = false
		for _, it := range plan.Install {
			if failed[it.Pkg.Name] {
				continue
			}
			for _, ds := range it.Pkg.Depends {
				d := alpm.ParseDep(ds)
				if satisfiedLocally(local, d) {
					continue
				}
				if slices.ContainsFunc(plan.Install, func(o *solve.Item) bool { return failed[o.Pkg.Name] && d.SatisfiedBy(o.Pkg) }) {
					failed[it.Pkg.Name] = true
					changed = true
					break
				}
			}
		}
	}
	var dropped []string
	for _, it := range plan.Install {
		if failed[it.Pkg.Name] {
			dropped = append(dropped, it.Pkg.Name)
		}
	}
	fmt.Fprintf(os.Stderr, "tipi: not installed, because building failed: %s\n", strings.Join(dropped, " "))
	if !slices.ContainsFunc(items, func(it *solve.Item) bool { return !failed[it.Pkg.Name] }) {
		fmt.Println("Nothing was changed.")
		return false, false
	}
	if !a.confirm("Install the rest?") {
		return false, false
	}
	var keep []string
	for _, t := range req.Install {
		n := t[strings.LastIndexByte(t, '/')+1:]
		if !failed[n] {
			keep = append(keep, t)
		}
	}
	req.Install = keep
	for _, n := range dropped {
		req.Holds[n] = true
		a.ignore = append(a.ignore, n)
	}
	a.partial = true
	return true, true
}

func (a *app) ensureBuildDeps(src *repo.Sources, sb *repo.SourceBase) (bool, bool) {
	local := a.localDB()
	var missing []string
	for _, d := range append(append([]string{}, sb.Depends...), sb.MakeDepends...) {
		dep := alpm.ParseDep(d)
		if slices.Contains(sb.Names, dep.Name) || satisfiedLocally(local, dep) || slices.Contains(missing, d) {
			continue
		}
		if a.failed[dep.Name] {
			fmt.Fprintf(os.Stderr, "tipi: %s needs %s, which could not be built\n", sb.Base, d)
			return false, false
		}
		missing = append(missing, d)
	}
	if len(missing) == 0 {
		return false, true
	}
	fmt.Printf(":: installing what building %s needs: %s\n", sb.Base, strings.Join(missing, " "))
	saved := *a
	a.asDeps, a.needed, a.targetsIn, a.dryRun, a.nested = true, true, false, false, true
	rc := a.installCmd(missing)
	*a = saved
	return true, rc == 0
}

func (a *app) buildArch(c *repo.Config, sb *repo.SourceBase) string {
	local := a.localDB()
	for _, n := range sb.Names {
		if p := local.Get(n); p != nil && p.Arch != "any" && slices.Contains(sb.Arch, p.Arch) {
			return p.Arch
		}
	}
	for _, arch := range sb.Arch {
		if arch == c.Arch {
			return arch
		}
	}
	if strings.HasPrefix(c.Arch, "x86_64_v") && slices.Contains(sb.Arch, "x86_64") {
		return "x86_64"
	}
	return c.Arch
}

func (a *app) makeSource(c *repo.Config, src *repo.Sources, sb *repo.SourceBase) bool {
	if _, err := exec.LookPath("makep"); err != nil {
		fmt.Fprintf(os.Stderr, "tipi: makep is needed to build packages from %s (tipi install makep)\n", sb.Repo)
		return false
	}
	cx, cancel := ctx()
	dir, err := src.Checkout(cx, sb)
	cancel()
	if err != nil {
		fmt.Fprintf(os.Stderr, "tipi: could not download the files of %s: %v\n", sb.Base, err)
		return false
	}
	work := filepath.Join(c.WorkDir, "build", sb.Base)
	defer os.RemoveAll(work)
	os.RemoveAll(work)
	pkgDir, out := filepath.Join(work, "pkg"), filepath.Join(work, "out")
	if err := os.MkdirAll(work, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "tipi: %v\n", err)
		return false
	}
	if err := exec.Command("cp", "-r", "--", dir, pkgDir).Run(); err != nil {
		fmt.Fprintf(os.Stderr, "tipi: copying %s: %v\n", dir, err)
		return false
	}
	for _, d := range []string{"src", "out"} {
		os.MkdirAll(filepath.Join(work, d), 0o755)
	}
	who := buildUser()
	if os.Geteuid() == 0 {
		if err := chownTree(work, who); err != nil {
			fmt.Fprintf(os.Stderr, "tipi: %v\n", err)
			return false
		}
	}
	var env []string
	if who == "nobody" {
		env = append(env, "HOME="+work)
	}
	cmd := asUser(who, env, "makep", "-C", pkgDir, "-s", filepath.Join(work, "src"), "-o", out, "-a", a.buildArch(c, sb))
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return false
	}
	files := newPackages(out, time.Time{})
	if len(files) == 0 {
		fmt.Fprintf(os.Stderr, "tipi: building %s made no package file\n", sb.Base)
		return false
	}
	dest := a.builtDir(c)
	if err := os.MkdirAll(dest, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "tipi: %v\n", err)
		return false
	}
	for _, f := range files {
		to := filepath.Join(dest, filepath.Base(f))
		if os.Rename(f, to) != nil && copyFile(f, to) != nil {
			fmt.Fprintf(os.Stderr, "tipi: could not keep %s in %s\n", filepath.Base(f), dest)
			return false
		}
	}
	return true
}

func (a *app) escalate(c *repo.Config, src *repo.Sources, req *solve.Request, plan *solve.Plan) int {
	self, err := os.Executable()
	if err != nil {
		self = "tipi"
	}
	args := []string{self}
	if a.config != "" {
		abs, _ := filepath.Abs(a.config)
		args = append(args, "--config", abs)
	}
	if a.dbDir != depdb.DefaultDir(a.root) {
		args = append(args, "--db", a.dbDir)
	}
	if a.keep != 10 {
		args = append(args, "--keep", strconv.Itoa(a.keep))
	}
	for _, o := range a.overwrite {
		args = append(args, "--overwrite", o)
	}
	for _, r := range a.repos {
		args = append(args, "--repo", r)
	}
	for _, n := range a.ignore {
		args = append(args, "--ignore", n)
	}
	args = append(args, "--work", c.WorkDir, "--yes")
	for _, f := range []struct {
		on   bool
		flag string
	}{{a.asDeps, "--asdeps"}, {a.needed, "--needed"}, {a.noDeps, "--nodeps"}, {a.ignoreABI, "--ignore-abi"}, {a.force, "--force"},
		{a.noScripts, "--noscriptlet"}, {a.noHooks, "--nohooks"}, {a.quiet, "--quiet"}} {
		if f.on {
			args = append(args, f.flag)
		}
	}
	if req.Upgrade {
		args = append(args, "upgrade")
	} else {
		args = append(args, "install")
	}
	for _, t := range req.Install {
		if !strings.Contains(t, "/") {
			d := alpm.ParseDep(t)
			for _, it := range plan.Install {
				if it.File == nil && d.SatisfiedBy(it.Pkg) {
					t = it.Pkg.Repo + "/" + it.Pkg.Name
					break
				}
			}
		}
		args = append(args, t)
	}
	for _, f := range req.Files {
		args = append(args, f.Path)
	}
	var names []string
	for _, it := range plan.Install {
		names = append(names, it.Pkg.Name)
	}
	what := strings.Join(names, ", ")
	if len(names) > 6 {
		what = fmt.Sprintf("%s and %d more", strings.Join(names[:5], ", "), len(names)-5)
	}
	fmt.Printf(":: installing as root: %s\n", strings.Join(names, " "))
	var cmd *exec.Cmd
	if p, err := exec.LookPath("tinyhat-root"); err == nil {
		cmd = exec.Command(p, append([]string{"--why", "Installing " + what + " (built from source)."}, args...)...)
	} else if p, err := exec.LookPath("doas"); err == nil {
		cmd = exec.Command(p, args...)
	} else if p, err := exec.LookPath("sudo"); err == nil {
		cmd = exec.Command(p, args...)
	} else {
		fmt.Fprintf(os.Stderr, "tipi: installing needs root, and there is no tinyhat-root, doas or sudo; the packages are in %s\n", a.builtDir(c))
		return 1
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		if code := cmd.ProcessState.ExitCode(); code > 0 {
			return code
		}
		return 1
	}
	return 0
}
