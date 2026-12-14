package depdb

import (
	"bufio"
	"os"
	"path"
	"path/filepath"
	"strings"
)

func hostPath(root, p string) string {
	return filepath.Join(root, filepath.FromSlash(p))
}

type linkView interface {
	link(sysPath string) (target string, isLink bool, exists bool, known bool)
}

func evalInRoot(root, p string) (string, bool) {
	return evalWith(root, "", p, nil)
}

func evalWith(root, nested, p string, view linkView) (string, bool) {
	p = path.Clean("/" + p)
	for hops := 0; hops < 40; hops++ {
		parts := strings.Split(strings.TrimPrefix(p, "/"), "/")
		cur := "/"
		restarted := false
		for i, part := range parts {
			if part == "" {
				continue
			}
			next := path.Join(cur, part)
			var target string
			var isLink bool
			known := false
			if view != nil {
				var exists bool
				target, isLink, exists, known = view.link(path.Join("/", nested, next))
				if known && !exists {
					return "", false
				}
			}
			if !known {
				fi, err := os.Lstat(hostPath(root, next))
				if err != nil {
					return "", false
				}
				if fi.Mode()&os.ModeSymlink != 0 {
					isLink = true
					if target, err = os.Readlink(hostPath(root, next)); err != nil {
						return "", false
					}
				}
			}
			if isLink {
				rest := strings.Join(parts[i+1:], "/")
				if strings.HasPrefix(target, "/") {
					p = path.Clean(path.Join(target, rest))
				} else {
					p = path.Clean(path.Join(cur, target, rest))
				}
				restarted = true
				break
			}
			cur = next
		}
		if !restarted {
			return cur, true
		}
	}
	return "", false
}

func ldSoConf(root string) []string {
	var dirs []string
	seen := make(map[string]bool)
	var read func(file string, depth int)
	read = func(file string, depth int) {
		if depth > 8 || seen[file] {
			return
		}
		seen[file] = true
		f, err := os.Open(hostPath(root, file))
		if err != nil {
			return
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if i := strings.IndexByte(line, '#'); i >= 0 {
				line = strings.TrimSpace(line[:i])
			}
			if line == "" {
				continue
			}
			if rest, ok := strings.CutPrefix(line, "include"); ok && (rest == "" || rest[0] == ' ' || rest[0] == '\t') {
				for _, pattern := range strings.Fields(rest) {
					if !strings.HasPrefix(pattern, "/") {
						pattern = path.Join(path.Dir(file), pattern)
					}
					matches, _ := filepath.Glob(hostPath(root, pattern))
					for _, m := range matches {
						rel, err := filepath.Rel(root, m)
						if err == nil {
							read("/"+filepath.ToSlash(rel), depth+1)
						}
					}
				}
				continue
			}
			for _, d := range strings.FieldsFunc(line, func(r rune) bool { return r == ':' || r == ',' || r == ' ' || r == '\t' }) {
				dirs = append(dirs, path.Clean(d))
			}
		}
	}
	read("/etc/ld.so.conf", 0)
	return dirs
}

func systemDirs(root string) []string {
	dirs := ldSoConf(root)
	dirs = append(dirs, "/lib", "/usr/lib", "/lib64", "/usr/lib64", "/lib32", "/usr/lib32")
	var out []string
	seen := make(map[string]bool)
	for _, d := range dirs {
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	return out
}
