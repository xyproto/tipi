package repo

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestKeyringVerifiesArchPackage(t *testing.T) {
	pkg := "/var/cache/pacman/pkg/bash-5.3.20-1-x86_64.pkg.tar.zst"
	sig, err := os.ReadFile(pkg + ".sig")
	if err != nil {
		t.Skip("no cached bash package with signature")
	}
	start := time.Now()
	k, err := LoadKeyring("/usr/share/pacman/keyrings")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d valid keys, loaded in %v", k.Count(), time.Since(start))
	who, err := k.VerifyFile(pkg, sig)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("signed by %s", who)
	if _, err := k.Verify(strings.NewReader("tampered"), sig); err == nil {
		t.Fatal("a tampered file verified")
	}
}

func TestConfig(t *testing.T) {
	if _, err := os.Stat("/etc/pacman.conf"); err != nil {
		t.Skip()
	}
	c, err := LoadConfig("/", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Repos) == 0 || len(c.Repos[0].Servers) == 0 || strings.Contains(c.Repos[0].Servers[0], "$") {
		t.Fatalf("bad config: %+v", c.Repos)
	}
	if !c.Repos[0].PackagesRequireSig() || c.Repos[0].DatabaseRequiresSig() {
		t.Error("SigLevel = Required DatabaseOptional is read wrong")
	}
}
