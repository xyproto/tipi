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
	"sort"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

type Keyring struct {
	valid  openpgp.EntityList
	scoped map[string]openpgp.EntityList
	all    openpgp.EntityList
	names  map[string]string
	origin map[string]string
}

type KeyInfo struct {
	Fingerprint string
	Name        string
	Origin      string
	Scope       string
	Expires     time.Time
}

type UnknownKeyError struct {
	File   string
	Issuer string
	Name   string
	Reason string
}

func (e *UnknownKeyError) Error() string {
	who := "key " + e.Issuer
	if e.Name != "" {
		who = e.Name + " (key " + e.Issuer + ")"
	}
	return fmt.Sprintf("%s: signed by %s, %s", e.File, who, e.Reason)
}

func fingerprint(e *openpgp.Entity) string {
	return strings.ToUpper(hex.EncodeToString(e.PrimaryKey.Fingerprint))
}

func readList(path string) map[string]bool {
	data, _ := os.ReadFile(path)
	return parseList(data)
}

func parseList(data []byte) map[string]bool {
	out := make(map[string]bool)
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		fp, _, _ := strings.Cut(strings.TrimSpace(sc.Text()), ":")
		if fp != "" && !strings.HasPrefix(fp, "#") {
			out[strings.ToUpper(fp)] = true
		}
	}
	return out
}

func NewKeyring() *Keyring {
	return &Keyring{names: make(map[string]string), origin: make(map[string]string), scoped: make(map[string]openpgp.EntityList)}
}

func LoadKeyring(dirs ...string) (*Keyring, error) {
	k := NewKeyring()
	for _, dir := range dirs {
		files, _ := filepath.Glob(filepath.Join(dir, "*.gpg"))
		for _, file := range files {
			base := strings.TrimSuffix(file, ".gpg")
			data, err := os.ReadFile(file)
			if err != nil {
				return nil, err
			}
			if err := k.AddDistro(file, data, readList(base+"-trusted"), readList(base+"-revoked")); err != nil {
				return nil, err
			}
		}
	}
	if len(k.valid) == 0 {
		return nil, errors.New("no trusted keys found (is a keyring package such as archlinux-keyring installed?)")
	}
	return k, nil
}

func (k *Keyring) AddDistro(origin string, data []byte, trusted, revoked map[string]bool) error {
	el, err := readKeys(data)
	if err != nil && len(el) == 0 {
		return fmt.Errorf("%s: %w", origin, err)
	}
	now := time.Now()
	var masters []*openpgp.Entity
	for _, e := range el {
		if trusted[fingerprint(e)] && !revoked[fingerprint(e)] {
			masters = append(masters, e)
		}
	}
	for _, e := range el {
		fp := fingerprint(e)
		k.remember(e, origin)
		if revoked[fp] || e.Revoked(now) {
			continue
		}
		if trusted[fp] || certifiedBy(e, masters) {
			k.valid = replaceEntity(k.valid, e)
		}
	}
	return nil
}

func (k *Keyring) LoadRepoKeys(dir string) error {
	repos, _ := os.ReadDir(dir)
	for _, r := range repos {
		if !r.IsDir() {
			continue
		}
		files, _ := filepath.Glob(filepath.Join(dir, r.Name(), "*.asc"))
		for _, file := range files {
			data, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			el, err := readKeys(data)
			if err != nil {
				return fmt.Errorf("%s: %w", file, err)
			}
			for _, e := range el {
				k.remember(e, file)
				if !e.Revoked(time.Now()) {
					k.scoped[r.Name()] = replaceEntity(k.scoped[r.Name()], e)
				}
			}
		}
	}
	return nil
}

func (k *Keyring) remember(e *openpgp.Entity, origin string) {
	fp := fingerprint(e)
	k.all = replaceEntity(k.all, e)
	k.origin[fp] = origin
	if id := e.PrimaryIdentity(); id != nil {
		k.names[fp] = id.Name
	}
}

func replaceEntity(list openpgp.EntityList, e *openpgp.Entity) openpgp.EntityList {
	fp := fingerprint(e)
	for i, o := range list {
		if fingerprint(o) == fp {
			list[i] = e
			return list
		}
	}
	return append(list, e)
}

func readKeys(data []byte) (openpgp.EntityList, error) {
	const begin = "-----BEGIN PGP PUBLIC KEY BLOCK-----"
	if !bytes.HasPrefix(bytes.TrimSpace(data), []byte("-----BEGIN")) {
		return openpgp.ReadKeyRing(bytes.NewReader(data))
	}
	var all openpgp.EntityList
	var firstErr error
	for _, block := range bytes.Split(data, []byte(begin))[1:] {
		el, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(append([]byte(begin), block...)))
		if err != nil && firstErr == nil {
			firstErr = err
		}
		all = append(all, el...)
	}
	if len(all) == 0 && firstErr == nil {
		firstErr = errors.New("no keys")
	}
	return all, firstErr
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

