# tipi

The Tiny Package Installer, the package manager for [Tiny Hat](https://github.com/xyproto/tinyhat).

### Build

    CGO_ENABLED=0 go build

For a static 32-bit build without SSE:

    GOOS=linux GOARCH=386 GO386=softfloat CGO_ENABLED=0 go build

### Usage

    tipi update                     download the repository databases that changed (ranks the mirrors weekly)
    tipi install NAME|FILE...       resolve, show the plan, download, check signatures and the ABI, install
                                    (TINYBUILDs build from source; alpine/NAME and arch/NAME pick the source)
    tipi remove [-s] [--cascade] NAME...
    tipi autoremove                 remove dependencies that nothing needs anymore
    tipi upgrade                    download the databases and upgrade the installed packages
    tipi distupgrade                upgrade Tiny Hat itself (the base layer, zsync from GitHub); also dist-upgrade
    tipi distrollback               go back to the Tiny Hat version before the last distupgrade
    tipi clean                      remove cached package files of versions that are not installed
    tipi downgrade NAME=VERSION     from the cache or the Arch archive; the package is then held
    tipi hold|unhold NAME...
    tipi generations | rollback [N] | recover
    tipi reconcile                  after the first start of a new base: restore what was changed before it
    tipi keys | key add REPO FPR | key remove FPR
    tipi build [DIR] [--on HOST] [--install]   TINYBUILD (makep) or PKGBUILD (makepkg)
    tipi build NAME...              from the Arch PKGBUILD or the AUR, with a time and disk estimate first
    tipi search WORD... | list | info (show) | files | owner
    tipi mirrors | online           rank the mirrors; check that the package servers can be reached

The pacman forms work too: `-S`, `-Sy`, `-Syu`, `-Ss`, `-Si`, `-Sc`, `-U`, `-R`, `-Rs`, `-Rns`, `-Rc`, `-Q`, `-Qq`,
`-Qi`, `-Ql`, `-Qo`, `-Qdt` and `-Qdtt`, and apt's `show`, `dist-upgrade`, `full-upgrade`, `--assume-yes` and `--simulate`.

    tipi needs FILE | why NAME | breaks NAME | check | scan
    tipi zsyncmake FILE [URL] | zsync URL.zsync -i SEED -o OUT
    tipi abisig [--headers] PKGDIR NAME | abidiff OLD.abi NEW.abi   function signature tables

* `-r ROOT` works on another root (the host's configuration, keyring and package cache are used when the root has none)
* `-n` is for dry run
* `-y` does not ask

tipi reads `/etc/tipi.conf` (pacman.conf format; `/etc/pacman.conf` when there is none) and writes pacman's local database, so
`tipi install pacman` gives a working pacman next to it, with its keyring set up.

* **Progress:** pacman's ILoveCandy bars for database and package downloads (one line per parallel download, and a
  total) and for each package change; `Color` in tipi.conf colors them.
* **Keyrings:** read from the keyring packages' files; no gnupg directory, so keyring packages need no pacman.
* **Tiny Hat's own builds yield when needed:** when a new package needs another version of a library that a Tiny Hat
  build holds, tipi makes a `NAME-compat` package with just the missing libraries (in `/var/lib/tinyhat/compat`);
  when a package needs another version of a held package, or the ABI check finds symbols that Tiny Hat's build
  leaves out, tipi offers the repository's build instead (Python brings its site packages along).
* **Old CPUs:** on 32-bit x86, packages whose programs need SSE2, or CX8 for Go and Rust, are offered as source builds
  from their Arch PKGBUILD (or the AUR), with an estimate, optionally built on a USB drive.

### How the dependency database works

`tipi scan` reads the dynamic segment of each ELF file, so section-stripped files work too. It records the soname,
`DT_NEEDED`, `RPATH`/`RUNPATH`, the interpreter, and a 64-bit hash of each exported and imported symbol (with its symbol version).
The records take 2–4 KiB per file, compressed.
The checks resolve libraries the way `ld.so` does (`RPATH`, `$ORIGIN`, `RUNPATH`, `ld.so.conf`, nested roots such as `/usr/lib/alpine`) and bind symbols as `glibc` does.

### General info

* License: BSD-3-Clause
* Version: 0.3.0
