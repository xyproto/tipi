package main

import (
	"archive/tar"
	"debug/elf"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/xyproto/tipi/abi"
	"github.com/xyproto/tipi/alpm"
	"github.com/xyproto/tipi/depdb"
)

const sigDir = "usr/lib/tipi/abi"

func (a *app) abisigCmd(args []string) int {
	if len(args) <= 2 && len(a.seeds) == 1 {
		start := time.Now()
		opt := &abi.SigOptions{Headers: map[string]bool{}}
		if len(args) == 2 {
			opt.Headers = abi.HeaderSet(args[1])
		}
		soname, entries, err := abi.Signatures(args[0], a.seeds[0], opt)
		if err == nil && soname == "" {
			err = fmt.Errorf("not a shared library")
		}
		if err != nil {
			fail("%s: %v", args[0], err)
		}
		t := &abi.SigTable{Libs: map[string][]abi.SigEntry{soname: entries}, Order: []string{soname}}
		if a.out != "" {
			f, err := os.Create(a.out)
			if err != nil {
				fail("%v", err)
			}
			defer f.Close()
			if err := t.Write(f); err != nil {
				fail("%v", err)
			}
		}
		fmt.Fprintf(os.Stderr, "%s: %d signatures in %s\n", soname, len(entries), time.Since(start).Round(time.Millisecond))
		return 0
	}
	if len(args) != 2 {
		fail("usage: tipi abisig PKGDIR NAME   or   tipi abisig LIB -i DEBUGFILE [-o OUT]")
	}
	dir, name := args[0], args[1]
	opt := &abi.SigOptions{Headers: abi.HeaderSet(dir)}
	t := &abi.SigTable{Libs: make(map[string][]abi.SigEntry)}
	var libs []string
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		if strings.HasPrefix(rel, "usr/lib/debug/") || !abi.IsELF(p) {
			return nil
		}
		libs = append(libs, p)
		return nil
	})
	sort.Strings(libs)
	total := 0
	if a.headers {
		t.Kind = "headers"
		total = a.headerTable(dir, libs, t)
		libs = nil
	}
	for _, p := range libs {
		soname, entries, err := abi.Signatures(p, "", opt)
		if soname == "" || len(entries) == 0 {
			if err != nil && err != abi.ErrNoDWARF && !a.quiet {
				fmt.Fprintf(os.Stderr, "tipi abisig: %s: %v\n", p, err)
			}
			continue
		}
		if t.Libs[soname] == nil {
			t.Order = append(t.Order, soname)
		}
		t.Libs[soname] = append(t.Libs[soname], entries...)
		total += len(entries)
	}
	if total == 0 {
		return 0
	}
	out := filepath.Join(dir, sigDir, name+".abi")
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		fail("%v", err)
	}
	f, err := os.Create(out)
	if err != nil {
		fail("%v", err)
	}
	if err := t.Write(f); err != nil {
		fail("%v", err)
	}
	if err := f.Close(); err != nil {
		fail("%v", err)
	}
	if !a.quiet {
		fmt.Printf("tipi abisig: %d signatures of %d libraries in %s\n", total, len(t.Order), filepath.Join(sigDir, name+".abi"))
	}
	return 0
}

func readSigFile(p string) *abi.SigTable {
	f, err := os.Open(p)
	if err != nil {
		fail("%v", err)
	}
	defer f.Close()
	t, err := abi.ReadSigTable(f)
	if err != nil {
		fail("%s: %v", p, err)
	}
	return t
}

func (a *app) abidiffCmd(args []string) int {
	if len(args) != 2 {
		fail("usage: tipi abidiff OLD.abi NEW.abi")
	}
	old, cur := readSigFile(args[0]), readSigFile(args[1])
	changed, same, gone := 0, 0, 0
	for _, lib := range old.Order {
		now := make(map[string]uint64)
		for _, e := range cur.Libs[lib] {
			now[e.Name] = e.Hash
		}
		for _, e := range old.Libs[lib] {
			h, ok := now[e.Name]
			switch {
			case !ok:
				gone++
			case h != e.Hash:
				changed++
				fmt.Printf("%s: %s changed\n", lib, e.Name)
			default:
				same++
			}
		}
	}
	fmt.Printf("%d unchanged, %d changed, %d not in the new table\n", same, changed, gone)
	if changed > 0 {
		return 1
	}
	return 0
}

func libExports(path string) (soname string, class elf.Class, machine elf.Machine, exports map[string]string) {
	ef, err := elf.Open(path)
	if err != nil {
		return
	}
	defer ef.Close()
	sonames, _ := ef.DynString(elf.DT_SONAME)
	if len(sonames) == 0 {
		return
	}
	syms, err := ef.DynamicSymbols()
	if err != nil {
		return
	}
	exports = make(map[string]string)
	for _, s := range syms {
		if s.Section == elf.SHN_UNDEF || s.Name == "" {
			continue
		}
		switch elf.ST_BIND(s.Info) {
		case elf.STB_GLOBAL, elf.STB_WEAK:
		default:
			continue
		}
		switch elf.ST_TYPE(s.Info) {
		case elf.STT_FUNC, elf.STT_OBJECT, elf.STT_GNU_IFUNC:
		default:
			continue
		}
		if s.HasVersion && s.VersionIndex.IsHidden() && s.VersionIndex.Index() != 2 {
			continue
		}
		exports[s.Name] = s.Version
	}
	return sonames[0], ef.Class, ef.Machine, exports
}

