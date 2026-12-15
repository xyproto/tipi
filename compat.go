package main

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/xyproto/tipi/alpm"
	"github.com/xyproto/tipi/depdb"
	"github.com/xyproto/tipi/repo"
	"github.com/xyproto/tipi/solve"
)

var libFile = regexp.MustCompile(`^usr/lib/lib[^/]*\.so\.[^/]*$`)

func (a *app) compatDir() string {
	return a.host("/var/lib/tinyhat/compat")
}

func (a *app) fetchOne(src *repo.Sources, p *alpm.Package) (*alpm.PkgFile, error) {
	dl := src.Plan([]*alpm.Package{p})
	cx, cancel := ctx()
	defer cancel()
	if err := src.Fetch(cx, dl); err != nil {
		return nil, err
	}
	return alpm.OpenPkgFile(dl[0].Path)
}

func (a *app) makeCompat(src *repo.Sources, cand *alpm.Package) (*alpm.PkgFile, error) {
	pf, err := a.fetchOne(src, cand)
	if err != nil {
		return nil, err
	}
	type entry struct {
		h    *tar.Header
		data []byte
	}
	var entries []entry
	var size int64
	have := make(map[string]bool)
	err = pf.Walk(func(h *tar.Header, r io.Reader) error {
		name := strings.TrimPrefix(h.Name, "./")
		if !libFile.MatchString(name) || (h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeSymlink) {
			return nil
		}
		if _, err := os.Lstat(a.host(name)); err == nil {
			return nil
		}
		data, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		entries = append(entries, entry{h, data})
		size += int64(len(data))
		have[name] = true
		return nil
	}, false)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("%s has no libraries that are missing here", cand.Name)
	}
	name := cand.Name + "-compat"
	var info strings.Builder
	fmt.Fprintf(&info, "pkgname = %s\npkgbase = %s\npkgver = %s\n", name, name, cand.Version)
	fmt.Fprintf(&info, "pkgdesc = Libraries from %s %s for programs that need them\n", cand.Name, cand.Version)
	fmt.Fprintf(&info, "url = %s\nbuilddate = %d\npackager = tipi compat\nsize = %d\narch = %s\n", cand.URL, time.Now().Unix(), size, cand.Arch)
	for _, l := range cand.Licenses {
		fmt.Fprintf(&info, "license = %s\n", l)
	}
	provides := 0
	for _, p := range cand.Provides {
		d := alpm.ParseDep(p)
		if !strings.Contains(d.Name, ".so") || d.Version == "" {
			continue
		}
		major, _, _ := strings.Cut(d.Version, "-")
		if have["usr/lib/"+d.Name+"."+major] {
			fmt.Fprintf(&info, "provides = %s\n", p)
			provides++
		}
	}
	if provides == 0 {
		return nil, fmt.Errorf("%s does not provide the missing libraries", cand.Name)
	}
	for _, d := range cand.Depends {
		if strings.Contains(d, ".so=") {
			fmt.Fprintf(&info, "depend = %s\n", d)
		}
	}
	dir := a.compatDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	old, _ := filepath.Glob(filepath.Join(dir, name+"-[0-9]*.pkg.tar.zst"))
	for _, o := range old {
		os.Remove(o)
	}
	out := filepath.Join(dir, fmt.Sprintf("%s-%s-%s.pkg.tar.zst", name, cand.Version, cand.Arch))
	f, err := os.Create(out + ".part")
	if err != nil {
		return nil, err
	}
	zw, err := zstd.NewWriter(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	tw := tar.NewWriter(zw)
	now := time.Now()
	write := func(h *tar.Header, data []byte) error {
		h.Uid, h.Gid, h.Uname, h.Gname = 0, 0, "root", "root"
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}
	pi := []byte(info.String())
	errs := []error{
		write(&tar.Header{Name: ".PKGINFO", Mode: 0o644, Size: int64(len(pi)), ModTime: now, Typeflag: tar.TypeReg}, pi),
		write(&tar.Header{Name: "usr/", Mode: 0o755, ModTime: now, Typeflag: tar.TypeDir}, nil),
		write(&tar.Header{Name: "usr/lib/", Mode: 0o755, ModTime: now, Typeflag: tar.TypeDir}, nil),
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].h.Name < entries[j].h.Name })
	for _, e := range entries {
		h := *e.h
		h.Name = strings.TrimPrefix(h.Name, "./")
		errs = append(errs, write(&h, e.data))
	}
	errs = append(errs, tw.Close(), zw.Close(), f.Close())
	if err := errors.Join(errs...); err != nil {
		os.Remove(out + ".part")
		return nil, err
	}
	if err := os.Rename(out+".part", out); err != nil {
		return nil, err
	}
	fmt.Printf(":: made %s from %s %s for the libraries it lacks here\n", name, cand.Name, cand.Version)
	return alpm.OpenPkgFile(out)
}

func pythonPackages(local *alpm.DB, src *repo.Sources, py *alpm.Package) []string {
	minor := py.Version
	if i := strings.IndexByte(minor, ':'); i >= 0 {
		minor = minor[i+1:]
	}
	parts := strings.SplitN(minor, ".", 3)
	if len(parts) < 2 {
		return nil
	}
	site := "usr/lib/python" + parts[0] + "." + parts[1] + "/site-packages/"
	var out []string
	for _, p := range local.Packages() {
		if p.Name == "python" || !strings.HasPrefix(p.Name, "python-") || src.Get(p.Name) == nil {
			continue
		}
		for _, f := range p.Files {
			if strings.HasPrefix(f, site) {
				out = append(out, p.Name)
				break
			}
		}
	}
	return out
}

