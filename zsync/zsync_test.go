package zsync

import (
	"bytes"
	"context"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func randomData(seed int64, n int) []byte {
	r := rand.New(rand.NewSource(seed))
	b := make([]byte, n)
	r.Read(b)
	return b
}

func serve(t *testing.T, dir string) *httptest.Server {
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	t.Cleanup(srv.Close)
	return srv
}

func TestSyncReusesSeed(t *testing.T) {
	dir := t.TempDir()
	old := randomData(1, 3_000_000)
	var nw []byte
	nw = append(nw, old[:1_000_000]...)
	nw = append(nw, []byte("inserted bytes shift everything after them")...)
	nw = append(nw, randomData(2, 50_000)...)
	nw = append(nw, old[1_000_000:2_500_000]...)
	nw = append(nw, old[2_600_000:]...)
	os.WriteFile(filepath.Join(dir, "old.img"), old, 0o644)
	os.WriteFile(filepath.Join(dir, "new.img"), nw, 0o644)
	var ctl bytes.Buffer
	if err := Make(filepath.Join(dir, "new.img"), "new.img", &ctl); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "new.img.zsync"), ctl.Bytes(), 0o644)
	srv := serve(t, dir)
	z := &Client{}
	c, err := z.FetchControl(context.Background(), srv.URL+"/new.img.zsync")
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "got.img")
	start := time.Now()
	res, err := z.Sync(context.Background(), c, []string{filepath.Join(dir, "old.img")}, out)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(out)
	if !bytes.Equal(got, nw) {
		t.Fatal("the result differs from the new file")
	}
	t.Logf("reused %d, downloaded %d of %d bytes in %v", res.Reused, res.Downloaded, len(nw), time.Since(start))
	if res.Downloaded > 120_000 {
		t.Errorf("downloaded too much: %d", res.Downloaded)
	}
	res, err = z.Sync(context.Background(), c, nil, out+"2")
	if err != nil || res.Downloaded < int64(len(nw)) {
		t.Fatalf("without a seed: %v %+v", err, res)
	}
}

func TestCompatibleWithZsyncmake(t *testing.T) {
	bin, err := exec.LookPath("zsyncmake")
	if err != nil {
		t.Skip("zsyncmake is not installed")
	}
	dir := t.TempDir()
	data := randomData(3, 700_001)
	os.WriteFile(filepath.Join(dir, "f.bin"), data, 0o644)
	cmd := exec.Command(bin, "-u", "f.bin", "-o", "f.bin.zsync", "f.bin")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	srv := serve(t, dir)
	z := &Client{}
	c, err := z.FetchControl(context.Background(), srv.URL+"/f.bin.zsync")
	if err != nil {
		t.Fatal(err)
	}
	seed := filepath.Join(t.TempDir(), "seed")
	os.WriteFile(seed, data[:600_000], 0o644)
	res, err := z.Sync(context.Background(), c, []string{seed}, filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Reused < 500_000 {
		t.Errorf("reused only %d bytes with zsyncmake's file (Hash-Lengths %d,%d,%d)", res.Reused, c.SeqMatches, c.RsumBytes, c.ChecksumLen)
	}
}

func TestParseRejectsGarbage(t *testing.T) {
	if _, err := Parse(bytes.NewReader([]byte("zsync: 0.6.2\nBlocksize: 1000\nLength: 5\n\n"))); err == nil {
		t.Error("a block size that is not a power of two was accepted")
	}
}
