package abi

import (
	"debug/elf"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func TestScanSystemFiles(t *testing.T) {
	for _, p := range []string{"/usr/bin/ls", "/usr/lib/libc.so.6"} {
		if _, err := os.Stat(p); err != nil {
			t.Skipf("%s is missing", p)
		}
		f, names, err := ScanNames(p)
		if err != nil {
			t.Fatal(err)
		}
		if len(f.Needed) == 0 && f.Soname != "libc.so.6" {
			t.Errorf("%s: no DT_NEEDED found", p)
		}
		if len(f.Imports) == 0 {
			t.Errorf("%s: no imports found", p)
		}
		for _, imp := range f.Imports {
			if names[imp.Hash] == "" {
				t.Errorf("%s: an import has no name", p)
				break
			}
		}
	}
	libc, err := Scan("/usr/lib/libc.so.6")
	if err != nil {
		t.Skip(err)
	}
	if !libc.Versioned || !libc.Exports64(Key("printf", "")) || libc.Exports64(Key("printf", "NOPE_1")) {
		t.Error("libc should export printf, also unversioned")
	}
	if libc.Machine == elf.EM_X86_64 && !libc.Exports64(Key("memcpy", "GLIBC_2.14")) {
		t.Error("libc should export memcpy@GLIBC_2.14")
	}
}

func TestNotELF(t *testing.T) {
	if _, err := Scan("/etc/hostname"); err != ErrNotELF && !os.IsNotExist(err) {
		t.Errorf("expected ErrNotELF, got %v", err)
	}
}

func TestStrippedSectionsMatch(t *testing.T) {
	objcopy, err := exec.LookPath("llvm-objcopy")
	if err != nil {
		t.Skip("llvm-objcopy is not installed")
	}
	for _, p := range []string{"/usr/bin/ls", "/usr/lib/libc.so.6", "/usr/lib/libgtk-4.so.1", "/usr/bin/foot", "/usr/bin/go"} {
		if _, err := os.Stat(p); err != nil {
			continue
		}
		stripped := filepath.Join(t.TempDir(), filepath.Base(p))
		if b, err := exec.Command(objcopy, "--strip-sections", p, stripped).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", p, err, b)
		}
		a, err := Scan(p)
		if err != nil {
			t.Fatal(err)
		}
		b, err := Scan(stripped)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(a.Exports, b.Exports) || !slices.Equal(a.Imports, b.Imports) || !slices.Equal(a.Needed, b.Needed) || a.Versioned != b.Versioned {
			t.Errorf("%s: exports %d/%d, imports %d/%d, needed %d/%d", p, len(a.Exports), len(b.Exports), len(a.Imports), len(b.Imports), len(a.Needed), len(b.Needed))
		}
	}
}
