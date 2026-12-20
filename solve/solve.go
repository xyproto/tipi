package solve

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/xyproto/tipi/alpm"
)

type Repos interface {
	Get(name string) *alpm.Package
	Providers(dep alpm.Dep) []*alpm.Package
	All() []*alpm.Package
}

type Request struct {
	Install   []string
	Files     []*alpm.PkgFile
	Remove    []string
	Upgrade   bool
	Recursive bool
	Cascade   bool
	AsDeps    bool
	Needed    bool
	Holds     map[string]bool
	HoldPkg   []string
	NoDeps    bool
	Force     bool
	DepFiles  []*alpm.PkgFile
	Refresh   []string
	Prefer    []string
	Only      bool
}

func Candidate(repos Repos, name string, prefer []string, only bool) *alpm.Package {
	for _, r := range prefer {
		if p := repos.Get(r + "/" + name); p != nil {
			return p
		}
	}
	if only {
		return nil
	}
	return repos.Get(name)
}

type Block struct {
	By   string
	Need string
	Held *alpm.Package
	Cand *alpm.Package
}

type Item struct {
	Pkg    *alpm.Package
	File   *alpm.PkgFile
	Old    *alpm.Package
	Reason int
	Why    string
}

type Removal struct {
	Pkg *alpm.Package
	Why string
}

type Plan struct {
	Install []*Item
	Remove  []*Removal
	Notes   []string
}

type Error struct {
	Problems []string
	Blocks   []Block
}

func (e *Error) Error() string {
	return strings.Join(e.Problems, "\n")
}

type solver struct {
	req      *Request
	local    *alpm.DB
	repos    Repos
	plan     *Plan
	planned  map[string]*Item
	removed  map[string]*Removal
	problems []string
	blocks   []Block
}

func Solve(local *alpm.DB, repos Repos, req *Request) (*Plan, error) {
	s := &solver{req: req, local: local, repos: repos, plan: &Plan{}, planned: make(map[string]*Item), removed: make(map[string]*Removal)}
	if req.Holds == nil {
		req.Holds = make(map[string]bool)
	}
	for _, name := range req.Remove {
		p := local.Get(name)
		if p == nil {
			s.problems = append(s.problems, fmt.Sprintf("%s is not installed", name))
			continue
		}
		s.remove(p, "requested")
	}
	upToDate := func(p *alpm.Package) bool {
		old := local.Get(p.Name)
		return req.Needed && old != nil && old.Version == p.Version
	}
	for _, f := range req.Files {
		if upToDate(f.Info) {
			continue
		}
		s.add(&Item{Pkg: f.Info, File: f, Why: "requested"}, true)
	}
	for _, f := range req.DepFiles {
		if upToDate(f.Info) {
			continue
		}
		s.add(&Item{Pkg: f.Info, File: f, Why: "compat libraries"}, false)
	}
	for _, t := range req.Refresh {
		if p := s.repos.Get(t); p != nil {
			s.add(&Item{Pkg: p, Why: "replaces Tiny Hat's build"}, false)
		}
	}
	for _, t := range req.Install {
		p := s.find(t)
		if p == nil {
			s.problems = append(s.problems, fmt.Sprintf("no package or provider named %s", t))
			continue
		}
		if upToDate(p) {
			continue
		}
		if req.Holds[p.Name] && local.Get(p.Name) != nil {
			s.problems = append(s.problems, fmt.Sprintf("%s is held (tipi unhold %s)", p.Name, p.Name))
			continue
		}
		s.add(&Item{Pkg: p, Why: "requested"}, true)
	}
	if req.Upgrade {
		s.sysupgrade()
	}
	if !req.NoDeps {
		s.resolveDeps()
	}
	s.conflicts()
	if req.Recursive {
		s.recursive()
	}
	s.checkRemovals()
	if len(s.problems) > 0 {
		return nil, &Error{s.problems, s.blocks}
	}
	s.order()
	for _, r := range s.removed {
		s.plan.Remove = append(s.plan.Remove, r)
	}
	sort.Slice(s.plan.Remove, func(i, j int) bool { return s.plan.Remove[i].Pkg.Name < s.plan.Remove[j].Pkg.Name })
	return s.plan, nil
}

func (s *solver) find(target string) *alpm.Package {
	if p := s.repos.Get(target); p != nil {
		return p
	}
	d := alpm.ParseDep(target)
	if p := s.repos.Get(d.Name); p != nil && d.SatisfiedBy(p) {
		return p
	}
	provs := s.repos.Providers(d)
	if len(provs) == 0 {
		return nil
	}
	for _, p := range provs {
		if s.local.Get(p.Name) != nil {
			return p
		}
	}
	if len(provs) > 1 {
		var names []string
		for _, p := range provs {
			names = append(names, p.Repo+"/"+p.Name)
		}
		s.plan.Notes = append(s.plan.Notes, fmt.Sprintf("%s is provided by %s; %s/%s was chosen", target, strings.Join(names, ", "), provs[0].Repo, provs[0].Name))
	}
	return provs[0]
}

