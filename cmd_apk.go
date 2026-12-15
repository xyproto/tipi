package main

import (
	"fmt"
	"os"
	"slices"
	"syscall"
)

const apkUsage = `apk add PACKAGE...    install packages (tipi install)
apk del PACKAGE...    remove packages (tipi remove)
apk update            download the latest package lists (tipi update)
apk upgrade           upgrade the installed packages (tipi upgrade)
apk search WORD       search for packages (tipi search)
apk info [PACKAGE]    show information about a package, or list the installed packages
apk info -L PACKAGE   list the files in an installed package

These work on all packages: Tiny Hat, Arch Linux and Alpine Linux. Other apk commands go to the
apk of the Alpine Linux in /usr/lib/alpine. See tipi --help.
`

func (a *app) apkArgs(raw []string) []string {
	if len(raw) == 0 {
		fmt.Print(apkUsage)
		os.Exit(0)
	}
	cmd, rest := raw[0], raw[1:]
	switch cmd {
	case "add":
		return append([]string{"install"}, rest...)
	case "del":
		return append([]string{"remove"}, rest...)
	case "update", "upgrade", "search":
		return raw
	case "info":
		if i := slices.Index(rest, "-L"); i >= 0 {
			return append([]string{"files"}, slices.Delete(slices.Clone(rest), i, i+1)...)
		}
		if len(rest) == 0 {
			return []string{"list"}
		}
		return raw
	case "help", "-h", "--help":
		fmt.Print(apkUsage)
		os.Exit(0)
	}
	if why := a.alpineWhyNot(); why != "" {
		fail("apk %s needs Alpine Linux, but %s", cmd, why)
	}
	args := append([]string{alpineTool, "--apk"}, raw...)
	if os.Geteuid() != 0 {
		args = append([]string{"/usr/bin/doas"}, args...)
	}
	err := syscall.Exec(args[0], args, os.Environ())
	fail("%v", err)
	return nil
}
