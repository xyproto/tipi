package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/xyproto/tipi/alpm"
	"github.com/xyproto/tipi/repo"
	"github.com/xyproto/tipi/solve"
)

func elfNeedsSSE2(head []byte) bool {
	if len(head) < 52 || string(head[:4]) != "\x7fELF" || head[4] != 1 || head[5] != 1 {
		return false
	}
	le := binary.LittleEndian
	phoff := int(le.Uint32(head[28:]))
	phentsize := int(le.Uint16(head[42:]))
	phnum := int(le.Uint16(head[44:]))
	for i := range phnum {
		ph := phoff + i*phentsize
		if ph+32 > len(head) {
			return false
		}
		typ := le.Uint32(head[ph:])
		if typ != 4 && typ != 0x6474e553 {
			continue
		}
		off, size := int(le.Uint32(head[ph+4:])), int(le.Uint32(head[ph+16:]))
		if off < 0 || off+size > len(head) {
			continue
		}
		notes := head[off : off+size]
		for len(notes) >= 12 {
			namesz, descsz, ntype := int(le.Uint32(notes)), int(le.Uint32(notes[4:])), le.Uint32(notes[8:])
			nameEnd := 12 + (namesz+3)&^3
			descEnd := nameEnd + (descsz+3)&^3
			if descEnd > len(notes) || nameEnd > len(notes) {
				break
			}
			if ntype == 5 && namesz == 4 && string(notes[12:15]) == "GNU" {
				props := notes[nameEnd : nameEnd+descsz]
				for len(props) >= 8 {
					pt, ps := le.Uint32(props), int(le.Uint32(props[4:]))
					if 8+ps > len(props) {
						break
					}
					if ps >= 4 {
						v := le.Uint32(props[8:])
						if pt == 0xc0008002 && v != 0 {
							return true
						}
						if pt == 0xc0010001 && v&(1<<3|1<<4|1<<5) != 0 {
							return true
						}
					}
					props = props[8+(ps+3)&^3:]
				}
			}
			notes = notes[descEnd:]
		}
	}
	return false
}

func unfitFile(pf *alpm.PkgFile) string {
	nosse2, nocx8 := !cpuHas("sse2"), !cpuHas("cx8")
	if !nosse2 && !nocx8 {
		return ""
	}
	reason := ""
	pf.Walk(func(h *tar.Header, r io.Reader) error {
		if reason != "" || h.Typeflag != tar.TypeReg || (h.Mode&0o111 == 0 && !strings.Contains(h.Name, ".so")) {
			return nil
		}
		br := bufio.NewReaderSize(r, 64<<10)
		head, _ := br.Peek(64 << 10)
		if len(head) < 4 || string(head[:4]) != "\x7fELF" {
			return nil
		}
		if nosse2 && elfNeedsSSE2(head) {
			reason = "sse2"
			return nil
		}
		if nocx8 {
			tail := []byte{}
			buf := make([]byte, 64<<10)
			for {
				n, err := br.Read(buf)
				chunk := append(tail, buf[:n]...)
				if bytes.Contains(chunk, []byte(`Go build ID: "`)) || bytes.Contains(chunk, []byte("/rustc/")) {
					reason = "gorust"
					return nil
				}
				tail = append([]byte{}, chunk[max(0, len(chunk)-16):]...)
				if err != nil {
					return nil
				}
			}
		}
		return nil
	}, false)
	return reason
}

type srcPlan struct {
	order     []string
	kind      map[string]string
	why       map[string]string
	base      map[string]string
	size      map[string]int64
	aur       map[string]bool
	requested []string
	workroot  string
	tools     bool
	src       *repo.Sources
	local     *alpm.DB
}

func gorustMessage(name string) {
	fmt.Fprintf(os.Stderr, "tipi: %s has programs written in Go or Rust, which need a Pentium or newer CPU, so it cannot run on this computer\n", name)
}

