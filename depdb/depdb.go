package depdb

import (
	"compress/gzip"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/xyproto/tipi/abi"
	"github.com/xyproto/tipi/alpm"
)

const formatVersion = 3

type Package struct {
	Format    int
	Name      string
	Version   string
	Files     []*abi.File
	Links     map[string]string
	Sigs      map[string]abi.Sigs
	SigKind   string
	SigDigest string
	SigSkip   []string
}

const SigPrefix = "usr/lib/tipi/abi/"

func (p *Package) addSigs(r io.Reader) {
	t, err := abi.ReadSigTable(r)
	if err != nil {
		return
	}
	p.SetSigs(t)
}

func (p *Package) SetSigs(t *abi.SigTable) {
	if p.Sigs == nil {
		p.Sigs = make(map[string]abi.Sigs)
	}
	p.SigKind = t.Kind
	for _, lib := range t.Order {
		p.Sigs[lib] = t.Keys(lib)
	}
}

type DB struct {
	Root       string
	Dir        string
	packages   map[string]*Package
	byPath     map[string]*abi.File
	owner      map[string]string
	bySoname   map[string][]*abi.File
	sysDirs    map[string][]string
	nested     []string
	loaderArch map[string]archKey
	runnable   map[archKey]bool
	live       map[string]*abi.File
	liveMu     sync.Mutex
	links      map[string]string
	hidden     map[string]bool
	dirs       map[string]bool
}

func DefaultDir(root string) string {
	return filepath.Join(root, "var", "lib", "tipi", "deps")
}

func ScanPackage(root string, p *alpm.Package) (*Package, error) {
	if err := p.LoadFiles(); err != nil {
		return nil, err
	}
	out := &Package{Format: formatVersion, Name: p.Name, Version: p.Version}
	for _, rel := range p.Files {
		if strings.HasSuffix(rel, "/") {
			continue
		}
		full := filepath.Join(root, filepath.FromSlash(rel))
		fi, err := os.Lstat(full)
		if err == nil && fi.Mode()&os.ModeSymlink != 0 {
			if target, err := os.Readlink(full); err == nil {
				if out.Links == nil {
					out.Links = make(map[string]string)
				}
				out.Links["/"+rel] = target
			}
			continue
		}
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if strings.HasPrefix(rel, SigPrefix) && strings.HasSuffix(rel, ".abi") {
			if fh, err := os.Open(full); err == nil {
				out.addSigs(fh)
				fh.Close()
			}
			continue
		}
		if fi.Size() < 64 {
			continue
		}
		f, err := abi.Scan(full)
		if err != nil {
			if errors.Is(err, abi.ErrNotELF) {
				continue
			}
			return nil, fmt.Errorf("%s: %w", full, err)
		}
		f.Path = "/" + rel
		out.Files = append(out.Files, f)
	}
	return out, nil
}

func ScanAll(root string, pkgs []*alpm.Package, progress func(done, total int)) ([]*Package, []error) {
	type result struct {
		i   int
		p   *Package
		err error
	}
	jobs := make(chan int)
	results := make(chan result)
	workers := runtime.NumCPU()
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				p, err := ScanPackage(root, pkgs[i])
				results <- result{i, p, err}
			}
		}()
	}
	go func() {
		for i := range pkgs {
			jobs <- i
		}
		close(jobs)
		wg.Wait()
		close(results)
	}()
	out := make([]*Package, len(pkgs))
	var errs []error
	done := 0
	for r := range results {
		done++
		if progress != nil {
			progress(done, len(pkgs))
		}
		if r.err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", pkgs[r.i].Name, r.err))
			continue
		}
		out[r.i] = r.p
	}
	var kept []*Package
	for _, p := range out {
		if p != nil {
			kept = append(kept, p)
		}
	}
	return kept, errs
}

func packageFile(dir, name string) string {
	return filepath.Join(dir, name+".gob.gz")
}

