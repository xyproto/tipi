package abi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"debug/dwarf"
	"debug/elf"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type HeaderJob struct {
	Dir     string
	Headers []string
	PCFiles []string
	Sysroot string
	Class   elf.Class
	Machine elf.Machine
	Exports map[string]string
	Clang   string
	Tmp     string
	Timeout time.Duration
	Skip    map[string]bool
}

type HeaderResult struct {
	Skip     []string
	Rounds   int
	Sigs     map[string]uint64
	Headers  int
	Included int
	Declared int
}

func triple(c elf.Class, m elf.Machine) string {
	switch {
	case m == elf.EM_X86_64 && c == elf.ELFCLASS64:
		return "x86_64-linux-gnu"
	case m == elf.EM_X86_64:
		return "x86_64-linux-gnux32"
	case m == elf.EM_386:
		return "i386-linux-gnu"
	case m == elf.EM_AARCH64:
		return "aarch64-linux-gnu"
	case m == elf.EM_ARM:
		return "arm-linux-gnueabihf"
	case m == elf.EM_RISCV && c == elf.ELFCLASS64:
		return "riscv64-linux-gnu"
	}
	return ""
}

var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func HeaderSignatures(job *HeaderJob) (*HeaderResult, error) {
	res := &HeaderResult{Sigs: make(map[string]uint64)}
	inc := filepath.Join(job.Dir, "usr", "include")
	headers := job.Headers
	if headers == nil {
		walkFiles(inc, func(rel string) {
			if strings.HasSuffix(rel, ".h") {
				headers = append(headers, rel)
			}
		})
	}
	res.Headers = len(headers)
	if len(headers) == 0 || len(job.Exports) == 0 {
		return res, nil
	}
	sort.Slice(headers, func(i, j int) bool {
		di, dj := strings.Count(headers[i], "/"), strings.Count(headers[j], "/")
		if di != dj {
			return di < dj
		}
		return headers[i] < headers[j]
	})
	tr := triple(job.Class, job.Machine)
	if tr == "" {
		return res, fmt.Errorf("no clang target for %v", job.Machine)
	}
	clang := job.Clang
	if clang == "" {
		clang = "clang"
	}
	timeout := job.Timeout
	if timeout == 0 {
		timeout = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	work, err := os.MkdirTemp(job.Tmp, "headers-")
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(work)
	flags := []string{"-target", tr, "-w", "-ferror-limit=0", "-fno-color-diagnostics", "-x", "c", "-std=gnu17", "-D_GNU_SOURCE"}
	if job.Sysroot != "" && job.Sysroot != "/" {
		flags = append(flags, "--sysroot="+job.Sysroot)
	}
	flags = append(flags, "-I"+inc)
	flags = append(flags, includeFlags(job)...)
	var names []string
	for n := range job.Exports {
		if identRe.MatchString(n) && !strings.HasPrefix(n, "_Z") {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	tu := filepath.Join(work, "tipi-abi.c")
	obj := filepath.Join(work, "tipi-abi.o")
	keep := make([]bool, len(headers))
	for i, h := range headers {
		keep[i] = !job.Skip["h:"+h]
	}
	use := make([]bool, len(names))
	for i, n := range names {
		use[i] = !job.Skip["n:"+n]
	}
	write := func(refs bool) (map[int]int, error) {
		var b bytes.Buffer
		lines := make(map[int]int)
		line := 1
		for i, h := range headers {
			if keep[i] {
				fmt.Fprintf(&b, "#include <%s>\n", h)
				lines[line] = i
				line++
			}
		}
		if refs {
			for i, n := range names {
				if use[i] {
					fmt.Fprintf(&b, "__typeof__(%s) *__tipi_%d;\n", n, i)
					lines[line] = -1 - i
					line++
				}
			}
		}
		return lines, os.WriteFile(tu, b.Bytes(), 0o644)
	}
	run := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, clang, append(append([]string{}, flags...), args...)...)
		cmd.Dir = work
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		t0 := time.Now()
		err := cmd.Run()
		if sigDebug {
			fmt.Fprintf(os.Stderr, "clang %s: %s, %d bytes of messages\n", args[0], time.Since(t0).Round(time.Millisecond), stderr.Len())
		}
		return stderr.String(), err
	}
	lineRe := regexp.MustCompile(`(?m)(?:^|In file included from )` + regexp.QuoteMeta(tu) + `:(\d+):`)
	errRe := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(tu) + `:(\d+):\d+: (?:fatal )?error: (.*)$`)
	compiled := false
	for round := 0; round < 16 && !compiled; round++ {
		lines, err := write(true)
		if err != nil {
			return res, err
		}
		res.Rounds++
		out, err := run("-c", "-g", "-O0", "-gno-column-info", "-fno-spell-checking", "-o", obj, tu)
		if err == nil {
			compiled = true
			break
		}
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		headerDropped := false
		for _, m := range lineRe.FindAllStringSubmatch(out, -1) {
			n, _ := strconv.Atoi(m[1])
			if i, ok := lines[n]; ok && i >= 0 && keep[i] && strings.HasPrefix(m[0], "In file") {
				keep[i] = false
				headerDropped = true
			}
		}
		for _, m := range errRe.FindAllStringSubmatch(out, -1) {
			n, _ := strconv.Atoi(m[1])
			i, ok := lines[n]
			if !ok {
				continue
			}
			if i >= 0 {
				if keep[i] {
					keep[i] = false
					headerDropped = true
				}
			}
		}
		dropped := headerDropped
		for _, m := range errRe.FindAllStringSubmatch(out, -1) {
			n, _ := strconv.Atoi(m[1])
			i, ok := lines[n]
			if !ok || i >= 0 || !use[-1-i] {
				continue
			}
			if !headerDropped || strings.Contains(m[2], "undeclared identifier") {
				use[-1-i] = false
				dropped = true
			}
		}
		if !dropped {
			return res, fmt.Errorf("clang: %s", firstLine(out))
		}
	}
	if !compiled {
		return res, fmt.Errorf("clang: the headers do not compile")
	}
	for i, k := range keep {
		if !k {
			res.Skip = append(res.Skip, "h:"+headers[i])
		}
	}
	for i, u := range use {
		if !u {
			res.Skip = append(res.Skip, "n:"+names[i])
		}
	}
	for _, k := range keep {
		if k {
			res.Included++
		}
	}
	ef, err := elf.Open(obj)
	if err != nil {
		return res, err
	}
	defer ef.Close()
	d, err := ef.DWARF()
	if err != nil {
		return res, err
	}
	h := &hasher{d: d, opt: &SigOptions{Headers: map[string]bool{}}, public: make(map[string]bool), memo: make(map[dwarf.Type]string), busy: make(map[dwarf.Type]bool)}
	if _, err := h.collect(nil); err != nil {
		return res, err
	}
	r := d.Reader()
	for {
		e, err := r.Next()
		if err != nil {
			return res, err
		}
		if e == nil {
			break
		}
		if e.Tag != dwarf.TagVariable {
			if e.Children && e.Tag != dwarf.TagCompileUnit {
				r.SkipChildren()
			}
			continue
		}
		name, _ := e.Val(dwarf.AttrName).(string)
		idx, ok := strings.CutPrefix(name, "__tipi_")
		if !ok {
			continue
		}
		i, err := strconv.Atoi(idx)
		if err != nil || i < 0 || i >= len(names) {
			continue
		}
		off, ok := e.Val(dwarf.AttrType).(dwarf.Offset)
		if !ok {
			continue
		}
		t, err := d.Type(off)
		if err != nil {
			continue
		}
		p, ok := strip(t).(*dwarf.PtrType)
		if !ok {
			continue
		}
		text := h.pointeeSig(p.Type)
		if sigDebug {
			fmt.Fprintf(os.Stderr, "%s %s\n", names[i], text)
		}
		res.Sigs[names[i]] = sigHash(text)
		res.Declared++
	}
	return res, nil
}

