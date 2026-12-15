package txn

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"

	"github.com/xyproto/tipi/alpm"
)

func Glob(pattern, name string) bool {
	px, nx := 0, 0
	nextPx, nextNx := -1, -1
	for px < len(pattern) || nx < len(name) {
		if px < len(pattern) {
			switch c := pattern[px]; c {
			case '*':
				nextPx, nextNx = px, nx+1
				px++
				continue
			case '?':
				if nx < len(name) {
					px++
					nx++
					continue
				}
			case '[':
				if nx < len(name) {
					if end, ok := matchClass(pattern[px:], name[nx]); end > 0 {
						if ok {
							px += end
							nx++
							continue
						}
					} else if name[nx] == '[' {
						px++
						nx++
						continue
					}
				}
			case '\\':
				if px+1 < len(pattern) && nx < len(name) && pattern[px+1] == name[nx] {
					px += 2
					nx++
					continue
				}
			default:
				if nx < len(name) && name[nx] == c {
					px++
					nx++
					continue
				}
			}
		}
		if nextNx > 0 && nextNx <= len(name) {
			px, nx = nextPx, nextNx
			continue
		}
		return false
	}
	return true
}

func matchClass(p string, c byte) (int, bool) {
	i := 1
	neg := false
	if i < len(p) && (p[i] == '!' || p[i] == '^') {
		neg = true
		i++
	}
	ok := false
	first := true
	for i < len(p) && (p[i] != ']' || first) {
		first = false
		lo := p[i]
		hi := lo
		if i+2 < len(p) && p[i+1] == '-' && p[i+2] != ']' {
			hi = p[i+2]
			i += 2
		}
		if c >= lo && c <= hi {
			ok = true
		}
		i++
	}
	if i >= len(p) {
		return 0, false
	}
	return i + 1, ok != neg
}

type trigger struct {
	ops     []string
	kind    string
	targets []string
}

type Hook struct {
	Name         string
	Desc         string
	When         string
	Exec         []string
	AbortOnFail  bool
	NeedsTargets bool
	triggers     []trigger
}

func parseHook(name string, data []byte) (*Hook, error) {
	h := &Hook{Name: name}
	section := ""
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = line[1 : len(line)-1]
			if section == "Trigger" {
				h.triggers = append(h.triggers, trigger{})
			}
			continue
		}
		key, value, _ := strings.Cut(line, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		switch section {
		case "Trigger":
			t := &h.triggers[len(h.triggers)-1]
			switch key {
			case "Operation":
				t.ops = append(t.ops, value)
			case "Type":
				if value == "File" {
					value = "Path"
				}
				t.kind = value
			case "Target":
				t.targets = append(t.targets, value)
			}
		case "Action":
			switch key {
			case "Description":
				h.Desc = value
			case "When":
				h.When = value
			case "Exec":
				h.Exec = wordSplit(value)
			case "AbortOnFail":
				h.AbortOnFail = true
			case "NeedsTargets":
				h.NeedsTargets = true
			}
		}
	}
	if len(h.triggers) == 0 || len(h.Exec) == 0 || (h.When != "PreTransaction" && h.When != "PostTransaction") {
		return nil, fmt.Errorf("hook %s is incomplete", name)
	}
	return h, sc.Err()
}

func wordSplit(s string) []string {
	var out []string
	var cur strings.Builder
	in := false
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			} else if c == '\\' && quote == '"' && i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
			} else {
				cur.WriteByte(c)
			}
		case c == '\'' || c == '"':
			quote, in = c, true
		case c == '\\' && i+1 < len(s):
			i++
			cur.WriteByte(s[i])
			in = true
		case c == ' ' || c == '\t':
			if in {
				out = append(out, cur.String())
				cur.Reset()
				in = false
			}
		default:
			cur.WriteByte(c)
			in = true
		}
	}
	if in {
		out = append(out, cur.String())
	}
	return out
}

func (s *System) loadHooks() []*Hook {
	if s.NoHooks {
		return nil
	}
	files := make(map[string]string)
	for _, dir := range []string{"/usr/share/libalpm/hooks", "/etc/pacman.d/hooks"} {
		entries, err := os.ReadDir(s.host(dir))
		if err != nil {
			continue
		}
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".hook") {
				files[e.Name()] = filepath.Join(s.host(dir), e.Name())
			}
		}
	}
	var names []string
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	var hooks []*Hook
	for _, n := range names {
		if t, err := os.Readlink(files[n]); err == nil && t == "/dev/null" {
			continue
		}
		data, err := os.ReadFile(files[n])
		if err != nil {
			continue
		}
		h, err := parseHook(n, data)
		if err != nil {
			s.logf("warning: %v", err)
			continue
		}
		hooks = append(hooks, h)
	}
	return hooks
}

type triggers struct {
	paths map[string][]string
	pkgs  map[string][]string
}

