package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/xyproto/tipi/repo"
	"github.com/xyproto/tipi/zsync"
)

func (a *app) zsyncmakeCmd(args []string) int {
	if len(args) < 1 || len(args) > 2 {
		fail("usage: tipi zsyncmake FILE [URL] [-o OUT]")
	}
	u := ""
	if len(args) == 2 {
		u = args[1]
	}
	out := a.out
	if out == "" {
		out = args[0] + ".zsync"
	}
	tmp := out + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		fail("%v", err)
	}
	w := bufio.NewWriterSize(f, 1<<20)
	if err := zsync.Make(args[0], u, w); err != nil {
		f.Close()
		os.Remove(tmp)
		fail("%v", err)
	}
	if err := w.Flush(); err != nil {
		fail("%v", err)
	}
	if err := f.Close(); err != nil {
		fail("%v", err)
	}
	if err := os.Rename(tmp, out); err != nil {
		fail("%v", err)
	}
	return 0
}

func (a *app) zsyncCmd(args []string) int {
	if len(args) != 1 || a.out == "" {
		fail("usage: tipi zsync URL.zsync [-i SEED]... -o OUT")
	}
	cx, cancel := ctx()
	defer cancel()
	z := &zsync.Client{}
	c, err := z.FetchControl(cx, args[0])
	if err != nil {
		fail("%v", err)
	}
	seeds := a.seeds
	if exists(a.out) {
		seeds = append(seeds, a.out)
	}
	res, err := z.Sync(cx, c, seeds, a.out)
	if err != nil {
		fail("%v", err)
	}
	fmt.Printf("%s: reused %s, downloaded %s\n", a.out, mib(res.Reused), mib(res.Downloaded))
	return 0
}

func osRelease(root string) map[string]string {
	out := make(map[string]string)
	data, err := os.ReadFile(filepath.Join(root, "etc", "os-release"))
	if err != nil {
		return out
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok {
			out[k] = strings.Trim(v, `"'`)
		}
	}
	return out
}

func isMountpoint(p string) bool {
	var a, b syscall.Stat_t
	if syscall.Stat(p, &a) != nil || syscall.Stat(filepath.Dir(p), &b) != nil {
		return false
	}
	return a.Dev != b.Dev
}

type upgradeInfo struct {
	version, base, baseVersion, file, sha, url, zsync string
	size                                              int64
}

var safeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func readPointer(dir, name string) string {
	data, _ := os.ReadFile(filepath.Join(dir, name))
	return strings.TrimSpace(string(data))
}

func writePointer(dir, name, value string) error {
	tmp := filepath.Join(dir, "."+name+".new")
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	fmt.Fprintln(f, value)
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	f.Close()
	return os.Rename(tmp, filepath.Join(dir, name))
}

func (a *app) baseDir() (string, string, error) {
	if a.root != "/" {
		return "", "", errors.New("the base system is only upgraded on the running system")
	}
	base, err := os.ReadFile("/run/tinyhat/base")
	if err != nil {
		return "", "", errors.New("this system was not started from a Tiny Hat boot image, so its base is upgraded with its packages")
	}
	if !isMountpoint("/persist") {
		return "", "", errors.New(`upgrades are kept with the saved data: start Tiny Hat with "save config to this memory stick" first`)
	}
	return "/persist/upgrade", strings.TrimSpace(string(base)), nil
}