func (sp *srcPlan) srcinfoField(base, name, key, arch string) []string {
	data, err := os.ReadFile(filepath.Join(sp.workroot, "pkgbuilds", base, ".SRCINFO"))
	if err != nil {
		return nil
	}
	var global, own []string
	section, hasOwn := "", false
	for line := range strings.SplitSeq(string(data), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), " = ")
		if !ok {
			continue
		}
		if k == "pkgname" {
			section = v
			continue
		}
		if k != key && k != key+"_"+arch {
			continue
		}
		switch section {
		case "":
			global = append(global, v)
		case name:
			own, hasOwn = append(own, v), true
		}
	}
	if hasOwn {
		return own
	}
	return global
}

func (a *app) fetchPKGBUILD(sp *srcPlan, base string) bool {
	dir := filepath.Join(sp.workroot, "pkgbuilds", base)
	if exists(filepath.Join(dir, ".SRCINFO")) {
		return true
	}
	os.MkdirAll(filepath.Dir(dir), 0o755)
	clone := func(u string) bool {
		os.RemoveAll(dir)
		cmd := exec.Command("git", "clone", "-q", "--depth", "1", u, dir)
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		return cmd.Run() == nil && exists(filepath.Join(dir, ".SRCINFO"))
	}
	if clone("https://gitlab.archlinux.org/archlinux/packaging/packages/" + strings.ReplaceAll(base, "+", "plus") + ".git") {
		return true
	}
	if clone("https://aur.archlinux.org/" + base + ".git") {
		sp.aur[base] = true
		return true
	}
	return false
}

func (a *app) planSource(sp *srcPlan, n string, force bool) bool {
	if sp.kind[n] != "" {
		return true
	}
	if !force && satisfiedLocally(sp.local, alpm.ParseDep(n)) {
		sp.kind[n] = "installed"
		return true
	}
	sp.kind[n] = "pending"
	if p := sp.src.Get(n); p != nil && !force {
		plan, err := solve.Solve(sp.local, sp.src, &solve.Request{Install: []string{n}, Holds: a.holds(sp.src.Config)})
		if err == nil {
			var pkgs []*alpm.Package
			for _, it := range plan.Install {
				pkgs = append(pkgs, it.Pkg)
			}
			dl := sp.src.Plan(pkgs)
			cx, cancel := ctx()
			err = sp.src.Fetch(cx, dl)
			cancel()
			if err != nil {
				sp.why[n] = "could not be downloaded"
				return a.planFromPKGBUILD(sp, n)
			}
			var bad []string
			for _, d := range dl {
				pf, err := alpm.OpenPkgFile(d.Path)
				if err != nil {
					continue
				}
				switch unfitFile(pf) {
				case "sse2":
					sp.why[d.Pkg.Name] = "uses SSE2"
				case "gorust":
					gorustMessage(d.Pkg.Name)
					return false
				default:
					continue
				}
				bad = append(bad, d.Pkg.Name)
			}
			for _, b := range bad {
				if b != n {
					delete(sp.kind, b)
					if !a.planSource(sp, b, true) {
						return false
					}
				}
			}
			if slices.Contains(bad, n) {
				return a.planFromPKGBUILD(sp, n)
			}
			sp.kind[n] = "binary"
			sp.order = append(sp.order, n)
			return true
		}
	}
	if sp.why[n] == "" {
		sp.why[n] = "not in the package repositories, or its dependencies do not fit"
		if force {
			sp.why[n] = "built from source on request"
		}
	}
	return a.planFromPKGBUILD(sp, n)
}

