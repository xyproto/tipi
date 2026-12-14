package alpm

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Package struct {
	Name        string
	Version     string
	Base        string
	Desc        string
	URL         string
	Arch        string
	Packager    string
	BuildDate   time.Time
	InstallDate time.Time
	Size        int64
	Reason      int
	Licenses    []string
	Groups      []string
	Depends     []string
	OptDepends  []string
	Provides    []string
	Conflicts   []string
	Replaces    []string
	Files       []string
	Backup      map[string]string
	BackupList  []string
	XData       []string
	Validation  string
	Filename    string
	CSize       int64
	SHA256      string
	Repo        string
	dir         string
}

func (p *Package) Explicit() bool {
	return p.Reason == 0
}

type DB struct {
	Dir      string
	packages []*Package
	byName   map[string]*Package
	files    bool
}

func LocalDir(root string) string {
	return filepath.Join(root, "var", "lib", "pacman", "local")
}

func Open(root string) (*DB, error) {
	dir := LocalDir(root)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	db := &DB{Dir: dir, byName: make(map[string]*Package)}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p, err := readDesc(filepath.Join(dir, e.Name()))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		db.packages = append(db.packages, p)
		db.byName[p.Name] = p
	}
	sort.Slice(db.packages, func(i, j int) bool { return db.packages[i].Name < db.packages[j].Name })
	return db, nil
}

func Empty() *DB {
	return &DB{byName: make(map[string]*Package), files: true}
}

func (db *DB) Add(p *Package) {
	db.packages = append(db.packages, p)
	db.byName[p.Name] = p
	sort.Slice(db.packages, func(i, j int) bool { return db.packages[i].Name < db.packages[j].Name })
}

func (db *DB) Packages() []*Package {
	return db.packages
}

func (db *DB) Get(name string) *Package {
	return db.byName[name]
}

func (db *DB) LoadFiles() error {
	if db.files {
		return nil
	}
	for _, p := range db.packages {
		if err := p.LoadFiles(); err != nil {
			return err
		}
	}
	db.files = true
	return nil
}

func (p *Package) LoadFiles() error {
	if p.Files != nil {
		return nil
	}
	sections, err := readSections(filepath.Join(p.dir, "files"))
	if err != nil {
		return fmt.Errorf("%s: %w", p.Name, err)
	}
	p.Files = sections["FILES"]
	if p.Files == nil {
		p.Files = []string{}
	}
	p.Backup = make(map[string]string)
	for _, line := range sections["BACKUP"] {
		path, sum, _ := strings.Cut(line, "\t")
		p.Backup[path] = sum
	}
	return nil
}

func (db *DB) Owner(path string) *Package {
	rel := strings.TrimPrefix(filepath.Clean(path), "/")
	for _, p := range db.packages {
		if p.LoadFiles() != nil {
			continue
		}
		i := sort.SearchStrings(p.Files, rel)
		if i < len(p.Files) && p.Files[i] == rel {
			return p
		}
	}
	return nil
}

func readSections(path string) (map[string][]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sections := make(map[string][]string)
	current := ""
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if len(line) > 2 && line[0] == '%' && line[len(line)-1] == '%' {
			current = line[1 : len(line)-1]
			if _, ok := sections[current]; !ok {
				sections[current] = []string{}
			}
			continue
		}
		if line == "" || current == "" {
			continue
		}
		sections[current] = append(sections[current], line)
	}
	return sections, sc.Err()
}

func first(s map[string][]string, key string) string {
	if v := s[key]; len(v) > 0 {
		return v[0]
	}
	return ""
}

func unixTime(s string) time.Time {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n == 0 {
		return time.Time{}
	}
	return time.Unix(n, 0)
}

func readDesc(dir string) (*Package, error) {
	s, err := readSections(filepath.Join(dir, "desc"))
	if err != nil {
		return nil, err
	}
	p := &Package{
		Name:        first(s, "NAME"),
		Version:     first(s, "VERSION"),
		Base:        first(s, "BASE"),
		Desc:        first(s, "DESC"),
		URL:         first(s, "URL"),
		Arch:        first(s, "ARCH"),
		Packager:    first(s, "PACKAGER"),
		BuildDate:   unixTime(first(s, "BUILDDATE")),
		InstallDate: unixTime(first(s, "INSTALLDATE")),
		Licenses:    s["LICENSE"],
		Groups:      s["GROUPS"],
		Depends:     s["DEPENDS"],
		OptDepends:  s["OPTDEPENDS"],
		Provides:    s["PROVIDES"],
		Conflicts:   s["CONFLICTS"],
		Replaces:    s["REPLACES"],
		XData:       s["XDATA"],
		Validation:  first(s, "VALIDATION"),
		dir:         dir,
	}
	if p.Name == "" || p.Version == "" {
		return nil, fmt.Errorf("%s: no %%NAME%% or %%VERSION%%", dir)
	}
	p.Size, _ = strconv.ParseInt(first(s, "SIZE"), 10, 64)
	p.Reason, _ = strconv.Atoi(first(s, "REASON"))
	return p, nil
}