func (a *app) baseUpgrade() int {
	dir, base, err := a.baseDir()
	if err != nil {
		if !a.base {
			return 0
		}
		fmt.Fprintf(os.Stderr, "tipi: %v\n", err)
		return 1
	}
	rel := osRelease("/")
	platform, version := rel["VARIANT_ID"], rel["VERSION_ID"]
	if platform == "" {
		fmt.Fprintln(os.Stderr, "tipi: unknown Tiny Hat edition (no VARIANT_ID in /etc/os-release)")
		return 1
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fail("%v", err)
	}
	baseURL := os.Getenv("TINYHAT_UPGRADE_URL")
	if baseURL == "" {
		baseURL = "https://github.com/xyproto/tinyhat/releases/latest/download"
	}
	cx, cancel := ctx()
	defer cancel()
	info, err := a.fetchUpgradeInfo(cx, baseURL+"/upgrade-"+platform+".txt")
	if errors.Is(err, errUntrusted) {
		fmt.Fprintf(os.Stderr, "tipi: %v; nothing was changed\n", err)
		return 1
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "tipi: could not get the upgrade information (is the network up?): %v\n", err)
		return 1
	}
	if info.version == version {
		fmt.Printf("The Tiny Hat base system %s is up to date.\n", version)
		return 0
	}
	if info.base != base || info.file == "" {
		v := info.baseVersion
		if v == "" {
			v = info.version
		}
		fmt.Printf("Tiny Hat %s is out, but it needs a new image (this one is based on a version before %s).\n", info.version, v)
		fmt.Println("Write the new image to the memory stick: https://github.com/xyproto/tinyhat/releases/latest")
		return 0
	}
	if !safeName.MatchString(info.file) || info.size <= 0 || len(info.sha) != 64 {
		fmt.Fprintln(os.Stderr, "tipi: the upgrade information is not valid")
		return 1
	}
	if readPointer(dir, "current") == info.file {
		fmt.Printf("Tiny Hat %s is downloaded. Restart to start it.\n", info.version)
		return 0
	}
	fmt.Printf("Tiny Hat %s is available (now %s): a download of at most %s.\n", info.version, version, mib(info.size))
	if a.dryRun || !a.confirm("Upgrade the base system now?") {
		return 0
	}
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) == nil && int64(st.Bavail)*int64(st.Bsize) < info.size+16<<20 {
		fmt.Fprintf(os.Stderr, "tipi: not enough room on the memory stick: %s needed\n", mib(info.size))
		return 1
	}
	cur := readPointer(dir, "current")
	out := filepath.Join(dir, info.file)
	var seeds []string
	if cur != "" && exists(filepath.Join(dir, cur)) {
		seeds = append(seeds, filepath.Join(dir, cur))
	}
	z := &zsync.Client{}
	done := false
	if info.zsync != "" && len(seeds) > 0 {
		fmt.Println("Downloading only the changes...")
		if c, err := z.FetchControl(cx, info.zsync); err == nil {
			c.URL = info.url
			if res, err := z.Sync(cx, c, seeds, out); err == nil {
				fmt.Printf("Reused %s, downloaded %s.\n", mib(res.Reused), mib(res.Downloaded))
				done = true
			} else {
				fmt.Fprintf(os.Stderr, "tipi: the diff download failed (%v), so the whole file is downloaded\n", err)
			}
		}
	}
	if !done {
		fmt.Println("Downloading...")
		if err := downloadWhole(cx, info.url, out); err != nil {
			fmt.Fprintf(os.Stderr, "tipi: the download failed: %v\n", err)
			return 1
		}
	}
	if sum := sha256File(out); sum != info.sha {
		os.Remove(out)
		fmt.Fprintln(os.Stderr, "tipi: the download is damaged (wrong SHA-256); nothing was changed")
		return 1
	}
	if err := writePointer(dir, "previous", cur); err != nil {
		fail("%v", err)
	}
	if err := writePointer(dir, "current", info.file); err != nil {
		fail("%v", err)
	}
	cleanupBase(dir)
	fmt.Printf("Tiny Hat %s is ready. Restart to start it. The current version stays available under Boot options (or tipi rollback --base).\n", info.version)
	return 0
}

var errUntrusted = errors.New("the upgrade information is not signed by Tiny Hat")

