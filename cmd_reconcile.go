package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/xyproto/tipi/alpm"
)

var rootDirRe = regexp.MustCompile(`^root-(\d+)(?:-(\d+))?$`)

type userChange struct {
	name, version string
	reason        int
}

func persistRoots(persist string) []string {
	entries, _ := os.ReadDir(persist)
	var out []string
	for _, e := range entries {
		if e.IsDir() && rootDirRe.MatchString(e.Name()) {
			out = append(out, e.Name())
		}
	}
	key := func(n string) (uint64, uint64) {
		m := rootDirRe.FindStringSubmatch(n)
		b, _ := strconv.ParseUint(m[1], 10, 64)
		l, _ := strconv.ParseUint(m[2], 10, 64)
		return b, l
	}
	sort.Slice(out, func(i, j int) bool {
		bi, li := key(out[i])
		bj, lj := key(out[j])
		if bi != bj {
			return bi < bj
		}
		return li < lj
	})
	return out
}

func splitEntryName(dir string) (string, string) {
	i := strings.LastIndexByte(dir, '-')
	if i <= 0 {
		return dir, ""
	}
	j := strings.LastIndexByte(dir[:i], '-')
	if j <= 0 {
		return dir, ""
	}
	return dir[:j], dir[j+1:]
}

func isWhiteout(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && fi.Mode()&os.ModeCharDevice != 0 && st.Rdev == 0
}

