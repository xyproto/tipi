package txn

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/xyproto/tipi/alpm"
)

type entry struct {
	name, body, link string
	dir, hard        bool
	mode             int64
}

func makePkg(t *testing.T, dir, name, version string, backup []string, install string, entries ...entry) *alpm.PkgFile {
	t.Helper()
	var buf bytes.Buffer
	zw, _ := zstd.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	info := fmt.Sprintf("pkgname = %s\npkgver = %s\narch = any\nsize = 1000\n", name, version)
	for _, b := range backup {
		info += "backup = " + b + "\n"
	}
	add := func(h *tar.Header, body string) {
		h.ModTime = time.Unix(1700000000, 0)
		h.Uid, h.Gid = os.Getuid(), os.Getgid()
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(body))
	}
	add(&tar.Header{Name: ".PKGINFO", Mode: 0o644, Size: int64(len(info)), Typeflag: tar.TypeReg}, info)
	if install != "" {
		add(&tar.Header{Name: ".INSTALL", Mode: 0o644, Size: int64(len(install)), Typeflag: tar.TypeReg}, install)
	}
	for _, e := range entries {
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		switch {
		case e.dir:
			add(&tar.Header{Name: e.name, Mode: 0o755, Typeflag: tar.TypeDir}, "")
		case e.hard:
			add(&tar.Header{Name: e.name, Linkname: e.link, Mode: mode, Typeflag: tar.TypeLink}, "")
		case e.link != "":
			add(&tar.Header{Name: e.name, Linkname: e.link, Mode: 0o777, Typeflag: tar.TypeSymlink}, "")
		default:
			add(&tar.Header{Name: e.name, Mode: mode, Size: int64(len(e.body)), Typeflag: tar.TypeReg}, e.body)
		}
	}
	tw.Close()
	zw.Close()
	path := filepath.Join(dir, name+"-"+version+"-any.pkg.tar.zst")
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	pf, err := alpm.OpenPkgFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return pf
}

func read(t *testing.T, root, p string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, p))
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(b)
}

func exists(root, p string) bool {
	_, err := os.Lstat(filepath.Join(root, p))
	return err == nil
}

func newSys(t *testing.T) (*System, string, string) {
	root, pkgs := t.TempDir(), t.TempDir()
	s := Open(root)
	s.NoHooks = true
	s.Log = &bytes.Buffer{}
	return s, root, pkgs
}

func installed(t *testing.T, root string) map[string]string {
	db, err := alpm.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, p := range db.Packages() {
		out[p.Name] = p.Version
	}
	return out
}

func v1(t *testing.T, dir string) *alpm.PkgFile {
	return makePkg(t, dir, "foo", "1-1", []string{"etc/foo.conf"}, "",
		entry{name: "usr/", dir: true}, entry{name: "usr/bin/", dir: true},
		entry{name: "usr/bin/foo", body: "foo v1", mode: 0o755},
		entry{name: "usr/bin/foo-alias", link: "foo"},
		entry{name: "usr/bin/foo-hard", link: "usr/bin/foo", hard: true, mode: 0o755},
		entry{name: "usr/share/", dir: true}, entry{name: "usr/share/foo/", dir: true},
		entry{name: "usr/share/foo/old.txt", body: "old"},
		entry{name: "etc/", dir: true}, entry{name: "etc/foo.conf", body: "setting=1\n"})
}

func v2(t *testing.T, dir string, conf string) *alpm.PkgFile {
	return makePkg(t, dir, "foo", "2-1", []string{"etc/foo.conf"}, "",
		entry{name: "usr/", dir: true}, entry{name: "usr/bin/", dir: true},
		entry{name: "usr/bin/foo", body: "foo v2", mode: 0o755},
		entry{name: "usr/bin/foo-alias", link: "foo"},
		entry{name: "usr/share/", dir: true}, entry{name: "usr/share/foo/", dir: true},
		entry{name: "usr/share/foo/new.txt", body: "new"},
		entry{name: "etc/", dir: true}, entry{name: "etc/foo.conf", body: conf})
}