func (s *System) triggers(plan *Plan, leaving map[string]*alpm.Package) *triggers {
	t := &triggers{paths: make(map[string][]string), pkgs: make(map[string][]string)}
	newFiles := make(map[string]bool)
	for _, in := range plan.Install {
		op := "Install"
		if in.old != nil {
			op = "Upgrade"
		}
		t.pkgs[op] = append(t.pkgs[op], in.File.Info.Name)
		old := make(map[string]bool)
		if in.old != nil {
			for _, f := range in.old.Files {
				old[f] = true
			}
		}
		for _, f := range in.files {
			newFiles[f] = true
			if old[f] {
				t.paths["Upgrade"] = append(t.paths["Upgrade"], f)
			} else {
				t.paths["Install"] = append(t.paths["Install"], f)
			}
		}
	}
	for _, p := range plan.Remove {
		t.pkgs["Remove"] = append(t.pkgs["Remove"], p.Name)
	}
	for _, p := range leaving {
		for _, f := range p.Files {
			if !newFiles[f] {
				t.paths["Remove"] = append(t.paths["Remove"], f)
			}
		}
	}
	return t
}

func (h *Hook) match(t *triggers) []string {
	seen := make(map[string]bool)
	var out []string
	for _, tr := range h.triggers {
		source := t.paths
		if tr.kind == "Package" {
			source = t.pkgs
		}
		for _, op := range tr.ops {
			for _, cand := range source[op] {
				ok := false
				for _, pat := range tr.targets {
					if neg, found := strings.CutPrefix(pat, "!"); found {
						if Glob(neg, cand) {
							ok = false
						}
					} else if Glob(pat, cand) {
						ok = true
					}
				}
				if ok && !seen[cand] {
					seen[cand] = true
					out = append(out, cand)
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

func (s *System) runHooks(hooks []*Hook, t *triggers, when string) error {
	for _, h := range hooks {
		if h.When != when {
			continue
		}
		targets := h.match(t)
		if len(targets) == 0 {
			continue
		}
		desc := h.Desc
		if desc == "" {
			desc = h.Name
		}
		s.logf(":: %s", desc)
		var stdin []byte
		if h.NeedsTargets {
			stdin = []byte(strings.Join(targets, "\n") + "\n")
		}
		if err := s.runIn(h.Exec, stdin); err != nil {
			if h.AbortOnFail && when == "PreTransaction" {
				return fmt.Errorf("hook %s failed: %w", h.Name, err)
			}
			s.logf("warning: hook %s failed: %v", h.Name, err)
		}
	}
	return nil
}

func (s *System) runIn(argv []string, stdin []byte) error {
	var cmd *exec.Cmd
	switch {
	case s.Root == "/" || s.Root == "":
		cmd = exec.Command(argv[0], argv[1:]...)
	case s.root:
		cmd = exec.Command(argv[0], argv[1:]...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Chroot: s.Root}
		cmd.Dir = "/"
	default:
		bw, err := exec.LookPath("bwrap")
		if err != nil {
			return fmt.Errorf("can not run %s inside %s without root or bwrap", argv[0], s.Root)
		}
		args := []string{"--bind", s.Root, "/", "--dev", "/dev", "--proc", "/proc", "--chdir", "/", "--"}
		cmd = exec.Command(bw, append(args, argv...)...)
	}
	cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/bin", "LANG=C"}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	cmd.Stdout = s.Log
	cmd.Stderr = s.Log
	return cmd.Run()
}

var scriptFuncs = map[string]*regexp.Regexp{}

func hasFunction(script []byte, fn string) bool {
	re := scriptFuncs[fn]
	if re == nil {
		re = regexp.MustCompile(`(?m)^\s*(function\s+` + fn + `\b|` + fn + `\s*\(\s*\))`)
		scriptFuncs[fn] = re
	}
	return re.Match(script)
}

func (s *System) scriptletData(script []byte, fn string, args ...string) {
	if s.NoScripts || script == nil || !hasFunction(script, fn) {
		return
	}
	if bytes.Contains(script, []byte("pacman-key")) && !fileExists(s.host("/usr/bin/pacman-key")) {
		return
	}
	tmpDir := s.host("/tmp")
	if err := os.MkdirAll(tmpDir, 0o1777); err != nil {
		s.logf("warning: %s: %v", fn, err)
		return
	}
	f, err := os.CreateTemp(tmpDir, "tipi-scriptlet-")
	if err != nil {
		s.logf("warning: %s: %v", fn, err)
		return
	}
	f.Write(script)
	f.Close()
	defer os.Remove(f.Name())
	inside := "/tmp/" + filepath.Base(f.Name())
	if s.Root == "/" || s.Root == "" {
		inside = f.Name()
	}
	cmd := ". " + inside + "; " + fn + ` "$@"`
	argv := append([]string{"/bin/bash", "-c", cmd, "tipi"}, args...)
	if err := s.runIn(argv, nil); err != nil {
		s.logf("warning: %s failed: %v", fn, err)
	}
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