func readUserChanges(upper string) (changed []userChange, removed []string, err error) {
	dir := filepath.Join(upper, "var", "lib", "pacman", "local")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	present := make(map[string]bool)
	var gone []string
	for _, e := range entries {
		fi, err := os.Lstat(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		if isWhiteout(fi) {
			name, _ := splitEntryName(e.Name())
			gone = append(gone, name)
			continue
		}
		if !fi.IsDir() {
			continue
		}
		p, err := alpm.ReadLocalEntry(filepath.Join(dir, e.Name()))
		if err != nil || p.Name == "" {
			continue
		}
		present[p.Name] = true
		changed = append(changed, userChange{p.Name, p.Version, p.Reason})
	}
	for _, n := range gone {
		if !present[n] {
			removed = append(removed, n)
		}
	}
	sort.Slice(changed, func(i, j int) bool { return changed[i].name < changed[j].name })
	sort.Strings(removed)
	return changed, removed, nil
}

func cachedPackage(dirs []string, name, version string) string {
	for _, d := range dirs {
		matches, _ := filepath.Glob(filepath.Join(d, name+"-"+version+"-*.pkg.tar.*"))
		for _, m := range matches {
			if strings.HasSuffix(m, ".sig") || strings.HasSuffix(m, ".part") {
				continue
			}
			pf, err := alpm.OpenPkgFile(m)
			if err != nil {
				continue
			}
			ok := pf.Info != nil && pf.Info.Name == name && pf.Info.Version == version
			if ok {
				return m
			}
		}
	}
	return ""
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".part"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

func (a *app) self(args ...string) error {
	exe, err := os.Executable()
	if err != nil {
		exe = os.Args[0]
	}
	full := []string{"-r", a.root, "-y"}
	if a.config != "" {
		full = append(full, "--config", a.config)
	}
	cmd := exec.Command(exe, append(full, args...)...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func (a *app) reconcileCmd(args []string) int {
	persist := "/persist"
	var upper, current, source string
	switch len(args) {
	case 0:
		if a.root != "/" {
			fail("usage: tipi -r ROOT reconcile OLD_UPPER")
		}
		data, err := os.ReadFile("/run/tinyhat/persistroot")
		if err != nil || !isMountpoint(persist) {
			if !a.quiet {
				fmt.Println("There are no saved changes from an earlier Tiny Hat version.")
			}
			return 0
		}
		current = strings.TrimSpace(string(data))
		if exists(filepath.Join(persist, current, "tipi-reconciled")) {
			return 0
		}
		roots := persistRoots(persist)
		for i := len(roots) - 1; i >= 0; i-- {
			if roots[i] != current {
				source = roots[i]
				break
			}
		}
		if source == "" {
			return 0
		}
		upper = filepath.Join(persist, source, "upper")
	case 1:
		upper = args[0]
	default:
		fail("usage: tipi reconcile [OLD_UPPER]")
	}
	changed, removed, err := readUserChanges(upper)
	if err != nil {
		fail("%v", err)
	}
	local, err := alpm.Open(a.root)
	if err != nil {
		fail("can not read the package database: %v", err)
	}
	syncDir := filepath.Join(a.root, "var", "lib", "pacman", "sync")
	if dbs, _ := filepath.Glob(filepath.Join(upper, "var", "lib", "pacman", "sync", "*.db")); len(dbs) > 0 {
		if have, _ := filepath.Glob(filepath.Join(syncDir, "*.db")); len(have) == 0 && os.MkdirAll(syncDir, 0o755) == nil {
			for _, db := range dbs {
				copyFile(db, filepath.Join(syncDir, filepath.Base(db)))
			}
		}
	}
	cfg := a.cfg()
	var cacheDirs []string
	for _, d := range cfg.CacheDirs {
		cacheDirs = append(cacheDirs, filepath.Join(upper, strings.TrimPrefix(d, "/")))
	}
	target := cfg.CacheDir()
	if err := os.MkdirAll(target, 0o755); err != nil {
		fail("%v", err)
	}
	var files, byName, notes, kept []string
	deps := make(map[string]bool)
	want := make(map[string]userChange)
	for _, c := range changed {
		cur := local.Get(c.name)
		if cur != nil && alpm.Vercmp(cur.Version, c.version) >= 0 {
			if cur.Version != c.version {
				notes = append(notes, fmt.Sprintf("%s: the new base has %s (you had %s)", c.name, cur.Version, c.version))
			} else {
				kept = append(kept, c.name)
			}
			if c.reason == 0 && cur.Reason != 0 {
				cur.Reason = 0
				cur.WriteDesc()
			}
			continue
		}
		want[c.name] = c
		if c.reason != 0 {
			deps[c.name] = true
		}
		if f := cachedPackage(cacheDirs, c.name, c.version); f != "" {
			dst := filepath.Join(target, filepath.Base(f))
			if !exists(dst) {
				if err := copyFile(f, dst); err != nil {
					byName = append(byName, c.name)
					continue
				}
			}
			for _, sig := range []string{".sig"} {
				if exists(f+sig) && !exists(dst+sig) {
					copyFile(f+sig, dst+sig)
				}
			}
			files = append(files, dst)
		} else {
			byName = append(byName, c.name)
		}
	}
	var recheck []string
	if len(kept) > 0 {
		broken := make(map[string]bool)
		for _, b := range a.depsDB(local).Check(kept) {
			if !b.Optional {
				broken[b.Owner] = true
			}
		}
		for _, n := range kept {
			if broken[n] {
				recheck = append(recheck, n)
				byName = append(byName, n)
				want[n] = userChange{name: n}
			}
		}
		if len(broken) > 0 {
			fmt.Printf("%d kept packages do not fit the new base system; installing their newest versions.\n", len(broken))
		}
	}
	var failed []string
	if len(want) > 0 {
		fmt.Printf("Restoring %d packages from before the upgrade of the base system...\n", len(want))
	}
	if len(files) > 0 {
		if err := a.self(append([]string{"install"}, files...)...); err != nil {
			fmt.Println("The packages from before the upgrade do not fit the new base system as they are; installing their newest versions instead.")
			for _, f := range files {
				pf, err := alpm.OpenPkgFile(f)
				if err == nil {
					byName = append(byName, pf.Info.Name)
				}
			}
		}
	}
	if len(byName) > 0 {
		sort.Strings(byName)
		if err := a.self(append([]string{"install"}, byName...)...); err != nil {
			for _, n := range byName {
				if err := a.self("install", n); err != nil {
					failed = append(failed, n)
				}
			}
		}
	}
	local, err = alpm.Open(a.root)
	if err == nil && len(recheck) > 0 {
		still := make(map[string]bool)
		for _, b := range a.depsDB(local).Check(recheck) {
			if !b.Optional {
				still[b.Owner] = true
			}
		}
		for _, n := range recheck {
			if still[n] && !slices.Contains(failed, n) {
				fmt.Printf("%s still does not fit the new base system (tipi check %s shows why).\n", n, n)
				failed = append(failed, n)
			}
		}
	}
	if err == nil {
		for n := range deps {
			if p := local.Get(n); p != nil && p.Reason == 0 {
				p.Reason = 1
				p.WriteDesc()
			}
		}
	}
	for _, n := range removed {
		if local != nil && local.Get(n) == nil {
			continue
		}
		if err := a.self("remove", n); err != nil {
			notes = append(notes, n+": was removed before the upgrade, but the new base system needs it")
		}
	}
	oldHolds, _ := os.ReadFile(filepath.Join(upper, "var", "lib", "tipi", "holds"))
	if names := strings.Fields(string(oldHolds)); len(names) > 0 {
		h := a.userHolds()
		for _, n := range names {
			h[n] = true
		}
		a.writeHolds(h)
	}
	for _, n := range notes {
		fmt.Println("note: " + n)
	}
	report := ""
	if len(failed) > 0 {
		report = strings.Join(failed, "\n") + "\n"
		fmt.Printf("Could not restore: %s\n", strings.Join(failed, " "))
	}
	if current != "" {
		os.WriteFile(filepath.Join(persist, "tipi-not-restored.txt"), []byte(report), 0o644)
		if len(failed) == 0 {
			os.WriteFile(filepath.Join(persist, current, "tipi-reconciled"), []byte(source+"\n"), 0o644)
		}
		for _, r := range persistRoots(persist) {
			if r != current && r != source {
				os.RemoveAll(filepath.Join(persist, r))
			}
		}
	}
	if len(want) > 0 || len(removed) > 0 {
		fmt.Printf("Restored %d of %d packages; %d removals applied again.\n", len(want)-len(failed), len(want), len(removed))
	}
	if len(failed) > 0 {
		return 1
	}
	return 0
}
