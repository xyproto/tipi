package depdb

import (
	"path"
	"slices"
	"sort"

	"github.com/xyproto/tipi/abi"
)

type Use struct {
	Consumer *abi.File
	Owner    string
	Lib      *abi.File
	Symbols  int
}

func (db *DB) allFiles() []*abi.File {
	out := make([]*abi.File, 0, len(db.byPath))
	for _, f := range db.byPath {
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func needsAny(f *abi.File, sonames map[string]bool) bool {
	for _, n := range f.Needed {
		if sonames[n] {
			return true
		}
	}
	return false
}

func (db *DB) Users(targets []*abi.File) []Use {
	want := make(map[string]*abi.File)
	sonames := make(map[string]bool)
	for _, t := range targets {
		want[t.Path] = t
		if t.Soname != "" {
			sonames[t.Soname] = true
		}
		sonames[t.Path[len(dirOf(t.Path)):]] = true
	}
	var uses []Use
	for _, f := range db.allFiles() {
		if want[f.Path] != nil || !needsAny(f, sonames) {
			continue
		}
		r := db.Resolve(f, nil)
		for _, l := range r.Libs {
			if t := want[l.File.Path]; t != nil && l.NeededBy == f.Path {
				uses = append(uses, Use{Consumer: f, Owner: db.owner[f.Path], Lib: t, Symbols: r.SymbolsFrom[t.Path]})
			}
		}
	}
	return uses
}

func dirOf(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			return p[:i+1]
		}
	}
	return ""
}

type Break struct {
	File     *abi.File
	Owner    string
	Result   *Resolution
	Optional bool
	Changed  []uint64
}

func (db *DB) Breaks(removed []string) []Break {
	gone := make(map[string]bool)
	for _, name := range removed {
		if p := db.packages[name]; p != nil {
			for _, f := range p.Files {
				gone[f.Path] = true
			}
		}
	}
	exclude := func(f *abi.File) bool { return gone[f.Path] }
	var out []Break
	reported := make(map[string]bool)
	for {
		sonames := make(map[string]bool)
		for _, f := range db.byPath {
			if gone[f.Path] && f.Soname != "" {
				sonames[f.Soname] = true
			}
		}
		added := false
		for _, f := range db.allFiles() {
			if gone[f.Path] || reported[f.Path] || !db.Runnable(f) {
				continue
			}
			if !needsAny(f, sonames) && !db.interpGone(f, gone) {
				continue
			}
			r := db.Resolve(f, exclude)
			if r.OK() {
				continue
			}
			reported[f.Path] = true
			out = append(out, Break{File: f, Owner: db.owner[f.Path], Result: r})
			if f.Soname != "" {
				gone[f.Path] = true
				added = true
			}
		}
		if !added {
			break
		}
	}
	return out
}

func (db *DB) Check(names []string) []Break {
	var files []*abi.File
	if len(names) == 0 {
		files = db.allFiles()
	} else {
		for _, n := range names {
			if p := db.packages[n]; p != nil {
				files = append(files, p.Files...)
			}
		}
	}
	var out []Break
	for _, f := range files {
		if !db.Runnable(f) {
			continue
		}
		r := db.Resolve(f, nil)
		if !r.OK() {
			out = append(out, Break{File: f, Owner: db.owner[f.Path], Result: r})
		}
	}
	slices.SortFunc(out, func(a, b Break) int {
		if a.Owner != b.Owner {
			if a.Owner < b.Owner {
				return -1
			}
			return 1
		}
		if a.File.Path < b.File.Path {
			return -1
		}
		if a.File.Path > b.File.Path {
			return 1
		}
		return 0
	})
	return out
}

func (db *DB) interpGone(f *abi.File, gone map[string]bool) bool {
	if f.Interp == "" {
		return false
	}
	in := db.FileAt(f.Interp)
	return in != nil && gone[in.Path]
}