func (h *hasher) pointeeSig(t dwarf.Type) string {
	ft, ok := strip(t).(*dwarf.FuncType)
	if !ok {
		return "var " + h.canon(t, true)
	}
	var params []string
	variadic := false
	for _, p := range ft.ParamType {
		if _, ok := p.(*dwarf.DotDotDotType); ok {
			variadic = true
			continue
		}
		params = append(params, h.canon(p, true))
	}
	return fnSig(params, variadic, h.canon(ft.ReturnType, true))
}

func firstLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, "error") {
			return strings.TrimSpace(l)
		}
	}
	return strings.TrimSpace(s)
}

func includeFlags(job *HeaderJob) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(f string) {
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	var requires []string
	pcs := job.PCFiles
	if pcs == nil {
		for _, dir := range []string{"usr/lib/pkgconfig", "usr/share/pkgconfig", "usr/lib32/pkgconfig"} {
			entries, _ := os.ReadDir(filepath.Join(job.Dir, dir))
			for _, e := range entries {
				if strings.HasSuffix(e.Name(), ".pc") {
					pcs = append(pcs, filepath.Join(job.Dir, dir, e.Name()))
				}
			}
		}
	}
	for _, pc := range pcs {
		cflags, reqs := readPC(pc, job.Dir)
		for _, f := range cflags {
			if strings.HasPrefix(f, "-I") || strings.HasPrefix(f, "-D") {
				add(f)
			}
		}
		requires = append(requires, reqs...)
	}
	if len(requires) > 0 {
		args := append([]string{"--cflags-only-I", "--cflags"}, requires...)
		cmd := exec.Command("pkg-config", args...)
		if job.Sysroot != "" && job.Sysroot != "/" {
			cmd.Env = append(os.Environ(),
				"PKG_CONFIG_SYSROOT_DIR="+job.Sysroot,
				"PKG_CONFIG_LIBDIR="+job.Sysroot+"/usr/lib/pkgconfig:"+job.Sysroot+"/usr/share/pkgconfig")
		}
		if b, err := cmd.Output(); err == nil {
			for _, f := range strings.Fields(string(b)) {
				if strings.HasPrefix(f, "-I") || strings.HasPrefix(f, "-D") {
					add(f)
				}
			}
		} else {
			for _, r := range requires {
				c := exec.Command("pkg-config", "--cflags", r)
				c.Env = cmd.Env
				if b, err := c.Output(); err == nil {
					for _, f := range strings.Fields(string(b)) {
						if strings.HasPrefix(f, "-I") || strings.HasPrefix(f, "-D") {
							add(f)
						}
					}
				}
			}
		}
	}
	if len(out) == 0 {
		tops := make(map[string]bool)
		if job.Headers != nil {
			for _, h := range job.Headers {
				if i := strings.IndexByte(h, '/'); i > 0 {
					tops[h[:i]] = true
				}
			}
		} else {
			entries, _ := os.ReadDir(filepath.Join(job.Dir, "usr", "include"))
			for _, e := range entries {
				if e.IsDir() {
					tops[e.Name()] = true
				}
			}
		}
		var names []string
		for t := range tops {
			names = append(names, t)
		}
		sort.Strings(names)
		for _, t := range names {
			add("-I" + filepath.Join(job.Dir, "usr", "include", t))
		}
	}
	return out
}

