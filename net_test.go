package main

import (
	"strings"
	"testing"
)

const sampleMirrorlist = `##
## Arch Linux repository mirrorlist
##

## Worldwide
#Server = https://geo.mirror.pkgbuild.com/$repo/os/$arch

## Germany
#Server = http://mirror.example.de/archlinux/$repo/os/$arch
#Server = https://mirror.example.de/archlinux/$repo/os/$arch

## Norway
#Server = http://mirror.example.no/archlinux/$repo/os/$arch
#Server = https://mirror.example.no/archlinux/$repo/os/$arch
#Server = https://mirror.example.ru/archlinux/$repo/os/$arch
`

func TestMirrorCandidates(t *testing.T) {
	got := strings.Join(mirrorCandidates(sampleMirrorlist, "Norway"), " ")
	want := "https://geo.mirror.pkgbuild.com/$repo/os/$arch https://mirror.example.de/archlinux/$repo/os/$arch https://mirror.example.no/archlinux/$repo/os/$arch"
	if got != want {
		t.Fatalf("got %s", got)
	}
	long := sampleMirrorlist + strings.Repeat("\n## Elsewhere\n#Server = https://other.example.com/$repo/os/$arch\n", 1)
	for range 30 {
		long += "#Server = https://x.example.org/$repo/os/$arch\n"
	}
	got = strings.Join(mirrorCandidates(long, "Norway"), " ")
	if strings.Contains(got, "example.de") || strings.Contains(got, "other.example") || !strings.Contains(got, "example.no") {
		t.Fatalf("only Norway and Worldwide expected with a long list, got %s", got)
	}
}

func TestCandyBar(t *testing.T) {
	var b candyBar
	if got := b.draw(0, 12, false); got != "[c  o  o  o  ]" && got != "[C  o  o  o  ]" {
		t.Fatalf("0%%: %q", got)
	}
	if got := b.draw(50, 12, false); !strings.HasPrefix(got, "[------") {
		t.Fatalf("50%%: %q", got)
	}
	if got := b.draw(100, 12, false); got != "[------------]" {
		t.Fatalf("100%%: %q", got)
	}
}

func TestOtherMirrors(t *testing.T) {
	data := "## Norway\n#Server = https://a.example/$repo\n#Server = http://b.example/$repo\nServer = https://c.example/$repo\n#Server = https://d.ru/$repo\n#Server = https://a.example/$repo\n"
	got := otherMirrors(data, 10)
	if len(got) != 2 {
		t.Fatalf("got %v", got)
	}
	for _, u := range got {
		if !strings.HasPrefix(u, "https://") || strings.Contains(u, ".ru/") {
			t.Fatalf("bad mirror %s", u)
		}
	}
	if len(otherMirrors(data, 1)) != 1 {
		t.Fatal("limit not applied")
	}
}