func (a *app) planFromPKGBUILD(sp *srcPlan, n string) bool {
	base := n
	if p := sp.src.Get(n); p != nil && p.Base != "" {
		base = p.Base
	}
	if !a.fetchPKGBUILD(sp, base) {
		fmt.Fprintf(os.Stderr, "tipi: no PKGBUILD found for %s in Arch Linux or the AUR (looked for %s)\n", n, base)
		return false
	}
	arch := "i686"
	if c := sp.src.Config.Arch; !is32x86(c) {
		arch = c
	}
	if !cpuHas("cx8") {
		for _, d := range sp.srcinfoField(base, n, "makedepends", arch) {
			if slices.Contains([]string{"go", "rust", "cargo", "rustup"}, alpm.ParseDep(d).Name) {
				gorustMessage(n)
				return false
			}
		}
	}
	if !sp.tools {
		sp.tools = true
		for _, t := range []string{"autoconf", "automake", "binutils", "bison", "fakeroot", "file", "findutils", "flex", "gettext", "grep", "gzip", "libtool", "m4", "make", "patch", "pkgconf", "sed", "texinfo", "which"} {
			if !a.planSource(sp, t, false) {
				return false
			}
		}
	}
	sp.base[n] = base
	sp.size[n] = 5 << 20
	if p := sp.src.Get(n); p != nil && p.Size > 0 {
		sp.size[n] = p.Size
	}
	deps := append(sp.srcinfoField(base, n, "depends", arch), sp.srcinfoField(base, n, "makedepends", arch)...)
	for _, d := range deps {
		dep := alpm.ParseDep(d)
		if satisfiedLocally(sp.local, dep) {
			continue
		}
		name := dep.Name
		if strings.Contains(name, ".so") {
			provs := sp.src.Providers(dep)
			if len(provs) == 0 {
				fmt.Fprintf(os.Stderr, "tipi: nothing provides %s, which %s needs\n", d, n)
				return false
			}
			name = provs[0].Name
		}
		if name != n && !a.planSource(sp, name, false) {
			return false
		}
	}
	sp.kind[n] = "source"
	sp.order = append(sp.order, n)
	return true
}

func cpuSpeed() float64 {
	if data, err := os.ReadFile("/run/tinyhat-bench/bench.conf"); err == nil {
		var capacity, cores float64
		for line := range strings.SplitSeq(string(data), "\n") {
			k, v, _ := strings.Cut(line, "=")
			f, _ := strconv.ParseFloat(strings.TrimSpace(v), 64)
			switch k {
			case "capacity":
				capacity = f
			case "cores":
				cores = f
			}
		}
		if capacity > 0 {
			return max(1, capacity*max(cores, 1)/12700)
		}
	}
	var sum float64
	if data, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		for line := range strings.SplitSeq(string(data), "\n") {
			if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == "bogomips" {
				f, _ := strconv.ParseFloat(strings.TrimSpace(v), 64)
				sum += f
			}
		}
	}
	if sum <= 0 {
		return 1000
	}
	return sum
}

func human(minutes float64) string {
	switch {
	case minutes < 2:
		return "a minute or two"
	case minutes < 90:
		return fmt.Sprintf("about %d minutes", int(minutes))
	case minutes < 2880:
		return fmt.Sprintf("about %d hours", int((minutes+30)/60))
	}
	return fmt.Sprintf("about %d days", int((minutes+720)/1440))
}

func freeMiB(dir string) int64 {
	out, err := exec.Command("df", "-Pm", dir).Output()
	if err != nil {
		return 0
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) < 2 {
		return 0
	}
	f := strings.Fields(lines[1])
	if len(f) < 4 {
		return 0
	}
	n, _ := strconv.ParseInt(f[3], 10, 64)
	return n
}