var pcVarRe = regexp.MustCompile(`\$\{([A-Za-z0-9_.]+)\}`)

func readPC(path, dir string) ([]string, []string) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil
	}
	defer f.Close()
	vars := map[string]string{"pcfiledir": filepath.Dir(path)}
	expand := func(s string) string {
		for i := 0; i < 8 && strings.Contains(s, "${"); i++ {
			s = pcVarRe.ReplaceAllStringFunc(s, func(m string) string {
				return vars[m[2:len(m)-1]]
			})
		}
		return s
	}
	var cflags, reqs []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		if i := strings.IndexAny(line, "=:"); i > 0 {
			key, val := strings.TrimSpace(line[:i]), strings.TrimSpace(line[i+1:])
			if line[i] == '=' {
				v := expand(val)
				if key == "prefix" && strings.HasPrefix(v, "/") {
					v = filepath.Join(dir, v)
				}
				vars[key] = v
				continue
			}
			switch key {
			case "Cflags":
				cflags = append(cflags, strings.Fields(expand(val))...)
			case "Requires":
				for _, r := range strings.Split(expand(val), ",") {
					fs := strings.Fields(r)
					if len(fs) > 0 && !strings.ContainsAny(fs[0], "<>=") {
						reqs = append(reqs, fs[0])
					}
				}
			}
		}
	}
	for i, c := range cflags {
		if p, ok := strings.CutPrefix(c, "-I"); ok && strings.HasPrefix(p, "/") && !strings.HasPrefix(p, dir) {
			cflags[i] = "-I" + filepath.Join(dir, p)
		}
	}
	return cflags, reqs
}

func HeaderDigest(files map[string][]byte) string {
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, n := range names {
		fmt.Fprintf(h, "%s\x00%d\x00", n, len(files[n]))
		h.Write(files[n])
	}
	return hex.EncodeToString(h.Sum(nil))
}
