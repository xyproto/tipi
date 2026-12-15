package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/xyproto/tipi/repo"
)

var fprRe = regexp.MustCompile(`^[0-9A-F]{40}$`)

func (a *app) keyDir() string {
	return filepath.Join(a.root, strings.TrimPrefix(repo.KeyDir, "/"))
}

func (a *app) keysCmd() int {
	k, err := repo.NewSources(a.cfg()).Keyring()
	if err != nil {
		fail("%v", err)
	}
	for _, ki := range k.Keys() {
		scope := "all repositories"
		if ki.Scope != "" {
			scope = "only " + ki.Scope
		}
		exp := ""
		switch {
		case ki.Expires.IsZero():
		case ki.Expires.Before(time.Now()):
			exp = ", expired " + ki.Expires.Format("2006-01-02")
		default:
			exp = ", expires " + ki.Expires.Format("2006-01-02")
		}
		fmt.Printf("%s  %s (%s%s; from %s)\n", ki.Fingerprint, ki.Name, scope, exp, ki.Origin)
	}
	return 0
}

func fetchKey(fpr string) ([]byte, error) {
	urls := []string{
		"https://keys.openpgp.org/vks/v1/by-fingerprint/" + fpr,
		"https://keyserver.ubuntu.com/pks/lookup?op=get&options=mr&search=0x" + fpr,
	}
	cx, cancel := ctx()
	defer cancel()
	var last error
	for _, u := range urls {
		req, err := http.NewRequestWithContext(cx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "tipi")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			last = err
			continue
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			last = fmt.Errorf("%s: %s", u, resp.Status)
			continue
		}
		return data, nil
	}
	return nil, last
}

func (a *app) keyCmd(args []string) int {
	if len(args) == 0 {
		fail("usage: tipi key add REPO FINGERPRINT|FILE, tipi key remove FINGERPRINT")
	}
	switch args[0] {
	case "add":
		if len(args) != 3 {
			fail("usage: tipi key add REPO FINGERPRINT|FILE")
		}
		return a.keyAdd(args[1], args[2])
	case "remove":
		if len(args) != 2 {
			fail("usage: tipi key remove FINGERPRINT")
		}
		return a.keyRemove(strings.ToUpper(args[1]))
	}
	fail("unknown key command: %s", args[0])
	return 1
}

func (a *app) keyAdd(repoName, src string) int {
	if !safeName.MatchString(repoName) {
		fail("bad repository name: %s", repoName)
	}
	known := false
	for _, r := range a.cfg().Repos {
		known = known || r.Name == repoName
	}
	if !known {
		fmt.Fprintf(os.Stderr, "tipi: warning: there is no repository named %s in /etc/tipi.conf (yet)\n", repoName)
	}
	want := strings.ToUpper(strings.ReplaceAll(src, " ", ""))
	var data []byte
	var err error
	if fprRe.MatchString(want) {
		data, err = fetchKey(want)
	} else {
		want = ""
		data, err = os.ReadFile(src)
	}
	if err != nil {
		fail("could not get the key: %v", err)
	}
	el, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(data))
	if err != nil {
		el, err = openpgp.ReadKeyRing(bytes.NewReader(data))
	}
	if err != nil || len(el) != 1 {
		fail("expected exactly one key (%v)", err)
	}
	e := el[0]
	fpr := strings.ToUpper(fmt.Sprintf("%X", e.PrimaryKey.Fingerprint))
	if want != "" && fpr != want {
		fail("the key server sent key %s, not %s; nothing was changed", fpr, want)
	}
	name := ""
	if id := e.PrimaryIdentity(); id != nil {
		name = id.Name
	}
	fmt.Printf("Key %s\n    %s\nwill be trusted for packages and databases of the %s repository only.\n", fpr, name, repoName)
	if a.dryRun || !a.confirm("Trust this key?") {
		return 0
	}
	var b bytes.Buffer
	w, err := armor.Encode(&b, openpgp.PublicKeyType, nil)
	if err != nil {
		fail("%v", err)
	}
	if err := e.Serialize(w); err != nil {
		fail("%v", err)
	}
	w.Close()
	dir := filepath.Join(a.keyDir(), repoName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fail("%v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, fpr+".asc"), b.Bytes(), 0o644); err != nil {
		fail("%v", err)
	}
	fmt.Printf("Trusted for %s: %s\n", repoName, name)
	return 0
}

func (a *app) keyRemove(fpr string) int {
	matches, _ := filepath.Glob(filepath.Join(a.keyDir(), "*", fpr+".asc"))
	if len(matches) == 0 {
		fail("no key %s was added with tipi key add (keys from keyring packages are changed by their packages)", fpr)
	}
	for _, m := range matches {
		if err := os.Remove(m); err != nil {
			fail("%v", err)
		}
		fmt.Printf("Removed %s from %s\n", fpr, filepath.Base(filepath.Dir(m)))
	}
	return 0
}