func (s *solver) add(it *Item, explicit bool) {
	name := it.Pkg.Name
	if prev := s.planned[name]; prev != nil {
		return
	}
	it.Old = s.local.Get(name)
	if it.Old != nil {
		it.Reason = it.Old.Reason
		if explicit && !s.req.AsDeps {
			it.Reason = 0
		}
	} else if !explicit || s.req.AsDeps {
		it.Reason = 1
	}
	delete(s.removed, name)
	s.planned[name] = it
	s.plan.Install = append(s.plan.Install, it)
}

func (s *solver) essential(name string) bool {
	for _, h := range s.req.HoldPkg {
		if h == name && !s.req.Force {
			return true
		}
	}
	return false
}

func (s *solver) remove(p *alpm.Package, why string) bool {
	if s.removed[p.Name] != nil {
		return false
	}
	if s.essential(p.Name) {
		s.problems = append(s.problems, fmt.Sprintf("%s is essential (HoldPkg) and is not removed", p.Name))
		return false
	}
	s.removed[p.Name] = &Removal{Pkg: p, Why: why}
	return true
}

func (s *solver) sysupgrade() {
	var held, names []string
	defer func() {
		if len(held) > 5 {
			s.plan.Notes = append(s.plan.Notes, fmt.Sprintf("%d held packages have newer versions (%s, ...); run \"tipi holds\" to list them", len(held), strings.Join(names[:3], ", ")))
			return
		}
		s.plan.Notes = append(s.plan.Notes, held...)
	}()
	for _, p := range s.local.Packages() {
		if s.planned[p.Name] != nil || s.removed[p.Name] != nil {
			continue
		}
		cand := Candidate(s.repos, p.Name, s.req.Prefer, s.req.Only)
		if cand == nil {
			continue
		}
		c := alpm.Vercmp(cand.Version, p.Version)
		if c <= 0 {
			continue
		}
		if s.req.Holds[p.Name] {
			names = append(names, p.Name)
			held = append(held, fmt.Sprintf("%s is held at %s (%s is available)", p.Name, p.Version, cand.Version))
			continue
		}
		s.add(&Item{Pkg: cand, Why: "upgrade from " + p.Version}, false)
	}
	for _, cand := range s.repos.All() {
		if s.req.Only && !slices.Contains(s.req.Prefer, cand.Repo) {
			continue
		}
		for _, r := range cand.Replaces {
			d := alpm.ParseDep(r)
			old := s.local.Get(d.Name)
			if old == nil || old.Name == cand.Name || s.removed[old.Name] != nil || s.req.Holds[old.Name] || !d.SatisfiedBy(old) {
				continue
			}
			if s.local.Get(cand.Name) != nil && s.planned[cand.Name] == nil {
				continue
			}
			s.add(&Item{Pkg: cand, Why: "replaces " + old.Name}, false)
			s.planned[cand.Name].Reason = old.Reason
			s.remove(old, "replaced by "+cand.Name)
		}
	}
}

func (s *solver) world() []*alpm.Package {
	var out []*alpm.Package
	for _, it := range s.plan.Install {
		out = append(out, it.Pkg)
	}
	for _, p := range s.local.Packages() {
		if s.planned[p.Name] == nil && s.removed[p.Name] == nil {
			out = append(out, p)
		}
	}
	return out
}

func satisfied(d alpm.Dep, world []*alpm.Package) bool {
	return slices.ContainsFunc(world, d.SatisfiedBy)
}

func (s *solver) resolveDeps() {
	for i := 0; i < len(s.plan.Install); i++ {
		it := s.plan.Install[i]
		for _, ds := range it.Pkg.Depends {
			d := alpm.ParseDep(ds)
			if satisfied(d, s.world()) || keyringNeedsPacman(it.Pkg.Name, d) {
				continue
			}
			p := s.repos.Get(d.Name)
			if p == nil || !d.SatisfiedBy(p) {
				p = nil
				provs := s.repos.Providers(d)
				if len(provs) > 0 {
					p = provs[0]
				}
			}
			if p == nil {
				s.problems = append(s.problems, fmt.Sprintf("%s needs %s, which no repository has", it.Pkg.Name, ds))
				continue
			}
			if s.req.Holds[p.Name] && s.local.Get(p.Name) != nil {
				s.problems = append(s.problems, fmt.Sprintf("%s needs %s, but %s is held at %s", it.Pkg.Name, ds, p.Name, s.local.Get(p.Name).Version))
				s.blocks = append(s.blocks, Block{By: it.Pkg.Name, Need: ds, Held: s.local.Get(p.Name), Cand: p})
				continue
			}
			s.add(&Item{Pkg: p, Why: "needed by " + it.Pkg.Name}, false)
		}
	}
}

