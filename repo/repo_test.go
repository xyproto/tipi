package repo

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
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
	who, err := k.VerifyFile(pkg, sig, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("signed by %s", who)
	if _, err := k.Verify(strings.NewReader("tampered"), sig, ""); err == nil {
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

func TestReadKeysConcatenatedArmor(t *testing.T) {
	var all []byte
	for i := range 3 {
		e, err := openpgp.NewEntity(fmt.Sprintf("k%d", i), "", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		var b bytes.Buffer
		w, _ := armor.Encode(&b, openpgp.PublicKeyType, nil)
		e.Serialize(w)
		w.Close()
		all = append(append(all, b.Bytes()...), '\n')
	}
	el, err := readKeys(all)
	if err != nil || len(el) != 3 {
		t.Fatalf("read %d keys: %v", len(el), err)
	}
}
