package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

func (a *app) host(p string) string {
	return filepath.Join(a.root, strings.TrimPrefix(p, "/"))
}

func (a *app) mirrorHosts() []string {
	var out []string
	for _, r := range a.cfg().Repos {
		for _, s := range append(append([]string{}, r.Servers...), r.Source) {
			if u, err := url.Parse(s); err == nil && u.Hostname() != "" && !slices.Contains(out, u.Hostname()) {
				out = append(out, u.Hostname())
			}
		}
	}
	return out
}

func hasDefaultRoute() bool {
	for _, f := range []string{"/proc/net/route", "/proc/net/ipv6_route"} {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			fields := strings.Fields(line)
			if f == "/proc/net/route" && len(fields) > 2 && fields[1] == "00000000" && fields[0] != "lo" {
				return true
			}
			if f == "/proc/net/ipv6_route" && len(fields) == 10 && fields[0] == strings.Repeat("0", 32) && fields[1] == "00" && fields[9] != "lo" {
				return true
			}
		}
	}
	return false
}

func (a *app) online() bool {
	if !hasDefaultRoute() {
		return false
	}
	hosts := a.mirrorHosts()
	if len(hosts) == 0 {
		return true
	}
	cx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, h := range hosts[:min(3, len(hosts))] {
		if _, err := net.DefaultResolver.LookupHost(cx, h); err == nil {
			return true
		}
	}
	return false
}

func wifiHint() {
	if entries, _ := os.ReadDir("/sys/class/ieee80211"); len(entries) > 0 {
		fmt.Fprintln(os.Stderr, "  Click the Wi-Fi icon in the top bar (or press Ctrl+Alt+W) to connect, or plug in a network cable.")
		return
	}
	fmt.Fprintln(os.Stderr, "  Plug in a network cable, or connect to a network.")
}

func (a *app) needOnline() {
	if a.online() {
		return
	}
	fmt.Fprintln(os.Stderr, "tipi: there is no network connection, so packages can not be downloaded.")
	wifiHint()
	os.Exit(1)
}

func (a *app) onlineCmd() int {
	if a.online() {
		if !a.quiet {
			fmt.Println("The package servers can be reached.")
		}
		return 0
	}
	fmt.Fprintln(os.Stderr, "tipi: there is no network connection")
	wifiHint()
	return 1
}

func (a *app) country() string {
	target, err := os.Readlink(a.host("/etc/localtime"))
	if err != nil {
		return ""
	}
	_, tz, ok := strings.Cut(target, "zoneinfo/")
	if !ok {
		return ""
	}
	code := ""
	readTab(a.host("/usr/share/zoneinfo/zone.tab"), func(f []string) bool {
		if len(f) > 2 && f[2] == tz {
			code = f[0]
			return false
		}
		return true
	})
	name := ""
	readTab(a.host("/usr/share/zoneinfo/iso3166.tab"), func(f []string) bool {
		if len(f) > 1 && f[0] == code {
			name = f[1]
			return false
		}
		return true
	})
	return name
}

func readTab(path string, each func([]string) bool) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "#") {
			continue
		}
		if !each(strings.Split(sc.Text(), "\t")) {
			return
		}
	}
}

func mirrorCandidates(data, country string) []string {
	lines := strings.Split(data, "\n")
	total := 0
	for _, l := range lines {
		if s := strings.TrimLeft(l, "# "); strings.HasPrefix(s, "Server") {
			total++
		}
	}
	all := total <= 30
	var out []string
	seen := make(map[string]bool)
	inside, level := false, 0
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "#") {
			hashes := len(t) - len(strings.TrimLeft(t, "#"))
			rest := strings.TrimSpace(t[hashes:])
			if rest != "" && !strings.HasPrefix(rest, "Server") {
				if inside && hashes == level {
					inside = false
				}
				if rest == country || rest == "Worldwide" {
					inside, level = true, hashes
				}
				continue
			}
		}
		commented := strings.HasPrefix(t, "#")
		key, value, ok := strings.Cut(strings.TrimLeft(t, "# "), "=")
		if !ok || strings.TrimSpace(key) != "Server" {
			continue
		}
		if commented && !inside && !all {
			continue
		}
		value = strings.TrimSpace(value)
		u, err := url.Parse(value)
		if err != nil || strings.HasSuffix(u.Hostname(), ".ru") || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	secure := make(map[string]bool)
	for _, s := range out {
		if u, _ := url.Parse(s); u.Scheme == "https" {
			secure[u.Hostname()] = true
		}
	}
	var keep []string
	for _, s := range out {
		if u, _ := url.Parse(s); u.Scheme != "http" || !secure[u.Hostname()] {
			keep = append(keep, s)
		}
	}
	return keep
}

