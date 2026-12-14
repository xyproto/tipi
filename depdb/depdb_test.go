package depdb_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xyproto/tipi/abi"
	"github.com/xyproto/tipi/alpm"
	"github.com/xyproto/tipi/depdb"
)

type fixture struct {
	t    *testing.T
	root string
	src  string
}

func newFixture(t *testing.T) *fixture {
	if _, err := exec.LookPath("clang"); err != nil {
		t.Skip("clang is not installed")
	}
	return &fixture{t: t, root: t.TempDir(), src: t.TempDir()}
}

func (f *fixture) write(name, content string) string {
	p := filepath.Join(f.src, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
	return p
}

func (f *fixture) cc(out string, args ...string) {
	full := filepath.Join(f.root, out)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		f.t.Fatal(err)
	}
	cmd := exec.Command("clang", append([]string{"-nostdlib", "-fPIC", "-o", full}, args...)...)
	if b, err := cmd.CombinedOutput(); err != nil {
		f.t.Fatalf("clang %v: %v\n%s", args, err, b)
	}
}

func (f *fixture) install(name string, files ...string) {
	dir := filepath.Join(alpm.LocalDir(f.root), name+"-1-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		f.t.Fatal(err)
	}
	desc := "%NAME%\n" + name + "\n\n%VERSION%\n1-1\n\n%ARCH%\nx86_64\n\n"
	list := "%FILES%\n" + strings.Join(files, "\n") + "\n\n"
	for file, content := range map[string]string{"desc": desc, "files": list} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *fixture) db() *depdb.DB {
	adb, err := alpm.Open(f.root)
	if err != nil {
		f.t.Fatal(err)
	}
	pkgs, errs := depdb.ScanAll(f.root, adb.Packages(), nil)
	if len(errs) > 0 {
		f.t.Fatal(errs)
	}
	dir := filepath.Join(f.t.TempDir(), "deps")
	for _, p := range pkgs {
		if err := depdb.Save(dir, p); err != nil {
			f.t.Fatal(err)
		}
	}
	db, err := depdb.Open(f.root, dir)
	if err != nil {
		f.t.Fatal(err)
	}
	return db
}

func (f *fixture) base(fooVersion int) {
	f.cc("usr/lib/ld.so", "-shared", "-Wl,-soname,ld.so", f.write("ld.c", "int ld_marker;\n"))
	f.install("loader", "usr/lib/ld.so")
	fooSrc := "int foo(void) { return 1; }\nint bar(void) { return 2; }\n"
	script := "FOO_1 { global: foo; bar; local: *; };\n"
	if fooVersion == 2 {
		fooSrc = "int foo(void) { return 1; }\n"
		script = "FOO_1 { global: foo; local: *; };\n"
	}
	f.cc("usr/lib/libfoo.so.1", "-shared", "-Wl,-soname,libfoo.so.1",
		"-Wl,--version-script="+f.write("foo.map", script), f.write("foo.c", fooSrc))
	f.install("libfoo", "usr/", "usr/lib/", "usr/lib/libfoo.so.1")
	f.cc("usr/lib/libbaz.so.0", "-shared", "-Wl,-soname,libbaz.so.0", f.write("baz.c", "int baz(void) { return 3; }\n"))
	f.install("libbaz", "usr/lib/libbaz.so.0")
	f.cc("usr/lib/libwrap.so.0", "-shared", "-Wl,-soname,libwrap.so.0", "-L"+filepath.Join(f.root, "usr/lib"), "-l:libfoo.so.1",
		f.write("wrap.c", "int foo(void);\nint wrap(void) { return foo(); }\n"))
	f.install("libwrap", "usr/lib/libwrap.so.0")
}

func (f *fixture) program(uses string) {
	src := "int foo(void);\nint bar(void);\nint baz(void);\nint wrap(void);\nint _start(void) { return " + uses + "; }\n"
	f.cc("usr/bin/app", "-Wl,--dynamic-linker=/usr/lib/ld.so", "-Wl,-e,_start", "-Wl,-z,now", "-pie",
		"-L"+filepath.Join(f.root, "usr/lib"), f.write("app.c", src), "-l:libwrap.so.0", "-l:libfoo.so.1", "-l:libbaz.so.0")
	f.install("app", "usr/bin/app")
}

func missingNames(db *depdb.DB, r *depdb.Resolution) []string {
	var out []string
	for _, m := range r.MissingLibs {
		out = append(out, "lib:"+m.Soname)
	}
	if r.MissingInterp {
		out = append(out, "interp")
	}
	for range r.Missing {
		out = append(out, "symbol")
	}
	return out
}

