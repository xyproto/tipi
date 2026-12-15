package solve

import (
	"strings"
	"testing"
	"time"

	"github.com/xyproto/tipi/alpm"
)

type fakeRepos []*alpm.Package

func (f fakeRepos) Get(name string) *alpm.Package {
	for _, p := range f {
		if p.Name == name {
			return p
		}
	}
	return nil
}

func (f fakeRepos) Providers(d alpm.Dep) []*alpm.Package {
	var out []*alpm.Package
	for _, p := range f {
		if d.SatisfiedBy(p) {
			out = append(out, p)
		}
	}
	return out
}

func (f fakeRepos) All() []*alpm.Package { return f }

func pkg(spec string, depends ...string) *alpm.Package {
	name, ver, _ := strings.Cut(spec, "=")
	p := &alpm.Package{Name: name, Version: ver, Repo: "core"}
	for _, d := range depends {
		switch {
		case strings.HasPrefix(d, "provides:"):
			p.Provides = append(p.Provides, d[9:])
		case strings.HasPrefix(d, "conflicts:"):
			p.Conflicts = append(p.Conflicts, d[10:])
		case strings.HasPrefix(d, "replaces:"):
			p.Replaces = append(p.Replaces, d[9:])
		default:
			p.Depends = append(p.Depends, d)
		}
	}
	return p
}

func localDB(pkgs ...*alpm.Package) *alpm.DB {
	db := alpm.Empty()
	for _, p := range pkgs {
		db.Add(p)
	}
	return db
}

func names(p *Plan) (string, string) {
	var in, out []string
	for _, it := range p.Install {
		in = append(in, it.Pkg.Name)
	}
	for _, r := range p.Remove {
		out = append(out, r.Pkg.Name)
	}
	return strings.Join(in, " "), strings.Join(out, " ")
}

func TestInstallWithDepsInOrder(t *testing.T) {
	repos := fakeRepos{pkg("app=1-1", "libfoo>=2", "sh"), pkg("libfoo=2-1", "glibc"), pkg("bash=5-1", "provides:sh", "glibc"), pkg("glibc=2.40-1")}
	p, err := Solve(localDB(pkg("glibc=2.40-1")), repos, &Request{Install: []string{"app"}})
	if err != nil {
		t.Fatal(err)
	}
	if in, _ := names(p); in != "libfoo bash app" {
		t.Fatalf("got %q", in)
	}
	if p.Install[2].Reason != 0 || p.Install[0].Reason != 1 {
		t.Error("install reasons are wrong")
	}
}

func TestMissingDepAndVersion(t *testing.T) {
	repos := fakeRepos{pkg("app=1-1", "libfoo>=3"), pkg("libfoo=2-1")}
	_, err := Solve(localDB(), repos, &Request{Install: []string{"app"}})
	if err == nil || !strings.Contains(err.Error(), "libfoo>=3") {
		t.Fatalf("expected a missing dependency, got %v", err)
	}
}

func TestSysupgradeHoldsReplacesConflicts(t *testing.T) {
	local := localDB(pkg("a=1-1"), pkg("b=1-1"), pkg("oldname=1-1"), pkg("tinyhat-newer=9-1"), pkg("held=1-1"))
	repos := fakeRepos{pkg("a=2-1"), pkg("b=1-1"), pkg("newname=2-1", "replaces:oldname", "conflicts:oldname"),
		pkg("tinyhat-newer=5-1"), pkg("held=2-1")}
	p, err := Solve(local, repos, &Request{Upgrade: true, Holds: map[string]bool{"held": true}})
	if err != nil {
		t.Fatal(err)
	}
	in, out := names(p)
	if in != "a newname" || out != "oldname" {
		t.Fatalf("got install %q remove %q", in, out)
	}
	if !strings.Contains(strings.Join(p.Notes, "\n"), "held is held") {
		t.Errorf("no note about the hold: %v", p.Notes)
	}
}