func (a *app) mirrorsCmd() int {
	if os.Geteuid() != 0 {
		fail("ranking the mirrors changes /etc/pacman.d/mirrorlist: run tipi as root (doas tipi mirrors)")
	}
	a.needOnline()
	if !a.rankMirrors() {
		return 1
	}
	return 0
}

func (a *app) rankMirrors() bool {
	list := a.host("/etc/pacman.d/mirrorlist")
	orig := list + ".orig"
	if _, err := os.Stat(orig); err != nil {
		data, err := os.ReadFile(list)
		if err != nil {
			fmt.Fprintf(os.Stderr, "tipi: %v\n", err)
			return false
		}
		if err := os.WriteFile(orig, data, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "tipi: %v\n", err)
			return false
		}
	}
	data, err := os.ReadFile(orig)
	if err != nil {
		fmt.Fprintf(os.Stderr, "tipi: %v\n", err)
		return false
	}
	arch := a.cfg().Arch
	type timed struct {
		url   string
		speed float64
	}
	var mu sync.Mutex
	var results []timed
	measure := func(cands []string) {
		sem := make(chan struct{}, 8)
		var wg sync.WaitGroup
		client := &http.Client{Timeout: 6 * time.Second, Transport: &http.Transport{DialContext: (&net.Dialer{Timeout: 3 * time.Second}).DialContext}}
		for _, c := range cands {
			wg.Add(1)
			sem <- struct{}{}
			go func(c string) {
				defer wg.Done()
				defer func() { <-sem }()
				u := strings.NewReplacer("$repo", "core", "$arch", arch).Replace(c) + "/core.db"
				start := time.Now()
				resp, err := client.Get(u)
				if err != nil {
					return
				}
				defer resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					return
				}
				n, err := io.Copy(io.Discard, resp.Body)
				if err != nil || n == 0 {
					return
				}
				mu.Lock()
				results = append(results, timed{c, float64(n) / time.Since(start).Seconds()})
				mu.Unlock()
			}(c)
		}
		wg.Wait()
	}
	fmt.Println(":: Timing the package mirrors...")
	measure(mirrorCandidates(string(data), a.country()))
	if len(results) == 0 {
		fmt.Println(":: No nearby mirror answered, trying mirrors from the whole list...")
		measure(otherMirrors(string(data), 40))
	}
	if len(results) == 0 {
		fmt.Fprintln(os.Stderr, "tipi: no mirror answered; the mirror list is unchanged")
		return false
	}
	sort.Slice(results, func(i, j int) bool { return results[i].speed > results[j].speed })
	results = results[:min(5, len(results))]
	var sb strings.Builder
	fmt.Fprintf(&sb, "# The fastest mirrors from here, found by \"tipi mirrors\" on %s\n", time.Now().UTC().Format("2006-01-02"))
	for _, r := range results {
		fmt.Fprintf(&sb, "Server = %s\n", r.url)
	}
	sb.WriteString("\n")
	sb.Write(data)
	if err := os.WriteFile(list+".new", []byte(sb.String()), 0o644); err != nil || os.Rename(list+".new", list) != nil {
		fmt.Fprintf(os.Stderr, "tipi: could not write %s\n", list)
		return false
	}
	for _, r := range results {
		fmt.Printf("   %s\n", r.url)
	}
	stamp := a.host("/var/lib/tinyhat/mirrors-ranked")
	os.MkdirAll(filepath.Dir(stamp), 0o755)
	os.WriteFile(stamp, nil, 0o644)
	return true
}

func (a *app) rankedRecently() bool {
	fi, err := os.Stat(a.host("/var/lib/tinyhat/mirrors-ranked"))
	return err == nil && time.Since(fi.ModTime()) < 7*24*time.Hour
}

func otherMirrors(data string, n int) []string {
	var out []string
	seen := make(map[string]bool)
	for l := range strings.SplitSeq(data, "\n") {
		key, value, ok := strings.Cut(strings.TrimLeft(strings.TrimSpace(l), "# "), "=")
		if !ok || strings.TrimSpace(key) != "Server" {
			continue
		}
		value = strings.TrimSpace(value)
		u, err := url.Parse(value)
		if err != nil || u.Scheme != "https" || strings.HasSuffix(u.Hostname(), ".ru") || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	rand.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out[:min(n, len(out))]
}
