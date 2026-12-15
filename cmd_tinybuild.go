package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/xyproto/tipi/alpm"
)

const (
	shippedTinybuilds = "/usr/share/tinyhat/tinybuilds"
	fetchedTinybuilds = "/var/lib/tinyhat/tinybuilds"
)

func (a *app) tinybuildDir(name string) string {
	if name == "" || strings.ContainsAny(name, "/<>=") {
		return ""
	}
	for _, d := range []string{fetchedTinybuilds, shippedTinybuilds} {
		dir := a.host(filepath.Join(d, name))
		if exists(filepath.Join(dir, ".SRCINFO")) {
			return dir
		}
	}
	return ""
}

type tinybuild struct {
	name    string
	version string
	desc    string
	deps    []string
	dir     string
}

func (a *app) readTinybuild(name string) *tinybuild {
	dir := a.tinybuildDir(name)
	if dir == "" {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(dir, ".SRCINFO"))
	if err != nil {
		return nil
	}
	t := &tinybuild{name: name, dir: dir}
	var ver, rel, epoch string
	for line := range strings.SplitSeq(string(data), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), " = ")
		if !ok {
			continue
		}
		base, _, _ := strings.Cut(key, "_")
		switch {
		case key == "pkgver" && ver == "":
			ver = value
		case key == "pkgrel" && rel == "":
			rel = value
		case key == "epoch" && epoch == "":
			epoch = value + ":"
		case key == "pkgdesc" && t.desc == "":
			t.desc = value
		case base == "depends" || base == "makedepends":
			t.deps = append(t.deps, value)
		}
	}
	t.version = epoch + ver + "-" + rel
	return t
}

func (a *app) allTinybuilds() []*tinybuild {
	seen := make(map[string]bool)
	var out []*tinybuild
	for _, d := range []string{fetchedTinybuilds, shippedTinybuilds} {
		entries, _ := os.ReadDir(a.host(d))
		for _, e := range entries {
			if seen[e.Name()] {
				continue
			}
			if t := a.readTinybuild(e.Name()); t != nil {
				seen[e.Name()] = true
				out = append(out, t)
			}
		}
	}
	return out
}

func buildUser() string {
	for _, v := range []string{"DOAS_USER", "SUDO_USER"} {
		if u := os.Getenv(v); u != "" && u != "root" {
			return u
		}
	}
	if os.Geteuid() != 0 {
		if u, err := user.Current(); err == nil {
			return u.Username
		}
	}
	return "nobody"
}

func chownTree(dir, name string) error {
	u, err := user.Lookup(name)
	if err != nil {
		return err
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	return filepath.Walk(dir, func(p string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(p, uid, gid)
	})
}

func asUser(name string, env []string, argv ...string) *exec.Cmd {
	if os.Geteuid() != 0 {
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Env = append(os.Environ(), env...)
		return cmd
	}
	args := append([]string{"-u", name, "--", "env"}, env...)
	return exec.Command("runuser", append(args, argv...)...)
}

func (a *app) buildTinybuilds(names []string) int {
	if len(names) == 0 {
		return 0
	}
	if os.Geteuid() != 0 && !a.dryRun {
		fail("installing a TINYBUILD needs root (doas tipi install ...)")
	}
	done := make(map[string]bool)
	before := a.orphanNames(true, false)
	rc := 0
	for _, n := range names {
		if !a.buildTinybuild(n, done) {
			rc = 1
		}
	}
	if !a.dryRun {
		a.removeNewOrphans(before)
	}
	return rc
}

func (a *app) removeNewOrphans(before []string) {
	var gone []string
	for _, n := range a.orphanNames(true, false) {
		if !slices.Contains(before, n) {
			gone = append(gone, n)
		}
	}
	if len(gone) == 0 {
		return
	}
	saved := *a
	a.yes, a.recursive, a.quiet = true, true, true
	a.removeCmd(gone)
	*a = saved
}

func (a *app) buildTinybuild(name string, done map[string]bool) bool {
	if done[name] {
		return true
	}
	done[name] = true
	t := a.readTinybuild(name)
	if t == nil {
		fmt.Fprintf(os.Stderr, "tipi: there is no TINYBUILD named %s\n", name)
		return false
	}
	local := a.localDB()
	if p := local.Get(name); p != nil && a.needed && p.Version == t.version {
		fmt.Printf("warning: %s-%s is up to date -- skipping\n", name, t.version)
		return true
	}
	var deps []string
	for _, d := range t.deps {
		dep := alpm.ParseDep(d)
		if a.tinybuildDir(dep.Name) != "" && dep.Name != name {
			if local.Get(dep.Name) == nil && !a.buildTinybuild(dep.Name, done) {
				return false
			}
			continue
		}
		if !satisfiedLocally(local, dep) {
			deps = append(deps, d)
		}
	}
	if a.dryRun {
		fmt.Printf("TINYBUILD: would build and install %s %s", name, t.version)
		if len(deps) > 0 {
			fmt.Printf(" (after installing %s)", strings.Join(deps, " "))
		}
		fmt.Println()
		return true
	}
	if len(deps) > 0 {
		saved := *a
		a.asDeps, a.needed = true, true
		rc := a.installCmd(deps)
		*a = saved
		if rc != 0 {
			return false
		}
	}
	work, err := os.MkdirTemp(a.host("/var/tmp"), "tinybuild.")
	if err != nil {
		fmt.Fprintf(os.Stderr, "tipi: %v\n", err)
		return false
	}
	defer os.RemoveAll(work)
	pkgDir := filepath.Join(work, "pkg")
	if err := exec.Command("cp", "-r", t.dir, pkgDir).Run(); err != nil {
		fmt.Fprintf(os.Stderr, "tipi: copying %s: %v\n", t.dir, err)
		return false
	}
	for _, d := range []string{"src", "out", "build"} {
		os.MkdirAll(filepath.Join(work, d), 0o755)
	}
	who := buildUser()
	if os.Geteuid() == 0 {
		if err := chownTree(work, who); err != nil {
			fmt.Fprintf(os.Stderr, "tipi: %v\n", err)
			return false
		}
	}
	fmt.Printf(":: building %s from its TINYBUILD\n", name)
	var env []string
	if who == "nobody" {
		env = append(env, "HOME="+work)
	}
	var cmd *exec.Cmd
	if exists(filepath.Join(pkgDir, "TINYBUILD")) {
		cmd = asUser(who, env, "makep", "-C", pkgDir, "-s", filepath.Join(work, "src"), "-o", filepath.Join(work, "out"))
	} else {
		if !a.haveMakepkg() {
			return false
		}
		env = append(env, "SRCDEST="+filepath.Join(work, "src"), "PKGDEST="+filepath.Join(work, "out"), "BUILDDIR="+filepath.Join(work, "build"))
		cmd = asUser(who, env, "sh", "-c", `cd "$1" && makepkg --nodeps --noconfirm`, "sh", pkgDir)
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "tipi: building %s failed: %v\n", name, err)
		return false
	}
	files := newPackages(filepath.Join(work, "out"), time.Time{})
	if len(files) == 0 {
		fmt.Fprintf(os.Stderr, "tipi: building %s made no package file\n", name)
		return false
	}
	saved := *a
	a.needed = false
	rc := a.installCmd(files)
	*a = saved
	return rc == 0
}