func TestInstallUpgradeRemoveRollback(t *testing.T) {
	s, root, pkgs := newSys(t)
	if _, err := s.Apply(&Plan{Command: "install foo", Install: []*Install{{File: v1(t, pkgs)}}}); err != nil {
		t.Fatal(err)
	}
	if read(t, root, "usr/bin/foo") != "foo v1" || read(t, root, "usr/bin/foo-hard") != "foo v1" || installed(t, root)["foo"] != "1-1" {
		t.Fatal("v1 is not installed right")
	}
	if l, _ := os.Readlink(filepath.Join(root, "usr/bin/foo-alias")); l != "foo" {
		t.Fatal("symlink is wrong")
	}
	if fi, _ := os.Stat(filepath.Join(root, "usr/bin/foo")); fi.Mode().Perm() != 0o755 {
		t.Fatal("mode is wrong")
	}
	if pac, err := exec.LookPath("pacman"); err == nil {
		out, err := exec.Command(pac, "--root", root, "--dbpath", filepath.Join(root, "var/lib/pacman"), "-Ql", "foo").CombinedOutput()
		if err != nil || !strings.Contains(string(out), "/usr/bin/foo-alias\n") {
			t.Errorf("pacman does not read tipi's database: %v\n%s", err, out)
		}
	}

	os.WriteFile(filepath.Join(root, "etc/foo.conf"), []byte("setting=mine\n"), 0o644)
	if _, err := s.Apply(&Plan{Command: "upgrade foo", Install: []*Install{{File: v2(t, pkgs, "setting=2\n")}}}); err != nil {
		t.Fatal(err)
	}
	if read(t, root, "usr/bin/foo") != "foo v2" || exists(root, "usr/share/foo/old.txt") || exists(root, "usr/bin/foo-hard") || read(t, root, "usr/share/foo/new.txt") != "new" {
		t.Fatal("v2 is not installed right")
	}
	if read(t, root, "etc/foo.conf") != "setting=mine\n" || read(t, root, "etc/foo.conf.pacnew") != "setting=2\n" {
		t.Fatalf("backup handling is wrong: %q %q", read(t, root, "etc/foo.conf"), read(t, root, "etc/foo.conf.pacnew"))
	}

	g3, err := s.Apply(&Plan{Command: "remove foo", Remove: []*alpm.Package{localPkg(t, root, "foo")}})
	if err != nil {
		t.Fatal(err)
	}
	if exists(root, "usr/bin/foo") || exists(root, "usr/share/foo") || read(t, root, "etc/foo.conf.pacsave") != "setting=mine\n" || len(installed(t, root)) != 0 {
		t.Fatalf("removal is wrong: foo=%v share=%v pacsave=%q installed=%v", exists(root, "usr/bin/foo"), exists(root, "usr/share/foo"), read(t, root, "etc/foo.conf.pacsave"), installed(t, root))
	}
	if g3.Number != 3 {
		t.Fatalf("generation %d", g3.Number)
	}

	if _, err := s.Rollback(1, "rollback 1"); err != nil {
		t.Fatal(err)
	}
	if read(t, root, "usr/bin/foo") != "foo v1" || read(t, root, "usr/bin/foo-hard") != "foo v1" || read(t, root, "usr/share/foo/old.txt") != "old" ||
		exists(root, "usr/share/foo/new.txt") || installed(t, root)["foo"] != "1-1" || read(t, root, "etc/foo.conf") != "setting=mine\n" || exists(root, "etc/foo.conf.pacnew") || exists(root, "etc/foo.conf.pacsave") {
		t.Fatalf("rollback to 1 is wrong: %v %q", installed(t, root), read(t, root, "etc/foo.conf"))
	}
	if _, err := s.Rollback(3, "undo the rollback"); err != nil {
		t.Fatal(err)
	}
	if exists(root, "usr/bin/foo") || len(installed(t, root)) != 0 {
		t.Fatal("undoing the rollback is wrong")
	}
}

func localPkg(t *testing.T, root, name string) *alpm.Package {
	db, err := alpm.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	p := db.Get(name)
	if p == nil {
		t.Fatalf("%s is not installed", name)
	}
	if err := p.LoadFiles(); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCrashIsUndone(t *testing.T) {
	s, root, pkgs := newSys(t)
	if _, err := s.Apply(&Plan{Install: []*Install{{File: v1(t, pkgs)}}}); err != nil {
		t.Fatal(err)
	}
	n := 0
	faultHook = func(p string) error {
		n++
		if n == 3 {
			return errors.New("power cut")
		}
		return nil
	}
	defer func() { faultHook = nil }()
	_, err := s.Apply(&Plan{Install: []*Install{{File: v2(t, pkgs, "setting=1\n")}}})
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("expected an undone failure, got %v", err)
	}
	if read(t, root, "usr/bin/foo") != "foo v1" || read(t, root, "usr/share/foo/old.txt") != "old" || exists(root, "usr/share/foo/new.txt") || installed(t, root)["foo"] != "1-1" {
		t.Fatal("the failed upgrade was not undone")
	}
	if exists(root, "var/lib/tipi/journal") {
		t.Fatal("journal left behind")
	}
	matches, _ := filepath.Glob(filepath.Join(root, "usr/*/*.tipi-new"))
	if len(matches) > 0 {
		t.Fatalf("temporary files left: %v", matches)
	}
}

