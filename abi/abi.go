package abi

import (
	"debug/elf"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"slices"
	"strings"
)

var ErrNotELF = errors.New("not an ELF file")

type Import struct {
	Hash    uint64
	Library string
	Weak    bool
}

type File struct {
	Path      string
	Class     elf.Class
	Machine   elf.Machine
	Type      elf.Type
	Soname    string
	Interp    string
	Runpath   []string
	Rpath     []string
	Needed    []string
	Versioned bool
	Exports   []uint64
	Imports   []Import
}

func Key(name, version string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(name))
	if version != "" {
		h.Write([]byte{'@'})
		h.Write([]byte(version))
	}
	return h.Sum64()
}

func (f *File) Exports64(key uint64) bool {
	_, found := slices.BinarySearch(f.Exports, key)
	return found
}

func (f *File) SameArch(o *File) bool {
	return f.Class == o.Class && f.Machine == o.Machine
}

func IsELF(path string) bool {
	fh, err := os.Open(path)
	if err != nil {
		return false
	}
	defer fh.Close()
	var magic [4]byte
	if _, err := io.ReadFull(fh, magic[:]); err != nil {
		return false
	}
	return string(magic[:]) == elf.ELFMAG
}

func Scan(path string) (*File, error) {
	f, _, err := scan(path, false)
	return f, err
}

func ScanNames(path string) (*File, map[uint64]string, error) {
	return scan(path, true)
}

func exported(s dynSymbol) bool {
	if s.name == "" || s.shndx == uint16(elf.SHN_UNDEF) {
		return false
	}
	switch elf.ST_BIND(s.info) {
	case elf.STB_GLOBAL, elf.STB_WEAK, elf.STB_LOOS:
	default:
		return false
	}
	switch elf.ST_VISIBILITY(s.other) {
	case elf.STV_DEFAULT, elf.STV_PROTECTED:
		return true
	}
	return false
}

func imported(s dynSymbol) (bool, bool) {
	if s.name == "" || s.shndx != uint16(elf.SHN_UNDEF) {
		return false, false
	}
	switch elf.ST_BIND(s.info) {
	case elf.STB_GLOBAL:
		return true, false
	case elf.STB_WEAK:
		return true, true
	}
	return false, false
}

func scan(path string, names bool) (*File, map[uint64]string, error) {
	if !IsELF(path) {
		return nil, nil, ErrNotELF
	}
	fh, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer fh.Close()
	ef, err := elf.NewFile(fh)
	if err != nil {
		return nil, nil, err
	}
	out := &File{Path: path, Class: ef.Class, Machine: ef.Machine, Type: ef.Type}
	var nameMap map[uint64]string
	if names {
		nameMap = make(map[uint64]string)
	}
	for _, p := range ef.Progs {
		if p.Type != elf.PT_INTERP {
			continue
		}
		b := make([]byte, p.Filesz)
		if _, err := fh.ReadAt(b, int64(p.Off)); err == nil {
			out.Interp = strings.TrimRight(string(b), "\x00")
		}
	}
	info, err := readDynamic(ef, fh)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	if info == nil {
		return out, nameMap, nil
	}
	out.Soname = info.soname
	out.Needed = info.needed
	for _, r := range info.runpath {
		out.Runpath = append(out.Runpath, strings.Split(r, ":")...)
	}
	for _, r := range info.rpath {
		out.Rpath = append(out.Rpath, strings.Split(r, ":")...)
	}
	out.Versioned = info.versioned
	seen := make(map[Import]bool)
	for _, s := range info.symbols {
		if exported(s) {
			if s.hasVer && s.version != "" {
				k := Key(s.name, s.version)
				out.Exports = append(out.Exports, k)
				if nameMap != nil {
					nameMap[k] = s.name + "@" + s.version
				}
				if s.hidden {
					continue
				}
			}
			k := Key(s.name, "")
			out.Exports = append(out.Exports, k)
			if nameMap != nil {
				nameMap[k] = s.name
			}
			continue
		}
		ok, weak := imported(s)
		if !ok {
			continue
		}
		imp := Import{Weak: weak}
		if s.hasVer && s.version != "" && s.library != "" {
			imp.Hash = Key(s.name, s.version)
			imp.Library = s.library
			if nameMap != nil {
				nameMap[imp.Hash] = s.name + "@" + s.version
			}
		} else {
			imp.Hash = Key(s.name, "")
			if nameMap != nil {
				nameMap[imp.Hash] = s.name
			}
		}
		if !seen[imp] {
			seen[imp] = true
			out.Imports = append(out.Imports, imp)
		}
	}
	slices.Sort(out.Exports)
	out.Exports = slices.Compact(out.Exports)
	slices.SortFunc(out.Imports, func(a, b Import) int {
		switch {
		case a.Hash < b.Hash:
			return -1
		case a.Hash > b.Hash:
			return 1
		}
		return strings.Compare(a.Library, b.Library)
	})
	return out, nameMap, nil
}
