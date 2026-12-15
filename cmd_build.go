package main

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/xyproto/tipi/alpm"
	"github.com/xyproto/tipi/repo"
	"github.com/xyproto/tipi/solve"
)

func (a *app) downgradeCmd(args []string) int {
	if len(args) == 0 {
		fail("usage: tipi downgrade NAME=VERSION...")
	}
	c := a.cfg()
	local := a.localDB()
	var files []*alpm.PkgFile
	var names []string
	for _, arg := range args {
		name, ver, ok := strings.Cut(arg, "=")
		if !ok || ver == "" {
			fail("usage: tipi downgrade NAME=VERSION (see tipi info NAME for the installed version)")
		}
		path := a.findCached(c, name, ver)
		if path == "" {
			path = a.fetchArchive(c, local, name, ver)
		}
		pf, err := alpm.OpenPkgFile(path)
		if err != nil {
			fail("%v", err)
		}
		files = append(files, pf)
		names = append(names, name)
	}
	req := &solve.Request{Files: files, HoldPkg: c.HoldPkg, NoDeps: a.noDeps}
	src := a.sources(c, false)
	req.Holds = a.holds(c)
	for _, n := range names {
		delete(req.Holds, n)
	}
	rc := a.execute(c, src, req, "downgrade "+strings.Join(args, " "))
	if rc == 0 && !a.dryRun {
		h := a.holds(c)
		for _, n := range names {
			h[n] = true
		}
		a.writeHolds(h)
		fmt.Printf("Held so upgrades keep it: %s (tipi unhold to undo).\n", strings.Join(names, " "))
	}
	return rc
}

func (a *app) findCached(c *repo.Config, name, ver string) string {
	var found []string
	for _, dir := range c.CacheDirs {
		matches, _ := filepath.Glob(filepath.Join(a.root, dir, name+"-"+ver+"*.pkg.tar.*"))
		for _, m := range matches {
			if strings.HasSuffix(m, ".sig") || strings.HasSuffix(m, ".part") {
				continue
			}
			pf, err := alpm.OpenPkgFile(m)
			if err != nil || pf.Info.Name != name {
				continue
			}
			v := pf.Info.Version
			if v == ver || strings.HasPrefix(v, ver+"-") {
				found = append(found, m)
			}
		}
	}
	if len(found) == 0 {
		return ""
	}
	sort.Strings(found)
	return found[len(found)-1]
}

func isArchLinux(c *repo.Config) bool {
	for _, r := range c.Repos {
		for _, s := range r.Servers {
			if strings.Contains(s, "archlinux32") || strings.Contains(s, "archlinuxarm") {
				return false
			}
		}
	}
	return c.Arch == "x86_64"
}

func (a *app) fetchArchive(c *repo.Config, local *alpm.DB, name, ver string) string {
	if !isArchLinux(c) {
		fail("%s %s is not in the package cache, and only Arch Linux (x86_64) has an archive of old versions", name, ver)
	}
	if !strings.Contains(ver, "-") {
		fail("%s %s is not in the cache; give the full version with the release, like %s=%s-1, to download it from the Arch archive", name, ver, name, ver)
	}
	arches := []string{c.Arch, "any"}
	if p := local.Get(name); p != nil && p.Arch == "any" {
		arches = []string{"any", c.Arch}
	}
	src := repo.NewSources(c)
	cx, cancel := ctx()
	defer cancel()
	var errs []string
	for _, arch := range arches {
		file := fmt.Sprintf("%s-%s-%s.pkg.tar.zst", name, ver, arch)
		url := fmt.Sprintf("https://archive.archlinux.org/packages/%c/%s/%s", name[0], name, file)
		dest := filepath.Join(c.CacheDir(), file)
		if err := src.Fetcher.Get(cx, repo.Request{URLs: []string{url}, Dest: dest, Label: file}); err != nil {
			errs = append(errs, err.Error())
			continue
		}
		if err := src.Fetcher.Get(cx, repo.Request{URLs: []string{url + ".sig"}, Dest: dest + ".sig", Label: file + ".sig"}); err != nil {
			os.Remove(dest)
			fail("%s has no signature in the archive: %v", file, err)
		}
		a.verifyLocalFile(c, dest)
		return dest
	}
	fail("%s %s is not in the cache or the Arch archive: %s", name, ver, strings.Join(errs, "; "))
	return ""
}

type srcinfo struct {
	pkgbase  string
	names    []string
	deps     []string
	makeDeps []string
}

func parseSrcinfo(data []byte) *srcinfo {
	s := &srcinfo{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		key, value, ok := strings.Cut(strings.TrimSpace(sc.Text()), " = ")
		if !ok {
			continue
		}
		base, _, _ := strings.Cut(key, "_")
		switch {
		case key == "pkgbase":
			s.pkgbase = value
		case key == "pkgname":
			s.names = append(s.names, value)
		case base == "depends":
			s.deps = append(s.deps, value)
		case base == "makedepends" || base == "checkdepends":
			s.makeDeps = append(s.makeDeps, value)
		}
	}
	return s
}

