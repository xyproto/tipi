package alpm

import (
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

func TestVercmp(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0", "1.0", 0}, {"1.0", "1.1", -1}, {"1.1", "1.0", 1}, {"1.0a", "1.0", -1}, {"1.0", "1.0a", 1},
		{"1.0alpha", "1.0beta", -1}, {"1.0", "1.0.1", -1}, {"1.0.1", "1.0", 1}, {"1:1.0", "2.0", 1},
		{"1.0-1", "1.0-2", -1}, {"1.0-2", "1.0", 0}, {"1.0", "1.0-2", 0}, {"010", "10", 0}, {"1.0", "1_0", 0},
		{"1..0", "1.0", 1}, {"1.0rc1", "1.0", -1}, {"2.4.0-1", "2.4.0.1-1", -1}, {"1:1.0-1", "0:1.0-1", 1},
		{"5.40.0-1", "5.40-1", 1}, {"0.9.9.1", "0.9.10", -1},
	}
	for _, c := range cases {
		if got := Vercmp(c.a, c.b); got != c.want {
			t.Errorf("Vercmp(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestDeps(t *testing.T) {
	p := &Package{Name: "foo", Version: "2.0-1", Provides: []string{"libfoo.so=1-64", "bar", "baz=3"}}
	for s, want := range map[string]bool{
		"foo": true, "foo>=2": true, "foo<2": false, "bar": true, "bar>=1": false, "baz>=2": true,
		"libfoo.so=1-64": true, "libfoo.so": true, "qux": false, "foo=2.0": true,
	} {
		if got := ParseDep(s).SatisfiedBy(p); got != want {
			t.Errorf("%s: got %v", s, got)
		}
	}
	if d := ParseDep("python>=3.14: for scripts"); d.Name != "python" || d.Op != GE || d.Version != "3.14" || d.Desc != "for scripts" {
		t.Errorf("bad parse %+v", d)
	}
}

func TestVercmpAgainstPacman(t *testing.T) {
	bin, err := exec.LookPath("vercmp")
	if err != nil {
		t.Skip("pacman's vercmp is not installed")
	}
	parts := []string{"1", "1.0", "1.0.1", "1.0a", "1.0.a", "1a", "1.a", "1..0", "1_0", "1.0rc1", "1.0-1", "1.0-2", "1:1.0",
		"2:0.1-1", "010", "10", "1.0~beta", "1.0+git", "1.0.0", "20261214", "1.2.3.r4.gabc", "1.2.3.r10.gdef", "a", "b1", "1.0b", ""}
	for _, a := range parts {
		for _, b := range parts {
			out, err := exec.Command(bin, a, b).Output()
			if err != nil {
				continue
			}
			want, _ := strconv.Atoi(strings.TrimSpace(string(out)))
			if got := Vercmp(a, b); got != want {
				t.Errorf("Vercmp(%q, %q) = %d, pacman says %d", a, b, got, want)
			}
		}
	}
}
