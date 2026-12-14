package depdb

import (
	"archive/tar"
	"bufio"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/xyproto/tipi/abi"
	"github.com/xyproto/tipi/alpm"
)

func ScanPkgFile(pf *alpm.PkgFile, tmp string) (*Package, error) {
	out := &Package{Format: formatVersion, Name: pf.Info.Name, Version: pf.Info.Version, Links: make(map[string]string)}
	dir, err := os.MkdirTemp(tmp, "scan-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	err = pf.Walk(func(h *tar.Header, r io.Reader) error {
		name := "/" + strings.TrimSuffix(strings.TrimPrefix(h.Name, "./"), "/")
		switch h.Typeflag {
		case tar.TypeSymlink:
			out.Links[name] = h.Linkname
			return nil
		case tar.TypeReg:
		default:
			return nil
		}
		if strings.HasPrefix(name, "/"+SigPrefix) && strings.HasSuffix(name, ".abi") {
			out.addSigs(r)
			return nil
		}
		if h.Size < 64 {
			return nil
		}
		br := bufio.NewReaderSize(r, 4096)
		magic, _ := br.Peek(4)
		if !bytes.Equal(magic, []byte("\x7fELF")) {
			return nil
		}
		tmpFile := filepath.Join(dir, "elf")
		f, err := os.Create(tmpFile)
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, br); err != nil {
			f.Close()
			return err
		}
		f.Close()
		af, err := abi.Scan(tmpFile)
		os.Remove(tmpFile)
		if err != nil {
			return nil
		}
		af.Path = name
		out.Files = append(out.Files, af)
		return nil
	}, false)
	return out, err
}