func TestResolveOK(t *testing.T) {
	f := newFixture(t)
	f.base(1)
	f.program("foo() + bar() + baz() + wrap()")
	db := f.db()
	app := db.FileAt("/usr/bin/app")
	if app == nil {
		t.Fatal("app was not scanned")
	}
	r := db.Resolve(app, nil)
	if !r.OK() || !r.Program {
		t.Fatalf("app should resolve: %v", missingNames(db, r))
	}
	if n := r.SymbolsFrom["/usr/lib/libfoo.so.1"]; n != 2 {
		t.Errorf("app should use 2 symbols from libfoo, not %d", n)
	}
	if bad := db.Check(nil); len(bad) != 0 {
		t.Errorf("check should find nothing, found %d files", len(bad))
	}
	uses := db.Users([]*abi.File{db.FileAt("/usr/lib/libfoo.so.1")})
	users := map[string]int{}
	for _, u := range uses {
		users[u.Consumer.Path] = u.Symbols
	}
	if users["/usr/bin/app"] != 2 || users["/usr/lib/libwrap.so.0"] != 1 || len(users) != 2 {
		t.Errorf("libfoo users are wrong: %v", users)
	}
}

func TestVersionedSymbolRemoved(t *testing.T) {
	f := newFixture(t)
	f.base(1)
	f.program("foo() + bar() + baz() + wrap()")
	f.base(2)
	db := f.db()
	r := db.Resolve(db.FileAt("/usr/bin/app"), nil)
	if len(r.Missing) != 1 || r.Missing[0].Library != "libfoo.so.1" || len(r.MissingLibs) != 0 {
		t.Fatalf("app should lack bar@FOO_1 only: %v %+v", missingNames(db, r), r.Missing)
	}
	if bad := db.Check([]string{"libwrap"}); len(bad) != 0 {
		t.Errorf("libwrap only uses foo and should still resolve")
	}
}

func TestUnversionedSymbolRemoved(t *testing.T) {
	f := newFixture(t)
	f.base(1)
	f.program("baz()")
	f.cc("usr/lib/libbaz.so.0", "-shared", "-Wl,-soname,libbaz.so.0", f.write("baz2.c", "int qux(void) { return 3; }\n"))
	db := f.db()
	r := db.Resolve(db.FileAt("/usr/bin/app"), nil)
	if len(r.Missing) != 1 || r.Missing[0].Library != "" {
		t.Fatalf("app should lack baz: %v", missingNames(db, r))
	}
}

func TestBreaks(t *testing.T) {
	f := newFixture(t)
	f.base(1)
	f.program("baz() + wrap()")
	db := f.db()
	broken := map[string]bool{}
	for _, b := range db.Breaks([]string{"libfoo"}) {
		broken[b.File.Path] = true
	}
	if !broken["/usr/lib/libwrap.so.0"] || !broken["/usr/bin/app"] || len(broken) != 2 {
		t.Errorf("removing libfoo should break libwrap and app: %v", broken)
	}
	if b := db.Breaks([]string{"app"}); len(b) != 0 {
		t.Errorf("removing app should break nothing")
	}
	if b := db.Breaks([]string{"loader"}); len(b) != 1 || !b[0].Result.MissingInterp {
		t.Errorf("removing the loader should break app")
	}
}

func TestRunpathOrigin(t *testing.T) {
	f := newFixture(t)
	f.cc("usr/lib/ld.so", "-shared", "-Wl,-soname,ld.so", f.write("ld.c", "int ld_marker;\n"))
	f.install("loader", "usr/lib/ld.so")
	f.cc("opt/game/lib/libengine.so", "-shared", "-Wl,-soname,libengine.so", f.write("e.c", "int engine(void) { return 1; }\n"))
	f.cc("opt/game/game", "-Wl,--dynamic-linker=/usr/lib/ld.so", "-Wl,-e,_start", "-pie", "-Wl,-rpath,$ORIGIN/lib", "-Wl,--enable-new-dtags",
		"-L"+filepath.Join(f.root, "opt/game/lib"), f.write("g.c", "int engine(void);\nint _start(void) { return engine(); }\n"), "-l:libengine.so")
	f.install("game", "opt/game/game", "opt/game/lib/libengine.so")
	db := f.db()
	r := db.Resolve(db.FileAt("/opt/game/game"), nil)
	if !r.OK() || len(r.Libs) != 1 || r.Libs[0].File.Path != "/opt/game/lib/libengine.so" {
		t.Fatalf("$ORIGIN/lib should resolve libengine.so: %v", missingNames(db, r))
	}
}

