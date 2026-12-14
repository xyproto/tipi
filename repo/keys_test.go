package repo

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

func newKey(t *testing.T, name string, at time.Time) *openpgp.Entity {
	t.Helper()
	e, err := openpgp.NewEntity(name, "", "", &packet.Config{Time: func() time.Time { return at }})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func sign(t *testing.T, e *openpgp.Entity, data string, at time.Time) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := openpgp.DetachSign(&b, e, strings.NewReader(data), &packet.Config{Time: func() time.Time { return at }}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestVerifyWithClockBehind(t *testing.T) {
	later := time.Now().Add(2 * 365 * 24 * time.Hour)
	e := newKey(t, "packager", later)
	k := NewKeyring()
	k.remember(e, "test")
	k.valid = append(k.valid, e)
	if _, err := k.Verify(strings.NewReader("pkg"), sign(t, e, "pkg", later), "core"); err != nil {
		t.Fatal(err)
	}
}

func TestScopedKeys(t *testing.T) {
	now := time.Now()
	e := newKey(t, "cachyos", now)
	k := NewKeyring()
	k.remember(e, "test")
	k.scoped["cachyos"] = openpgp.EntityList{e}
	sig := sign(t, e, "pkg", now)
	if _, err := k.Verify(strings.NewReader("pkg"), sig, "cachyos"); err != nil {
		t.Fatal(err)
	}
	_, err := k.Verify(strings.NewReader("pkg"), sig, "extra")
	var ue *UnknownKeyError
	if !errors.As(err, &ue) || !strings.Contains(ue.Reason, "other repositories") {
		t.Fatalf("got %v", err)
	}
}

func TestUnknownAndTampered(t *testing.T) {
	now := time.Now()
	trusted := newKey(t, "trusted", now)
	stranger := newKey(t, "stranger", now)
	k := NewKeyring()
	k.remember(trusted, "test")
	k.valid = append(k.valid, trusted)
	_, err := k.Verify(strings.NewReader("pkg"), sign(t, stranger, "pkg", now), "core")
	var ue *UnknownKeyError
	if !errors.As(err, &ue) || !strings.Contains(ue.Reason, "none of the keyrings") {
		t.Fatalf("got %v", err)
	}
	_, err = k.Verify(strings.NewReader("tampered"), sign(t, trusted, "pkg", now), "core")
	if err == nil || errors.As(err, &ue) {
		t.Fatalf("got %v", err)
	}
}
