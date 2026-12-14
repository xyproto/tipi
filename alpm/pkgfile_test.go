package alpm

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPkgFileRoundTrip(t *testing.T) {
	var path string
	for _, p := range []string{"/var/cache/pacman/pkg/bash-5.3.20-1-x86_64.pkg.tar.zst", "/home/alexander/clones/tinyhat/build/repo/bash-5.3.20-2-x86_64.pkg.tar.zst"} {
		if _, err := os.Stat(p); err == nil {
			path = p
			break
		}
	}
	if path == "" {
		t.Skip("no bash package file")
	}
	pf, err := OpenPkgFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if pf.Info.Name != "bash" || pf.Mtree == nil || len(pf.Info.Depends) == 0 || len(pf.Info.BackupList) == 0 {
		t.Fatalf("bad package info: %+v", pf.Info)
	}
	files, err := pf.Files()
	if err != nil || len(files) < 10 {
		t.Fatalf("files: %v %d", err, len(files))
	}
	root := t.TempDir()
	pf.Info.Files = files
	pf.Info.Backup = map[string]string{pf.Info.BackupList[0]: "0123"}
	if err := WriteLocal(root, pf.Info, pf.Mtree, pf.Install); err != nil {
		t.Fatal(err)
	}
	db, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	got := db.Get("bash")
	if got == nil || got.Version != pf.Info.Version || len(got.Depends) != len(pf.Info.Depends) {
		t.Fatalf("read back: %+v", got)
	}
	if err := got.LoadFiles(); err != nil || len(got.Files) != len(files) || got.Backup[pf.Info.BackupList[0]] != "0123" {
		t.Fatalf("files read back: %v %d/%d", err, len(got.Files), len(files))
	}
	if db.Owner("/usr/bin/bash") == nil {
		t.Error("no owner for /usr/bin/bash")
	}
	if _, err := os.Stat(filepath.Join(root, "var/lib/pacman/local/bash-"+pf.Info.Version+"/mtree")); err != nil {
		t.Error(err)
	}
}
