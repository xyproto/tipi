package alpm

import (
	"archive/tar"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
)

type SyncDB struct {
	Name     string
	packages []*Package
	byName   map[string]*Package
	provides map[string][]*Package
}

func parseSyncDesc(data []byte) *Package {
	p := &Package{}
	var key string
	for line := range strings.SplitSeq(string(data), "\n") {
		if len(line) > 2 && line[0] == '%' && line[len(line)-1] == '%' {
			key = line[1 : len(line)-1]
			continue
		}
		if line == "" {
			continue
		}
		switch key {
		case "FILENAME":
			p.Filename = line
		case "NAME":
			p.Name = line
		case "BASE":
			p.Base = line
		case "VERSION":
			p.Version = line
		case "DESC":
			p.Desc = line
		case "CSIZE":
			p.CSize, _ = strconv.ParseInt(line, 10, 64)
		case "ISIZE":
			p.Size, _ = strconv.ParseInt(line, 10, 64)
		case "SHA256SUM":
			p.SHA256 = line
		case "URL":
			p.URL = line
		case "ARCH":
			p.Arch = line
		case "BUILDDATE":
			p.BuildDate = unixTime(line)
		case "PACKAGER":
			p.Packager = line
		case "LICENSE":
			p.Licenses = append(p.Licenses, line)
		case "GROUPS":
			p.Groups = append(p.Groups, line)
		case "DEPENDS":
			p.Depends = append(p.Depends, line)
		case "OPTDEPENDS":
			p.OptDepends = append(p.OptDepends, line)
		case "PROVIDES":
			p.Provides = append(p.Provides, line)
		case "CONFLICTS":
			p.Conflicts = append(p.Conflicts, line)
		case "REPLACES":
			p.Replaces = append(p.Replaces, line)
		}
	}
	return p
}

func ReadSyncDB(name, path string) (*SyncDB, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	d, err := Decompress(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	defer d.Close()
	db := &SyncDB{Name: name, byName: make(map[string]*Package), provides: make(map[string][]*Package)}
	tr := tar.NewReader(d)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if !strings.HasSuffix(h.Name, "/desc") {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(tr, 1<<20))
		if err != nil {
			return nil, err
		}
		p := parseSyncDesc(data)
		if p.Name == "" || p.Version == "" || p.Filename == "" {
			continue
		}
		p.Repo = name
		db.packages = append(db.packages, p)
		db.byName[p.Name] = p
		for _, prov := range p.Provides {
			pn := ParseDep(prov).Name
			db.provides[pn] = append(db.provides[pn], p)
		}
	}
	sort.Slice(db.packages, func(i, j int) bool { return db.packages[i].Name < db.packages[j].Name })
	return db, nil
}

func NewSyncDB(name string, pkgs []*Package) *SyncDB {
	db := &SyncDB{Name: name, byName: make(map[string]*Package), provides: make(map[string][]*Package)}
	for _, p := range pkgs {
		if db.byName[p.Name] != nil {
			continue
		}
		p.Repo = name
		db.packages = append(db.packages, p)
		db.byName[p.Name] = p
		for _, prov := range p.Provides {
			pn := ParseDep(prov).Name
			db.provides[pn] = append(db.provides[pn], p)
		}
	}
	sort.Slice(db.packages, func(i, j int) bool { return db.packages[i].Name < db.packages[j].Name })
	return db
}

func (db *SyncDB) Packages() []*Package { return db.packages }

func (db *SyncDB) Get(name string) *Package { return db.byName[name] }

func (db *SyncDB) Providers(name string) []*Package {
	out := append([]*Package(nil), db.provides[name]...)
	if p := db.byName[name]; p != nil {
		out = append([]*Package{p}, out...)
	}
	return out
}

func ReadSignatures(path string, names map[string]bool) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	d, err := Decompress(f)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	out := make(map[string]string)
	tr := tar.NewReader(d)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if !strings.HasSuffix(h.Name, "/desc") {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(tr, 1<<20))
		if err != nil {
			return nil, err
		}
		text := string(data)
		name := sectionValue(text, "NAME")
		if !names[name] {
			continue
		}
		if sig := sectionValue(text, "PGPSIG"); sig != "" {
			out[name] = sig
		}
	}
}

func sectionValue(text, key string) string {
	_, rest, ok := strings.Cut(text, "%"+key+"%\n")
	if !ok {
		return ""
	}
	value, _, _ := strings.Cut(rest, "\n")
	return value
}
