package abi

import (
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

type dynSymbol struct {
	nameOff uint32
	name    string
	info    byte
	other   byte
	shndx   uint16
	version string
	library string
	hidden  bool
	hasVer  bool
}

type dynInfo struct {
	needed    []string
	soname    string
	rpath     []string
	runpath   []string
	versioned bool
	symbols   []dynSymbol
}

type segReader struct {
	r     io.ReaderAt
	order binary.ByteOrder
	is64  bool
	loads []*elf.Prog
}

func (s *segReader) off(vaddr uint64) (int64, error) {
	for _, p := range s.loads {
		if vaddr >= p.Vaddr && vaddr < p.Vaddr+p.Filesz {
			return int64(p.Off + (vaddr - p.Vaddr)), nil
		}
	}
	return 0, fmt.Errorf("address %#x is in no loaded segment", vaddr)
}

func (s *segReader) read(vaddr uint64, n int) ([]byte, error) {
	if n < 0 || n > 1<<30 {
		return nil, fmt.Errorf("bad size %d", n)
	}
	o, err := s.off(vaddr)
	if err != nil {
		return nil, err
	}
	b := make([]byte, n)
	if _, err := s.r.ReadAt(b, o); err != nil {
		return nil, err
	}
	return b, nil
}

func (s *segReader) u32(vaddr uint64) (uint32, error) {
	b, err := s.read(vaddr, 4)
	if err != nil {
		return 0, err
	}
	return s.order.Uint32(b), nil
}

func plausible(syms []dynSymbol, strsz int) []dynSymbol {
	for i, d := range syms {
		if i == 0 {
			continue
		}
		if d.nameOff == 0 || d.nameOff >= uint32(strsz) || elf.ST_TYPE(d.info) > elf.STT_TLS && elf.ST_TYPE(d.info) != elf.STT_GNU_IFUNC {
			return syms[:i]
		}
	}
	return syms
}

func cstring(tab []byte, off uint64) string {
	if off >= uint64(len(tab)) {
		return ""
	}
	end := off
	for end < uint64(len(tab)) && tab[end] != 0 {
		end++
	}
	return string(tab[off:end])
}

func readDynamic(ef *elf.File, r io.ReaderAt) (*dynInfo, error) {
	s := &segReader{r: r, order: ef.ByteOrder, is64: ef.Class == elf.ELFCLASS64}
	var dyn *elf.Prog
	for _, p := range ef.Progs {
		switch p.Type {
		case elf.PT_LOAD:
			s.loads = append(s.loads, p)
		case elf.PT_DYNAMIC:
			dyn = p
		}
	}
	if dyn == nil {
		return nil, nil
	}
	raw := make([]byte, dyn.Filesz)
	if _, err := r.ReadAt(raw, int64(dyn.Off)); err != nil {
		return nil, err
	}
	entSize := 8
	if s.is64 {
		entSize = 16
	}
	vals := make(map[elf.DynTag]uint64)
	var neededOff, rpathOff, runpathOff []uint64
	for i := 0; i+entSize <= len(raw); i += entSize {
		var tag elf.DynTag
		var val uint64
		if s.is64 {
			tag = elf.DynTag(s.order.Uint64(raw[i:]))
			val = s.order.Uint64(raw[i+8:])
		} else {
			tag = elf.DynTag(int32(s.order.Uint32(raw[i:])))
			val = uint64(s.order.Uint32(raw[i+4:]))
		}
		if tag == elf.DT_NULL {
			break
		}
		switch tag {
		case elf.DT_NEEDED:
			neededOff = append(neededOff, val)
		case elf.DT_RPATH:
			rpathOff = append(rpathOff, val)
		case elf.DT_RUNPATH:
			runpathOff = append(runpathOff, val)
		default:
			vals[tag] = val
		}
	}
	strtab, ok := vals[elf.DT_STRTAB]
	if !ok {
		return nil, nil
	}
	if _, err := s.off(strtab); err != nil {
		return nil, nil
	}
	strs, err := s.read(strtab, int(vals[elf.DT_STRSZ]))
	if err != nil {
		return nil, err
	}
	info := &dynInfo{}
	for _, o := range neededOff {
		info.needed = append(info.needed, cstring(strs, o))
	}
	if o, ok := vals[elf.DT_SONAME]; ok {
		info.soname = cstring(strs, o)
	}
	for _, o := range rpathOff {
		info.rpath = append(info.rpath, cstring(strs, o))
	}
	for _, o := range runpathOff {
		info.runpath = append(info.runpath, cstring(strs, o))
	}
	_, info.versioned = vals[elf.DT_VERDEF]
	symtab, ok := vals[elf.DT_SYMTAB]
	if !ok {
		return info, nil
	}
	count := 0
	exact := false
	if sec := ef.SectionByType(elf.SHT_DYNSYM); sec != nil && sec.Entsize > 0 {
		count, exact = int(sec.Size/sec.Entsize), true
	} else if h, ok := vals[elf.DT_HASH]; ok {
		n, err := s.u32(h + 4)
		if err != nil {
			return nil, err
		}
		count, exact = int(n), true
	} else {
		n, err := s.symbolCount(vals)
		if err != nil {
			return nil, err
		}
		count = max(n, s.symbolBound(vals, symtab))
	}
	syms, err := s.readSymbols(symtab, count, strs)
	if err != nil {
		return nil, err
	}
	if !exact {
		syms = plausible(syms, len(strs))
	}
	if err := s.applyVersions(vals, syms, strs); err != nil {
		return nil, err
	}
	info.symbols = syms
	return info, nil
}

func (s *segReader) symbolCount(vals map[elf.DynTag]uint64) (int, error) {
	if h, ok := vals[elf.DT_HASH]; ok {
		n, err := s.u32(h + 4)
		return int(n), err
	}
	g, ok := vals[elf.DT_GNU_HASH]
	if !ok {
		return 0, errors.New("no DT_HASH or DT_GNU_HASH")
	}
	hdr, err := s.read(g, 16)
	if err != nil {
		return 0, err
	}
	nbuckets := uint64(s.order.Uint32(hdr[0:]))
	symoffset := uint64(s.order.Uint32(hdr[4:]))
	bloomSize := uint64(s.order.Uint32(hdr[8:]))
	word := uint64(4)
	if s.is64 {
		word = 8
	}
	buckets := g + 16 + bloomSize*word
	chains := buckets + nbuckets*4
	last := uint64(0)
	bb, err := s.read(buckets, int(nbuckets*4))
	if err != nil {
		return 0, err
	}
	for i := uint64(0); i < nbuckets; i++ {
		if b := uint64(s.order.Uint32(bb[i*4:])); b > last {
			last = b
		}
	}
	if last < symoffset {
		return int(symoffset), nil
	}
	for {
		h, err := s.u32(chains + (last-symoffset)*4)
		if err != nil {
			return 0, err
		}
		if h&1 != 0 {
			return int(last + 1), nil
		}
		last++
	}
}

var addressTags = []elf.DynTag{
	elf.DT_STRTAB, elf.DT_HASH, elf.DT_GNU_HASH, elf.DT_VERSYM, elf.DT_VERNEED, elf.DT_VERDEF,
	elf.DT_RELA, elf.DT_REL, elf.DT_JMPREL, elf.DT_INIT_ARRAY, elf.DT_FINI_ARRAY, elf.DT_PREINIT_ARRAY,
	elf.DT_INIT, elf.DT_FINI, elf.DT_PLTGOT, elf.DynTag(36),
}

func (s *segReader) symbolBound(vals map[elf.DynTag]uint64, symtab uint64) int {
	size := uint64(16)
	if s.is64 {
		size = 24
	}
	end := uint64(0)
	for _, p := range s.loads {
		if symtab >= p.Vaddr && symtab < p.Vaddr+p.Filesz {
			end = p.Vaddr + p.Filesz
		}
	}
	for _, t := range addressTags {
		if v, ok := vals[t]; ok && v > symtab && v < end {
			end = v
		}
	}
	if end <= symtab {
		return 0
	}
	return int((end - symtab) / size)
}

func (s *segReader) readSymbols(symtab uint64, count int, strs []byte) ([]dynSymbol, error) {
	size := 16
	if s.is64 {
		size = 24
	}
	raw, err := s.read(symtab, count*size)
	if err != nil {
		return nil, err
	}
	syms := make([]dynSymbol, count)
	for i := 0; i < count; i++ {
		b := raw[i*size:]
		var d dynSymbol
		d.nameOff = s.order.Uint32(b[0:])
		if s.is64 {
			d.name = cstring(strs, uint64(s.order.Uint32(b[0:])))
			d.info, d.other = b[4], b[5]
			d.shndx = s.order.Uint16(b[6:])
		} else {
			d.name = cstring(strs, uint64(s.order.Uint32(b[0:])))
			d.info, d.other = b[12], b[13]
			d.shndx = s.order.Uint16(b[14:])
		}
		syms[i] = d
	}
	return syms, nil
}

type verName struct {
	name    string
	library string
}

func (s *segReader) applyVersions(vals map[elf.DynTag]uint64, syms []dynSymbol, strs []byte) error {
	versym, ok := vals[elf.DT_VERSYM]
	if !ok {
		return nil
	}
	names := make(map[uint16]verName)
	if vn, ok := vals[elf.DT_VERNEED]; ok {
		at := vn
		for i := uint64(0); i < vals[elf.DT_VERNEEDNUM]; i++ {
			h, err := s.read(at, 16)
			if err != nil {
				return err
			}
			cnt := s.order.Uint16(h[2:])
			file := cstring(strs, uint64(s.order.Uint32(h[4:])))
			aux := at + uint64(s.order.Uint32(h[8:]))
			for j := uint16(0); j < cnt; j++ {
				a, err := s.read(aux, 16)
				if err != nil {
					return err
				}
				other := s.order.Uint16(a[6:])
				names[other&0x7fff] = verName{cstring(strs, uint64(s.order.Uint32(a[8:]))), file}
				next := s.order.Uint32(a[12:])
				if next == 0 {
					break
				}
				aux += uint64(next)
			}
			next := s.order.Uint32(h[12:])
			if next == 0 {
				break
			}
			at += uint64(next)
		}
	}
	if vd, ok := vals[elf.DT_VERDEF]; ok {
		at := vd
		for i := uint64(0); i < vals[elf.DT_VERDEFNUM]; i++ {
			h, err := s.read(at, 20)
			if err != nil {
				return err
			}
			flags := s.order.Uint16(h[2:])
			ndx := s.order.Uint16(h[4:])
			aux := at + uint64(s.order.Uint32(h[12:]))
			a, err := s.read(aux, 8)
			if err != nil {
				return err
			}
			if flags&1 == 0 {
				names[ndx&0x7fff] = verName{cstring(strs, uint64(s.order.Uint32(a[0:]))), ""}
			}
			next := s.order.Uint32(h[16:])
			if next == 0 {
				break
			}
			at += uint64(next)
		}
	}
	raw, err := s.read(versym, len(syms)*2)
	if err != nil {
		return err
	}
	for i := range syms {
		v := s.order.Uint16(raw[i*2:])
		idx := v & 0x7fff
		syms[i].hidden = v&0x8000 != 0 && idx != 2
		if idx < 2 {
			continue
		}
		if n, ok := names[idx]; ok {
			syms[i].hasVer = true
			syms[i].version = n.name
			if syms[i].shndx == uint16(elf.SHN_UNDEF) {
				syms[i].library = n.library
			}
		}
	}
	return nil
}
