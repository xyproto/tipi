package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
)

func armored(t *testing.T, e *openpgp.Entity) []byte {
	var b bytes.Buffer
	w, _ := armor.Encode(&b, openpgp.PublicKeyType, nil)
	if err := e.Serialize(w); err != nil {
		t.Fatal(err)
	}
	w.Close()
	return b.Bytes()
}

func TestUpgradeInfoSignature(t *testing.T) {
	ours, _ := openpgp.NewEntity("Tiny Hat", "", "", nil)
	other, _ := openpgp.NewEntity("Someone", "", "", nil)
	root := t.TempDir()
	kd := filepath.Join(root, "usr/share/pacman/keyrings")
	os.MkdirAll(kd, 0o755)
	os.WriteFile(filepath.Join(kd, "tinyhat.gpg"), armored(t, ours), 0o644)
	os.WriteFile(filepath.Join(kd, "tinyhat-trusted"), []byte(fmt.Sprintf("%X:4:\n", ours.PrimaryKey.Fingerprint)), 0o644)
	os.WriteFile(filepath.Join(kd, "other.gpg"), armored(t, other), 0o644)
	os.WriteFile(filepath.Join(kd, "other-trusted"), []byte(fmt.Sprintf("%X:4:\n", other.PrimaryKey.Fingerprint)), 0o644)
	os.MkdirAll(filepath.Join(root, "etc"), 0o755)
	os.WriteFile(filepath.Join(root, "etc/pacman.conf"), []byte("[options]\n"), 0o644)

	info := []byte("version=9.9.9\nbase=1\nfile=x.sfs\n")
	served := map[string][]byte{}
	setup := func(signer *openpgp.Entity, txt []byte) {
		sum := sha256.Sum256(info)
		sums := []byte(hex.EncodeToString(sum[:]) + "  upgrade-x86_64.txt\n")
		var sig bytes.Buffer
		openpgp.ArmoredDetachSign(&sig, signer, bytes.NewReader(sums), nil)
		served["/upgrade-x86_64.txt"] = txt
		served["/SHA256SUMS"] = sums
		served["/SHA256SUMS.asc"] = sig.Bytes()
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d, ok := served[r.URL.Path]; ok {
			w.Write(d)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	a := &app{root: root}
	get := func() error {
		_, err := a.fetchUpgradeInfo(context.Background(), srv.URL+"/upgrade-x86_64.txt")
		return err
	}
	setup(ours, info)
	if err := get(); err != nil {
		t.Fatal(err)
	}
	setup(ours, []byte("version=6.6.6\nbase=1\nfile=evil.sfs\n"))
	if err := get(); !errors.Is(err, errUntrusted) || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("tampered: %v", err)
	}
	setup(other, info)
	if err := get(); !errors.Is(err, errUntrusted) {
		t.Fatalf("other signer: %v", err)
	}
}
