package repo

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

type Repo struct {
	Name     string
	Servers  []string
	SigLevel []string
	Source   string
	Branch   string
	Path     string
	Disabled bool
}

type Config struct {
	Root        string
	Arch        string
	CacheDirs   []string
	DBPath      string
	HoldPkg     []string
	IgnorePkg   []string
	IgnoreGroup []string
	NoUpgrade   []string
	NoExtract   []string
	SigLevel    []string
	LocalSig    []string
	Repos       []*Repo
	AllRepos    []*Repo
	WorkDir     string
	Parallel    int
	Color       bool
}

func hostArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "386":
		return "i686"
	case "arm64":
		return "aarch64"
	}
	return runtime.GOARCH
}

func (c *Config) host(p string) string {
	return filepath.Join(c.Root, strings.TrimPrefix(p, "/"))
}

func (c *Config) hostOrOuter(p string) string {
	if in := c.host(p); exists(in) || c.Root == "/" {
		return in
	}
	return p
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func LoadConfig(root, path string) (*Config, error) {
	c := &Config{Root: root, Parallel: 4, SigLevel: []string{"Required", "DatabaseOptional"}}
	if path == "" {
		path = c.hostOrOuter("/etc/tipi.conf")
		if !exists(path) {
			path = c.hostOrOuter("/etc/pacman.conf")
		}
	}
	if err := c.parse(path, ""); err != nil {
		return nil, err
	}
	if c.Arch == "" || c.Arch == "auto" {
		c.Arch = machineArch(root)
	}
	if len(c.CacheDirs) == 0 {
		c.CacheDirs = []string{"/var/cache/pacman/pkg/"}
	}
	if c.DBPath == "" {
		c.DBPath = "/var/lib/pacman/"
	}
	c.WorkDir = c.host("/var/cache/tipi")
	c.AllRepos = c.Repos
	c.Repos = nil
	for _, r := range c.AllRepos {
		for i, s := range r.Servers {
			s = strings.ReplaceAll(s, "$repo", r.Name)
			r.Servers[i] = strings.ReplaceAll(s, "$arch", c.Arch)
		}
		if len(r.SigLevel) == 0 {
			r.SigLevel = c.SigLevel
		}
		if r.IsSource() && r.Branch == "" {
			r.Branch = "main"
		}
		if !r.Disabled {
			c.Repos = append(c.Repos, r)
		}
	}
	return c, nil
}

func (c *Config) Use(names []string) error {
	want := make(map[string]bool)
	for _, n := range names {
		found := false
		for _, r := range c.AllRepos {
			found = found || r.Name == n
		}
		if !found {
			return fmt.Errorf("there is no repository named %s in the configuration", n)
		}
		want[n] = true
	}
	c.Repos = nil
	for _, r := range c.AllRepos {
		if !r.Disabled || want[r.Name] {
			c.Repos = append(c.Repos, r)
		}
	}
	return nil
}

func (c *Config) Repo(name string) *Repo {
	for _, r := range c.Repos {
		if r.Name == name {
			return r
		}
	}
	return nil
}

func (r *Repo) IsSource() bool {
	return r.Source != ""
}

func (r *Repo) Location() string {
	if r.IsSource() {
		return "git+" + r.Source + " (" + r.Branch + ")"
	}
	if len(r.Servers) > 0 {
		return r.Servers[0]
	}
	return ""
}

func machineArch(root string) string {
	if data, err := os.ReadFile(filepath.Join(root, "etc", "os-release")); err == nil {
		for line := range strings.SplitSeq(string(data), "\n") {
			if v, ok := strings.CutPrefix(line, "VARIANT_ID="); ok {
				switch strings.Trim(v, `"`) {
				case "i486":
					return "i486"
				case "i686", "tinyhat32":
					return "i686"
				}
			}
		}
	}
	return hostArch()
}

func (c *Config) parse(path, section string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	var cur *Repo
	if section != "" && section != "options" {
		for _, r := range c.Repos {
			if r.Name == section {
				cur = r
			}
		}
	}
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = line[1 : len(line)-1]
			cur = nil
			if section != "options" {
				cur = &Repo{Name: section}
				c.Repos = append(c.Repos, cur)
			}
			continue
		}
		key, value, _ := strings.Cut(line, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if key == "Include" {
			matches, _ := filepath.Glob(c.host(value))
			if len(matches) == 0 && c.Root != "/" {
				matches, _ = filepath.Glob(value)
			}
			for _, m := range matches {
				if err := c.parse(m, section); err != nil {
					return err
				}
			}
			continue
		}
		if cur != nil {
			switch key {
			case "Server":
				if u, ok := strings.CutPrefix(value, "git+"); ok {
					cur.Source = u
					continue
				}
				cur.Servers = append(cur.Servers, value)
			case "Branch":
				cur.Branch = value
			case "Path":
				cur.Path = strings.Trim(value, "/")
			case "Disabled":
				cur.Disabled = true
			case "SigLevel":
				cur.SigLevel = strings.Fields(value)
			}
			continue
		}
		switch key {
		case "Architecture":
			c.Arch = strings.Fields(value + " auto")[0]
		case "CacheDir":
			c.CacheDirs = append(c.CacheDirs, value)
		case "DBPath":
			c.DBPath = value
		case "HoldPkg":
			c.HoldPkg = append(c.HoldPkg, strings.Fields(value)...)
		case "IgnorePkg":
			c.IgnorePkg = append(c.IgnorePkg, strings.Fields(value)...)
		case "IgnoreGroup":
			c.IgnoreGroup = append(c.IgnoreGroup, strings.Fields(value)...)
		case "NoUpgrade":
			c.NoUpgrade = append(c.NoUpgrade, strings.Fields(value)...)
		case "NoExtract":
			c.NoExtract = append(c.NoExtract, strings.Fields(value)...)
		case "SigLevel":
			c.SigLevel = strings.Fields(value)
		case "LocalFileSigLevel":
			c.LocalSig = strings.Fields(value)
		case "Color":
			c.Color = true
		case "ParallelDownloads":
			if n, err := strconv.Atoi(value); err == nil && n > 0 {
				c.Parallel = n
			}
		}
	}
	return sc.Err()
}

func (c *Config) SyncDir() string {
	return c.host(filepath.Join(c.DBPath, "sync"))
}

func (c *Config) CacheDir() string {
	return c.host(c.CacheDirs[0])
}

func (r *Repo) PackagesRequireSig() bool {
	return level(r.SigLevel, "Package")
}

func (r *Repo) DatabaseRequiresSig() bool {
	return level(r.SigLevel, "Database")
}

func level(levels []string, what string) bool {
	required := false
	for _, l := range levels {
		switch l {
		case "Required", what + "Required":
			required = true
		case "Optional", "Never", what + "Optional", what + "Never":
			required = false
		case "TrustAll", what + "TrustAll":
		}
	}
	return required
}