func TestCheckChange(t *testing.T) {
	f := newFixture(t)
	f.base(1)
	f.program("foo() + bar() + baz() + wrap()")
	db := f.db()
	v2 := newFixture(t)
	v2.root = t.TempDir()
	v2.base(2)
	newFoo, err := depdb.ScanPackage(v2.root, mustLocal(t, v2.root, "libfoo"))
	if err != nil {
		t.Fatal(err)
	}
	breaks := db.CheckChange(nil, []*depdb.Package{newFoo})
	if len(breaks) != 1 || breaks[0].File.Path != "/usr/bin/app" {
		var got []string
		for _, b := range breaks {
			got = append(got, b.File.Path)
		}
		t.Fatalf("upgrading libfoo to v2 should break only app (bar@FOO_1), got %v", got)
	}
	same, err := depdb.ScanPackage(f.root, mustLocal(t, f.root, "libfoo"))
	if err != nil {
		t.Fatal(err)
	}
	if b := db.CheckChange(nil, []*depdb.Package{same}); len(b) != 0 {
		t.Fatalf("reinstalling libfoo v1 should break nothing, got %d", len(b))
	}
	if b := db.CheckChange([]string{"libbaz"}, nil); len(b) != 1 {
		t.Fatalf("removing libbaz should break app, got %d", len(b))
	}
}

func mustLocal(t *testing.T, root, name string) *alpm.Package {
	db, err := alpm.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	p := db.Get(name)
	if p == nil {
		t.Fatalf("%s missing", name)
	}
	return p
}

func (f *fixture) sigLib(version int) {
	pub := "struct priv;\nstruct pub { int a; };\nint same(int);\nint param(int);\nint pubptr(struct pub *);\nint privptr(struct priv *);\n"
	priv := "struct priv { int a; };\n"
	params := "int param(int x) { return x; }\n"
	if version == 2 {
		pub = "struct priv;\nstruct pub { int a; int b; };\nint same(int);\nint param(long);\nint pubptr(struct pub *);\nint privptr(struct priv *);\n"
		priv = "struct priv { int a; long b; };\n"
		params = "int param(long x) { return (int)x; }\n"
	}
	inc := filepath.Join(f.root, "usr/include")
	if err := os.MkdirAll(inc, 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inc, "sig.h"), []byte(pub), 0o644); err != nil {
		f.t.Fatal(err)
	}
	f.write("priv.h", priv)
	src := f.write("sig.c", "#include <sig.h>\n#include \"priv.h\"\nint same(int x) { return x; }\n"+params+
		"int pubptr(struct pub *p) { return p->a; }\nint privptr(struct priv *p) { return p->a; }\n")
	f.cc("usr/lib/libsig.so.1", "-shared", "-g", "-I"+inc, "-Wl,-soname,libsig.so.1", src)
	soname, entries, err := abi.Signatures(filepath.Join(f.root, "usr/lib/libsig.so.1"), "", &abi.SigOptions{Headers: abi.HeaderSet(f.root)})
	if err != nil || len(entries) != 4 {
		f.t.Fatalf("signatures: %v, %v", entries, err)
	}
	table := filepath.Join(f.root, depdb.SigPrefix, "libsig.abi")
	os.MkdirAll(filepath.Dir(table), 0o755)
	out, err := os.Create(table)
	if err != nil {
		f.t.Fatal(err)
	}
	(&abi.SigTable{Libs: map[string][]abi.SigEntry{soname: entries}, Order: []string{soname}}).Write(out)
	out.Close()
	f.install("libsig", "usr/lib/libsig.so.1", "usr/include/sig.h", depdb.SigPrefix+"libsig.abi")
}

func TestSignatureChange(t *testing.T) {
	f := newFixture(t)
	f.base(1)
	f.sigLib(1)
	for _, use := range []string{"same", "param", "pubptr", "privptr"} {
		f.cc("usr/bin/use-"+use, "-Wl,--dynamic-linker=/usr/lib/ld.so", "-Wl,-e,_start", "-pie",
			"-L"+filepath.Join(f.root, "usr/lib"), f.write(use+".c", "int "+use+"();\nint _start(void) { return "+use+"(0); }\n"), "-l:libsig.so.1")
		f.install("use-"+use, "usr/bin/use-"+use)
	}
	db := f.db()
	v2 := newFixture(t)
	v2.root = t.TempDir()
	v2.sigLib(2)
	newSig, err := depdb.ScanPackage(v2.root, mustLocal(t, v2.root, "libsig"))
	if err != nil {
		t.Fatal(err)
	}
	if len(newSig.Sigs["libsig.so.1"]) == 0 {
		t.Fatal("the new package has no signature table")
	}
	var got []string
	for _, b := range db.CheckChange(nil, []*depdb.Package{newSig}) {
		if len(b.Changed) > 0 {
			got = append(got, b.File.Path)
		}
	}
	want := "/usr/bin/use-param /usr/bin/use-pubptr"
	if strings.Join(got, " ") != want {
		t.Fatalf("got %v, want %s", got, want)
	}
	same, err := depdb.ScanPackage(f.root, mustLocal(t, f.root, "libsig"))
	if err != nil {
		t.Fatal(err)
	}
	if b := db.CheckChange(nil, []*depdb.Package{same}); len(b) != 0 {
		t.Fatalf("the same library should change nothing, got %d", len(b))
	}
}
