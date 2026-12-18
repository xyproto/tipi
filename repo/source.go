package repo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/xyproto/tipi/alpm"
)

type SourceBase struct {
	Repo        string
	Base        string
	Dir         string
	Version     string
	Arch        []string
	Names       []string
	Depends     []string
	MakeDepends []string
}

func plainArch(arch string) string {
	if strings.HasPrefix(arch, "x86_64_v") {
		return "x86_64"
	}
	return arch
}

func archValues(m map[string][]string, key, arch string, extra ...string) ([]string, bool) {
	keys := append([]string{key, key + "_" + arch}, extra...)
	if p := plainArch(arch); p != arch {
		keys = append(keys, key+"_"+p)
	}
	var out []string
	found := false
	for _, k := range keys {
		if v, ok := m[k]; ok {
			found = true
			out = append(out, v...)
		}
	}
	return out, found
}

func ArchFits(list []string, arch string) bool {
	return slices.Contains(list, "any") || slices.Contains(list, arch) || slices.Contains(list, plainArch(arch))
}

func ParseSrcinfo(data []byte, arch string) (*SourceBase, []*alpm.Package) {
	global := make(map[string][]string)
	var names []string
	own := make(map[string]map[string][]string)
	cur := global
	for line := range strings.SplitSeq(string(data), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), " = ")
		if !ok {
			continue
		}
		if key == "pkgname" {
			names = append(names, value)
			cur = make(map[string][]string)
			own[value] = cur
			continue
		}
		cur[key] = append(cur[key], value)
	}
	one := func(m map[string][]string, key string) string {
		if v := m[key]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	if len(global["pkgbase"]) == 0 || one(global, "pkgver") == "" || one(global, "pkgrel") == "" || len(names) == 0 {
		return nil, nil
	}
	version := one(global, "pkgver") + "-" + one(global, "pkgrel")
	if e := one(global, "epoch"); e != "" && e != "0" {
		version = e + ":" + version
	}
	sb := &SourceBase{Base: one(global, "pkgbase"), Version: version, Arch: global["arch"]}
	sb.MakeDepends, _ = archValues(global, "makedepends", arch, "makedepends_build", "makedepends_host")
	field := func(m map[string][]string, key string) []string {
		if v, ok := archValues(m, key, arch); ok {
			return v
		}
		v, _ := archValues(global, key, arch)
		return v
	}
	var pkgs []*alpm.Package
	for _, n := range names {
		m := own[n]
		archs := global["arch"]
		if v, ok := m["arch"]; ok {
			archs = v
		}
		if !ArchFits(archs, arch) {
			continue
		}
		p := &alpm.Package{Name: n, Version: version, Base: sb.Base, Arch: arch,
			Desc: one(m, "pkgdesc"), URL: one(m, "url"),
			Licenses: field(m, "license"), Groups: field(m, "groups"), Depends: field(m, "depends"),
			OptDepends: field(m, "optdepends"), Provides: field(m, "provides"), Conflicts: field(m, "conflicts"),
			Replaces: field(m, "replaces")}
		if slices.Contains(archs, "any") {
			p.Arch = "any"
		}
		if p.Desc == "" {
			p.Desc = one(global, "pkgdesc")
		}
		if p.URL == "" {
			p.URL = one(global, "url")
		}
		sb.Names = append(sb.Names, n)
		for _, d := range p.Depends {
			if !slices.Contains(sb.Depends, d) {
				sb.Depends = append(sb.Depends, d)
			}
		}
		pkgs = append(pkgs, p)
	}
	if len(pkgs) == 0 {
		return nil, nil
	}
	return sb, pkgs
}

func (c *Config) SourceDir(r *Repo) string {
	return filepath.Join(c.WorkDir, "sources", r.Name)
}

func (r *Repo) pattern() string {
	return "/" + path.Join(r.Path, "*", ".SRCINFO")
}