func (a *app) sourceSummary(sp *srcPlan) (int64, bool) {
	var srcs, bins []string
	var srcBytes, binBytes int64
	for _, n := range sp.order {
		switch sp.kind[n] {
		case "source":
			srcs = append(srcs, n)
			srcBytes += sp.size[n]
		case "binary":
			bins = append(bins, n)
			if p := sp.src.Get(n); p != nil {
				binBytes += p.Size
			}
		}
	}
	if len(srcs) == 0 {
		return 0, false
	}
	minutes := float64(srcBytes) / (1 << 20) * 1.2 * 2000 / cpuSpeed()
	need := srcBytes>>20*8 + binBytes>>20 + 300
	fmt.Println()
	fmt.Println("These packages have to be built from source for this computer:")
	for _, n := range srcs {
		why := sp.why[n]
		if why == "" {
			why = "needed to build the others"
		}
		fmt.Printf("  %-24s %s\n", n, why)
	}
	for _, n := range srcs {
		if sp.aur[sp.base[n]] {
			fmt.Printf("%s is from the AUR, made by users and not checked by Arch Linux: read %s first\n", n, filepath.Join(sp.workroot, "pkgbuilds", sp.base[n], "PKGBUILD"))
		}
	}
	if len(bins) > 0 {
		fmt.Printf("and these come from the package repositories: %s\n", strings.Join(bins, " "))
	}
	fmt.Printf("Rough estimate: %s on this CPU, and %d MiB of disk space while building.\n", human(minutes), need)
	return need, true
}

func mediaMounts() []string {
	data, err := os.ReadFile("/proc/self/mounts")
	if err != nil {
		return nil
	}
	var out []string
	for line := range strings.SplitSeq(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) > 2 && strings.HasPrefix(f[1], "/media/") {
			out = append(out, f[1]+"\t"+f[2])
		}
	}
	return out
}

type buildPlace struct {
	dir   string
	image string
	mount string
}

func (a *app) useDrive(m, fstype string, need int64, who string) (*buildPlace, bool) {
	bp := &buildPlace{dir: filepath.Join(m, "tinyhat-build")}
	switch fstype {
	case "vfat", "exfat", "ntfs", "ntfs3", "fuseblk":
		if fstype == "vfat" && need > 4000 {
			fmt.Printf("%s is FAT32, which holds at most 4 GB in one file, and about %d MiB are needed.\n", m, need)
			return nil, false
		}
		bp.image, bp.mount = filepath.Join(m, "tinyhat-build.img"), "/run/tinyhat-build"
		ok := exec.Command("truncate", "-s", fmt.Sprintf("%dM", need), bp.image).Run() == nil &&
			exec.Command("mkfs.xfs", "-q", "-f", bp.image).Run() == nil &&
			os.MkdirAll(bp.mount, 0o755) == nil &&
			exec.Command("mount", "-o", "loop", bp.image, bp.mount).Run() == nil
		if !ok {
			os.Remove(bp.image)
			return nil, false
		}
		bp.dir = filepath.Join(bp.mount, "build")
	}
	if os.MkdirAll(bp.dir, 0o755) != nil || chownTree(bp.dir, who) != nil {
		return nil, false
	}
	fmt.Printf("Building on %s.\n", m)
	return bp, true
}

func (a *app) chooseDrive(need int64, who string) (*buildPlace, bool) {
	fmt.Printf("\nThere is not enough space here: %d MiB free in /var/tmp, about %d MiB needed.\n", freeMiB("/var/tmp"), need)
	if !a.confirm("Build on a USB stick or another drive instead?") {
		return nil, false
	}
	for _, mf := range mediaMounts() {
		m, fstype, _ := strings.Cut(mf, "\t")
		if free := freeMiB(m); free >= need && a.confirm(fmt.Sprintf("Use %s (%d MiB free) for building?", m, free)) {
			if bp, ok := a.useDrive(m, fstype, need, who); ok {
				return bp, true
			}
		}
	}
	fmt.Printf("Insert a USB stick or drive with at least %d MiB free. Press Ctrl+C to cancel.\n", need)
	before := mediaMounts()
	for range 600 {
		time.Sleep(time.Second)
		now := mediaMounts()
		for _, mf := range now {
			if slices.Contains(before, mf) {
				continue
			}
			m, fstype, _ := strings.Cut(mf, "\t")
			free := freeMiB(m)
			if free < need {
				fmt.Printf("%s has only %d MiB free, about %d MiB are needed. Insert another one, or press Ctrl+C to cancel.\n", m, free, need)
				continue
			}
			if a.confirm(fmt.Sprintf("Use %s (%d MiB free) for building?", m, free)) {
				if bp, ok := a.useDrive(m, fstype, need, who); ok {
					return bp, true
				}
			}
		}
		before = now
	}
	fmt.Println("No drive was inserted.")
	return nil, false
}

