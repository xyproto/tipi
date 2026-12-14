package abi

import (
	"bufio"
	"debug/dwarf"
	"debug/elf"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
)

var ErrNoDWARF = errors.New("no DWARF type information")

var sigDebug = os.Getenv("TIPI_ABI_DEBUG") != ""

type Sigs map[uint64]uint64

type SigTable struct {
	Kind  string
	Libs  map[string][]SigEntry
	Order []string
}

type SigEntry struct {
	Name string
	Hash uint64
}

func (t *SigTable) Keys(soname string) Sigs {
	out := make(Sigs)
	for _, e := range t.Libs[soname] {
		name, ver, _ := strings.Cut(e.Name, "@")
		out[Key(name, "")] = e.Hash
		if ver != "" {
			out[Key(name, ver)] = e.Hash
		}
	}
	return out
}

func (t *SigTable) Write(w io.Writer) error {
	bw := bufio.NewWriter(w)
	kind := t.Kind
	if kind == "" {
		kind = "debug"
	}
	fmt.Fprintf(bw, "tipi-abi 1 %s\n", kind)
	for _, lib := range t.Order {
		fmt.Fprintf(bw, "@ %s\n", lib)
		for _, e := range t.Libs[lib] {
			fmt.Fprintf(bw, "%s %016x\n", e.Name, e.Hash)
		}
	}
	return bw.Flush()
}

func ReadSigTable(r io.Reader) (*SigTable, error) {
	t := &SigTable{Libs: make(map[string][]SigEntry)}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	lib := ""
	first := true
	for sc.Scan() {
		line := sc.Text()
		if first {
			kind, ok := strings.CutPrefix(line, "tipi-abi 1")
			if !ok {
				return nil, fmt.Errorf("not a tipi ABI table")
			}
			t.Kind = strings.TrimSpace(kind)
			if t.Kind == "" {
				t.Kind = "debug"
			}
			first = false
			continue
		}
		if s, ok := strings.CutPrefix(line, "@ "); ok {
			lib = s
			t.Order = append(t.Order, lib)
			continue
		}
		name, hex, ok := strings.Cut(line, " ")
		if !ok || lib == "" {
			return nil, fmt.Errorf("bad ABI table line %q", line)
		}
		h, err := strconv.ParseUint(hex, 16, 64)
		if err != nil {
			return nil, err
		}
		t.Libs[lib] = append(t.Libs[lib], SigEntry{name, h})
	}
	return t, sc.Err()
}

type SigOptions struct {
	Headers map[string]bool
}

func (o *SigOptions) public(file string) bool {
	if file == "" {
		return false
	}
	if strings.HasPrefix(file, "/usr/include/") || strings.Contains(file, "/usr/include/") {
		return true
	}
	for p := file; ; {
		if o.Headers[p] {
			return true
		}
		i := strings.IndexByte(p, '/')
		if i < 0 {
			return false
		}
		p = p[i+1:]
	}
}

