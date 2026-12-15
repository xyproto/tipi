package txn

import (
	"archive/tar"
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/xyproto/tipi/alpm"
	"golang.org/x/sys/unix"
)

type System struct {
	Root            string
	StateDir        string
	Store           *Store
	KeepGenerations int
	NoScripts       bool
	NoHooks         bool
	Log             io.Writer
	Progress        func(action, name string, i, n int, frac float64)
	LockWait        time.Duration
	root            bool
	journalCrash    bool
}

func Open(root string) *System {
	state := filepath.Join(root, "var", "lib", "tipi")
	return &System{
		Root:            root,
		StateDir:        state,
		Store:           &Store{Dir: filepath.Join(state, "store")},
		KeepGenerations: 10,
		Log:             os.Stdout,
		root:            os.Geteuid() == 0,
	}
}

func (s *System) logf(format string, args ...any) {
	if s.Log != nil {
		fmt.Fprintf(s.Log, format+"\n", args...)
	}
}

func (s *System) host(p string) string {
	return filepath.Join(s.Root, filepath.FromSlash(strings.TrimPrefix(p, "/")))
}

func (s *System) lockPath() string {
	return filepath.Join(s.Root, "var", "lib", "pacman", "db.lck")
}

var ErrLocked = errors.New("another package manager is running (tipi or pacman); if not, remove var/lib/pacman/db.lck")