func (bp *buildPlace) cleanup() {
	os.RemoveAll(bp.dir)
	if bp.image != "" {
		exec.Command("umount", bp.mount).Run()
		os.Remove(bp.image)
	}
}

func (a *app) buildFromPKGBUILD(sp *srcPlan, bp *buildPlace, n, who string) bool {
	base := sp.base[n]
	work := filepath.Join(bp.dir, base)
	out := filepath.Join(work, "out")
	if !exists(out) {
		os.RemoveAll(work)
		if os.MkdirAll(work, 0o755) != nil || exec.Command("cp", "-r", filepath.Join(sp.workroot, "pkgbuilds", base), filepath.Join(work, "pkg")).Run() != nil {
			return false
		}
		for _, d := range []string{"src", "out", "build", "bin"} {
			os.MkdirAll(filepath.Join(work, d), 0o755)
		}
		conf, _ := os.ReadFile("/etc/makepkg.conf")
		conf = append(conf, fmt.Sprintf("\nOPTIONS=(strip docs !libtool !staticlibs emptydirs zipman purge !debug !lto)\nMAKEFLAGS=\"-j%d\"\n", nprocs())...)
		os.WriteFile(filepath.Join(work, "makepkg.conf"), conf, 0o644)
		if _, err := exec.LookPath("gcc"); err != nil {
			os.Symlink("/usr/bin/clang", filepath.Join(work, "bin", "gcc"))
			os.Symlink("/usr/bin/clang++", filepath.Join(work, "bin", "g++"))
		}
		if chownTree(work, who) != nil {
			return false
		}
		fmt.Printf(":: building %s from source (Arch Linux PKGBUILD)\n", base)
		home := work
		if who != "nobody" {
			if out, err := exec.Command("getent", "passwd", who).Output(); err == nil {
				if f := strings.Split(strings.TrimSpace(string(out)), ":"); len(f) > 5 {
					home = f[5]
				}
			}
		}
		env := []string{"HOME=" + home, "SRCDEST=" + filepath.Join(work, "src"), "PKGDEST=" + out, "BUILDDIR=" + filepath.Join(work, "build"),
			"PATH=" + filepath.Join(work, "bin") + ":" + os.Getenv("PATH"), "CC=cc", "CXX=c++"}
		cmd := asUser(who, env, "sh", "-c", `cd "$1" && makepkg --config "$2" --ignorearch --nodeps --nocheck --skippgpcheck --noconfirm`, "sh", filepath.Join(work, "pkg"), filepath.Join(work, "makepkg.conf"))
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if cmd.Run() != nil {
			fmt.Fprintf(os.Stderr, "tipi: building %s failed\n", base)
			os.RemoveAll(out)
			return false
		}
	}
	var file string
	for _, f := range newPackages(out, time.Time{}) {
		b := filepath.Base(f)
		if strings.HasPrefix(b, n+"-") && !strings.Contains(b, "-debug-") {
			rest := strings.TrimPrefix(b, n+"-")
			if rest != "" && rest[0] >= '0' && rest[0] <= '9' {
				file = f
				break
			}
			if file == "" {
				file = f
			}
		}
	}
	if file == "" {
		fmt.Fprintf(os.Stderr, "tipi: building %s did not make a package for %s\n", base, n)
		return false
	}
	pf, err := alpm.OpenPkgFile(file)
	if err != nil {
		return false
	}
	switch unfitFile(pf) {
	case "sse2":
		fmt.Fprintf(os.Stderr, "tipi: %s was built, but its programs still need SSE2 (this happens with Rust and with hand-written SSE code), so it is not installed\n", n)
		return false
	case "gorust":
		gorustMessage(n)
		return false
	}
	saved := *a
	a.yes, a.needed, a.asDeps = true, false, !slices.Contains(sp.requested, n)
	rc := a.installCmd([]string{file})
	*a = saved
	if rc != 0 {
		return false
	}
	a.recordSourceBuilt(n)
	return true
}