func satisfiedLocally(local *alpm.DB, dep alpm.Dep) bool {
	return slices.ContainsFunc(local.Packages(), dep.SatisfiedBy)
}

func (a *app) haveMakepkg() bool {
	if _, err := exec.LookPath("makepkg"); err == nil {
		return true
	}
	fmt.Println("Building Arch Linux PKGBUILDs needs makepkg, which comes with pacman.")
	if !a.confirm("Install pacman?") {
		return false
	}
	saved := *a
	a.asDeps, a.needed = true, true
	rc := a.installCmd([]string{"pacman"})
	*a = saved
	return rc == 0
}

func (a *app) refreshTinybuilds() {
	if os.Geteuid() != 0 || a.root != "/" {
		return
	}
	if _, err := exec.LookPath("git"); err != nil {
		return
	}
	tmp, err := os.MkdirTemp(a.host("/var/tmp"), "tinybuilds.")
	if err != nil {
		return
	}
	defer os.RemoveAll(tmp)
	fmt.Println(":: fetching the latest TINYBUILD files")
	repoDir := filepath.Join(tmp, "repo")
	clone := exec.Command("git", "clone", "-q", "--depth", "1", "--filter=blob:none", "--sparse", "https://github.com/xyproto/tinyhat", repoDir)
	clone.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if clone.Run() != nil || exec.Command("git", "-C", repoDir, "sparse-checkout", "set", "packages/tinyhat-tinybuilds").Run() != nil {
		fmt.Fprintln(os.Stderr, "warning: could not fetch the latest TINYBUILD files, using the ones that are here")
		return
	}
	src := filepath.Join(repoDir, "packages", "tinyhat-tinybuilds")
	entries, _ := os.ReadDir(src)
	next := a.host(fetchedTinybuilds) + ".new"
	os.RemoveAll(next)
	if err := os.MkdirAll(next, 0o755); err != nil {
		return
	}
	for _, e := range entries {
		d := filepath.Join(src, e.Name())
		if e.IsDir() && exists(filepath.Join(d, ".SRCINFO")) {
			exec.Command("cp", "-r", d, filepath.Join(next, e.Name())).Run()
		}
	}
	old := a.host(fetchedTinybuilds) + ".old"
	os.RemoveAll(old)
	os.Rename(a.host(fetchedTinybuilds), old)
	if os.Rename(next, a.host(fetchedTinybuilds)) == nil {
		os.RemoveAll(old)
	}
}

func (a *app) outdatedTinybuilds() []string {
	local := a.localDB()
	var installed []string
	for _, t := range a.allTinybuilds() {
		if local.Get(t.name) != nil {
			installed = append(installed, t.name)
		}
	}
	if len(installed) == 0 {
		return nil
	}
	a.refreshTinybuilds()
	var out []string
	for _, n := range installed {
		t := a.readTinybuild(n)
		if p := local.Get(n); t != nil && p != nil && alpm.Vercmp(t.version, p.Version) > 0 {
			out = append(out, n)
		}
	}
	return out
}
