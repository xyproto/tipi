package repo

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/xyproto/tipi/alpm"
)

const splitSrcinfo = `pkgbase = bluez
	pkgdesc = Daemons for the bluetooth protocol stack
	pkgver = 5.86
	pkgrel = 2
	epoch = 1
	arch = i686
	arch = x86_64
	makedepends = python
	makedepends_build = flex
	makedepends_x86_64 = nasm
	makedepends_aarch64 = armthing
	makedepends_optional = docs
	depends = glibc

pkgname = bluez
	depends = dbus
	depends_x86_64 = lib64

pkgname = bluez-libs
	pkgdesc = Libraries
	provides = libbluetooth.so

pkgname = bluez-arm
	arch = aarch64
`

func TestParseSrcinfo(t *testing.T) {
	sb, pkgs := ParseSrcinfo([]byte(splitSrcinfo), "x86_64_v3")
	if sb == nil || len(pkgs) != 2 {
		t.Fatalf("got %v %v", sb, pkgs)
	}
	if sb.Base != "bluez" || sb.Version != "1:5.86-2" || !slices.Equal(sb.Names, []string{"bluez", "bluez-libs"}) {
		t.Fatalf("base %+v", sb)
	}
	if !slices.Equal(sb.MakeDepends, []string{"python", "flex", "nasm"}) {
		t.Errorf("makedepends %v", sb.MakeDepends)
	}
	if !slices.Equal(pkgs[0].Depends, []string{"dbus", "lib64"}) || !slices.Equal(pkgs[1].Depends, []string{"glibc"}) {
		t.Errorf("depends %v %v", pkgs[0].Depends, pkgs[1].Depends)
	}
	if pkgs[1].Desc != "Libraries" || pkgs[0].Desc != "Daemons for the bluetooth protocol stack" || pkgs[0].Base != "bluez" {
		t.Errorf("desc %q %q", pkgs[0].Desc, pkgs[1].Desc)
	}
	if !slices.Equal(sb.Depends, []string{"dbus", "lib64", "glibc"}) {
		t.Errorf("build depends %v", sb.Depends)
	}
	if sb, _ := ParseSrcinfo([]byte(splitSrcinfo), "i486"); sb != nil {
		t.Error("an i686 and x86_64 package was taken for i486")
	}
	if _, pkgs := ParseSrcinfo([]byte(splitSrcinfo), "aarch64"); len(pkgs) != 1 || pkgs[0].Name != "bluez-arm" {
		t.Errorf("aarch64: %v", pkgs)
	}
}

func TestSourceRepoConfig(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "tipi.conf")
	os.WriteFile(conf, []byte("[options]\nArchitecture = x86_64\n\n[core]\nServer = https://example.org/$repo/os/$arch\n\n[main]\nServer = git+https://github.com/xyproto/tinyhat\nPath = /packages/\nDisabled\n"), 0o644)
	c, err := LoadConfig(dir, conf)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Repos) != 1 || len(c.AllRepos) != 2 || c.Repo("main") != nil {
		t.Fatalf("main is not disabled: %+v", c.Repos)
	}
	if err := c.Use([]string{"main"}); err != nil {
		t.Fatal(err)
	}
	m := c.Repo("main")
	if m == nil || !m.IsSource() || m.Source != "https://github.com/xyproto/tinyhat" || m.Branch != "main" || m.Path != "packages" || len(m.Servers) != 0 {
		t.Fatalf("main: %+v", m)
	}
	if c.Repos[0].Name != "core" || m.pattern() != "/packages/*/.SRCINFO" {
		t.Errorf("order or pattern: %v %s", c.Repos[0].Name, m.pattern())
	}
	if c.Use([]string{"nosuch"}) == nil {
		t.Error("an unknown repository was accepted")
	}
}

func TestLoadSource(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "tipi.conf")
	os.WriteFile(conf, []byte("[options]\nArchitecture = x86_64\n[main]\nServer = git+https://example.org/x\nPath = packages\n"), 0o644)
	c, err := LoadConfig(dir, conf)
	if err != nil {
		t.Fatal(err)
	}
	c.WorkDir = filepath.Join(dir, "work")
	src := NewSources(c)
	if err := src.Load(); err != nil || !slices.Contains(src.Missing, "main") {
		t.Fatalf("a missing checkout: %v %v", err, src.Missing)
	}
	pkgDir := filepath.Join(c.SourceDir(c.Repo("main")), "packages", "bluez")
	os.MkdirAll(pkgDir, 0o755)
	os.MkdirAll(filepath.Join(c.SourceDir(c.Repo("main")), ".git"), 0o755)
	os.WriteFile(filepath.Join(pkgDir, ".SRCINFO"), []byte(splitSrcinfo), 0o644)
	if err := src.Load(); err != nil || len(src.Missing) != 0 {
		t.Fatal(err, src.Missing)
	}
	p := src.Get("main/bluez-libs")
	if p == nil || p.Repo != "main" || p.Version != "1:5.86-2" || !src.IsSource("main") {
		t.Fatalf("got %+v", p)
	}
	if sb := src.Base(p); sb == nil || sb.Dir != "bluez" || sb.Repo != "main" {
		t.Fatalf("base %+v", sb)
	}
	if len(src.Providers(alpm.ParseDep("libbluetooth.so"))) != 1 {
		t.Error("provides are not indexed")
	}
}