func (s *Sources) loadSource(r *Repo) (*alpm.SyncDB, error) {
	dir := s.Config.SourceDir(r)
	if !exists(filepath.Join(dir, ".git")) {
		return nil, fs.ErrNotExist
	}
	matches, err := filepath.Glob(filepath.Join(dir, filepath.FromSlash(r.Path), "*", ".SRCINFO"))
	if err != nil {
		return nil, err
	}
	var all []*alpm.Package
	for _, m := range matches {
		data, err := os.ReadFile(m)
		if err != nil {
			continue
		}
		sb, pkgs := ParseSrcinfo(data, s.Config.Arch)
		if sb == nil {
			continue
		}
		sb.Repo, sb.Dir = r.Name, filepath.Base(filepath.Dir(m))
		for _, p := range pkgs {
			if s.bases[r.Name+"/"+p.Name] == nil {
				s.bases[r.Name+"/"+p.Name] = sb
			}
		}
		all = append(all, pkgs...)
	}
	return alpm.NewSyncDB(r.Name, all), nil
}

func (s *Sources) Base(p *alpm.Package) *SourceBase {
	if p == nil {
		return nil
	}
	return s.bases[p.Repo+"/"+p.Name]
}

func (s *Sources) IsSource(repoName string) bool {
	r := s.repoOf(repoName)
	return r != nil && r.IsSource()
}

func git(ctx context.Context, dir string, args ...string) error {
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	var errb bytes.Buffer
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(errb.String()); msg != "" {
			return errors.New(msg)
		}
		return fmt.Errorf("git %s: %w", args[0], err)
	}
	return nil
}

func ownedBySelf(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return !ok || int(st.Uid) == os.Geteuid()
}

func (s *Sources) updateSource(ctx context.Context, r *Repo) (bool, error) {
	if _, err := exec.LookPath("git"); err != nil {
		return false, fmt.Errorf("git is needed for the %s repository (tipi install git)", r.Name)
	}
	dir := s.Config.SourceDir(r)
	if fi, err := os.Stat(dir); err == nil && !ownedBySelf(fi) {
		return false, ErrNotModified
	}
	if exists(filepath.Join(dir, ".git")) {
		old := Revision(dir)
		if git(ctx, dir, "fetch", "-q", "--depth", "1", "--filter=blob:none", "origin", r.Branch) == nil &&
			git(ctx, dir, "sparse-checkout", "set", "--no-cone", r.pattern()) == nil &&
			git(ctx, dir, "reset", "-q", "--hard", "FETCH_HEAD") == nil {
			if Revision(dir) == old {
				return false, ErrNotModified
			}
			return true, nil
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
	}
	tmp := dir + ".new"
	os.RemoveAll(tmp)
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return false, err
	}
	err := git(ctx, "", "clone", "-q", "--depth", "1", "--filter=blob:none", "--no-checkout", "--branch", r.Branch, "--", r.Source, tmp)
	if err == nil {
		err = git(ctx, tmp, "sparse-checkout", "set", "--no-cone", r.pattern())
	}
	if err == nil {
		err = git(ctx, tmp, "checkout", "-q", "-f", r.Branch)
	}
	if err != nil {
		os.RemoveAll(tmp)
		return false, err
	}
	os.RemoveAll(dir)
	return true, os.Rename(tmp, dir)
}

func Revision(dir string) string {
	out, err := exec.Command("git", "-C", dir, "log", "-1", "--format=%h %cs").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (s *Sources) Checkout(ctx context.Context, sb *SourceBase) (string, error) {
	r := s.repoOf(sb.Repo)
	if r == nil {
		return "", fmt.Errorf("unknown repository %s", sb.Repo)
	}
	dir := s.Config.SourceDir(r)
	pkgDir := filepath.Join(dir, filepath.FromSlash(r.Path), sb.Dir)
	entries, _ := os.ReadDir(pkgDir)
	if len(entries) > 1 {
		return pkgDir, nil
	}
	if err := git(ctx, dir, "sparse-checkout", "add", "/"+path.Join(r.Path, sb.Dir)+"/"); err != nil {
		return "", err
	}
	return pkgDir, nil
}