func Save(dir string, p *Package) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(tmp)
	err = gob.NewEncoder(zw).Encode(p)
	if cerr := zw.Close(); err == nil {
		err = cerr
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o644)
	}
	if err == nil {
		err = os.Rename(tmp.Name(), packageFile(dir, p.Name))
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

func Remove(dir, name string) error {
	err := os.Remove(packageFile(dir, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func load(file string) (*Package, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	var p Package
	if err := gob.NewDecoder(zr).Decode(&p); err != nil {
		return nil, err
	}
	if p.Format != formatVersion {
		return nil, fmt.Errorf("%s: format %d, expected %d (run tipi scan)", file, p.Format, formatVersion)
	}
	return &p, nil
}

func Open(root, dir string) (*DB, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("there is no dependency database in %s (run tipi scan)", dir)
		}
		return nil, err
	}
	db := &DB{
		Root:     root,
		Dir:      dir,
		packages: make(map[string]*Package),
		byPath:   make(map[string]*abi.File),
		owner:    make(map[string]string),
		bySoname: make(map[string][]*abi.File),
		sysDirs:  make(map[string][]string),
		live:     make(map[string]*abi.File),
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".gob.gz") {
			continue
		}
		p, err := load(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		db.add(p)
	}
	db.findNestedRoots()
	return db, nil
}

func New(root string, pkgs []*Package) *DB {
	db := &DB{
		Root:     root,
		packages: make(map[string]*Package),
		byPath:   make(map[string]*abi.File),
		owner:    make(map[string]string),
		bySoname: make(map[string][]*abi.File),
		sysDirs:  make(map[string][]string),
		live:     make(map[string]*abi.File),
	}
	for _, p := range pkgs {
		db.add(p)
	}
	db.findNestedRoots()
	return db
}

func (db *DB) add(p *Package) {
	db.packages[p.Name] = p
	if db.links == nil {
		db.links = make(map[string]string)
	}
	if db.dirs == nil {
		db.dirs = make(map[string]bool)
	}
	addParents := func(p string) {
		for d := path.Dir(p); d != "/" && d != "." && !db.dirs[d]; d = path.Dir(d) {
			db.dirs[d] = true
		}
	}
	for l, t := range p.Links {
		db.links[l] = t
		addParents(l)
	}
	for _, f := range p.Files {
		addParents(f.Path)
	}
	for _, f := range p.Files {
		db.byPath[f.Path] = f
		db.owner[f.Path] = p.Name
		if f.Soname != "" {
			db.bySoname[f.Soname] = append(db.bySoname[f.Soname], f)
		}
	}
}

func (db *DB) Package(name string) *Package {
	return db.packages[name]
}

func (db *DB) Packages() []*Package {
	out := make([]*Package, 0, len(db.packages))
	for _, p := range db.packages {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (db *DB) Owner(path string) string {
	return db.owner[path]
}

func (db *DB) File(path string) *abi.File {
	return db.byPath[path]
}

func (db *DB) Providers(soname string) []*abi.File {
	return db.bySoname[soname]
}

func (db *DB) FileAt(p string) *abi.File {
	return db.fileIn(db.nestedRootOf(p), local(db.nestedRootOf(p), p))
}

func (db *DB) link(sysPath string) (string, bool, bool, bool) {
	if t, ok := db.links[sysPath]; ok {
		return t, true, true, true
	}
	if db.byPath[sysPath] != nil || db.dirs[sysPath] {
		return "", false, true, true
	}
	if db.hidden[sysPath] {
		return "", false, false, true
	}
	return "", false, false, false
}

func (db *DB) fileIn(nested, p string) *abi.File {
	resolved, ok := evalWith(hostPath(db.Root, nested), nested, p, db)
	if !ok {
		return nil
	}
	if nested != "" {
		resolved = path.Join(nested, resolved)
	}
	if f := db.byPath[resolved]; f != nil {
		return f
	}
	if db.hidden[resolved] {
		return nil
	}
	db.liveMu.Lock()
	defer db.liveMu.Unlock()
	if f, ok := db.live[resolved]; ok {
		return f
	}
	f, err := abi.Scan(hostPath(db.Root, resolved))
	if err != nil {
		db.live[resolved] = nil
		return nil
	}
	f.Path = resolved
	db.live[resolved] = f
	return f
}

func (db *DB) Overlay(remove []string, add []*Package) *DB {
	gone := make(map[string]bool)
	for _, n := range remove {
		gone[n] = true
	}
	for _, p := range add {
		gone[p.Name] = true
	}
	var keep []*Package
	hidden := make(map[string]bool)
	for name, p := range db.packages {
		if !gone[name] {
			keep = append(keep, p)
			continue
		}
		for _, f := range p.Files {
			hidden[f.Path] = true
		}
		for l := range p.Links {
			hidden[l] = true
		}
	}
	keep = append(keep, add...)
	o := New(db.Root, keep)
	o.hidden = hidden
	return o
}
