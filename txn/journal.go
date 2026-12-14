package txn

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Change struct {
	Action byte
	Name   string
	Old    string
	New    string
}

type Undo struct {
	Path string
	Old  State
}

type Generation struct {
	Number    int
	Time      time.Time
	Command   string
	Changes   []Change
	Undo      []Undo
	Temps     []string
	Committed bool
}

type journal struct {
	f *os.File
	w *bufio.Writer
}

func openJournal(path string) (*journal, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	return &journal{f: f, w: bufio.NewWriterSize(f, 64*1024)}, nil
}

func (j *journal) line(fields ...string) error {
	_, err := j.w.WriteString(strings.Join(fields, "\t") + "\n")
	return err
}

func (j *journal) undo(path string, old State) error {
	return j.line("u", strconv.Quote(path), old.encode())
}

func (j *journal) sync() error {
	if err := j.w.Flush(); err != nil {
		return err
	}
	return j.f.Sync()
}

func (j *journal) close() error {
	if err := j.sync(); err != nil {
		j.f.Close()
		return err
	}
	return j.f.Close()
}

func readGeneration(path string) (*Generation, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	g := &Generation{}
	lines := strings.Split(string(data), "\n")
	lines = lines[:len(lines)-1]
	for _, line := range lines {
		fields := strings.Split(line, "\t")
		switch fields[0] {
		case "begin":
			if len(fields) >= 3 {
				n, _ := strconv.ParseInt(fields[1], 10, 64)
				g.Time = time.Unix(n, 0)
				g.Command, _ = strconv.Unquote(fields[2])
			}
		case "pkg":
			if len(fields) == 5 && len(fields[1]) == 1 {
				g.Changes = append(g.Changes, Change{fields[1][0], fields[2], fields[3], fields[4]})
			}
		case "t":
			if len(fields) == 2 {
				if p, err := strconv.Unquote(fields[1]); err == nil {
					g.Temps = append(g.Temps, p)
				}
			}
		case "u":
			if len(fields) != 9 {
				return nil, fmt.Errorf("%s: bad undo line", path)
			}
			p, err := strconv.Unquote(fields[1])
			if err != nil {
				return nil, err
			}
			st, err := decodeState(fields[2:])
			if err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			g.Undo = append(g.Undo, Undo{p, st})
		case "commit":
			g.Committed = true
		}
	}
	return g, nil
}

func (s *System) generationsDir() string { return filepath.Join(s.StateDir, "generations") }
func (s *System) journalPath() string    { return filepath.Join(s.StateDir, "journal") }

func (s *System) Generations() ([]*Generation, error) {
	entries, err := os.ReadDir(s.generationsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []*Generation
	for _, e := range entries {
		n, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		g, err := readGeneration(filepath.Join(s.generationsDir(), e.Name()))
		if err != nil {
			return nil, err
		}
		g.Number = n
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Number < out[j].Number })
	return out, nil
}

func (s *System) nextGeneration() (int, error) {
	entries, err := os.ReadDir(s.generationsDir())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	last := 0
	for _, e := range entries {
		if n, err := strconv.Atoi(e.Name()); err == nil && n > last {
			last = n
		}
	}
	return last + 1, nil
}