func (s *System) Lock() (func(), error) {
	if err := os.MkdirAll(filepath.Dir(s.lockPath()), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(s.lockPath(), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	deadline := time.Now().Add(s.LockWait)
	told := false
	for errors.Is(err, fs.ErrExist) {
		if s.staleLock() {
			os.Remove(s.lockPath())
		} else if time.Now().After(deadline) {
			return nil, ErrLocked
		} else {
			if !told {
				s.logf(":: waiting for another package operation to finish...")
				told = true
			}
			time.Sleep(time.Second)
		}
		f, err = os.OpenFile(s.lockPath(), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	}
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(f, "%d\n", os.Getpid())
	f.Close()
	return func() { os.Remove(s.lockPath()) }, nil
}

func (s *System) staleLock() bool {
	data, err := os.ReadFile(s.lockPath())
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return false
	}
	_, err = os.Stat(filepath.Join("/proc", strconv.Itoa(pid)))
	return errors.Is(err, fs.ErrNotExist)
}

func (s *System) step(action, name string, i, n int, frac float64) {
	if s.Progress != nil {
		s.Progress(action, name, i, n, frac)
	}
}

func action(in *Install) string {
	if in.old == nil {
		return "installing"
	}
	switch c := alpm.Vercmp(in.File.Info.Version, in.old.Version); {
	case c > 0:
		return "upgrading"
	case c < 0:
		return "downgrading"
	}
	return "reinstalling"
}

type Install struct {
	File   *alpm.PkgFile
	Reason int
	old    *alpm.Package
	files  []string
	sums   map[string]string
	step   func(float64)
}

type Plan struct {
	Command   string
	Remove    []*alpm.Package
	Install   []*Install
	Overwrite []string
	DBOnly    bool
}

type op struct {
	final string
	temp  string
	state State
	link  bool
}

func md5File(p string) string {
	f, err := os.Open(p)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func isDirEntry(f string) bool { return strings.HasSuffix(f, "/") }

func depth(p string) int { return strings.Count(strings.TrimSuffix(p, "/"), "/") }

type ConflictError struct {
	Lines []string
}

func (e *ConflictError) Error() string {
	return "file conflicts:\n  " + strings.Join(e.Lines, "\n  ")
}

func (s *System) Apply(plan *Plan) (*Generation, error) {
	unlock, err := s.Lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.recoverLocked(); err != nil {
		return nil, err
	}
	local, err := alpm.Open(s.Root)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if local == nil {
		local = alpm.Empty()
	}
	if err := local.LoadFiles(); err != nil {
		return nil, err
	}
	leaving := make(map[string]*alpm.Package)
	for _, p := range plan.Remove {
		leaving[p.Name] = p
	}
	for _, in := range plan.Install {
		if in.old = local.Get(in.File.Info.Name); in.old != nil {
			leaving[in.old.Name] = in.old
		}
		if in.files, err = in.File.Files(); err != nil {
			return nil, err
		}
	}
	if err := s.checkConflicts(plan, local, leaving); err != nil {
		return nil, err
	}
	if err := s.checkSpace(plan, leaving); err != nil {
		return nil, err
	}
	hooks := s.loadHooks()
	trig := s.triggers(plan, leaving)
	if err := s.runHooks(hooks, trig, "PreTransaction"); err != nil {
		return nil, err
	}
	rmScripts := make(map[string][]byte)
	for _, p := range plan.Remove {
		if data, err := os.ReadFile(filepath.Join(p.Dir(), "install")); err == nil {
			rmScripts[p.Name] = data
		}
		s.scriptletData(rmScripts[p.Name], "pre_remove", p.Version)
	}
	for _, in := range plan.Install {
		if in.old != nil {
			s.scriptletData(in.File.Install, "pre_upgrade", in.File.Info.Version, in.old.Version)
		} else {
			s.scriptletData(in.File.Install, "pre_install", in.File.Info.Version)
		}
	}

	if err := os.MkdirAll(s.generationsDir(), 0o755); err != nil {
		return nil, err
	}
	j, err := openJournal(s.journalPath())
	if err != nil {
		return nil, err
	}
	j.line("begin", strconv.FormatInt(time.Now().Unix(), 10), strconv.Quote(plan.Command))
	for _, p := range plan.Remove {
		j.line("pkg", "-", p.Name, p.Version, "")
	}
	for _, in := range plan.Install {
		old := ""
		if in.old != nil {
			old = in.old.Version
		}
		j.line("pkg", "+", in.File.Info.Name, old, in.File.Info.Version)
	}
	fail := func(err error) (*Generation, error) {
		j.close()
		if s.journalCrash {
			return nil, err
		}
		if rerr := s.undoJournal(); rerr != nil {
			return nil, fmt.Errorf("%w (and undoing it failed: %v)", err, rerr)
		}
		return nil, fmt.Errorf("%w (nothing was changed)", err)
	}
	total := len(plan.Remove) + len(plan.Install)
	for i, p := range plan.Remove {
		s.step("removing", p.Name, i+1, total, 0)
	}
	if err := s.removeFiles(j, plan, leaving); err != nil {
		return fail(err)
	}
	for i, p := range plan.Remove {
		if err := s.replaceEntry(j, p, nil, nil, nil); err != nil {
			return fail(err)
		}
		s.step("removing", p.Name, i+1, total, 1)
	}
	for i, in := range plan.Install {
		in.step = func(frac float64) { s.step(action(in), in.File.Info.Name, len(plan.Remove)+i+1, total, frac) }
		in.step(0)
		if !plan.DBOnly {
			if err := s.extract(j, in); err != nil {
				return fail(fmt.Errorf("%s: %w", in.File.Info.Name, err))
			}
		}
		info := *in.File.Info
		info.Files = in.files
		info.InstallDate = time.Now()
		info.Reason = in.Reason
		if in.old != nil {
			info.Reason = in.old.Reason
		}
		info.Validation = "sha256"
		info.Backup = make(map[string]string)
		for _, b := range info.BackupList {
			info.Backup[b] = in.sums[b]
		}
		if err := s.replaceEntry(j, in.old, &info, in.File.Mtree, in.File.Install); err != nil {
			return fail(err)
		}
		in.step(1)
	}
	syncFS(s.Root)
	j.line("commit")
	if err := j.close(); err != nil {
		return fail(err)
	}
	n, err := s.nextGeneration()
	if err != nil {
		return nil, err
	}
	gpath := filepath.Join(s.generationsDir(), strconv.Itoa(n))
	if err := os.Rename(s.journalPath(), gpath); err != nil {
		return nil, err
	}
	for _, in := range plan.Install {
		if in.old != nil {
			s.scriptletData(in.File.Install, "post_upgrade", in.File.Info.Version, in.old.Version)
		} else {
			s.scriptletData(in.File.Install, "post_install", in.File.Info.Version)
		}
	}
	for _, p := range plan.Remove {
		s.scriptletData(rmScripts[p.Name], "post_remove", p.Version)
	}
	s.ldconfig()
	s.runHooks(hooks, trig, "PostTransaction")
	s.pruneGenerations()
	g, err := readGeneration(gpath)
	if err == nil {
		g.Number = n
	}
	return g, err
}

var faultHook func(path string) error

func syncFS(root string) {
	f, err := os.Open(root)
	if err != nil {
		return
	}
	defer f.Close()
	if unix.Syncfs(int(f.Fd())) != nil {
		syscall.Sync()
	}
}

func (s *System) checkConflicts(plan *Plan, local *alpm.DB, leaving map[string]*alpm.Package) error {
	owner := make(map[string]string)
	for _, p := range local.Packages() {
		if leaving[p.Name] != nil {
			continue
		}
		for _, f := range p.Files {
			if !isDirEntry(f) {
				owner[f] = p.Name
			}
		}
	}
	oldFiles := make(map[string]bool)
	for _, p := range leaving {
		for _, f := range p.Files {
			oldFiles[strings.TrimSuffix(f, "/")] = true
		}
	}
	newOwner := make(map[string]string)
	var lines []string
	for _, in := range plan.Install {
		name := in.File.Info.Name
		for _, f := range in.files {
			if isDirEntry(f) {
				if o := owner[strings.TrimSuffix(f, "/")]; o != "" {
					lines = append(lines, fmt.Sprintf("%s: /%s is a directory here, but a file in %s", name, f, o))
				}
				continue
			}
			if o := newOwner[f]; o != "" {
				lines = append(lines, fmt.Sprintf("%s and %s both have /%s", o, name, f))
				continue
			}
			newOwner[f] = name
			if o := owner[f]; o != "" {
				lines = append(lines, fmt.Sprintf("%s: /%s is already owned by %s", name, f, o))
				continue
			}
			if oldFiles[f] || s.overwriteOK(plan, f) {
				continue
			}
			fi, err := os.Lstat(s.host(f))
			if err != nil {
				continue
			}
			if fi.IsDir() {
				lines = append(lines, fmt.Sprintf("%s: /%s is a directory on this system", name, f))
				continue
			}
			if inBackup(in.File.Info, f) {
				continue
			}
			lines = append(lines, fmt.Sprintf("%s: /%s exists on this system and belongs to no package", name, f))
		}
	}
	if len(lines) > 0 {
		sort.Strings(lines)
		return &ConflictError{lines}
	}
	return nil
}

func inBackup(p *alpm.Package, f string) bool {
	return slices.Contains(p.BackupList, f)
}

func (s *System) overwriteOK(plan *Plan, f string) bool {
	for _, g := range plan.Overwrite {
		if Glob(strings.TrimPrefix(g, "/"), f) {
			return true
		}
	}
	return false
}

func (s *System) checkSpace(plan *Plan, leaving map[string]*alpm.Package) error {
	var need int64
	for _, in := range plan.Install {
		need += in.File.Info.Size
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(s.Root, &st); err != nil {
		return nil
	}
	free := int64(st.Bavail) * int64(st.Bsize)
	if need+16<<20 > free {
		return fmt.Errorf("not enough free space: %d MiB needed, %d MiB free (the replaced files are kept for rollback until pruned)", need>>20+16, free>>20)
	}
	return nil
}

func (s *System) keepAndJournal(j *journal, p string) (State, error) {
	st, err := Capture(p)
	if err != nil {
		return st, err
	}
	if st.Kind == File {
		if err := s.Store.Keep(p, st.Hash); err != nil {
			return st, err
		}
	}
	return st, j.undo(p, st)
}

func (s *System) removeFiles(j *journal, plan *Plan, leaving map[string]*alpm.Package) error {
	keep := make(map[string]bool)
	for _, in := range plan.Install {
		for _, f := range in.files {
			keep[strings.TrimSuffix(f, "/")] = true
		}
	}
	local, _ := alpm.Open(s.Root)
	if local != nil {
		local.LoadFiles()
		for _, p := range local.Packages() {
			if leaving[p.Name] != nil {
				continue
			}
			for _, f := range p.Files {
				if isDirEntry(f) {
					keep[strings.TrimSuffix(f, "/")] = true
				}
			}
		}
	}
	type rm struct {
		path   string
		pacsav bool
	}
	var files []rm
	var dirs []string
	for _, p := range leaving {
		for _, f := range p.Files {
			clean := strings.TrimSuffix(f, "/")
			if keep[clean] {
				continue
			}
			if isDirEntry(f) {
				dirs = append(dirs, clean)
				continue
			}
			sum, isBackup := p.Backup[f]
			upgraded := false
			for _, in := range plan.Install {
				if in.old == p {
					upgraded = true
				}
			}
			save := isBackup && !upgraded && sum != "" && md5File(s.host(f)) != sum && md5File(s.host(f)) != ""
			files = append(files, rm{clean, save})
		}
	}
	sort.Slice(files, func(a, b int) bool { return files[a].path < files[b].path })
	sort.Slice(dirs, func(a, b int) bool { return depth(dirs[a]) > depth(dirs[b]) })
	if plan.DBOnly {
		return nil
	}
	for _, f := range files {
		if _, err := s.keepAndJournal(j, s.host(f.path)); err != nil {
			return err
		}
		if f.pacsav {
			if _, err := s.keepAndJournal(j, s.host(f.path)+".pacsave"); err != nil {
				return err
			}
		}
	}
	for _, d := range dirs {
		if _, err := s.keepAndJournal(j, s.host(d)); err != nil {
			return err
		}
	}
	if err := j.sync(); err != nil {
		return err
	}
	for _, f := range files {
		h := s.host(f.path)
		if f.pacsav {
			s.logf("warning: /%s was changed, so it is kept as /%s.pacsave", f.path, f.path)
			if err := os.Rename(h, h+".pacsave"); err != nil {
				return err
			}
			continue
		}
		if err := removePath(h); err != nil {
			return err
		}
	}
	for _, d := range dirs {
		if err := removePath(s.host(d)); err != nil {
			return err
		}
	}
	return nil
}

func (s *System) extract(j *journal, in *Install) error {
	info := in.File.Info
	backup := make(map[string]bool)
	for _, b := range info.BackupList {
		backup[b] = true
	}
	for _, f := range in.files {
		if !isDirEntry(f) {
			final := s.host(strings.TrimSuffix(f, "/"))
			j.line("t", strconv.Quote(final+".tipi-new"))
			if backup[f] {
				j.line("t", strconv.Quote(final+".pacnew.tipi-new"))
			}
		}
	}
	if err := j.sync(); err != nil {
		return err
	}
	var ops []op
	in.sums = make(map[string]string)
	temps := make(map[string]string)
	var made []string
	cleanup := func() {
		for _, o := range ops {
			if o.temp != "" {
				os.Remove(o.temp)
			}
		}
	}
	seen, every := 0, max(1, len(in.files)/50)
	err := in.File.Walk(func(h *tar.Header, r io.Reader) error {
		if seen++; in.step != nil && seen%every == 0 && seen < len(in.files) {
			in.step(float64(seen) / float64(len(in.files)))
		}
		name := strings.TrimPrefix(h.Name, "./")
		clean := strings.TrimSuffix(name, "/")
		final := s.host(clean)
		mode := fs.FileMode(h.Mode).Perm()
		if h.Mode&04000 != 0 {
			mode |= fs.ModeSetuid
		}
		if h.Mode&02000 != 0 {
			mode |= fs.ModeSetgid
		}
		if h.Mode&01000 != 0 {
			mode |= fs.ModeSticky
		}
		st := State{Mode: mode, UID: h.Uid, GID: h.Gid, Mtime: h.ModTime.Unix()}
		switch h.Typeflag {
		case tar.TypeDir:
			fi, err := os.Stat(final)
			if err == nil && fi.IsDir() {
				return nil
			}
			if err := ensureParentRecorded(final, &made); err != nil {
				return err
			}
			if err := os.Mkdir(final, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
			made = append(made, final)
			st.Kind = Dir
			ops = append(ops, op{final: final, state: st})
			return nil
		case tar.TypeReg, tar.TypeSymlink, tar.TypeLink:
		default:
			return fmt.Errorf("/%s: unsupported entry type %q", name, h.Typeflag)
		}
		if err := ensureParentRecorded(final, &made); err != nil {
			return err
		}
		if backup[clean] && h.Typeflag == tar.TypeReg {
			data, err := io.ReadAll(io.LimitReader(r, 64<<20))
			if err != nil {
				return err
			}
			sum := md5.Sum(data)
			in.sums[clean] = hex.EncodeToString(sum[:])
			r = bytes.NewReader(data)
			dest, skip := s.backupTarget(in, clean, final)
			if skip {
				return nil
			}
			final = dest
		}
		temp := final + ".tipi-new"
		os.Remove(temp)
		switch h.Typeflag {
		case tar.TypeSymlink:
			if err := os.Symlink(h.Linkname, temp); err != nil {
				return err
			}
			st.Kind, st.Target = Symlink, h.Linkname
		case tar.TypeLink:
			target := temps[strings.TrimPrefix(h.Linkname, "./")]
			if target == "" {
				return fmt.Errorf("/%s: hard link to %s, which is not earlier in the package", name, h.Linkname)
			}
			if err := os.Link(target, temp); err != nil {
				return err
			}
			st.Kind = File
			ops = append(ops, op{final: final, temp: temp, state: st, link: true})
			return nil
		default:
			f, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, r); err != nil {
				f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
			st.Kind = File
			temps[clean] = temp
		}
		if err := setMeta(temp, st, s.root); err != nil {
			return err
		}
		ops = append(ops, op{final: final, temp: temp, state: st})
		return nil
	}, false)
	if err != nil {
		cleanup()
		return err
	}
	for _, d := range made {
		if err := j.undo(d, State{Kind: Absent}); err != nil {
			cleanup()
			return err
		}
	}
	for _, o := range ops {
		if o.temp == "" {
			continue
		}
		if _, err := s.keepAndJournal(j, o.final); err != nil {
			cleanup()
			return err
		}
	}
	if err := j.sync(); err != nil {
		cleanup()
		return err
	}
	for _, o := range ops {
		if o.temp == "" {
			if err := setMeta(o.final, o.state, s.root); err != nil && !errors.Is(err, fs.ErrPermission) {
				return err
			}
			continue
		}
		if fi, err := os.Lstat(o.final); err == nil && fi.IsDir() {
			return fmt.Errorf("%s is a directory", o.final)
		}
		if faultHook != nil {
			if err := faultHook(o.final); err != nil {
				return err
			}
		}
		if err := os.Rename(o.temp, o.final); err != nil {
			return err
		}
	}
	return nil
}

func ensureParentRecorded(p string, made *[]string) error {
	dir := filepath.Dir(p)
	var missing []string
	for {
		if _, err := os.Lstat(dir); err == nil {
			break
		}
		missing = append(missing, dir)
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	for _, m := range slices.Backward(missing) {
		if err := os.Mkdir(m, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		*made = append(*made, m)
	}
	return nil
}

func (s *System) backupTarget(in *Install, rel, final string) (string, bool) {
	if _, err := os.Lstat(final); err != nil {
		return final, false
	}
	current := md5File(final)
	newSum := in.sums[rel]
	if current == newSum {
		return final, false
	}
	if in.old == nil {
		s.logf("warning: /%s exists, so the new version is installed as /%s.pacnew", rel, rel)
		return final + ".pacnew", false
	}
	original := in.old.Backup[rel]
	if original == "" || current == original {
		return final, false
	}
	if original == newSum {
		return "", true
	}
	s.logf("warning: /%s was changed, so the new version is installed as /%s.pacnew", rel, rel)
	return final + ".pacnew", false
}

func entryFiles(dir string) []string {
	var out []string
	for _, n := range []string{"desc", "files", "mtree", "install"} {
		out = append(out, filepath.Join(dir, n))
	}
	return out
}

func (s *System) replaceEntry(j *journal, old, info *alpm.Package, mtree, install []byte) error {
	local := alpm.LocalDir(s.Root)
	var paths []string
	if old != nil {
		d := filepath.Join(local, old.DirName())
		paths = append(paths, entryFiles(d)...)
		paths = append(paths, d)
	}
	if info != nil {
		d := filepath.Join(local, info.DirName())
		paths = append(paths, d)
		paths = append(paths, entryFiles(d)...)
	}
	for _, p := range paths {
		if _, err := s.keepAndJournal(j, p); err != nil {
			return err
		}
	}
	if err := j.sync(); err != nil {
		return err
	}
	if old != nil {
		if err := alpm.RemoveLocal(s.Root, old); err != nil {
			return err
		}
	}
	if info != nil {
		return alpm.WriteLocal(s.Root, info, mtree, install)
	}
	return nil
}

func (s *System) applyUndo(undo []Undo) error {
	var errs []string
	for _, u := range slices.Backward(undo) {

		var err error
		switch u.Old.Kind {
		case Absent:
			err = removePath(u.Path)
			os.Remove(u.Path + ".tipi-new")
		case File:
			if err = ensureParent(u.Path); err == nil {
				if cur, cerr := Capture(u.Path); cerr == nil && cur.Kind == File && cur.Hash == u.Old.Hash {
					err = setMeta(u.Path, u.Old, s.root)
				} else {
					if cur.Kind == Dir {
						os.Remove(u.Path)
					}
					if err = s.Store.Restore(u.Old.Hash, u.Path); err == nil {
						err = setMeta(u.Path, u.Old, s.root)
					}
				}
			}
			os.Remove(u.Path + ".tipi-new")
		case Symlink:
			if err = ensureParent(u.Path); err == nil {
				removePath(u.Path)
				err = os.Symlink(u.Old.Target, u.Path)
			}
			os.Remove(u.Path + ".tipi-new")
		case Dir:
			if err = os.MkdirAll(u.Path, 0o755); err == nil {
				err = setMeta(u.Path, u.Old, s.root)
			}
		}
		if err != nil && !errors.Is(err, fs.ErrPermission) {
			errs = append(errs, fmt.Sprintf("%s: %v", u.Path, err))
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

func (s *System) undoJournal() error {
	g, err := readGeneration(s.journalPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if g.Committed {
		n, err := s.nextGeneration()
		if err != nil {
			return err
		}
		return os.Rename(s.journalPath(), filepath.Join(s.generationsDir(), strconv.Itoa(n)))
	}
	if err := s.applyUndo(g.Undo); err != nil {
		return err
	}
	for _, t := range g.Temps {
		os.Remove(t)
	}
	syncFS(s.Root)
	return os.Remove(s.journalPath())
}

func (s *System) recoverLocked() error {
	if _, err := os.Stat(s.journalPath()); err != nil {
		return nil
	}
	s.logf("finishing an interrupted transaction: undoing its changes")
	return s.undoJournal()
}

func (s *System) Recover() error {
	unlock, err := s.Lock()
	if err != nil {
		return err
	}
	defer unlock()
	return s.recoverLocked()
}

func (s *System) Rollback(to int, command string) (*Generation, error) {
	unlock, err := s.Lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.recoverLocked(); err != nil {
		return nil, err
	}
	gens, err := s.Generations()
	if err != nil {
		return nil, err
	}
	var undo []Undo
	var changes []Change
	found := to == 0
	for _, g := range gens {
		if g.Number == to {
			found = true
		}
		if g.Number > to {
			undo = append(undo, g.Undo...)
			for _, c := range g.Changes {
				changes = append(changes, c)
			}
		}
	}
	if !found {
		return nil, fmt.Errorf("generation %d is no longer kept (see tipi generations)", to)
	}
	if len(undo) == 0 {
		return nil, fmt.Errorf("the system is already at generation %d", to)
	}
	for _, u := range undo {
		if u.Old.Kind == File && !s.Store.Has(u.Old.Hash) {
			return nil, fmt.Errorf("the old content of %s is no longer kept, so this rollback is not possible", u.Path)
		}
	}
	if err := os.MkdirAll(s.generationsDir(), 0o755); err != nil {
		return nil, err
	}
	j, err := openJournal(s.journalPath())
	if err != nil {
		return nil, err
	}
	j.line("begin", strconv.FormatInt(time.Now().Unix(), 10), strconv.Quote(command))
	for _, c := range slices.Backward(changes) {

		j.line("pkg", string(rollbackAction(c.Action)), c.Name, c.New, c.Old)
	}
	seen := make(map[string]bool)
	for _, u := range slices.Backward(undo) {
		p := u.Path
		if seen[p] {
			continue
		}
		seen[p] = true
		if _, err := s.keepAndJournal(j, p); err != nil {
			j.close()
			s.undoJournal()
			return nil, err
		}
	}
	if err := j.sync(); err != nil {
		j.close()
		s.undoJournal()
		return nil, err
	}
	if err := s.applyUndo(undo); err != nil {
		j.close()
		rerr := s.undoJournal()
		return nil, fmt.Errorf("the rollback failed and was undone: %v %v", err, rerr)
	}
	syncFS(s.Root)
	j.line("commit")
	if err := j.close(); err != nil {
		return nil, err
	}
	n, err := s.nextGeneration()
	if err != nil {
		return nil, err
	}
	gpath := filepath.Join(s.generationsDir(), strconv.Itoa(n))
	if err := os.Rename(s.journalPath(), gpath); err != nil {
		return nil, err
	}
	s.ldconfig()
	g, err := readGeneration(gpath)
	if err == nil {
		g.Number = n
	}
	return g, err
}

func rollbackAction(a byte) byte {
	switch a {
	case '+':
		return '<'
	case '-':
		return '>'
	}
	return '~'
}

func (s *System) pruneGenerations() {
	gens, err := s.Generations()
	if err != nil || s.KeepGenerations <= 0 || len(gens) <= s.KeepGenerations {
		return
	}
	drop := gens[:len(gens)-s.KeepGenerations]
	for _, g := range drop {
		os.Remove(filepath.Join(s.generationsDir(), strconv.Itoa(g.Number)))
	}
	keep := make(map[string]bool)
	for _, g := range gens[len(gens)-s.KeepGenerations:] {
		for _, u := range g.Undo {
			if u.Old.Kind == File {
				keep[u.Old.Hash] = true
			}
		}
	}
	s.Store.Prune(keep)
}

func (s *System) ldconfig() {
	if _, err := os.Stat(s.host("/etc/ld.so.conf")); err != nil {
		return
	}
	s.runIn([]string{"/usr/bin/ldconfig"}, nil)
}
