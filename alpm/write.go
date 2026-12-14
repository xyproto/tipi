package alpm

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const DBVersion = "9"

func (p *Package) DirName() string {
	return p.Name + "-" + p.Version
}

func section(b *strings.Builder, key string, values ...string) {
	var keep []string
	for _, v := range values {
		if v != "" {
			keep = append(keep, v)
		}
	}
	if len(keep) == 0 {
		return
	}
	fmt.Fprintf(b, "%%%s%%\n%s\n\n", key, strings.Join(keep, "\n"))
}

func (p *Package) DescText() string {
	var b strings.Builder
	section(&b, "NAME", p.Name)
	section(&b, "VERSION", p.Version)
	section(&b, "BASE", p.Base)
	section(&b, "DESC", p.Desc)
	section(&b, "URL", p.URL)
	section(&b, "ARCH", p.Arch)
	if !p.BuildDate.IsZero() {
		section(&b, "BUILDDATE", strconv.FormatInt(p.BuildDate.Unix(), 10))
	}
	if !p.InstallDate.IsZero() {
		section(&b, "INSTALLDATE", strconv.FormatInt(p.InstallDate.Unix(), 10))
	}
	section(&b, "PACKAGER", p.Packager)
	if p.Size > 0 {
		section(&b, "SIZE", strconv.FormatInt(p.Size, 10))
	}
	if p.Reason != 0 {
		section(&b, "REASON", strconv.Itoa(p.Reason))
	}
	section(&b, "GROUPS", p.Groups...)
	section(&b, "LICENSE", p.Licenses...)
	if p.Validation != "" {
		section(&b, "VALIDATION", p.Validation)
	}
	section(&b, "REPLACES", p.Replaces...)
	section(&b, "DEPENDS", p.Depends...)
	section(&b, "OPTDEPENDS", p.OptDepends...)
	section(&b, "CONFLICTS", p.Conflicts...)
	section(&b, "PROVIDES", p.Provides...)
	section(&b, "XDATA", p.XData...)
	return b.String()
}

func (p *Package) FilesText() string {
	var b strings.Builder
	files := append([]string(nil), p.Files...)
	sort.Strings(files)
	section(&b, "FILES", files...)
	if len(p.Backup) > 0 {
		var lines []string
		for path, sum := range p.Backup {
			lines = append(lines, path+"\t"+sum)
		}
		sort.Strings(lines)
		section(&b, "BACKUP", lines...)
	}
	return b.String()
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tipi-new"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func WriteLocal(root string, p *Package, mtree, install []byte) error {
	local := LocalDir(root)
	if err := os.MkdirAll(local, 0o755); err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(local, "ALPM_DB_VERSION")); os.IsNotExist(err) {
		if err := writeAtomic(filepath.Join(local, "ALPM_DB_VERSION"), []byte(DBVersion+"\n"), 0o644); err != nil {
			return err
		}
	}
	dir := filepath.Join(local, p.DirName())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(dir, "files"), []byte(p.FilesText()), 0o644); err != nil {
		return err
	}
	if mtree != nil {
		if err := writeAtomic(filepath.Join(dir, "mtree"), mtree, 0o644); err != nil {
			return err
		}
	}
	if install != nil {
		if err := writeAtomic(filepath.Join(dir, "install"), install, 0o644); err != nil {
			return err
		}
	}
	return writeAtomic(filepath.Join(dir, "desc"), []byte(p.DescText()), 0o644)
}

func RemoveLocal(root string, p *Package) error {
	return os.RemoveAll(filepath.Join(LocalDir(root), p.DirName()))
}

func (p *Package) Dir() string {
	return p.dir
}

func ReadLocalEntry(dir string) (*Package, error) {
	p, err := readDesc(dir)
	if err != nil {
		return nil, err
	}
	return p, p.LoadFiles()
}

func (p *Package) WriteDesc() error {
	if p.dir == "" {
		return os.ErrNotExist
	}
	return writeAtomic(filepath.Join(p.dir, "desc"), []byte(p.DescText()), 0o644)
}
