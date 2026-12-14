# tipi

The Tiny Package Installer, the package manager for [Tiny Hat](https://github.com/xyproto/tinyhat).

### Build

    CGO_ENABLED=0 go build

For a static 32-bit build without SSE:

    GOOS=linux GOARCH=386 GO386=softfloat CGO_ENABLED=0 go build

### Usage

    tipi update                     download the repository databases that changed
    tipi install NAME|FILE...       resolve, show the plan, download, check signatures and the ABI, install
    tipi remove [-s] [--cascade] NAME...
    tipi upgrade [--base|--packages] the Tiny Hat base layer (zsync from GitHub) and all packages
    tipi downgrade NAME=VERSION     from the cache or the Arch archive; the package is then held
    tipi hold|unhold NAME...
    tipi generations | rollback [N] | recover
    tipi reconcile                  after the first start of a new base: restore what was changed before it
    tipi keys | key add REPO FPR | key remove FPR
    tipi build [DIR] [--on HOST] [--install]   TINYBUILD (makep) or PKGBUILD (makepkg)
    tipi search WORD... | list | info | files | owner
    tipi needs FILE | why NAME | breaks NAME | check | scan
    tipi zsyncmake FILE [URL] | zsync URL.zsync -i SEED -o OUT
    tipi abisig [--headers] PKGDIR NAME | abidiff OLD.abi NEW.abi   function signature tables

* `-r ROOT` works on another root (the host's configuration, keyring and package cache are used when the root has none)
* `-n` is for dry run
* `-y` does not ask

tipi reads `/etc/pacman.conf` and writes pacman's local database, so pacman can keep working along side it.

### How the dependency database works

`tipi scan` reads the dynamic segment of each ELF file, so section-stripped files work too. It records the soname,
`DT_NEEDED`, `RPATH`/`RUNPATH`, the interpreter, and a 64-bit hash of each exported and imported symbol (with its symbol version).
The records take 2–4 KiB per file, compressed.
The checks resolve libraries the way `ld.so` does (`RPATH`, `$ORIGIN`, `RUNPATH`, `ld.so.conf`, nested roots such as `/usr/lib/alpine`) and bind symbols as `glibc` does.

### General info

* License: BSD-3-Clause
* Version: 0.2.0