func (db *DB) CheckChange(remove []string, add []*Package) []Break {
	after := db.Overlay(remove, add)
	affected := make(map[string]bool)
	for _, n := range remove {
		if p := db.packages[n]; p != nil {
			for _, f := range p.Files {
				if f.Soname != "" {
					affected[f.Soname] = true
				}
				affected[path.Base(f.Path)] = true
			}
		}
	}
	isNew := make(map[string]bool)
	var queue []*abi.File
	for _, p := range add {
		if old := db.packages[p.Name]; old != nil {
			for _, f := range old.Files {
				if f.Soname != "" {
					affected[f.Soname] = true
				}
				affected[path.Base(f.Path)] = true
			}
		}
		for _, f := range p.Files {
			isNew[f.Path] = true
			queue = append(queue, f)
			if f.Soname != "" {
				affected[f.Soname] = true
			}
		}
	}
	checked := make(map[string]bool)
	var out []Break
	for {
		for _, f := range after.allFiles() {
			if !checked[f.Path] && !isNew[f.Path] && (needsAny(f, affected) || db.interpAffected(f, remove, add)) {
				queue = append(queue, f)
			}
		}
		if len(queue) == 0 {
			break
		}
		var next []*abi.File
		for _, f := range queue {
			if checked[f.Path] || !after.Runnable(f) {
				continue
			}
			checked[f.Path] = true
			r := after.Resolve(f, nil)
			if r.OK() {
				continue
			}
			if old := db.FileAt(f.Path); old != nil && !db.Resolve(old, nil).OK() {
				continue
			}
			optional := isNew[f.Path] && onlyMissingLibs(r)
			out = append(out, Break{File: f, Owner: after.owner[f.Path], Result: r, Optional: optional})
			if optional {
				continue
			}
			if f.Soname != "" && !affected[f.Soname] {
				affected[f.Soname] = true
				next = append(next, nil)
			}
		}
		queue = nil
		if len(next) == 0 {
			break
		}
	}
	out = db.signatureChanges(after, add, isNew, out)
	sort.Slice(out, func(i, j int) bool { return out[i].File.Path < out[j].File.Path })
	return out
}

func (db *DB) signatureChanges(after *DB, add []*Package, isNew map[string]bool, out []Break) []Break {
	changed := make(map[string]map[uint64]bool)
	any := make(map[uint64]bool)
	for _, p := range add {
		old := db.packages[p.Name]
		if old == nil || old.Sigs == nil || p.Sigs == nil || old.SigKind != p.SigKind {
			continue
		}
		for lib, before := range old.Sigs {
			now := p.Sigs[lib]
			for k, h := range before {
				if nh, ok := now[k]; ok && nh != h {
					if changed[lib] == nil {
						changed[lib] = make(map[uint64]bool)
					}
					changed[lib][k] = true
					any[k] = true
				}
			}
		}
	}
	if len(changed) == 0 {
		return out
	}
	index := make(map[string]int)
	for i, b := range out {
		index[b.File.Path] = i
	}
	for _, f := range after.allFiles() {
		if isNew[f.Path] || !after.Runnable(f) {
			continue
		}
		hit := false
		for _, imp := range f.Imports {
			if any[imp.Hash] {
				hit = true
				break
			}
		}
		if !hit {
			continue
		}
		r := after.Resolve(f, nil)
		scope := []*abi.File{f}
		for _, l := range r.Libs {
			scope = append(scope, l.File)
		}
		if r.InterpFile != nil {
			scope = append(scope, r.InterpFile)
		}
		var keys []uint64
		for _, imp := range f.Imports {
			if !any[imp.Hash] {
				continue
			}
			lib := scopeExporter(scope, imp.Hash)
			if lib != nil && lib != f && changed[lib.Soname][imp.Hash] {
				keys = append(keys, imp.Hash)
			}
		}
		if len(keys) == 0 {
			continue
		}
		if i, ok := index[f.Path]; ok {
			out[i].Changed = keys
			continue
		}
		index[f.Path] = len(out)
		out = append(out, Break{File: f, Owner: after.owner[f.Path], Result: r, Changed: keys})
	}
	return out
}

func (db *DB) interpAffected(f *abi.File, remove []string, add []*Package) bool {
	if f.Interp == "" {
		return false
	}
	in := db.FileAt(f.Interp)
	if in == nil {
		return false
	}
	owner := db.owner[in.Path]
	for _, n := range remove {
		if n == owner {
			return true
		}
	}
	for _, p := range add {
		if p.Name == owner {
			return true
		}
	}
	return false
}

func onlyMissingLibs(r *Resolution) bool {
	if r.MissingInterp || len(r.MissingLibs) == 0 {
		return false
	}
	gone := make(map[string]bool)
	for _, m := range r.MissingLibs {
		gone[m.Soname] = true
	}
	for _, imp := range r.Missing {
		if imp.Library != "" && !gone[imp.Library] {
			return false
		}
	}
	return true
}