type libInfo struct {
	soname  string
	exports map[string]string
}

func (a *app) headerTable(dir string, libs []string, t *abi.SigTable) int {
	var infos []libInfo
	var class elf.Class
	var machine elf.Machine
	for _, p := range libs {
		soname, c, m, ex := libExports(p)
		if soname == "" || len(ex) == 0 {
			continue
		}
		if class == 0 {
			class, machine = c, m
		}
		if c == class && m == machine {
			infos = append(infos, libInfo{soname, ex})
		}
	}
	job := &abi.HeaderJob{Dir: dir, Class: class, Machine: machine, Tmp: os.TempDir()}
	nt, _, err := a.makeHeaderTable(job, infos)
	if err != nil {
		fmt.Fprintf(os.Stderr, "tipi abisig: %v\n", err)
	}
	if nt == nil {
		return 0
	}
	total := 0
	for _, lib := range nt.Order {
		t.Order = append(t.Order, lib)
		t.Libs[lib] = nt.Libs[lib]
		total += len(nt.Libs[lib])
	}
	return total
}

func (a *app) makeHeaderTable(job *abi.HeaderJob, libs []libInfo) (*abi.SigTable, *abi.HeaderResult, error) {
	if len(libs) == 0 {
		return nil, nil, nil
	}
	job.Exports = make(map[string]string)
	for _, l := range libs {
		for n, v := range l.exports {
			job.Exports[n] = v
		}
	}
	start := time.Now()
	res, err := abi.HeaderSignatures(job)
	if res != nil && !a.quiet {
		fmt.Fprintf(os.Stderr, "tipi: %d of %d headers, %d of %d exports declared, %d clang runs, %s\n",
			res.Included, res.Headers, res.Declared, len(job.Exports), res.Rounds, time.Since(start).Round(time.Millisecond))
	}
	if err != nil {
		return nil, res, err
	}
	t := &abi.SigTable{Kind: "headers", Libs: make(map[string][]abi.SigEntry)}
	for _, l := range libs {
		var entries []abi.SigEntry
		for n, v := range l.exports {
			h, ok := res.Sigs[n]
			if !ok {
				continue
			}
			key := n
			if v != "" {
				key = n + "@" + v
			}
			entries = append(entries, abi.SigEntry{Name: key, Hash: h})
		}
		if len(entries) == 0 {
			continue
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
		if t.Libs[l.soname] == nil {
			t.Order = append(t.Order, l.soname)
		}
		t.Libs[l.soname] = append(t.Libs[l.soname], entries...)
	}
	return t, res, nil
}

func (a *app) fillHeaderSigs(db *depdb.DB, local *alpm.DB, added []*depdb.Package, files map[string]*alpm.PkgFile, tmp string) {
	clang := ""
	noClang := false
	for _, p := range added {
		old := db.Package(p.Name)
		if old == nil || old.Sigs != nil && p.Sigs != nil && old.SigKind == p.SigKind {
			continue
		}
		sonames := make(map[string]bool)
		for _, f := range old.Files {
			if f.Soname != "" {
				sonames[f.Soname] = true
			}
		}
		if len(sonames) == 0 || !hasUsers(db, sonames, added) {
			continue
		}
		lp := local.Get(p.Name)
		if lp == nil || lp.LoadFiles() != nil {
			continue
		}
		var hdrs, pcs []string
		oldFiles := make(map[string][]byte)
		for _, rel := range lp.Files {
			h, isHeader := strings.CutPrefix(rel, "usr/include/")
			isHeader = isHeader && strings.HasSuffix(h, ".h")
			isPC := strings.HasSuffix(rel, ".pc") && strings.Contains(rel, "/pkgconfig/")
			if !isHeader && !isPC {
				continue
			}
			full := filepath.Join(a.root, rel)
			if fi, err := os.Lstat(full); err != nil || !fi.Mode().IsRegular() {
				continue
			}
			b, err := os.ReadFile(full)
			if err != nil {
				continue
			}
			oldFiles[rel] = b
			if isHeader {
				hdrs = append(hdrs, h)
			} else {
				pcs = append(pcs, filepath.Join(a.root, rel))
			}
		}
		if len(hdrs) == 0 {
			continue
		}
		oldDigest := abi.HeaderDigest(oldFiles)
		ext, err := extractForHeaders(p, files[p.Name], tmp)
		if err != nil || ext == nil {
			continue
		}
		if ext.digest == oldDigest {
			if old.Sigs != nil && old.SigKind == "headers" {
				p.Sigs, p.SigKind, p.SigDigest, p.SigSkip = old.Sigs, old.SigKind, old.SigDigest, old.SigSkip
			}
			os.RemoveAll(ext.dir)
			continue
		}
		if clang == "" && !noClang {
			c, err := exec.LookPath("clang")
			if err != nil {
				noClang = true
				if !a.quiet {
					fmt.Println("note: without clang, function signatures of packages without tables are not compared")
				}
			}
			clang = c
		}
		if noClang {
			os.RemoveAll(ext.dir)
			continue
		}
		if !a.quiet {
			fmt.Printf("Comparing the function signatures of %s (its headers changed)...\n", p.Name)
		}
		skip := make(map[string]bool)
		for _, k := range old.SigSkip {
			skip[k] = true
		}
		if old.Sigs == nil || old.SigKind != "headers" || old.SigDigest != oldDigest {
			var libs []libInfo
			var class elf.Class
			var machine elf.Machine
			for _, f := range old.Files {
				if f.Soname == "" {
					continue
				}
				so, c, m, ex := libExports(filepath.Join(a.root, f.Path))
				if so == "" || class != 0 && (c != class || m != machine) {
					continue
				}
				class, machine = c, m
				libs = append(libs, libInfo{so, ex})
			}
			oldT, res, err := a.makeHeaderTable(&abi.HeaderJob{Dir: a.root, Sysroot: a.root, Headers: hdrs, PCFiles: pcs,
				Class: class, Machine: machine, Clang: clang, Tmp: tmp, Skip: skip}, libs)
			if err != nil || oldT == nil {
				if err != nil && !a.quiet {
					fmt.Printf("note: %s: %v\n", p.Name, err)
				}
				os.RemoveAll(ext.dir)
				continue
			}
			old.SetSigs(oldT)
			old.SigDigest = oldDigest
			old.SigSkip = res.Skip
			skip = make(map[string]bool)
			for _, k := range res.Skip {
				skip[k] = true
			}
		}
		newT, res, err := a.makeHeaderTable(&abi.HeaderJob{Dir: ext.dir, Sysroot: a.root, Class: ext.class, Machine: ext.machine,
			Clang: clang, Tmp: tmp, Skip: skip}, ext.libs)
		os.RemoveAll(ext.dir)
		if err != nil || newT == nil {
			if err != nil && !a.quiet {
				fmt.Printf("note: %s: %v\n", p.Name, err)
			}
			continue
		}
		p.SetSigs(newT)
		p.SigDigest = ext.digest
		p.SigSkip = res.Skip
	}
}

func hasUsers(db *depdb.DB, sonames map[string]bool, added []*depdb.Package) bool {
	changing := make(map[string]bool)
	for _, p := range added {
		changing[p.Name] = true
	}
	for _, p := range db.Packages() {
		if changing[p.Name] {
			continue
		}
		for _, f := range p.Files {
			for _, n := range f.Needed {
				if sonames[n] {
					return true
				}
			}
		}
	}
	return false
}

type headerFiles struct {
	dir     string
	digest  string
	libs    []libInfo
	class   elf.Class
	machine elf.Machine
}

func extractForHeaders(p *depdb.Package, pf *alpm.PkgFile, tmp string) (*headerFiles, error) {
	if pf == nil {
		return nil, nil
	}
	libPaths := make(map[string]bool)
	for _, f := range p.Files {
		if f.Soname != "" {
			libPaths[strings.TrimPrefix(f.Path, "/")] = true
		}
	}
	dir, err := os.MkdirTemp(tmp, "headers-pkg-")
	if err != nil {
		return nil, err
	}
	contents := make(map[string][]byte)
	var libs []string
	err = pf.Walk(func(h *tar.Header, r io.Reader) error {
		name := strings.TrimPrefix(h.Name, "./")
		if h.Typeflag != tar.TypeReg {
			return nil
		}
		isText := strings.HasPrefix(name, "usr/include/") && strings.HasSuffix(name, ".h") ||
			strings.HasSuffix(name, ".pc") && strings.Contains(name, "/pkgconfig/")
		if !isText && !libPaths[name] {
			return nil
		}
		dest := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		if isText {
			b, err := io.ReadAll(r)
			if err != nil {
				return err
			}
			contents[name] = b
			return os.WriteFile(dest, b, 0o644)
		}
		f, err := os.Create(dest)
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, r); err != nil {
			f.Close()
			return err
		}
		libs = append(libs, dest)
		return f.Close()
	}, false)
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	out := &headerFiles{dir: dir, digest: abi.HeaderDigest(contents)}
	for _, l := range libs {
		so, c, m, ex := libExports(l)
		if so == "" || out.class != 0 && (c != out.class || m != out.machine) {
			continue
		}
		out.class, out.machine = c, m
		out.libs = append(out.libs, libInfo{so, ex})
	}
	return out, nil
}