func (a *app) buildCmd(args []string) int {
	if len(args) == 0 {
		args = []string{"."}
	}
	var names []string
	for _, arg := range args {
		if fi, err := os.Stat(arg); err != nil || !fi.IsDir() {
			names = append(names, arg)
		}
	}
	if len(names) > 0 {
		if len(names) != len(args) {
			fail("give either directories or package names to tipi build, not both")
		}
		if a.on != "" {
			fail("--on HOST builds a TINYBUILD or PKGBUILD directory")
		}
		return a.sourceBuild(names, true, false)
	}
	var built []string
	for _, dir := range args {
		abs, err := filepath.Abs(dir)
		if err != nil {
			fail("%v", err)
		}
		tool := ""
		switch {
		case exists(filepath.Join(abs, "TINYBUILD")):
			tool = "makep"
		case exists(filepath.Join(abs, "PKGBUILD")):
			tool = "makepkg"
		default:
			fail("%s has no TINYBUILD or PKGBUILD", dir)
		}
		info := a.readSrcinfo(abs, tool)
		start := time.Now().Add(-time.Second)
		if a.on != "" {
			a.buildRemote(abs, tool, info)
		} else {
			a.installBuildDeps(info)
			cmd := exec.Command(tool)
			if tool == "makepkg" {
				cmd.Args = append(cmd.Args, "--nodeps", "--force")
			}
			cmd.Dir = abs
			cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
			if err := cmd.Run(); err != nil {
				fail("%s in %s failed: %v", tool, dir, err)
			}
		}
		files := newPackages(abs, start)
		if len(files) == 0 {
			fail("%s in %s made no package file", tool, dir)
		}
		for _, f := range files {
			fmt.Printf("Built %s\n", f)
		}
		built = append(built, files...)
	}
	if a.install {
		return a.installCmd(built)
	}
	return 0
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func (a *app) readSrcinfo(dir, tool string) *srcinfo {
	if data, err := os.ReadFile(filepath.Join(dir, ".SRCINFO")); err == nil {
		return parseSrcinfo(data)
	}
	cmd := exec.Command(tool, "--printsrcinfo")
	if tool == "makep" {
		cmd = exec.Command(tool, "--srcinfo")
	}
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return &srcinfo{}
	}
	return parseSrcinfo(out)
}

func (a *app) installBuildDeps(info *srcinfo) {
	local := a.localDB()
	var missing []string
	world := local.Packages()
	for _, d := range append(append([]string{}, info.deps...), info.makeDeps...) {
		dep := alpm.ParseDep(d)
		ok := slices.ContainsFunc(world, dep.SatisfiedBy)
		if !ok {
			missing = append(missing, d)
		}
	}
	if len(missing) == 0 {
		return
	}
	fmt.Printf("Installing what the build needs: %s\n", strings.Join(missing, " "))
	saved := a.asDeps
	a.asDeps = true
	if rc := a.installCmd(missing); rc != 0 {
		fail("the build dependencies could not be installed")
	}
	a.asDeps = saved
}

func newPackages(dir string, since time.Time) []string {
	matches, _ := filepath.Glob(filepath.Join(dir, "*.pkg.tar.*"))
	var out []string
	for _, m := range matches {
		if strings.HasSuffix(m, ".sig") || strings.HasSuffix(m, ".part") {
			continue
		}
		if fi, err := os.Stat(m); err == nil && fi.ModTime().After(since) {
			out = append(out, m)
		}
	}
	sort.Strings(out)
	return out
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (a *app) buildRemote(dir, tool string, info *srcinfo) {
	name := info.pkgbase
	if name == "" && len(info.names) > 0 {
		name = info.names[0]
	}
	if name == "" {
		name = filepath.Base(dir)
	}
	remote := ".cache/tipi/build/" + name
	arch := a.cfg().Arch
	fmt.Printf("Building %s on %s for %s...\n", name, a.on, arch)
	pack := exec.Command("tar", "-C", dir, "--exclude=*.pkg.tar.*", "--exclude=src", "--exclude=pkg", "-cf", "-", ".")
	unpack := exec.Command("ssh", a.on, "rm -rf "+shellQuote(remote)+" && mkdir -p "+shellQuote(remote)+" && tar -C "+shellQuote(remote)+" -xf -")
	pipe, err := pack.StdoutPipe()
	if err != nil {
		fail("%v", err)
	}
	unpack.Stdin = pipe
	unpack.Stderr = os.Stderr
	if err := unpack.Start(); err != nil {
		fail("ssh %s: %v", a.on, err)
	}
	if err := pack.Run(); err != nil {
		fail("packing %s: %v", dir, err)
	}
	if err := unpack.Wait(); err != nil {
		fail("copying %s to %s: %v", dir, a.on, err)
	}
	run := "cd " + shellQuote(remote) + " && CARCH=" + shellQuote(arch) + " "
	if tool == "makepkg" {
		run += "makepkg --syncdeps --noconfirm --force"
	} else {
		run += "makep"
	}
	cmd := exec.Command("ssh", "-t", a.on, run)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		fail("the build on %s failed: %v", a.on, err)
	}
	fetch := exec.Command("ssh", a.on, "cd "+shellQuote(remote)+" && tar -cf - *.pkg.tar.*")
	untar := exec.Command("tar", "-C", dir, "-m", "-xf", "-")
	out, err := fetch.StdoutPipe()
	if err != nil {
		fail("%v", err)
	}
	untar.Stdin = out
	if err := untar.Start(); err != nil {
		fail("%v", err)
	}
	if err := fetch.Run(); err != nil {
		fail("getting the packages from %s: %v", a.on, err)
	}
	if err := untar.Wait(); err != nil {
		fail("%v", err)
	}
}
