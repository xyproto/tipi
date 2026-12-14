package repo

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/xyproto/tipi/alpm"
)

type Sources struct {
	Config  *Config
	DBs     []*alpm.SyncDB
	Fetcher *Fetcher
	keyring *Keyring
	Missing []string
}

func NewSources(c *Config) *Sources {
	return &Sources{Config: c, Fetcher: NewFetcher()}
}

func (s *Sources) dbPath(name string) string {
	return filepath.Join(s.Config.SyncDir(), name+".db")
}

type UpdateResult struct {
	Repo    string
	Changed bool
	Err     error
}

func (s *Sources) Update(ctx context.Context) []UpdateResult {
	var reqs []Request
	for _, r := range s.Config.Repos {
		var urls []string
		for _, srv := range r.Servers {
			urls = append(urls, strings.TrimSuffix(srv, "/")+"/"+r.Name+".db")
		}
		reqs = append(reqs, Request{URLs: urls, Dest: s.dbPath(r.Name), IfNewer: true, Label: r.Name + ".db"})
	}
	errs := s.Fetcher.GetAll(ctx, reqs, s.Config.Parallel)
	out := make([]UpdateResult, len(reqs))
	for i, r := range s.Config.Repos {
		out[i] = UpdateResult{Repo: r.Name}
		switch {
		case errs[i] == nil:
			out[i].Changed = true
			if r.DatabaseRequiresSig() {
				out[i].Err = s.verifyDB(ctx, r)
			}
		case errors.Is(errs[i], ErrNotModified):
		default:
			out[i].Err = errs[i]
		}
	}
	return out
}

func (s *Sources) verifyDB(ctx context.Context, r *Repo) error {
	var urls []string
	for _, srv := range r.Servers {
		urls = append(urls, strings.TrimSuffix(srv, "/")+"/"+r.Name+".db.sig")
	}
	sigPath := s.dbPath(r.Name) + ".sig"
	if err := s.Fetcher.Get(ctx, Request{URLs: urls, Dest: sigPath, Label: r.Name + ".db.sig"}); err != nil {
		os.Remove(s.dbPath(r.Name))
		return err
	}
	sig, err := os.ReadFile(sigPath)
	if err != nil {
		return err
	}
	k, err := s.Keyring()
	if err != nil {
		return err
	}
	if _, err := k.VerifyFile(s.dbPath(r.Name), sig); err != nil {
		os.Remove(s.dbPath(r.Name))
		return err
	}
	return nil
}

func (s *Sources) Load() error {
	s.DBs = nil
	s.Missing = nil
	for _, r := range s.Config.Repos {
		db, err := alpm.ReadSyncDB(r.Name, s.dbPath(r.Name))
		if errors.Is(err, fs.ErrNotExist) {
			s.Missing = append(s.Missing, r.Name)
			continue
		}
		if err != nil {
			return err
		}
		s.DBs = append(s.DBs, db)
	}
	return nil
}

func (s *Sources) Keyring() (*Keyring, error) {
	if s.keyring != nil {
		return s.keyring, nil
	}
	dirs := []string{s.Config.hostOrOuter("/usr/share/pacman/keyrings")}
	k, err := LoadKeyring(dirs...)
	if err != nil {
		return nil, err
	}
	s.keyring = k
	return k, nil
}

func (s *Sources) repoOf(name string) *Repo {
	for _, r := range s.Config.Repos {
		if r.Name == name {
			return r
		}
	}
	return nil
}

func (s *Sources) Get(name string) *alpm.Package {
	if repoName, pkg, ok := strings.Cut(name, "/"); ok {
		for _, db := range s.DBs {
			if db.Name == repoName {
				return db.Get(pkg)
			}
		}
		return nil
	}
	for _, db := range s.DBs {
		if p := db.Get(name); p != nil {
			return p
		}
	}
	return nil
}

func (s *Sources) Providers(dep alpm.Dep) []*alpm.Package {
	var out []*alpm.Package
	for _, db := range s.DBs {
		for _, p := range db.Providers(dep.Name) {
			if dep.SatisfiedBy(p) {
				out = append(out, p)
			}
		}
	}
	return out
}

func (s *Sources) CachePath(p *alpm.Package) string {
	return filepath.Join(s.Config.CacheDir(), p.Filename)
}