func (a *app) yieldPackages(names []string, req *solve.Request, local *alpm.DB, src *repo.Sources) {
	for _, n := range names {
		delete(req.Holds, n)
		if !slices.Contains(req.Refresh, n) {
			req.Refresh = append(req.Refresh, n)
		}
		if n == "python" {
			if py := local.Get("python"); py != nil {
				for _, m := range pythonPackages(local, src, py) {
					delete(req.Holds, m)
					if !slices.Contains(req.Refresh, m) {
						req.Refresh = append(req.Refresh, m)
					}
				}
			}
		}
	}
}

func (a *app) resolveBlocks(err error, req *solve.Request, src solve.Repos) bool {
	var se *solve.Error
	sources, _ := src.(*repo.Sources)
	if !errors.As(err, &se) || len(se.Blocks) == 0 || sources == nil {
		return false
	}
	local := a.localDB()
	local.LoadFiles()
	var compat []*alpm.PkgFile
	var yield []string
	var why []string
	for _, b := range se.Blocks {
		d := alpm.ParseDep(b.Need)
		if strings.Contains(d.Name, ".so") && b.Cand != nil {
			pf, err := a.makeCompat(sources, b.Cand)
			if err == nil {
				compat = append(compat, pf)
				continue
			}
			fmt.Fprintf(os.Stderr, "tipi: %v\n", err)
		}
		if b.Cand == nil || slices.Contains(yield, b.Held.Name) {
			continue
		}
		yield = append(yield, b.Held.Name)
		why = append(why, fmt.Sprintf("  %s needs %s: %s's %s %s replaces Tiny Hat's %s %s", b.By, b.Need, b.Cand.Repo, b.Cand.Name, b.Cand.Version, b.Held.Name, b.Held.Version))
	}
	if len(yield) > 0 {
		fmt.Println("These packages need other versions of Tiny Hat's own builds:")
		for _, w := range why {
			fmt.Println(w)
		}
		if slices.Contains(yield, "python") {
			if py := local.Get("python"); py != nil {
				if extra := pythonPackages(local, sources, py); len(extra) > 0 {
					fmt.Printf("  These Python packages are replaced too: %s\n", strings.Join(extra, " "))
				}
			}
		}
		if !a.confirm("Replace them?") {
			yield = nil
		}
	}
	if len(compat) == 0 && len(yield) == 0 {
		return false
	}
	req.DepFiles = append(req.DepFiles, compat...)
	a.yieldPackages(yield, req, local, sources)
	return true
}

func sonameDep(soname string) (string, string, bool) {
	i := strings.Index(soname, ".so.")
	if i < 0 {
		return "", "", false
	}
	return soname[:i+3], soname[i+4:], true
}

func (a *app) abiFix(breaks []depdb.Break, plan *solve.Plan, local *alpm.DB, src *repo.Sources, req *solve.Request) bool {
	if src == nil {
		return false
	}
	changed := make(map[string]bool)
	for _, it := range plan.Install {
		changed[it.Pkg.Name] = true
	}
	owner := make(map[string]string)
	for _, p := range local.Packages() {
		for _, f := range p.Files {
			if strings.HasPrefix(f, "usr/lib/") {
				owner[path.Base(f)] = p.Name
			}
		}
	}
	var compat []*alpm.PkgFile
	var yield, why []string
	made := make(map[string]bool)
	extra := 0
	for _, b := range breaks {
		if !changed[b.Owner] {
			continue
		}
		for _, m := range b.Result.MissingLibs {
			name, major, ok := sonameDep(m.Soname)
			if !ok {
				continue
			}
			for _, p := range src.Providers(alpm.Dep{Name: name}) {
				hit := false
				for _, prov := range p.Provides {
					pd := alpm.ParseDep(prov)
					if pd.Name == name && (pd.Version == major || strings.HasPrefix(pd.Version, major+"-")) {
						hit = true
					}
				}
				if !hit || made[p.Name] {
					continue
				}
				made[p.Name] = true
				if local.Get(p.Name) == nil {
					req.Refresh = append(req.Refresh, p.Name)
					extra++
					break
				}
				if pf, err := a.makeCompat(src, p); err == nil {
					compat = append(compat, pf)
				} else {
					fmt.Fprintf(os.Stderr, "tipi: %v\n", err)
				}
				break
			}
		}
		for _, imp := range b.Result.Missing {
			o := owner[imp.Library]
			held := local.Get(o)
			cand := src.Get(o)
			if o == "" || held == nil || cand == nil || !req.Holds[o] || cand.Version == held.Version || slices.Contains(yield, o) {
				continue
			}
			yield = append(yield, o)
			why = append(why, fmt.Sprintf("  %s uses %s: %s's %s %s replaces Tiny Hat's %s", b.File.Path, imp.Library, cand.Repo, o, cand.Version, held.Version))
		}
	}
	if len(yield) > 0 {
		fmt.Println("These new programs need parts that Tiny Hat's builds leave out:")
		for _, w := range why {
			fmt.Println(w)
		}
		fmt.Println("  Arch Linux's builds can bring X11 libraries and other packages along.")
		if !a.confirm("Replace them?") {
			yield = nil
		}
	}
	if len(compat) == 0 && len(yield) == 0 && extra == 0 {
		return false
	}
	req.DepFiles = append(req.DepFiles, compat...)
	a.yieldPackages(yield, req, local, src)
	return true
}
