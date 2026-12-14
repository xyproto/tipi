package txn

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

type Store struct {
	Dir string
}

func (s *Store) path(hash string) string {
	return filepath.Join(s.Dir, hash[:2], hash[2:])
}

func (s *Store) Has(hash string) bool {
	_, err := os.Lstat(s.path(hash))
	return err == nil
}

func (s *Store) Keep(src, hash string) error {
	dst := s.path(hash)
	if _, err := os.Lstat(dst); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	err := os.Link(src, dst)
	if err == nil || errors.Is(err, fs.ErrExist) {
		return nil
	}
	if !errors.Is(err, syscall.EXDEV) && !errors.Is(err, syscall.EPERM) && !errors.Is(err, syscall.EMLINK) {
		return err
	}
	return copyFile(src, dst)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".part"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

func (s *Store) Restore(hash, dst string) error {
	src := s.path(hash)
	if _, err := os.Lstat(src); err != nil {
		return err
	}
	tmp := dst + ".tipi-new"
	os.Remove(tmp)
	if err := copyFile(src, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

func (s *Store) Prune(keep map[string]bool) (int, int64, error) {
	n, size := 0, int64(0)
	err := filepath.WalkDir(s.Dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		hash := filepath.Base(filepath.Dir(p)) + d.Name()
		if keep[hash] {
			return nil
		}
		if fi, err := d.Info(); err == nil {
			size += fi.Size()
		}
		n++
		return os.Remove(p)
	})
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	return n, size, err
}
