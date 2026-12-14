package txn

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type Kind byte

const (
	Absent  Kind = '-'
	File    Kind = 'f'
	Symlink Kind = 'l'
	Dir     Kind = 'd'
)

type State struct {
	Kind   Kind
	Mode   fs.FileMode
	UID    int
	GID    int
	Mtime  int64
	Hash   string
	Target string
}

func (s State) Same(o State) bool {
	if s.Kind != o.Kind {
		return false
	}
	switch s.Kind {
	case File:
		return s.Hash == o.Hash && s.Mode == o.Mode
	case Symlink:
		return s.Target == o.Target
	case Dir:
		return s.Mode == o.Mode
	}
	return true
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func Capture(path string) (State, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return State{Kind: Absent}, nil
	}
	if err != nil {
		return State{}, err
	}
	s := State{Mode: fi.Mode().Perm() | fi.Mode()&(fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky), Mtime: fi.ModTime().Unix()}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		s.UID, s.GID = int(st.Uid), int(st.Gid)
	}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		s.Kind = Symlink
		s.Target, err = os.Readlink(path)
	case fi.IsDir():
		s.Kind = Dir
	case fi.Mode().IsRegular():
		s.Kind = File
		s.Hash, err = hashFile(path)
	default:
		return State{}, fmt.Errorf("%s is neither a file, a directory nor a symlink", path)
	}
	return s, err
}

func (s State) encode() string {
	return strings.Join([]string{string(s.Kind), strconv.FormatUint(uint64(s.Mode), 8), strconv.Itoa(s.UID),
		strconv.Itoa(s.GID), strconv.FormatInt(s.Mtime, 10), s.Hash, strconv.Quote(s.Target)}, "\t")
}

func decodeState(fields []string) (State, error) {
	if len(fields) != 7 || len(fields[0]) != 1 {
		return State{}, errors.New("bad state")
	}
	var s State
	s.Kind = Kind(fields[0][0])
	mode, err := strconv.ParseUint(fields[1], 8, 32)
	if err != nil {
		return s, err
	}
	s.Mode = fs.FileMode(mode)
	if s.UID, err = strconv.Atoi(fields[2]); err != nil {
		return s, err
	}
	if s.GID, err = strconv.Atoi(fields[3]); err != nil {
		return s, err
	}
	if s.Mtime, err = strconv.ParseInt(fields[4], 10, 64); err != nil {
		return s, err
	}
	s.Hash = fields[5]
	s.Target, err = strconv.Unquote(fields[6])
	return s, err
}

func setMeta(path string, s State, root bool) error {
	if root {
		if err := os.Lchown(path, s.UID, s.GID); err != nil {
			return err
		}
	}
	if s.Kind == Symlink {
		return nil
	}
	if err := os.Chmod(path, s.Mode); err != nil {
		return err
	}
	if s.Mtime != 0 && s.Kind == File {
		t := time.Unix(s.Mtime, 0)
		return os.Chtimes(path, t, t)
	}
	return nil
}

func removePath(path string) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.IsDir() {
		err := os.Remove(path)
		if err != nil && (errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST)) {
			return nil
		}
		return err
	}
	return os.Remove(path)
}

func ensureParent(path string) error {
	return os.MkdirAll(filepath.Dir(path), 0o755)
}
