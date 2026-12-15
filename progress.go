package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

type candyBar struct {
	hash  int
	mouth bool
}

func (b *candyBar) draw(pct, width int, color bool) string {
	if width < 1 {
		return ""
	}
	pct = min(max(pct, 0), 100)
	hash := pct * width / 100
	if hash != b.hash {
		b.hash = hash
		b.mouth = !b.mouth
	}
	var sb strings.Builder
	sb.WriteByte('[')
	for i := width; i > 0; i-- {
		switch {
		case i > width-hash:
			sb.WriteByte('-')
		case i == width-hash:
			m := "c"
			if b.mouth {
				m = "C"
			}
			if color {
				m = "\033[1;33m" + m + "\033[0m"
			}
			sb.WriteString(m)
		case i%3 == 0:
			if color {
				sb.WriteString("\033[0;37mo\033[0m")
			} else {
				sb.WriteByte('o')
			}
		default:
			sb.WriteByte(' ')
		}
	}
	sb.WriteByte(']')
	return sb.String()
}

func termWidth() int {
	if ws, err := unix.IoctlGetWinsize(int(os.Stdout.Fd()), unix.TIOCGWINSZ); err == nil && ws.Col > 0 {
		return int(ws.Col)
	}
	if n, err := strconv.Atoi(os.Getenv("COLUMNS")); err == nil && n > 0 {
		return n
	}
	return 80
}

func fit(s string, w int) string {
	r := []rune(s)
	if len(r) <= w {
		return s + strings.Repeat(" ", w-len(r))
	}
	if w <= 3 {
		return string(r[:max(w, 0)])
	}
	return string(r[:w-3]) + "..."
}

func shortSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	default:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
}

func clock(d time.Duration) string {
	s := int(d.Seconds())
	if s < 0 || s > 99*60+59 {
		return "--:--"
	}
	return fmt.Sprintf("%02d:%02d", s/60, s%60)
}

func progressLine(name, info string, pct int, bar *candyBar, color bool) string {
	w := termWidth()
	infoW := w * 6 / 10
	barW := w - infoW - 8
	if barW < 6 {
		return fit(name+" "+info, w-1)
	}
	nameW := infoW - len(info) - 2
	if nameW < 8 {
		nameW, info = infoW-1, ""
	}
	return fmt.Sprintf(" %s%s %s %3d%%", fit(name, nameW), info, bar.draw(pct, barW, color), pct)
}

type download struct {
	label string
	got   int64
	size  int64
	start time.Time
	bar   candyBar
}

type meter struct {
	mu       sync.Mutex
	color    bool
	active   []*download
	drawn    int
	count    int
	finished int
	total    int64
	done     int64
	start    time.Time
	last     time.Time
	totalBar candyBar
}

func newMeter(count int, total int64, color bool) *meter {
	return &meter{count: count, total: total, color: color, start: time.Now()}
}

func (m *meter) find(label string) *download {
	for _, d := range m.active {
		if d.label == label {
			return d
		}
	}
	return nil
}

func (m *meter) Watch(label string, got, size int64, done bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.find(label)
	if done {
		if d == nil {
			return
		}
		for i, x := range m.active {
			if x == d {
				m.active = append(m.active[:i], m.active[i+1:]...)
				break
			}
		}
		m.finished++
		m.done += d.got
		m.clear()
		fmt.Println(m.line(d, true))
		m.redraw()
		return
	}
	if d == nil {
		d = &download{label: label, start: time.Now()}
		m.active = append(m.active, d)
	}
	d.got, d.size = got, size
	if time.Since(m.last) >= 100*time.Millisecond {
		m.clear()
		m.redraw()
	}
}

func rate(got int64, since time.Time) float64 {
	sec := time.Since(since).Seconds()
	if sec <= 0 {
		return 0
	}
	return float64(got) / sec
}

func (m *meter) line(d *download, final bool) string {
	pct := 0
	if d.size > 0 {
		pct = int(d.got * 100 / d.size)
	}
	if final {
		pct = 100
	}
	r := rate(d.got, d.start)
	eta := time.Duration(0)
	if final {
		eta = time.Since(d.start)
	} else if r > 0 && d.size > d.got {
		eta = time.Duration(float64(d.size-d.got) / r * float64(time.Second))
	}
	name := d.label
	if i := strings.Index(name, ".pkg.tar"); i > 0 {
		name = name[:i]
		if j := strings.LastIndexByte(name, '-'); j > 0 {
			name = name[:j]
		}
	}
	info := fmt.Sprintf("%10s %10s/s %s", shortSize(d.got), shortSize(int64(r)), clock(eta))
	return progressLine(name, info, pct, &d.bar, m.color)
}

func (m *meter) totalLine() string {
	var got int64
	for _, d := range m.active {
		got += d.got
	}
	got += m.done
	pct := 0
	if m.total > 0 {
		pct = int(got * 100 / m.total)
	}
	r := rate(got, m.start)
	eta := time.Duration(0)
	if r > 0 && m.total > got {
		eta = time.Duration(float64(m.total-got) / r * float64(time.Second))
	}
	info := fmt.Sprintf("%10s %10s/s %s", shortSize(got), shortSize(int64(r)), clock(eta))
	return progressLine(fmt.Sprintf("Total (%d/%d)", m.finished, m.count), info, pct, &m.totalBar, m.color)
}

func (m *meter) clear() {
	if m.drawn > 0 {
		fmt.Printf("\033[%dA", m.drawn)
	}
	fmt.Print("\r\033[J")
	m.drawn = 0
}

func (m *meter) redraw() {
	m.last = time.Now()
	for _, d := range m.active {
		fmt.Println(m.line(d, false))
		m.drawn++
	}
	if m.count > 1 && m.total > 0 {
		fmt.Println(m.totalLine())
		m.drawn++
	}
}

func (m *meter) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clear()
	if m.count > 1 && m.total > 0 {
		fmt.Println(m.totalLine())
	}
}

type stepper struct {
	color bool
	bar   candyBar
	name  string
	tty   bool
}

func (s *stepper) Step(action, name string, i, n int, frac float64) {
	label := fmt.Sprintf("(%*d/%d) %s %s", len(strconv.Itoa(n)), i, n, action, name)
	if !s.tty {
		if frac >= 1 {
			fmt.Println(label)
		}
		return
	}
	if label != s.name {
		s.name, s.bar = label, candyBar{}
	}
	fmt.Printf("\r\033[K%s", progressLine(label, "", int(frac*100), &s.bar, s.color)[1:])
	if frac >= 1 {
		fmt.Println()
	}
}