func nprocs() int {
	out, err := exec.Command("nproc").Output()
	if n, e := strconv.Atoi(strings.TrimSpace(string(out))); err == nil && e == nil && n > 0 {
		return n
	}
	return 1
}

func (a *app) recordSourceBuilt(n string) {
	f := a.host("/etc/pacman.d/source-built.conf")
	data, _ := os.ReadFile(f)
	line := "IgnorePkg = " + n
	if slices.Contains(strings.Split(string(data), "\n"), line) {
		return
	}
	if len(data) > 0 && data[len(data)-1] != '\n' {
		data = append(data, '\n')
	}
	os.MkdirAll(filepath.Dir(f), 0o755)
	os.WriteFile(f, append(data, line+"\n"...), 0o644)
}

func (a *app) sourceBuild(names []string, force, estimateOnly bool) int {
	saved := a.inSource
	a.inSource = true
	defer func() { a.inSource = saved }()
	if os.Geteuid() != 0 && !estimateOnly && !a.dryRun {
		fail("building and installing packages needs root (doas tipi ...)")
	}
	c := a.cfg()
	src := a.sources(c, false)
	work, err := os.MkdirTemp(a.host("/var/tmp"), "tipi-source.")
	if err != nil {
		fail("%v", err)
	}
	defer os.RemoveAll(work)
	sp := &srcPlan{kind: map[string]string{}, why: map[string]string{}, base: map[string]string{}, size: map[string]int64{},
		aur: map[string]bool{}, requested: names, workroot: work, src: src, local: a.localDB()}
	for _, n := range names {
		if a.needed && !force && sp.local.Get(n) != nil {
			fmt.Printf("warning: %s is up to date -- skipping\n", n)
			continue
		}
		if !a.planSource(sp, n, force) {
			return 1
		}
	}
	need, any := a.sourceSummary(sp)
	if estimateOnly || a.dryRun {
		if !any {
			fmt.Println("Nothing has to be built from source.")
		} else {
			fmt.Printf("Free space in /var/tmp: %d MiB.\n", freeMiB("/var/tmp"))
		}
		return 0
	}
	who := buildUser()
	bp := &buildPlace{dir: filepath.Join(a.host("/var/tmp"), "tinyhat-build")}
	if any {
		if !a.haveMakepkg() || !a.confirm("Build them now?") {
			return 1
		}
		if freeMiB("/var/tmp") < need {
			var ok bool
			if bp, ok = a.chooseDrive(need, who); !ok {
				return 1
			}
		} else if os.MkdirAll(bp.dir, 0o755) != nil || chownTree(bp.dir, who) != nil {
			return 1
		}
		defer bp.cleanup()
	}
	before := a.orphanNames(true, false)
	rc := 0
	for _, n := range sp.order {
		switch sp.kind[n] {
		case "binary":
			saved := *a
			a.yes, a.needed, a.asDeps = true, true, !slices.Contains(names, n)
			r := a.installCmd([]string{n})
			*a = saved
			if r != 0 {
				rc = 1
			}
		case "source":
			if !a.buildFromPKGBUILD(sp, bp, n, who) {
				rc = 1
			}
		}
		if rc != 0 {
			break
		}
	}
	a.removeNewOrphans(before)
	return rc
}
