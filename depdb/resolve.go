package depdb

import (
	"path"
	"strings"

	"github.com/xyproto/tipi/abi"
)

type Lib struct {
	Soname   string
	File     *abi.File
	NeededBy string
}

type MissingLib struct {
	Soname   string
	NeededBy string
}

type Resolution struct {
	File          *abi.File
	Program       bool
	Libs          []Lib
	MissingLibs   []MissingLib
	MissingInterp bool
	Deferred      []MissingLib
	Missing       []abi.Import
	Unbound       []abi.Import
	SymbolsFrom   map[string]int
	InterpFile    *abi.File
}

func (r *Resolution) OK() bool {
	return len(r.MissingLibs) == 0 && len(r.Missing) == 0 && !r.MissingInterp
}

func IsProgram(f *abi.File) bool {
	return f.Interp != "" && f.Soname == ""
}

func expand(dir, origin string) string {
	dir = strings.ReplaceAll(dir, "${ORIGIN}", origin)
	dir = strings.ReplaceAll(dir, "$ORIGIN", origin)
	return dir
}

func (db *DB) searchDirs(nested string, needer, exe *abi.File) []string {
	var dirs []string
	origin := path.Dir(local(nested, needer.Path))
	if len(needer.Runpath) == 0 {
		for _, d := range needer.Rpath {
			dirs = append(dirs, expand(d, origin))
		}
		if exe != nil && exe != needer && len(exe.Runpath) == 0 {
			for _, d := range exe.Rpath {
				dirs = append(dirs, expand(d, path.Dir(local(nested, exe.Path))))
			}
		}
	}
	for _, d := range needer.Runpath {
		dirs = append(dirs, expand(d, origin))
	}
	return append(dirs, db.systemDirsIn(nested)...)
}

func local(nested, p string) string {
	if nested == "" {
		return p
	}
	return "/" + strings.TrimPrefix(strings.TrimPrefix(p, nested), "/")
}

func (db *DB) lookup(nested, soname string, needer, exe *abi.File, exclude func(*abi.File) bool) *abi.File {
	if strings.Contains(soname, "/") {
		f := db.fileIn(nested, soname)
		if f != nil && f.SameArch(needer) && (exclude == nil || !exclude(f)) {
			return f
		}
		return nil
	}
	for _, d := range db.searchDirs(nested, needer, exe) {
		if d == "" {
			continue
		}
		f := db.fileIn(nested, path.Join(d, soname))
		if f == nil || !f.SameArch(needer) {
			continue
		}
		if exclude != nil && exclude(f) {
			continue
		}
		return f
	}
	return nil
}

func (db *DB) Resolve(f *abi.File, exclude func(*abi.File) bool) *Resolution {
	r := &Resolution{File: f, Program: IsProgram(f), SymbolsFrom: make(map[string]int)}
	nested := db.nestedRootFor(f)
	scope := []*abi.File{f}
	bySoname := make(map[string]*abi.File)
	loaded := map[string]bool{f.Path: true}
	if f.Soname != "" {
		bySoname[f.Soname] = f
	}
	exe := f
	if !r.Program {
		exe = nil
	}
	type need struct {
		soname string
		by     *abi.File
	}
	queue := make([]need, 0, len(f.Needed))
	for _, n := range f.Needed {
		queue = append(queue, need{n, f})
	}
	missingSeen := make(map[string]bool)
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		if bySoname[n.soname] != nil {
			continue
		}
		lib := db.lookup(nested, n.soname, n.by, exe, exclude)
		if lib == nil {
			if pl := db.packageLib(n.by, n.soname); pl != nil && (exclude == nil || !exclude(pl)) {
				lib = pl
				r.Deferred = append(r.Deferred, MissingLib{n.soname, n.by.Path})
			}
		}
		if lib == nil {
			if !missingSeen[n.soname] {
				missingSeen[n.soname] = true
				r.MissingLibs = append(r.MissingLibs, MissingLib{n.soname, n.by.Path})
			}
			continue
		}
		bySoname[n.soname] = lib
		if lib.Soname != "" {
			bySoname[lib.Soname] = lib
		}
		if loaded[lib.Path] {
			continue
		}
		loaded[lib.Path] = true
		scope = append(scope, lib)
		r.Libs = append(r.Libs, Lib{n.soname, lib, n.by.Path})
		for _, nn := range lib.Needed {
			queue = append(queue, need{nn, lib})
		}
	}
	if f.Interp != "" {
		in := db.fileIn(nested, f.Interp)
		if in == nil || (exclude != nil && exclude(in)) {
			r.MissingInterp = true
		} else {
			r.InterpFile = in
			if !loaded[in.Path] {
				scope = append(scope, in)
			}
		}
	}
	for _, imp := range f.Imports {
		if imp.Library != "" {
			if lib := scopeExporter(scope, imp.Hash); lib != nil {
				if lib != f {
					r.SymbolsFrom[lib.Path]++
				}
				continue
			}
			if lib := bySoname[imp.Library]; lib != nil && !lib.Versioned {
				r.SymbolsFrom[lib.Path]++
				continue
			}
			if !imp.Weak && !missingSeen[imp.Library] {
				r.Missing = append(r.Missing, imp)
			}
			continue
		}
		found := false
		for _, s := range scope {
			if s.Exports64(imp.Hash) {
				if s != f {
					r.SymbolsFrom[s.Path]++
				}
				found = true
				break
			}
		}
		if found || imp.Weak {
			continue
		}
		if r.Program {
			r.Missing = append(r.Missing, imp)
		} else {
			r.Unbound = append(r.Unbound, imp)
		}
	}
	return r
}

func scopeExporter(scope []*abi.File, hash uint64) *abi.File {
	for _, s := range scope {
		if s.Exports64(hash) {
			return s
		}
	}
	return nil
}
