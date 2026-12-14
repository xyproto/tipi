package alpm

import "strings"

type Op int

const (
	Any Op = iota
	EQ
	GE
	LE
	GT
	LT
)

type Dep struct {
	Name    string
	Op      Op
	Version string
	Desc    string
}

func ParseDep(s string) Dep {
	var d Dep
	if name, desc, ok := strings.Cut(s, ": "); ok {
		s, d.Desc = name, desc
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '<', '>', '=':
			d.Name = s[:i]
			rest := s[i:]
			switch {
			case strings.HasPrefix(rest, ">="):
				d.Op, d.Version = GE, rest[2:]
			case strings.HasPrefix(rest, "<="):
				d.Op, d.Version = LE, rest[2:]
			case strings.HasPrefix(rest, "="):
				d.Op, d.Version = EQ, rest[1:]
			case strings.HasPrefix(rest, ">"):
				d.Op, d.Version = GT, rest[1:]
			default:
				d.Op, d.Version = LT, rest[1:]
			}
			return d
		}
	}
	d.Name = s
	return d
}

func (d Dep) String() string {
	ops := [...]string{"", "=", ">=", "<=", ">", "<"}
	return d.Name + ops[d.Op] + d.Version
}

func (d Dep) versionOK(v string) bool {
	if d.Op == Any {
		return true
	}
	c := Vercmp(v, d.Version)
	switch d.Op {
	case EQ:
		return c == 0
	case GE:
		return c >= 0
	case LE:
		return c <= 0
	case GT:
		return c > 0
	default:
		return c < 0
	}
}

func (d Dep) SatisfiedBy(p *Package) bool {
	if p.Name == d.Name && d.versionOK(p.Version) {
		return true
	}
	for _, prov := range p.Provides {
		pd := ParseDep(prov)
		if pd.Name != d.Name {
			continue
		}
		if d.Op == Any {
			return true
		}
		if pd.Op == EQ && d.versionOK(pd.Version) {
			return true
		}
	}
	return false
}