func TestRemoveChecksDependents(t *testing.T) {
	lib := pkg("lib=1-1")
	app := pkg("app=1-1", "lib")
	_, err := Solve(localDB(lib, app), fakeRepos{}, &Request{Remove: []string{"lib"}})
	if err == nil || !strings.Contains(err.Error(), "app needs lib") {
		t.Fatalf("expected a dependent error, got %v", err)
	}
	p, err := Solve(localDB(lib, app), fakeRepos{}, &Request{Remove: []string{"lib"}, Cascade: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, out := names(p); out != "app lib" {
		t.Fatalf("cascade removed %q", out)
	}
}

func TestRecursiveRemoval(t *testing.T) {
	dep := pkg("dep=1-1")
	dep.Reason = 1
	shared := pkg("shared=1-1")
	shared.Reason = 1
	app := pkg("app=1-1", "dep", "shared")
	other := pkg("other=1-1", "shared")
	p, err := Solve(localDB(dep, shared, app, other), fakeRepos{}, &Request{Remove: []string{"app"}, Recursive: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, out := names(p); out != "app dep" {
		t.Fatalf("recursive removal removed %q", out)
	}
}

func TestHoldPkg(t *testing.T) {
	_, err := Solve(localDB(pkg("glibc=2-1")), fakeRepos{}, &Request{Remove: []string{"glibc"}, HoldPkg: []string{"glibc"}})
	if err == nil {
		t.Fatal("glibc was removable")
	}
}

func TestRecursiveKeepsEssential(t *testing.T) {
	glibc := pkg("glibc=2-1")
	glibc.Reason = 1
	app := pkg("app=1-1", "glibc")
	done := make(chan struct{})
	go func() {
		defer close(done)
		p, err := Solve(localDB(glibc, app), fakeRepos{}, &Request{Remove: []string{"app"}, Recursive: true, HoldPkg: []string{"glibc"}})
		if err != nil {
			t.Error(err)
			return
		}
		if _, out := names(p); out != "app" {
			t.Errorf("removed %q", out)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the solver does not stop")
	}
}

func TestUnmetBeforeIsNotBlamed(t *testing.T) {
	local := localDB(pkg("gcc-libs=16-1", "libasan"), pkg("tty-solitaire=1-1"), pkg("jq=1-1", "oniguruma"), pkg("oniguruma=6-1"))
	plan, err := Solve(local, fakeRepos{}, &Request{Remove: []string{"tty-solitaire"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Remove) != 1 {
		t.Fatalf("plan %+v", plan)
	}
	if _, err := Solve(local, fakeRepos{}, &Request{Remove: []string{"oniguruma"}}); err == nil {
		t.Fatal("removing a needed package was allowed")
	}
}

func TestNeededSkipsUpToDate(t *testing.T) {
	local := localDB(pkg("jq=1-1"), pkg("sl=1-1"))
	repos := fakeRepos{pkg("jq=1-1"), pkg("sl=2-1")}
	plan, err := Solve(local, repos, &Request{Install: []string{"jq", "sl"}, Needed: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Install) != 1 || plan.Install[0].Pkg.Name != "sl" {
		t.Fatalf("plan %+v", plan.Install)
	}
}

func TestHeldBlockIsReported(t *testing.T) {
	local := localDB(pkg("python=3.15.0-1"))
	repos := fakeRepos{pkg("python=3.14.2-1"), pkg("python-foo=1-1", "python<3.15")}
	_, err := Solve(local, repos, &Request{Install: []string{"python-foo"}, Holds: map[string]bool{"python": true}})
	se, ok := err.(*Error)
	if !ok || len(se.Blocks) != 1 || se.Blocks[0].Held.Name != "python" || se.Blocks[0].Cand.Version != "3.14.2-1" || se.Blocks[0].By != "python-foo" {
		t.Fatalf("want one block by python-foo on held python, got %v", err)
	}
	plan, err := Solve(local, repos, &Request{Install: []string{"python-foo"}, Refresh: []string{"python"}, Holds: map[string]bool{}})
	if err != nil {
		t.Fatal(err)
	}
	got := ""
	for _, it := range plan.Install {
		got += it.Pkg.Name + "=" + it.Pkg.Version + " "
	}
	if got != "python=3.14.2-1 python-foo=1-1 " && got != "python-foo=1-1 python=3.14.2-1 " {
		t.Fatalf("plan: %s", got)
	}
}

func TestKeyringNeedsNoPacman(t *testing.T) {
	repos := fakeRepos{pkg("archlinux-keyring=20261201-1", "pacman"), pkg("pacman=7.1.0-1")}
	plan, err := Solve(localDB(), repos, &Request{Install: []string{"archlinux-keyring"}})
	if err != nil {
		t.Fatal(err)
	}
	if in, _ := names(plan); in != "archlinux-keyring" {
		t.Fatalf("pacman should not be pulled in by a keyring: %s", in)
	}
	plan, err = Solve(localDB(), fakeRepos{pkg("pacman-contrib=1-1", "pacman"), pkg("pacman=7.1.0-1")}, &Request{Install: []string{"pacman-contrib"}})
	if err != nil {
		t.Fatal(err)
	}
	if in, _ := names(plan); !strings.Contains(" "+in+" ", " pacman ") {
		t.Fatalf("pacman-contrib needs pacman: %s", in)
	}
}
