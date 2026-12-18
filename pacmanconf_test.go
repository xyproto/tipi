package main

import "testing"

func TestPacmanConfCandy(t *testing.T) {
	got := string(pacmanConf([]byte("[options]\nCheckSpace\n\n[core]\n")))
	if got != "[options]\nILoveCandy\nCheckSpace\n\n[core]\n" {
		t.Fatalf("got %q", got)
	}
	same := "[options]\nILoveCandy\n"
	if string(pacmanConf([]byte(same))) != same {
		t.Fatal("ILoveCandy added twice")
	}
}

func TestPacmanConfWithoutSourceRepos(t *testing.T) {
	conf := "[options]\nCheckSpace\n\n[core]\nInclude = /etc/pacman.d/mirrorlist\n\n[main]\nServer = git+https://github.com/xyproto/tinyhat\nPath = packages\nDisabled\n\n[off]\nDisabled\nServer = https://example.org\n\n[aur]\nInclude = /etc/pacman.d/mirrorlist\n"
	want := "[options]\nILoveCandy\nCheckSpace\n\n[core]\nInclude = /etc/pacman.d/mirrorlist\n\n[aur]\nInclude = /etc/pacman.d/mirrorlist\n"
	if got := string(pacmanConf([]byte(conf))); got != want {
		t.Fatalf("got %q", got)
	}
}

func TestRepoEnableDisable(t *testing.T) {
	conf := "[core]\nInclude = x\n\n[main]\nServer = git+https://example.org\nDisabled\n\n[extra]\nInclude = x\n"
	on, found, changed := setDisabled(conf, "main", false)
	if !found || !changed || on != "[core]\nInclude = x\n\n[main]\nServer = git+https://example.org\n\n[extra]\nInclude = x\n" {
		t.Fatalf("enable: %q", on)
	}
	if _, _, changed := setDisabled(on, "main", false); changed {
		t.Error("enabled twice")
	}
	off, _, changed := setDisabled(on, "main", true)
	if !changed || off != "[core]\nInclude = x\n\n[main]\nDisabled\nServer = git+https://example.org\n\n[extra]\nInclude = x\n" {
		t.Fatalf("disable: %q", off)
	}
	if _, found, _ := setDisabled(conf, "nosuch", true); found {
		t.Error("found a missing repository")
	}
}