func fetchSmall(cx context.Context, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(cx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "tipi")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New(resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

func (a *app) checkUpgradeInfo(cx context.Context, dir, name string, data []byte) error {
	sums, err := fetchSmall(cx, dir+"/SHA256SUMS")
	if err != nil {
		return fmt.Errorf("the release has no SHA256SUMS: %w", err)
	}
	sig, err := fetchSmall(cx, dir+"/SHA256SUMS.asc")
	if err != nil {
		return fmt.Errorf("the release has no signature (SHA256SUMS.asc): %w", err)
	}
	k, err := repo.NewSources(a.cfg()).Keyring()
	if err != nil {
		return err
	}
	if _, err := k.VerifyFrom(bytes.NewReader(sums), sig, "tinyhat.gpg", "tinyhat-upgrade"); err != nil {
		return fmt.Errorf("SHA256SUMS: %w", err)
	}
	sum := sha256.Sum256(data)
	want := hex.EncodeToString(sum[:])
	for line := range strings.SplitSeq(string(sums), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == name {
			if f[0] == want {
				return nil
			}
			return fmt.Errorf("%s does not match the signed SHA256SUMS", name)
		}
	}
	return fmt.Errorf("%s is not in the signed SHA256SUMS", name)
}

func (a *app) fetchUpgradeInfo(cx context.Context, u string) (*upgradeInfo, error) {
	data, err := fetchSmall(cx, u)
	if err != nil {
		return nil, err
	}
	if err := a.checkUpgradeInfo(cx, u[:strings.LastIndex(u, "/")], u[strings.LastIndex(u, "/")+1:], data); err != nil {
		return nil, fmt.Errorf("%w: %w", errUntrusted, err)
	}
	info := &upgradeInfo{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		k, v, _ := strings.Cut(sc.Text(), "=")
		switch k {
		case "version":
			info.version = v
		case "base":
			info.base = v
		case "base_version":
			info.baseVersion = v
		case "file":
			info.file = v
		case "size":
			fmt.Sscan(v, &info.size)
		case "sha256":
			info.sha = strings.ToLower(v)
		case "url":
			info.url = v
		case "zsync":
			info.zsync = v
		}
	}
	if info.version == "" {
		return nil, errors.New("the upgrade information is incomplete")
	}
	if info.url == "" {
		info.url = strings.TrimSuffix(u[:strings.LastIndex(u, "/")], "/latest/download") + "/download/v" + info.version + "/" + info.file
	}
	return info, nil
}

func downloadWhole(cx context.Context, u, out string) error {
	req, err := http.NewRequestWithContext(cx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "tipi")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New(resp.Status)
	}
	part := out + ".part"
	f, err := os.Create(part)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, resp.Body)
	if err == nil {
		err = f.Sync()
	}
	f.Close()
	if err != nil {
		os.Remove(part)
		return err
	}
	return os.Rename(part, out)
}

func sha256File(p string) string {
	f, err := os.Open(p)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil))
}

func cleanupBase(dir string) {
	cur, prev := readPointer(dir, "current"), readPointer(dir, "previous")
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		n := e.Name()
		if n == cur || n == prev || n == "current" || n == "previous" {
			continue
		}
		if strings.HasSuffix(n, ".sfs") || strings.HasSuffix(n, ".part") || strings.HasSuffix(n, ".zsync") {
			os.Remove(filepath.Join(dir, n))
		}
	}
}

func (a *app) baseRollback() int {
	dir, _, err := a.baseDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "tipi: %v\n", err)
		return 1
	}
	cur, prev := readPointer(dir, "current"), readPointer(dir, "previous")
	if cur == "" && prev == "" {
		fmt.Fprintln(os.Stderr, "tipi: there is no earlier base version to go back to")
		return 1
	}
	if err := writePointer(dir, "previous", cur); err != nil {
		fail("%v", err)
	}
	if err := writePointer(dir, "current", prev); err != nil {
		fail("%v", err)
	}
	if prev == "" {
		fmt.Println("Restart to start the version on the memory stick, without upgrades.")
	} else {
		fmt.Printf("Restart to start %s (the version before the last upgrade).\n", strings.TrimSuffix(prev, "-layer.sfs"))
	}
	return 0
}
