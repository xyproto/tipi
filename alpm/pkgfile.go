package alpm

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
)

type readCloser struct {
	io.Reader
	close func() error
}

func (r readCloser) Close() error { return r.close() }

func Decompress(r io.Reader) (io.ReadCloser, error) {
	br := bufio.NewReaderSize(r, 64*1024)
	magic, _ := br.Peek(6)
	nop := func() error { return nil }
	switch {
	case bytes.HasPrefix(magic, []byte{0x28, 0xb5, 0x2f, 0xfd}):
		d, err := zstd.NewReader(br, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true), zstd.WithDecoderMaxWindow(1<<28))
		if err != nil {
			return nil, err
		}
		return readCloser{d, func() error { d.Close(); return nil }}, nil
	case bytes.HasPrefix(magic, []byte{0xfd, '7', 'z', 'X', 'Z', 0}):
		x, err := xz.NewReader(br)
		if err != nil {
			return nil, err
		}
		return readCloser{x, nop}, nil
	case bytes.HasPrefix(magic, []byte{0x1f, 0x8b}):
		g, err := gzip.NewReader(br)
		if err != nil {
			return nil, err
		}
		return readCloser{g, g.Close}, nil
	case bytes.HasPrefix(magic, []byte("BZh")):
		return readCloser{bzip2.NewReader(br), nop}, nil
	}
	return readCloser{br, nop}, nil
}

type PkgFile struct {
	Path    string
	Info    *Package
	Install []byte
	Mtree   []byte
}

type Entry struct {
	Header *tar.Header
	Reader io.Reader
}

func ParsePkgInfo(data []byte) (*Package, error) {
	p := &Package{}
	for _, line := range strings.Split(string(data), "\n") {
		key, value, ok := strings.Cut(line, " = ")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}
		switch key {
		case "pkgname":
			p.Name = value
		case "pkgbase":
			p.Base = value
		case "pkgver":
			p.Version = value
		case "pkgdesc":
			p.Desc = value
		case "url":
			p.URL = value
		case "builddate":
			p.BuildDate = unixTime(value)
		case "packager":
			p.Packager = value
		case "size":
			p.Size, _ = strconv.ParseInt(value, 10, 64)
		case "arch":
			p.Arch = value
		case "license":
			p.Licenses = append(p.Licenses, value)
		case "group":
			p.Groups = append(p.Groups, value)
		case "depend":
			p.Depends = append(p.Depends, value)
		case "optdepend":
			p.OptDepends = append(p.OptDepends, value)
		case "provides":
			p.Provides = append(p.Provides, value)
		case "conflict":
			p.Conflicts = append(p.Conflicts, value)
		case "replaces":
			p.Replaces = append(p.Replaces, value)
		case "backup":
			p.BackupList = append(p.BackupList, value)
		case "xdata":
			p.XData = append(p.XData, value)
		}
	}
	if p.Name == "" || p.Version == "" {
		return nil, errors.New("the .PKGINFO has no pkgname or pkgver")
	}
	return p, nil
}

func isMeta(name string) bool {
	return strings.HasPrefix(name, ".") && !strings.Contains(strings.TrimPrefix(name, "./"), "/")
}

func OpenPkgFile(path string) (*PkgFile, error) {
	pf := &PkgFile{Path: path}
	err := pf.Walk(func(h *tar.Header, r io.Reader) error {
		name := strings.TrimPrefix(h.Name, "./")
		if !isMeta(name) {
			if pf.Info != nil {
				return io.EOF
			}
			return nil
		}
		data, err := io.ReadAll(io.LimitReader(r, 64<<20))
		if err != nil {
			return err
		}
		switch name {
		case ".PKGINFO":
			pf.Info, err = ParsePkgInfo(data)
			return err
		case ".INSTALL":
			pf.Install = data
		case ".MTREE":
			pf.Mtree = data
		}
		return nil
	}, true)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if pf.Info == nil {
		return nil, fmt.Errorf("%s: no .PKGINFO", path)
	}
	return pf, nil
}

func (pf *PkgFile) Walk(fn func(h *tar.Header, r io.Reader) error, includeMeta bool) error {
	f, err := os.Open(pf.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	d, err := Decompress(f)
	if err != nil {
		return err
	}
	defer d.Close()
	tr := tar.NewReader(d)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(h.Name, "./")
		if name == "" || name == "." {
			continue
		}
		if !includeMeta && isMeta(name) {
			continue
		}
		if err := fn(h, tr); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

func (pf *PkgFile) Files() ([]string, error) {
	var files []string
	err := pf.Walk(func(h *tar.Header, r io.Reader) error {
		name := strings.TrimPrefix(h.Name, "./")
		if h.Typeflag == tar.TypeDir && !strings.HasSuffix(name, "/") {
			name += "/"
		}
		files = append(files, name)
		return nil
	}, false)
	return files, err
}
