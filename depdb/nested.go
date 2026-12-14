package depdb

import (
	"debug/elf"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/xyproto/tipi/abi"
)

var loaderName = regexp.MustCompile(`^ld-(linux|musl)[^/]*\.so(\.[0-9]+)*$|^ld\.so(\.[0-9]+)*$`)

type archKey struct {
	class   elf.Class
	machine elf.Machine
}

func keyOf(f *abi.File) archKey {
	return archKey{f.Class, f.Machine}
}

func (db *DB) findNestedRoots() {
	seen := make(map[string]bool)
	db.loaderArch = make(map[string]archKey)
	db.runnable = make(map[archKey]bool)
	for p, f := range db.byPath {
		base := path.Base(p)
		if strings.HasPrefix(base, "libc.so") || strings.HasPrefix(base, "libc.musl") {
			db.runnable[keyOf(f)] = true
		}
		if !loaderName.MatchString(base) {
			continue
		}
		db.runnable[keyOf(f)] = true
		dir := path.Dir(p)
		for _, suffix := range []string{"/usr/lib64", "/usr/lib", "/lib64", "/lib32", "/lib"} {
			if strings.HasSuffix(dir, suffix) {
				n := strings.TrimSuffix(dir, suffix)
				if n != "" && n != "/usr" && !seen[n] {
					seen[n] = true
					db.nested = append(db.nested, n)
					db.loaderArch[n] = keyOf(f)
				}
				break
			}
		}
	}
	sort.Slice(db.nested, func(i, j int) bool { return len(db.nested[i]) > len(db.nested[j]) })
}

func (db *DB) nestedRootOf(p string) string {
	for _, n := range db.nested {
		if strings.HasPrefix(p, n+"/") {
			return n
		}
	}
	return ""
}

func (db *DB) nestedRootFor(f *abi.File) string {
	n := db.nestedRootOf(f.Path)
	if n != "" && db.loaderArch[n] != keyOf(f) {
		return ""
	}
	return n
}

func (db *DB) Runnable(f *abi.File) bool {
	return db.runnable[keyOf(f)]
}

func (db *DB) NestedRoots() []string {
	return db.nested
}

func (db *DB) systemDirsIn(nested string) []string {
	db.liveMu.Lock()
	defer db.liveMu.Unlock()
	if dirs, ok := db.sysDirs[nested]; ok {
		return dirs
	}
	dirs := systemDirs(hostPath(db.Root, nested))
	db.sysDirs[nested] = dirs
	return dirs
}

func (db *DB) packageLib(needer *abi.File, soname string) *abi.File {
	p := db.packages[db.owner[needer.Path]]
	if p == nil {
		return nil
	}
	for _, f := range p.Files {
		if f != needer && f.SameArch(needer) && (f.Soname == soname || path.Base(f.Path) == soname) {
			return f
		}
	}
	return nil
}