func (s *solver) conflicts() {
	for _, it := range s.plan.Install {
		for _, cs := range it.Pkg.Conflicts {
			d := alpm.ParseDep(cs)
			for _, q := range s.world() {
				if q.Name == it.Pkg.Name || !d.SatisfiedBy(q) {
					continue
				}
				if other := s.planned[q.Name]; other != nil {
					s.problems = append(s.problems, fmt.Sprintf("%s and %s conflict with each other", it.Pkg.Name, q.Name))
					continue
				}
				s.remove(q, "conflicts with "+it.Pkg.Name)
			}
		}
		for _, q := range s.local.Packages() {
			if q.Name == it.Pkg.Name || s.removed[q.Name] != nil || s.planned[q.Name] != nil {
				continue
			}
			for _, cs := range q.Conflicts {
				if alpm.ParseDep(cs).SatisfiedBy(it.Pkg) {
					s.remove(q, "conflicts with "+it.Pkg.Name)
				}
			}
		}
	}
}

func (s *solver) requiredBy(name string, world []*alpm.Package) []string {
	p := s.local.Get(name)
	if p == nil {
		return nil
	}
	var out []string
	for _, q := range world {
		for _, ds := range q.Depends {
			d := alpm.ParseDep(ds)
			if keyringNeedsPacman(q.Name, d) {
				continue
			}
			if d.SatisfiedBy(p) && !satisfiedWithout(d, world, p) {
				out = append(out, q.Name)
			}
		}
	}
	return out
}

func satisfiedWithout(d alpm.Dep, world []*alpm.Package, without *alpm.Package) bool {
	for _, p := range world {
		if p.Name != without.Name && d.SatisfiedBy(p) {
			return true
		}
	}
	return false
}

func (s *solver) recursive() {
	for changed := true; changed; {
		changed = false
		world := s.world()
		for _, r := range s.removed {
			for _, ds := range r.Pkg.Depends {
				for _, cand := range s.local.Packages() {
					if s.removed[cand.Name] != nil || s.planned[cand.Name] != nil || cand.Reason != 1 || !alpm.ParseDep(ds).SatisfiedBy(cand) {
						continue
					}
					if s.essential(cand.Name) {
						continue
					}
					if len(s.requiredBy(cand.Name, world)) == 0 && s.remove(cand, "no longer needed (was needed by "+r.Pkg.Name+")") {
						changed = true
					}
				}
			}
		}
	}
}

func (s *solver) checkRemovals() {
	before := s.local.Packages()
	for changed := true; changed; {
		changed = false
		world := s.world()
		for _, q := range world {
			for _, ds := range q.Depends {
				d := alpm.ParseDep(ds)
				if satisfied(d, world) {
					continue
				}
				if s.planned[q.Name] == nil && !satisfied(d, before) {
					continue
				}
				if s.planned[q.Name] != nil && !s.req.NoDeps {
					continue
				}
				if s.req.Cascade && s.planned[q.Name] == nil && s.remove(q, "needs "+ds) {
					changed = true
					break
				}
				if s.planned[q.Name] == nil {
					s.problems = append(s.problems, fmt.Sprintf("%s needs %s, which would be removed (use --cascade to remove %s too)", q.Name, ds, q.Name))
				}
			}
		}
		if !changed {
			break
		}
	}
}

func (s *solver) order() {
	idx := make(map[string]int)
	for i, it := range s.plan.Install {
		idx[it.Pkg.Name] = i
	}
	visited := make(map[string]int)
	var out []*Item
	var visit func(it *Item)
	visit = func(it *Item) {
		if visited[it.Pkg.Name] != 0 {
			return
		}
		visited[it.Pkg.Name] = 1
		for _, ds := range it.Pkg.Depends {
			d := alpm.ParseDep(ds)
			for _, other := range s.plan.Install {
				if other != it && d.SatisfiedBy(other.Pkg) {
					visit(other)
					break
				}
			}
		}
		visited[it.Pkg.Name] = 2
		out = append(out, it)
	}
	for _, it := range s.plan.Install {
		visit(it)
	}
	s.plan.Install = out
}

func keyringNeedsPacman(name string, d alpm.Dep) bool {
	return d.Name == "pacman" && strings.HasSuffix(name, "-keyring")
}
