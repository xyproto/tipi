package abi

import (
	"debug/elf"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func headerFixture(t *testing.T, header string) map[string]uint64 {
	dir := t.TempDir()
	inc := filepath.Join(dir, "usr", "include", "demo")
	if err := os.MkdirAll(inc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inc, "demo.h"), []byte(header), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inc, "broken.h"), []byte("#error only demo.h\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := HeaderSignatures(&HeaderJob{Dir: dir, Class: elf.ELFCLASS64, Machine: elf.EM_X86_64, Tmp: t.TempDir(),
		Exports: map[string]string{"same": "", "param": "", "grow": "", "hidden": "", "counter": "", "undeclared": ""}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Included != 1 || res.Declared != 5 {
		t.Fatalf("included %d headers, declared %d", res.Included, res.Declared)
	}
	return res.Sigs
}

func TestHeaderSignatures(t *testing.T) {
	if _, err := exec.LookPath("clang"); err != nil || runtime.GOARCH != "amd64" {
		t.Skip("needs clang on x86_64")
	}
	v1 := headerFixture(t, "struct pub { int a; };\nstruct opaque;\nint same(int);\nint param(int);\nint grow(struct pub *);\nint hidden(struct opaque *);\nextern int counter;\n")
	v2 := headerFixture(t, "struct pub { int a; long b; };\nstruct opaque;\ntypedef int myint;\nmyint same(const int);\nint param(long);\nint grow(struct pub *);\nint hidden(void *);\nextern int counter;\n")
	for name, changed := range map[string]bool{"same": false, "param": true, "grow": true, "hidden": false, "counter": false} {
		if (v1[name] != v2[name]) != changed {
			t.Errorf("%s: changed is %v, want %v", name, v1[name] != v2[name], changed)
		}
	}
}
