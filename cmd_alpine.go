package main

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const alpineTool = "/usr/bin/tinyhat-alpine"

func cpuHas(flag string) bool {
	data, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return false
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == "flags" {
			return slices.Contains(strings.Fields(v), flag)
		}
	}
	return false
}

func is32x86(arch string) bool {
	return arch == "i486" || arch == "i686" || arch == "pentium4"
}

func (a *app) alpineWhyNot() string {
	if a.root != "/" {
		return "Alpine Linux packages can only be added to the running system"
	}
	if is32x86(a.cfg().Arch) && !cpuHas("sse2") {
		return "Alpine Linux packages for 32-bit x86 need a CPU with SSE2, and this CPU has none"
	}
	if fi, err := os.Stat(alpineTool); err != nil || fi.Mode()&0o111 == 0 {
		return "tinyhat-alpine is not installed"
	}
	if fi, err := os.Stat("/usr/lib/alpine/etc/apk"); err != nil || !fi.IsDir() {
		return "the Alpine Linux root in /usr/lib/alpine is missing"
	}
	return ""
}

func (a *app) alpineReady() bool {
	return a.alpineWhyNot() == ""
}

func alpineOut(args ...string) ([]byte, error) {
	return exec.Command(alpineTool, append([]string{"apk"}, args...)...).Output()
}

func alpineRun(args ...string) error {
	cmd := exec.Command(alpineTool, append([]string{"--apk"}, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

func (a *app) alpineIndex() {
	if m, _ := filepath.Glob("/usr/lib/alpine/var/cache/apk/APKINDEX.*"); len(m) == 0 && os.Geteuid() == 0 {
		exec.Command(alpineTool, "--apk", "update").Run()
	}
}

func (a *app) alpineHas(name string) bool {
	if !a.alpineReady() {
		return false
	}
	a.alpineIndex()
	out, err := alpineOut("search", "--exact", name)
	return err == nil && len(bytes.TrimSpace(out)) > 0
}

func (a *app) alpineInstalled(name string) bool {
	if !a.alpineReady() || a.localDB().Get(name) != nil {
		return false
	}
	return exec.Command(alpineTool, "apk", "info", "-e", name).Run() == nil
}

var alpineSkip = map[string]bool{"alpine-baselayout": true, "alpine-keys": true, "alpine-release": true, "apk-tools": true, "ca-certificates-bundle": true, "tinyhat-provides": true}

func (a *app) alpineWorld() []string {
	if !a.alpineReady() {
		return nil
	}
	f, err := os.Open("/usr/lib/alpine/etc/apk/world")
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		n := strings.TrimSpace(sc.Text())
		if n == "" || strings.HasPrefix(n, "!") {
			continue
		}
		if i := strings.IndexAny(n, "<>=~"); i >= 0 {
			n = n[:i]
		}
		if !alpineSkip[n] {
			out = append(out, n)
		}
	}
	return out
}

func (a *app) alpineAdd(names []string) int {
	if len(names) == 0 {
		return 0
	}
	if why := a.alpineWhyNot(); why != "" {
		fail("%s", why)
	}
	if os.Geteuid() != 0 {
		fail("adding packages needs root (doas tipi install ...)")
	}
	if a.dryRun {
		fmt.Printf("Alpine Linux: would add %s\n", strings.Join(names, " "))
		return 0
	}
	if err := alpineRun(append([]string{"add"}, names...)...); err != nil {
		return 1
	}
	return 0
}

func (a *app) alpineDel(names []string) int {
	if len(names) == 0 {
		return 0
	}
	if os.Geteuid() != 0 {
		fail("removing packages needs root (doas tipi remove ...)")
	}
	if err := alpineRun(append([]string{"del"}, names...)...); err != nil {
		return 1
	}
	return 0
}

var apkNameVer = regexp.MustCompile(`^(.+)-([0-9][^-]*-r[0-9]+)$`)

var apkExtra = regexp.MustCompile(`-(doc|dbg|lang|openrc|bash-completion|zsh-completion|fish-completion)$`)

func (a *app) alpineSearch(words []string) []string {
	if !a.alpineReady() || len(words) == 0 {
		return nil
	}
	if m, _ := filepath.Glob("/usr/lib/alpine/var/cache/apk/APKINDEX.*"); len(m) == 0 {
		fmt.Fprintln(os.Stderr, "tipi: the Alpine Linux package list is missing, run doas tipi update")
		return nil
	}
	inst := make(map[string]bool)
	if out, err := alpineOut("info", "-v"); err == nil {
		for l := range strings.SplitSeq(string(out), "\n") {
			inst[strings.TrimSpace(l)] = true
		}
	}
	out, err := alpineOut("search", "-v", "--description", words[0])
	if err != nil {
		return nil
	}
	var lines []string
	for l := range strings.SplitSeq(string(out), "\n") {
		nv, desc, _ := strings.Cut(l, " - ")
		m := apkNameVer.FindStringSubmatch(nv)
		if m == nil || (m[1] != words[0] && apkExtra.MatchString(m[1])) || !matchesAll(m[1]+" "+desc, words) {
			continue
		}
		mark := ""
		if inst[nv] {
			mark = " [installed]"
		}
		lines = append(lines, fmt.Sprintf("alpine/%s %s%s\n    %s", m[1], m[2], mark, desc))
	}
	return lines
}

func matchesAll(text string, words []string) bool {
	text = strings.ToLower(text)
	for _, w := range words {
		if !strings.Contains(text, strings.ToLower(w)) {
			return false
		}
	}
	return true
}
