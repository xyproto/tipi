package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/xyproto/tipi/alpm"
)

func (a *app) pacmanOp(op string, rest []string) (string, bool) {
	if len(op) < 2 || op[0] != '-' || op[1] == '-' || !strings.ContainsRune("SRQU", rune(op[1])) {
		return "", false
	}
	has := func(c byte) bool { return strings.IndexByte(op[2:], c) >= 0 }
	for i := 2; i < len(op); i++ {
		if !strings.ContainsRune("yuscilonqdte", rune(op[i])) {
			fail("unknown option: %s (tipi understands -S, -Sy, -Syu, -Ss, -Si, -Sc, -R, -Rs, -Rns, -Rc, -Q, -Qi, -Ql, -Qo, -Qu, -Qdt, -Qdtt and -U)", op)
		}
	}
	switch op[1] {
	case 'S':
		switch {
		case has('s'):
			return "search", true
		case has('i'):
			return "info", true
		case has('c'):
			return "clean", true
		case has('u'):
			return "upgrade", true
		case has('y') && len(rest) == 0:
			return "update", true
		}
		a.refresh = a.refresh || has('y')
		return "install", true
	case 'R':
		a.recursive = a.recursive || has('s')
		a.cascade = a.cascade || has('c')
		return "remove", true
	case 'Q':
		a.quiet = a.quiet || has('q')
		switch {
		case has('d') && strings.Count(op, "t") > 1:
			return "orphans-all", true
		case has('d') && has('t'):
			return "orphans", true
		case has('i'):
			return "info", true
		case has('l'):
			return "files", true
		case has('o'):
			return "owner", true
		case has('u'):
			return "outdated", true
		}
		return "list", true
	}
	return "install", true
}

func depGraph(pkgs []*alpm.Package, optional bool) map[*alpm.Package][]*alpm.Package {
	byName := map[string][]*alpm.Package{}
	for _, p := range pkgs {
		byName[p.Name] = append(byName[p.Name], p)
		for _, pv := range p.Provides {
			n := alpm.ParseDep(pv).Name
			byName[n] = append(byName[n], p)
		}
	}
	graph := map[*alpm.Package][]*alpm.Package{}
	for _, p := range pkgs {
		deps := p.Depends
		if optional {
			deps = append(append([]string{}, deps...), p.OptDepends...)
		}
		for _, d := range deps {
			dep := alpm.ParseDep(d)
			for _, q := range byName[dep.Name] {
				if q != p && dep.SatisfiedBy(q) {
					graph[p] = append(graph[p], q)
				}
			}
		}
	}
	return graph
}

func (a *app) orphanNames(leavesOnly, optional bool) []string {
	pkgs := a.alpm().Packages()
	graph := depGraph(pkgs, optional)
	needed := map[*alpm.Package]bool{}
	if leavesOnly {
		for _, deps := range graph {
			for _, q := range deps {
				needed[q] = true
			}
		}
	} else {
		var queue []*alpm.Package
		for _, p := range pkgs {
			if p.Reason == 0 {
				needed[p] = true
				queue = append(queue, p)
			}
		}
		for len(queue) > 0 {
			p := queue[0]
			queue = queue[1:]
			for _, q := range graph[p] {
				if !needed[q] {
					needed[q] = true
					queue = append(queue, q)
				}
			}
		}
	}
	var orphans []string
	for _, p := range pkgs {
		if p.Reason != 0 && !needed[p] {
			orphans = append(orphans, p.Name)
		}
	}
	sort.Strings(orphans)
	return orphans
}

func (a *app) orphansCmd(optional bool) int {
	for _, n := range a.orphanNames(true, optional) {
		fmt.Println(n)
	}
	return 0
}

func (a *app) autoremoveCmd() int {
	orphans := a.orphanNames(false, true)
	if len(orphans) == 0 {
		fmt.Println("Nothing to remove: every package was installed by name or is needed by one.")
		return 0
	}
	a.recursive = true
	return a.removeCmd(orphans)
}

func (a *app) cleanCmd() int {
	installed := map[string]bool{}
	for _, p := range a.alpm().Packages() {
		installed[p.Name+"-"+p.Version] = true
	}
	c := a.cfg()
	removed, freed := 0, int64(0)
	for _, dir := range c.CacheDirs {
		files, _ := filepath.Glob(filepath.Join(c.Root, dir, "*.pkg.tar.*"))
		for _, f := range files {
			base := filepath.Base(f)
			if strings.HasSuffix(base, ".sig") {
				continue
			}
			name := base[:strings.Index(base, ".pkg.tar.")]
			if i := strings.LastIndexByte(name, '-'); i > 0 && installed[name[:i]] {
				continue
			}
			fi, err := os.Stat(f)
			if err != nil {
				continue
			}
			if a.dryRun {
				fmt.Println(f)
				continue
			}
			if os.Remove(f) == nil {
				os.Remove(f + ".sig")
				removed++
				freed += fi.Size()
			}
		}
	}
	if !a.dryRun {
		fmt.Printf("Removed %d cached package files that are not installed (%.1f MiB).\n", removed, float64(freed)/(1<<20))
	}
	return 0
}
