package repo

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

type Keyring struct {
	valid openpgp.EntityList
	names map[string]string
}

func fingerprint(e *openpgp.Entity) string {
	return strings.ToUpper(hex.EncodeToString(e.PrimaryKey.Fingerprint))
}

func readList(path string) map[string]bool {
	out := make(map[string]bool)
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fp, _, _ := strings.Cut(strings.TrimSpace(sc.Text()), ":")
		if fp != "" && !strings.HasPrefix(fp, "#") {
			out[strings.ToUpper(fp)] = true
		}
	}
	return out
}

func LoadKeyring(dirs ...string) (*Keyring, error) {
	k := &Keyring{names: make(map[string]string)}
	now := time.Now()
	for _, dir := range dirs {
		files, _ := filepath.Glob(filepath.Join(dir, "*.gpg"))
		for _, file := range files {
			base := strings.TrimSuffix(file, ".gpg")
			trusted := readList(base + "-trusted")
			revoked := readList(base + "-revoked")
			data, err := os.ReadFile(file)
			if err != nil {
				return nil, err
			}
			var el openpgp.EntityList
			if bytes.HasPrefix(bytes.TrimSpace(data), []byte("-----BEGIN")) {
				el, err = openpgp.ReadArmoredKeyRing(bytes.NewReader(data))
			} else {
				el, err = openpgp.ReadKeyRing(bytes.NewReader(data))
			}
			if err != nil && len(el) == 0 {
				return nil, fmt.Errorf("%s: %w", file, err)
			}
			var masters []*openpgp.Entity
			for _, e := range el {
				if trusted[fingerprint(e)] && !revoked[fingerprint(e)] {
					masters = append(masters, e)
				}
			}
			for _, e := range el {
				fp := fingerprint(e)
				if revoked[fp] || e.Revoked(now) {
					continue
				}
				if trusted[fp] || certifiedBy(e, masters) {
					k.valid = append(k.valid, e)
					if id := e.PrimaryIdentity(); id != nil {
						k.names[fp] = id.Name
					}
				}
			}
		}
	}
	if len(k.valid) == 0 {
		return nil, errors.New("no trusted keys found (is a keyring package such as archlinux-keyring installed?)")
	}
	return k, nil
}

func certifiedBy(e *openpgp.Entity, masters []*openpgp.Entity) bool {
	for _, id := range e.Identities {
		for _, sig := range id.Signatures {
			if sig.SigType != packet.SigTypeGenericCert && sig.SigType != packet.SigTypePersonaCert &&
				sig.SigType != packet.SigTypeCasualCert && sig.SigType != packet.SigTypePositiveCert {
				continue
			}
			for _, m := range masters {
				if sig.IssuerKeyId != nil && *sig.IssuerKeyId != m.PrimaryKey.KeyId {
					continue
				}
				if m == e {
					continue
				}
				if m.PrimaryKey.VerifyUserIdSignature(id.Name, e.PrimaryKey, sig) == nil && !sig.SigExpired(time.Now()) {
					return true
				}
			}
		}
	}
	return false
}

func (k *Keyring) Count() int { return len(k.valid) }

func (k *Keyring) Verify(signed io.Reader, sig []byte) (string, error) {
	r := bytes.NewReader(sig)
	var signer *openpgp.Entity
	var err error
	if bytes.HasPrefix(sig, []byte("-----BEGIN")) {
		signer, err = openpgp.CheckArmoredDetachedSignature(k.valid, signed, r, nil)
	} else {
		signer, err = openpgp.CheckDetachedSignature(k.valid, signed, r, nil)
	}
	if err != nil {
		return "", err
	}
	return k.names[fingerprint(signer)], nil
}

func (k *Keyring) VerifyFile(path string, sig []byte) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	who, err := k.Verify(bufio.NewReaderSize(f, 1<<16), sig)
	if err != nil {
		return "", fmt.Errorf("%s: bad signature: %w", filepath.Base(path), err)
	}
	return who, nil
}
