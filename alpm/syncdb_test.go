package alpm

import (
	"os"
	"testing"
)

func TestReadHostSyncDB(t *testing.T) {
	path := "/var/lib/pacman/sync/core.db"
	if _, err := os.Stat(path); err != nil {
		t.Skip("no core.db")
	}
	db, err := ReadSyncDB("core", path)
	if err != nil {
		t.Fatal(err)
	}
	g := db.Get("glibc")
	if g == nil || g.SHA256 == "" || g.Filename == "" || len(db.Packages()) < 100 {
		t.Fatalf("core.db looks wrong: %d packages, glibc %+v", len(db.Packages()), g)
	}
	if len(db.Providers("sh")) == 0 {
		t.Error("nothing provides sh")
	}
}