func Signatures(file, debugFile string, opt *SigOptions) (string, []SigEntry, error) {
	ef, err := elf.Open(file)
	if err != nil {
		return "", nil, err
	}
	defer ef.Close()
	sonames, _ := ef.DynString(elf.DT_SONAME)
	if len(sonames) == 0 {
		return "", nil, nil
	}
	syms, err := ef.DynamicSymbols()
	if err != nil {
		return sonames[0], nil, nil
	}
	want := make(map[string]string)
	byAddr := make(map[uint64][]string)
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
		case elf.STT_FUNC, elf.STT_OBJECT:
		default:
			continue
		}
		if v := elf.ST_VISIBILITY(s.Other); v != elf.STV_DEFAULT && v != elf.STV_PROTECTED {
			continue
		}
		if s.HasVersion && s.VersionIndex.IsHidden() && s.VersionIndex.Index() != 2 {
			continue
		}
		want[s.Name] = s.Version
		if s.Value != 0 {
			byAddr[s.Value] = append(byAddr[s.Value], s.Name)
		}
	}
	df := ef
	if debugFile != "" {
		if df, err = elf.Open(debugFile); err != nil {
			return sonames[0], nil, err
		}
		defer df.Close()
	}
	if df.Section(".debug_info") == nil {
		return sonames[0], nil, ErrNoDWARF
	}
	d, err := df.DWARF()
	if err != nil {
		return sonames[0], nil, err
	}
	h := &hasher{d: d, opt: opt, byAddr: byAddr, public: make(map[string]bool), memo: make(map[dwarf.Type]string), busy: make(map[dwarf.Type]bool)}
	found, err := h.collect(want)
	if err != nil {
		return sonames[0], nil, err
	}
	var out []SigEntry
	for name, sig := range found {
		key := name
		if v := want[name]; v != "" {
			key = name + "@" + v
		}
		text := h.signature(sig)
		if sigDebug {
			fmt.Fprintf(os.Stderr, "%s %s\n", key, text)
		}
		out = append(out, SigEntry{key, sigHash(text)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return sonames[0], out, nil
}

type sigInfo struct {
	variable bool
	ret      dwarf.Offset
	hasRet   bool
	params   []dwarf.Offset
	variadic bool
}

type hasher struct {
	byAddr map[uint64][]string
	d      *dwarf.Data
	opt    *SigOptions
	public map[string]bool
	memo   map[dwarf.Type]string
	busy   map[dwarf.Type]bool
}

func entryName(e *dwarf.Entry) string {
	if n, ok := e.Val(dwarf.AttrLinkageName).(string); ok {
		return n
	}
	if n, ok := e.Val(dwarf.Attr(0x2007)).(string); ok {
		return n
	}
	n, _ := e.Val(dwarf.AttrName).(string)
	return n
}

func (h *hasher) origin(e *dwarf.Entry) *dwarf.Entry {
	for i := 0; i < 4; i++ {
		off, ok := e.Val(dwarf.AttrSpecification).(dwarf.Offset)
		if !ok {
			off, ok = e.Val(dwarf.AttrAbstractOrigin).(dwarf.Offset)
		}
		if !ok {
			return e
		}
		r := h.d.Reader()
		r.Seek(off)
		o, err := r.Next()
		if err != nil || o == nil {
			return e
		}
		e = o
	}
	return e
}

func (h *hasher) collect(want map[string]string) (map[string]*sigInfo, error) {
	found := make(map[string]*sigInfo)
	r := h.d.Reader()
	var files []*dwarf.LineFile
	for {
		e, err := r.Next()
		if err != nil {
			return nil, err
		}
		if e == nil {
			break
		}
		switch e.Tag {
		case dwarf.TagCompileUnit, dwarf.TagPartialUnit:
			if lang, ok := e.Val(dwarf.AttrLanguage).(int64); ok && lang == 0x8001 {
				r.SkipChildren()
				continue
			}
			files = nil
			if lr, err := h.d.LineReader(e); err == nil && lr != nil {
				files = lr.Files()
			}
		case dwarf.TagStructType, dwarf.TagUnionType, dwarf.TagClassType:
			if decl, _ := e.Val(dwarf.AttrDeclaration).(bool); decl {
				break
			}
			name, _ := e.Val(dwarf.AttrName).(string)
			if name == "" || h.public[name] {
				break
			}
			if idx, ok := e.Val(dwarf.AttrDeclFile).(int64); ok && idx >= 0 && int(idx) < len(files) && files[idx] != nil {
				if h.opt.public(path.Clean(files[idx].Name)) {
					h.public[name] = true
				}
			}
		case dwarf.TagSubprogram, dwarf.TagVariable:
			if decl, _ := e.Val(dwarf.AttrDeclaration).(bool); decl {
				break
			}
			o := h.origin(e)
			names := h.namesOf(e, o, want, found)
			if len(names) == 0 {
				break
			}
			if e.Tag == dwarf.TagVariable {
				off, ok := o.Val(dwarf.AttrType).(dwarf.Offset)
				if !ok {
					off, ok = e.Val(dwarf.AttrType).(dwarf.Offset)
				}
				if ok {
					for _, n := range names {
						found[n] = &sigInfo{variable: true, ret: off, hasRet: true}
					}
				}
				break
			}
			s := &sigInfo{}
			if off, ok := o.Val(dwarf.AttrType).(dwarf.Offset); ok {
				s.ret, s.hasRet = off, true
			} else if off, ok := e.Val(dwarf.AttrType).(dwarf.Offset); ok {
				s.ret, s.hasRet = off, true
			}
			if o != e && o.Children {
				or := h.d.Reader()
				or.Seek(o.Offset)
				if _, err := or.Next(); err == nil {
					if err := h.params(or, s); err != nil {
						return nil, err
					}
				}
				if e.Children {
					r.SkipChildren()
				}
			} else if e.Children {
				if err := h.params(r, s); err != nil {
					return nil, err
				}
			}
			for _, n := range names {
				found[n] = s
			}
			continue
		}
		if e.Tag == dwarf.TagSubprogram && e.Children {
			r.SkipChildren()
		}
	}
	return found, nil
}

func varAddr(e *dwarf.Entry) (uint64, bool) {
	loc, ok := e.Val(dwarf.AttrLocation).([]byte)
	if !ok || len(loc) < 2 || loc[0] != 0x03 {
		return 0, false
	}
	var a uint64
	n := len(loc) - 1
	if n > 8 {
		n = 8
	}
	for i := n; i >= 1; i-- {
		a = a<<8 | uint64(loc[i])
	}
	return a, true
}

func (h *hasher) namesOf(e, o *dwarf.Entry, want map[string]string, found map[string]*sigInfo) []string {
	var addr uint64
	var ok bool
	if e.Tag == dwarf.TagVariable {
		addr, ok = varAddr(e)
	} else {
		addr, ok = e.Val(dwarf.AttrLowpc).(uint64)
	}
	var out []string
	if ok {
		for _, n := range h.byAddr[addr] {
			if found[n] == nil {
				out = append(out, n)
			}
		}
		if len(out) > 0 {
			return out
		}
		if len(h.byAddr[addr]) > 0 {
			return nil
		}
	}
	if e.Tag == dwarf.TagSubprogram {
		if inl, ok := e.Val(dwarf.AttrInline).(int64); ok && (inl == 1 || inl == 3) {
			return nil
		}
	}
	name := entryName(o)
	if _, w := want[name]; w && found[name] == nil {
		return []string{name}
	}
	return nil
}

func (h *hasher) params(r *dwarf.Reader, s *sigInfo) error {
	for {
		c, err := r.Next()
		if err != nil {
			return err
		}
		if c == nil || c.Tag == 0 {
			return nil
		}
		switch c.Tag {
		case dwarf.TagFormalParameter:
			if art, _ := c.Val(dwarf.AttrArtificial).(bool); art && len(s.params) > 0 {
				break
			}
			o := h.origin(c)
			off, ok := o.Val(dwarf.AttrType).(dwarf.Offset)
			if !ok {
				off, ok = c.Val(dwarf.AttrType).(dwarf.Offset)
			}
			if ok {
				s.params = append(s.params, off)
			}
		case dwarf.TagUnspecifiedParameters:
			s.variadic = true
		}
		if c.Children {
			r.SkipChildren()
		}
	}
}

func (h *hasher) signature(s *sigInfo) string {
	if s.variable {
		return "var " + h.typeAt(s.ret, true)
	}
	params := make([]string, len(s.params))
	for i, p := range s.params {
		params[i] = h.typeAt(p, true)
	}
	ret := "v"
	if s.hasRet {
		ret = h.typeAt(s.ret, true)
	}
	return fnSig(params, s.variadic, ret)
}

func fnSig(params []string, variadic bool, ret string) string {
	var b strings.Builder
	b.WriteString("fn(")
	b.WriteString(strings.Join(params, ","))
	if variadic {
		b.WriteString(",...")
	}
	b.WriteString(")")
	b.WriteString(ret)
	return b.String()
}

func sigHash(sig string) uint64 {
	f := fnv.New64a()
	f.Write([]byte(sig))
	return f.Sum64()
}

func (h *hasher) typeAt(off dwarf.Offset, byValue bool) string {
	t, err := h.d.Type(off)
	if err != nil {
		return "?"
	}
	return h.canon(t, byValue)
}

func strip(t dwarf.Type) dwarf.Type {
	for {
		switch x := t.(type) {
		case *dwarf.QualType:
			t = x.Type
		case *dwarf.TypedefType:
			t = x.Type
		default:
			return t
		}
	}
}

func (h *hasher) canon(t dwarf.Type, byValue bool) string {
	t = strip(t)
	if t == nil {
		return "v"
	}
	switch x := t.(type) {
	case *dwarf.PtrType:
		p := strip(x.Type)
		switch pt := p.(type) {
		case nil, *dwarf.VoidType, *dwarf.UnspecifiedType:
			return "*o"
		case *dwarf.StructType:
			if pt.Incomplete || !h.public[pt.StructName] || pt.Kind == "union" {
				return "*o"
			}
		}
		return "*" + h.canon(p, false)
	case *dwarf.StructType:
		if st := x; st.Incomplete {
			return st.Kind[:1] + ":" + st.StructName
		}
		if s, ok := h.memo[t]; ok {
			return s
		}
		if h.busy[t] {
			return x.Kind[:1] + ":" + x.StructName
		}
		if x.Kind == "union" {
			return fmt.Sprintf("u%d", x.ByteSize)
		}
		h.busy[t] = true
		var b strings.Builder
		fmt.Fprintf(&b, "%s%d{", x.Kind[:1], x.ByteSize)
		for _, f := range x.Field {
			if f.BitSize != 0 {
				continue
			}
			fmt.Fprintf(&b, "%d", f.ByteOffset)
			b.WriteByte('=')
			b.WriteString(h.canon(f.Type, true))
			b.WriteByte(';')
		}
		b.WriteByte('}')
		delete(h.busy, t)
		s := b.String()
		h.memo[t] = s
		return s
	case *dwarf.ArrayType:
		return fmt.Sprintf("[%d]%s", x.Count, h.canon(x.Type, true))
	case *dwarf.FuncType:
		var b strings.Builder
		b.WriteString("f(")
		for i, p := range x.ParamType {
			if i > 0 {
				b.WriteByte(',')
			}
			if _, ok := p.(*dwarf.DotDotDotType); ok {
				b.WriteString("...")
				continue
			}
			b.WriteString(h.canon(p, true))
		}
		b.WriteByte(')')
		b.WriteString(h.canon(x.ReturnType, true))
		return b.String()
	case *dwarf.EnumType:
		return fmt.Sprintf("n%d", x.ByteSize)
	case *dwarf.VoidType:
		return "v"
	case *dwarf.DotDotDotType:
		return "..."
	case *dwarf.IntType, *dwarf.CharType, *dwarf.UintType, *dwarf.UcharType, *dwarf.AddrType, *dwarf.BoolType:
		return fmt.Sprintf("n%d", t.Size())
	case *dwarf.FloatType:
		return fmt.Sprintf("f%d", t.Size())
	case *dwarf.ComplexType:
		return fmt.Sprintf("c%d", t.Size())
	case *dwarf.UnspecifiedType:
		return "n:" + x.Name
	}
	return fmt.Sprintf("%T%d", t, t.Size())
}

func HeaderSet(root string) map[string]bool {
	out := make(map[string]bool)
	base := root + "/usr/include"
	walkFiles(base, func(rel string) {
		out["usr/include/"+rel] = true
		for p := rel; ; {
			out[p] = true
			i := strings.IndexByte(p, '/')
			if i < 0 {
				break
			}
			p = p[i+1:]
		}
	})
	return out
}

func walkFiles(base string, fn func(rel string)) {
	var walk func(dir, rel string)
	walk = func(dir, rel string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			r := e.Name()
			if rel != "" {
				r = rel + "/" + e.Name()
			}
			if e.IsDir() {
				walk(dir+"/"+e.Name(), r)
			} else {
				fn(r)
			}
		}
	}
	walk(base, "")
}