func TestInterruptedJournalRecovers(t *testing.T) {
	s, root, pkgs := newSys(t)
	if _, err := s.Apply(&Plan{Install: []*Install{{File: v1(t, pkgs)}}}); err != nil {
		t.Fatal(err)
	}
	faultHook = func(p string) error {
		if strings.HasSuffix(p, "new.txt") {
			s.journalCrash = true
			return errors.New("killed")
		}
		return nil
	}
	defer func() { faultHook = nil }()
	s.Apply(&Plan{Install: []*Install{{File: v2(t, pkgs, "setting=1\n")}}})
	s.journalCrash = false
	if !exists(root, "var/lib/tipi/journal") {
		t.Fatal("the simulated crash left no journal")
	}
	os.Remove(filepath.Join(root, "var/lib/pacman/db.lck"))
	if err := s.Recover(); err != nil {
		t.Fatal(err)
	}
	if read(t, root, "usr/bin/foo") != "foo v1" || installed(t, root)["foo"] != "1-1" || exists(root, "var/lib/tipi/journal") {
		t.Fatal("recovery did not restore v1")
	}
}

func TestConflicts(t *testing.T) {
	s, root, pkgs := newSys(t)
	if _, err := s.Apply(&Plan{Install: []*Install{{File: v1(t, pkgs)}}}); err != nil {
		t.Fatal(err)
	}
	bar := makePkg(t, pkgs, "bar", "1-1", nil, "", entry{name: "usr/bin/foo", body: "bar's foo"})
	_, err := s.Apply(&Plan{Install: []*Install{{File: bar}}})
	var ce *ConflictError
	if !errors.As(err, &ce) || !strings.Contains(err.Error(), "already owned by foo") {
		t.Fatalf("expected a conflict, got %v", err)
	}
	os.WriteFile(filepath.Join(root, "usr/bin/stray"), []byte("x"), 0o644)
	baz := makePkg(t, pkgs, "baz", "1-1", nil, "", entry{name: "usr/bin/stray", body: "baz"})
	if _, err := s.Apply(&Plan{Install: []*Install{{File: baz}}}); err == nil {
		t.Fatal("expected an exists-in-filesystem conflict")
	}
	if _, err := s.Apply(&Plan{Install: []*Install{{File: baz}}, Overwrite: []string{"/usr/bin/*"}}); err != nil || read(t, root, "usr/bin/stray") != "baz" {
		t.Fatalf("overwrite failed: %v", err)
	}
}

func TestScriptletsAndHooks(t *testing.T) {
	if _, err := exec.LookPath("bwrap"); err != nil && os.Geteuid() != 0 {
		t.Skip("needs bwrap or root")
	}
	s, root, pkgs := newSys(t)
	s.NoHooks = false
	for _, d := range []string{"usr/bin", "usr/lib", "bin", "lib", "lib64", "usr/share/libalpm/hooks"} {
		os.MkdirAll(filepath.Join(root, d), 0o755)
	}
	if err := exec.Command("cp", "-a", "/usr/bin/bash", "/usr/bin/touch", filepath.Join(root, "usr/bin")).Run(); err != nil {
		t.Skip(err)
	}
	for _, l := range []string{"libc.so.6", "libreadline.so.8", "libncursesw.so.6", "ld-linux-x86-64.so.2"} {
		exec.Command("cp", "-aL", "/usr/lib/"+l, filepath.Join(root, "usr/lib")).Run()
	}
	os.Symlink("../usr/lib/ld-linux-x86-64.so.2", filepath.Join(root, "lib64/ld-linux-x86-64.so.2"))
	os.Symlink("../usr/bin/bash", filepath.Join(root, "bin/bash"))
	hook := "[Trigger]\nOperation = Install\nType = Path\nTarget = usr/share/hooked/*\n\n[Action]\nWhen = PostTransaction\nExec = /usr/bin/touch /hook-ran\n"
	os.WriteFile(filepath.Join(root, "usr/share/libalpm/hooks/test.hook"), []byte(hook), 0o644)
	script := "post_install() {\n  touch /post-install-$1\n}\n"
	pf := makePkg(t, pkgs, "hooked", "3-1", nil, script, entry{name: "usr/share/hooked/x", body: "x"})
	if _, err := s.Apply(&Plan{Install: []*Install{{File: pf}}}); err != nil {
		t.Fatal(err)
	}
	if !exists(root, "post-install-3-1") || !exists(root, "hook-ran") {
		t.Fatalf("scriptlet or hook did not run:\n%s", s.Log.(*bytes.Buffer).String())
	}
}

func TestGlob(t *testing.T) {
	for _, c := range []struct {
		p, n string
		ok   bool
	}{
		{"usr/lib/*.so*", "usr/lib/libfoo.so.1", true}, {"usr/share/*", "usr/share/a/b", true},
		{"usr/?in", "usr/bin", true}, {"usr/[a-c]in", "usr/bin", true}, {"usr/[!b]in", "usr/bin", false},
		{"*.hook", "x/y.hook", true}, {"etc/*", "usr/x", false}, {"a", "a", true}, {"a*b", "ab", true},
	} {
		if Glob(c.p, c.n) != c.ok {
			t.Errorf("Glob(%q, %q) != %v", c.p, c.n, c.ok)
		}
	}
}