func (s *Sources) cached(p *alpm.Package) string {
	var dirs []string
	for _, dir := range s.Config.CacheDirs {
		dirs = append(dirs, s.Config.host(dir))
		if s.Config.Root != "/" {
			dirs = append(dirs, dir)
		}
	}
	for _, dir := range dirs {
		path := filepath.Join(dir, p.Filename)
		if fi, err := os.Stat(path); err == nil && (p.CSize == 0 || fi.Size() == p.CSize) && (p.SHA256 == "" || fileSHA256(path) == p.SHA256) {
			return path
		}
	}
	return ""
}

type Download struct {
	Pkg   *alpm.Package
	Path  string
	Size  int64
	Cache bool
}

func (s *Sources) Plan(pkgs []*alpm.Package) []Download {
	var out []Download
	for _, p := range pkgs {
		if c := s.cached(p); c != "" {
			out = append(out, Download{Pkg: p, Path: c, Cache: true})
			continue
		}
		out = append(out, Download{Pkg: p, Path: s.CachePath(p), Size: p.CSize})
	}
	return out
}

func (s *Sources) Fetch(ctx context.Context, downloads []Download) error {
	var reqs []Request
	var idx []int
	for i, d := range downloads {
		if d.Cache {
			continue
		}
		r := s.repoOf(d.Pkg.Repo)
		if r == nil {
			return fmt.Errorf("%s: unknown repository %s", d.Pkg.Name, d.Pkg.Repo)
		}
		var urls []string
		for _, srv := range r.Servers {
			urls = append(urls, strings.TrimSuffix(srv, "/")+"/"+d.Pkg.Filename)
		}
		reqs = append(reqs, Request{URLs: urls, Dest: d.Path, Size: d.Pkg.CSize, SHA256: d.Pkg.SHA256, Label: d.Pkg.Filename})
		idx = append(idx, i)
	}
	var errs []string
	for i, err := range s.Fetcher.GetAll(ctx, reqs, s.Config.Parallel) {
		if err != nil {
			errs = append(errs, err.Error())
		} else {
			downloads[idx[i]].Cache = true
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "\n"))
	}
	return s.verify(ctx, downloads)
}

func (s *Sources) verify(ctx context.Context, downloads []Download) error {
	byRepo := make(map[string]map[string]bool)
	for _, d := range downloads {
		r := s.repoOf(d.Pkg.Repo)
		if r == nil || !r.PackagesRequireSig() {
			continue
		}
		if byRepo[r.Name] == nil {
			byRepo[r.Name] = make(map[string]bool)
		}
		byRepo[r.Name][d.Pkg.Name] = true
	}
	if len(byRepo) == 0 {
		return nil
	}
	k, err := s.Keyring()
	if err != nil {
		return err
	}
	sigs := make(map[string]string)
	for repoName, names := range byRepo {
		m, err := alpm.ReadSignatures(s.dbPath(repoName), names)
		if err != nil {
			return err
		}
		for n, sig := range m {
			sigs[repoName+"/"+n] = sig
		}
	}
	for _, d := range downloads {
		r := s.repoOf(d.Pkg.Repo)
		if r == nil || !r.PackagesRequireSig() {
			continue
		}
		var raw []byte
		if b64 := sigs[d.Pkg.Repo+"/"+d.Pkg.Name]; b64 != "" {
			raw, err = base64.StdEncoding.DecodeString(b64)
			if err != nil {
				return fmt.Errorf("%s: bad signature in the database", d.Pkg.Name)
			}
		} else {
			raw, err = s.fetchSig(ctx, r, d)
			if err != nil {
				return err
			}
		}
		if _, err := k.VerifyFile(d.Path, raw); err != nil {
			return err
		}
	}
	return nil
}

func (s *Sources) fetchSig(ctx context.Context, r *Repo, d Download) ([]byte, error) {
	sigPath := d.Path + ".sig"
	if data, err := os.ReadFile(sigPath); err == nil {
		return data, nil
	}
	var urls []string
	for _, srv := range r.Servers {
		urls = append(urls, strings.TrimSuffix(srv, "/")+"/"+d.Pkg.Filename+".sig")
	}
	if err := s.Fetcher.Get(ctx, Request{URLs: urls, Dest: sigPath, Label: d.Pkg.Filename + ".sig"}); err != nil {
		return nil, fmt.Errorf("%s: no signature: %w", d.Pkg.Name, err)
	}
	return os.ReadFile(sigPath)
}

func (s *Sources) All() []*alpm.Package {
	seen := make(map[string]bool)
	var out []*alpm.Package
	for _, db := range s.DBs {
		for _, p := range db.Packages() {
			if !seen[p.Name] {
				seen[p.Name] = true
				out = append(out, p)
			}
		}
	}
	return out
}
