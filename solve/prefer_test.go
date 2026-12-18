package solve

import (
	"strings"
	"testing"

	"github.com/xyproto/tipi/alpm"
)

type repoFake []*alpm.Package

func (f repoFake) Get(name string) *alpm.Package {
	r, n, ok := strings.Cut(name, "/")
	for _, p := range f {
		if ok && p.Repo == r && p.Name == n || !ok && p.Name == name {
			return p
		}
	}
	return nil
}

func (f repoFake) Providers(d alpm.Dep) []*alpm.Package { return fakeRepos(f).Providers(d) }
func (f repoFake) All() []*alpm.Package                 { return f }

func TestPreferredUpgrades(t *testing.T) {
	extraDwl, mainDwl := pkg("dwl=0.9-95"), pkg("dwl=0.9-93")
	mainDwl.Repo = "main"
	mainCow := pkg("cowsay=2-1")
	mainCow.Repo = "main"
	repos := repoFake{extraDwl, pkg("foot=2-1"), mainDwl, mainCow}
	local := localDB(pkg("dwl=0.9-92"), pkg("foot=1-1"), pkg("cowsay=1-1"))
	if c := Candidate(repos, "dwl", []string{"main"}, false); c != mainDwl {
		t.Fatalf("candidate %+v", c)
	}
	if Candidate(repos, "foot", []string{"main"}, true) != nil {
		t.Fatal("only main was asked for")
	}
	plan, err := Solve(local, repos, &Request{Upgrade: true, Prefer: []string{"main"}, Only: true})
	if err != nil {
		t.Fatal(err)
	}
	if in, _ := names(plan); in != "cowsay dwl" {
		t.Fatalf("plan %q", in)
	}
	for _, it := range plan.Install {
		if it.Pkg.Repo != "main" {
			t.Errorf("%s from %s", it.Pkg.Name, it.Pkg.Repo)
		}
	}
	plan, err = Solve(local, repos, &Request{Upgrade: true, Prefer: []string{"main"}})
	if err != nil {
		t.Fatal(err)
	}
	if in, _ := names(plan); in != "cowsay dwl foot" {
		t.Fatalf("plan %q", in)
	}
}