func (k *Keyring) Keys() []KeyInfo {
	var out []KeyInfo
	add := func(e *openpgp.Entity, scope string) {
		fp := fingerprint(e)
		ki := KeyInfo{Fingerprint: fp, Name: k.names[fp], Origin: k.origin[fp], Scope: scope}
		if id := e.PrimaryIdentity(); id != nil && id.SelfSignature != nil && id.SelfSignature.KeyLifetimeSecs != nil && *id.SelfSignature.KeyLifetimeSecs > 0 {
			ki.Expires = e.PrimaryKey.CreationTime.Add(time.Duration(*id.SelfSignature.KeyLifetimeSecs) * time.Second)
		}
		out = append(out, ki)
	}
	for _, e := range k.valid {
		add(e, "")
	}
	for repo, el := range k.scoped {
		for _, e := range el {
			add(e, repo)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Scope != out[j].Scope {
			return out[i].Scope < out[j].Scope
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func readSig(sig []byte) (*packet.Signature, error) {
	var r io.Reader = bytes.NewReader(sig)
	if bytes.HasPrefix(bytes.TrimSpace(sig), []byte("-----BEGIN")) {
		block, err := armor.Decode(bytes.NewReader(sig))
		if err != nil {
			return nil, err
		}
		r = block.Body
	}
	p, err := packet.Read(r)
	if err != nil {
		return nil, err
	}
	s, ok := p.(*packet.Signature)
	if !ok {
		return nil, errors.New("not a signature")
	}
	return s, nil
}

func issuerOf(s *packet.Signature) string {
	if len(s.IssuerFingerprint) > 0 {
		return strings.ToUpper(hex.EncodeToString(s.IssuerFingerprint))
	}
	if s.IssuerKeyId != nil {
		return fmt.Sprintf("%016X", *s.IssuerKeyId)
	}
	return "?"
}

func hasKey(e *openpgp.Entity, s *packet.Signature) bool {
	if s.IssuerKeyId == nil {
		return false
	}
	if e.PrimaryKey.KeyId == *s.IssuerKeyId {
		return true
	}
	for _, sub := range e.Subkeys {
		if sub.PublicKey.KeyId == *s.IssuerKeyId {
			return true
		}
	}
	return false
}

func findKey(list openpgp.EntityList, s *packet.Signature) *openpgp.Entity {
	for _, e := range list {
		if hasKey(e, s) {
			return e
		}
	}
	return nil
}

func (k *Keyring) Verify(signed io.Reader, sig []byte, repo string) (string, error) {
	keys := append(openpgp.EntityList{}, k.valid...)
	if repo == "" {
		for _, el := range k.scoped {
			keys = append(keys, el...)
		}
	} else {
		keys = append(keys, k.scoped[repo]...)
	}
	ps, perr := readSig(sig)
	ref := time.Now()
	if perr == nil && ps.CreationTime.After(ref) {
		ref = ps.CreationTime
	}
	cfg := &packet.Config{Time: func() time.Time { return ref }}
	r := bytes.NewReader(sig)
	var signer *openpgp.Entity
	var err error
	if bytes.HasPrefix(bytes.TrimSpace(sig), []byte("-----BEGIN")) {
		signer, err = openpgp.CheckArmoredDetachedSignature(keys, signed, r, cfg)
	} else {
		signer, err = openpgp.CheckDetachedSignature(keys, signed, r, cfg)
	}
	if err == nil {
		return k.names[fingerprint(signer)], nil
	}
	if perr != nil {
		return "", err
	}
	if e := findKey(keys, ps); e != nil {
		return "", fmt.Errorf("signed by %s, but %w", k.names[fingerprint(e)], err)
	}
	ue := &UnknownKeyError{Issuer: issuerOf(ps)}
	switch e := findKey(k.all, ps); {
	case e == nil:
		ue.Reason = "which is in none of the keyrings (the keyring may be older than the package)"
	case repo != "" && findKey(k.scoped[repo], ps) == nil && k.isScoped(e):
		ue.Name = k.names[fingerprint(e)]
		ue.Reason = "whose key is only trusted for other repositories (tipi keys lists them)"
	case e.Revoked(time.Now()):
		ue.Name = k.names[fingerprint(e)]
		ue.Reason = "whose key is revoked"
	default:
		ue.Name = k.names[fingerprint(e)]
		ue.Reason = "whose key no trusted master key has certified (or it is revoked in " + filepath.Base(k.origin[fingerprint(e)]) + ")"
	}
	return "", ue
}

func (k *Keyring) isScoped(e *openpgp.Entity) bool {
	fp := fingerprint(e)
	for _, el := range k.scoped {
		for _, o := range el {
			if fingerprint(o) == fp {
				return true
			}
		}
	}
	return false
}

func (k *Keyring) VerifyFile(path string, sig []byte, repo string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	who, err := k.Verify(bufio.NewReaderSize(f, 1<<16), sig, repo)
	if err != nil {
		if ue, ok := errors.AsType[*UnknownKeyError](err); ok {
			ue.File = filepath.Base(path)
			return "", ue
		}
		return "", fmt.Errorf("%s: bad signature: %w", filepath.Base(path), err)
	}
	return who, nil
}

func (k *Keyring) VerifyFrom(signed io.Reader, sig []byte, keyringFile, repo string) (string, error) {
	var keys openpgp.EntityList
	for _, e := range k.valid {
		if filepath.Base(k.origin[fingerprint(e)]) == keyringFile {
			keys = append(keys, e)
		}
	}
	keys = append(keys, k.scoped[repo]...)
	if len(keys) == 0 {
		return "", fmt.Errorf("there is no %s keyring and no key added for %s", keyringFile, repo)
	}
	sub := &Keyring{valid: keys, all: k.all, names: k.names, origin: k.origin, scoped: map[string]openpgp.EntityList{}}
	return sub.Verify(signed, sig, repo)
}
