package zsync

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/md4"
)

type Control struct {
	Filename    string
	MTime       time.Time
	BlockSize   int
	Length      int64
	SeqMatches  int
	RsumBytes   int
	ChecksumLen int
	URL         string
	SHA1        string
	Rsums       []uint32
	Checksums   [][]byte
}

func (c *Control) Blocks() int {
	return int((c.Length + int64(c.BlockSize) - 1) / int64(c.BlockSize))
}

type rsum struct{ a, b uint16 }

func (r rsum) value() uint32 { return uint32(r.a)<<16 | uint32(r.b) }

func weak(block []byte) rsum {
	var a, b uint16
	n := len(block)
	for i, c := range block {
		a += uint16(c)
		b += uint16(n-i) * uint16(c)
	}
	return rsum{a, b}
}

func strong(block []byte) []byte {
	h := md4.New()
	h.Write(block)
	return h.Sum(nil)
}

func Make(path, rawURL string, out io.Writer) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	bs := 2048
	if fi.Size() >= 100_000_000 {
		bs = 4096
	}
	c := &Control{Filename: fi.Name(), MTime: fi.ModTime(), BlockSize: bs, Length: fi.Size(), SeqMatches: 1, RsumBytes: 4, ChecksumLen: 8, URL: rawURL}
	if c.URL == "" {
		c.URL = fi.Name()
	}
	sh := sha1.New()
	r := bufio.NewReaderSize(f, 1<<20)
	block := make([]byte, bs)
	var sums bytes.Buffer
	for {
		n, err := io.ReadFull(r, block)
		if n == 0 {
			break
		}
		sh.Write(block[:n])
		for i := n; i < bs; i++ {
			block[i] = 0
		}
		w := weak(block)
		var rb [4]byte
		binary.BigEndian.PutUint32(rb[:], w.value())
		sums.Write(rb[4-c.RsumBytes:])
		sums.Write(strong(block)[:c.ChecksumLen])
		if err != nil {
			break
		}
	}
	c.SHA1 = hex.EncodeToString(sh.Sum(nil))
	fmt.Fprintf(out, "zsync: 0.6.2\nFilename: %s\nMTime: %s\nBlocksize: %d\nLength: %d\nHash-Lengths: %d,%d,%d\nURL: %s\nSHA-1: %s\n\n",
		c.Filename, c.MTime.UTC().Format(time.RFC1123Z), c.BlockSize, c.Length, c.SeqMatches, c.RsumBytes, c.ChecksumLen, c.URL, c.SHA1)
	_, err = out.Write(sums.Bytes())
	return err
}

func Parse(r io.Reader) (*Control, error) {
	br := bufio.NewReader(r)
	c := &Control{SeqMatches: 1, RsumBytes: 4, ChecksumLen: 16}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, errors.New("the .zsync header is cut short")
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		key, value, _ := strings.Cut(line, ": ")
		switch key {
		case "Filename":
			c.Filename = value
		case "MTime":
			c.MTime, _ = time.Parse(time.RFC1123Z, value)
		case "Blocksize":
			c.BlockSize, _ = strconv.Atoi(value)
		case "Length":
			c.Length, _ = strconv.ParseInt(value, 10, 64)
		case "Hash-Lengths":
			parts := strings.Split(value, ",")
			if len(parts) == 3 {
				c.SeqMatches, _ = strconv.Atoi(parts[0])
				c.RsumBytes, _ = strconv.Atoi(parts[1])
				c.ChecksumLen, _ = strconv.Atoi(parts[2])
			}
		case "URL":
			if c.URL == "" {
				c.URL = value
			}
		case "SHA-1":
			c.SHA1 = strings.ToLower(value)
		}
	}
	if c.BlockSize <= 0 || c.BlockSize&(c.BlockSize-1) != 0 || c.Length < 0 || c.RsumBytes < 1 || c.RsumBytes > 4 || c.ChecksumLen < 3 || c.ChecksumLen > 16 {
		return nil, errors.New("the .zsync header has bad values")
	}
	n := c.Blocks()
	rec := c.RsumBytes + c.ChecksumLen
	data := make([]byte, n*rec)
	if _, err := io.ReadFull(br, data); err != nil {
		return nil, errors.New("the .zsync block list is cut short")
	}
	c.Rsums = make([]uint32, n)
	c.Checksums = make([][]byte, n)
	for i := 0; i < n; i++ {
		var rb [4]byte
		copy(rb[4-c.RsumBytes:], data[i*rec:i*rec+c.RsumBytes])
		c.Rsums[i] = binary.BigEndian.Uint32(rb[:])
		c.Checksums[i] = data[i*rec+c.RsumBytes : (i+1)*rec]
	}
	return c, nil
}

func (c *Control) mask() uint32 {
	if c.RsumBytes == 4 {
		return 0xffffffff
	}
	return 1<<(8*c.RsumBytes) - 1
}

type Result struct {
	Reused     int64
	Downloaded int64
}

type Client struct {
	HTTP     *http.Client
	Parallel int
	Progress func(done, total int64)
}

func (z *Client) http() *http.Client {
	if z.HTTP != nil {
		return z.HTTP
	}
	return http.DefaultClient
}

func (z *Client) FetchControl(ctx context.Context, controlURL string) (*Control, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, controlURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "tipi")
	resp, err := z.http().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", controlURL, resp.Status)
	}
	c, err := Parse(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return nil, err
	}
	base, err := url.Parse(controlURL)
	if err == nil {
		if ref, err := url.Parse(c.URL); err == nil {
			c.URL = base.ResolveReference(ref).String()
		}
	}
	return c, nil
}

func (z *Client) Sync(ctx context.Context, c *Control, seeds []string, out string) (*Result, error) {
	part := out + ".part"
	f, err := os.OpenFile(part, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := f.Truncate(int64(c.Blocks()) * int64(c.BlockSize)); err != nil {
		return nil, err
	}
	have := make([]bool, c.Blocks())
	res := &Result{}
	index := make(map[uint32][]int)
	for i, r := range c.Rsums {
		index[r] = append(index[r], i)
	}
	for _, seed := range seeds {
		n, err := z.scanSeed(ctx, c, seed, index, have, f)
		if err != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		res.Reused += n
	}
	var ranges [][2]int
	for i := 0; i < len(have); i++ {
		if have[i] {
			continue
		}
		j := i
		for j+1 < len(have) && !have[j+1] && j+1-i < 4096 {
			j++
		}
		ranges = append(ranges, [2]int{i, j})
		i = j
	}
	n, err := z.fetchRanges(ctx, c, ranges, f)
	res.Downloaded = n
	if err != nil {
		return res, err
	}
	if err := f.Truncate(c.Length); err != nil {
		return res, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return res, err
	}
	h := sha1.New()
	if _, err := io.Copy(h, bufio.NewReaderSize(f, 1<<20)); err != nil {
		return res, err
	}
	if c.SHA1 != "" && hex.EncodeToString(h.Sum(nil)) != c.SHA1 {
		os.Remove(part)
		return res, errors.New("the assembled file has the wrong SHA-1")
	}
	if err := f.Sync(); err != nil {
		return res, err
	}
	if err := f.Close(); err != nil {
		return res, err
	}
	if !c.MTime.IsZero() {
		os.Chtimes(part, c.MTime, c.MTime)
	}
	return res, os.Rename(part, out)
}

func (z *Client) scanSeed(ctx context.Context, c *Control, seed string, index map[uint32][]int, have []bool, out *os.File) (int64, error) {
	f, err := os.Open(seed)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	bs := c.BlockSize
	mask := c.mask()
	filter := make([]uint64, 1<<18)
	for r := range index {
		h := (r * 2654435761) >> 8 & (1<<24 - 1)
		filter[h>>6] |= 1 << (h & 63)
	}
	r := bufio.NewReaderSize(f, 4<<20)
	win := make([]byte, 0, 4*bs)
	var reused int64
	fill := func() bool {
		for len(win) < bs {
			c, err := r.ReadByte()
			if err != nil {
				break
			}
			win = append(win, c)
		}
		return len(win) == bs
	}
	if !fill() {
		return 0, nil
	}
	cur := weak(win)
	pos := 0
	buf := make([]byte, bs)
	for {
		if pos&0xfffff == 0 && ctx.Err() != nil {
			return reused, ctx.Err()
		}
		v := cur.value() & mask
		h := (v * 2654435761) >> 8 & (1<<24 - 1)
		matched := false
		if filter[h>>6]&(1<<(h&63)) != 0 {
			if blocks := index[v]; len(blocks) > 0 {
				copy(buf, win[pos:pos+bs])
				sum := strong(buf)
				for _, b := range blocks {
					if bytes.Equal(sum[:c.ChecksumLen], c.Checksums[b]) {
						matched = true
						if !have[b] {
							if _, err := out.WriteAt(buf, int64(b)*int64(bs)); err != nil {
								return reused, err
							}
							have[b] = true
							reused += int64(bs)
						}
					}
				}
			}
		}
		if matched {
			win = append(win[:0], win[pos+bs:]...)
			pos = 0
			if !fill() {
				return reused, nil
			}
			cur = weak(win[:bs])
			continue
		}
		next, err := r.ReadByte()
		if err != nil {
			return reused, nil
		}
		old := win[pos]
		cur.a += uint16(next) - uint16(old)
		cur.b += cur.a - uint16(bs)*uint16(old)
		win = append(win, next)
		pos++
		if pos >= 2*bs {
			win = append(win[:0], win[pos:]...)
			pos = 0
		}
	}
}

func (z *Client) fetchRanges(ctx context.Context, c *Control, ranges [][2]int, out *os.File) (int64, error) {
	par := z.Parallel
	if par < 1 {
		par = 4
	}
	var total int64
	for _, rg := range ranges {
		total += int64(rg[1]-rg[0]+1) * int64(c.BlockSize)
	}
	var mu sync.Mutex
	var got int64
	var firstErr error
	sem := make(chan struct{}, par)
	var wg sync.WaitGroup
	sort.Slice(ranges, func(i, j int) bool { return ranges[i][0] < ranges[j][0] })
	for _, rg := range ranges {
		wg.Add(1)
		sem <- struct{}{}
		go func(rg [2]int) {
			defer wg.Done()
			defer func() { <-sem }()
			n, err := z.fetchRange(ctx, c, rg, out)
			mu.Lock()
			got += n
			if err != nil && firstErr == nil {
				firstErr = err
			}
			if z.Progress != nil {
				z.Progress(got, total)
			}
			mu.Unlock()
		}(rg)
	}
	wg.Wait()
	return got, firstErr
}

func (z *Client) fetchRange(ctx context.Context, c *Control, rg [2]int, out *os.File) (int64, error) {
	start := int64(rg[0]) * int64(c.BlockSize)
	end := int64(rg[1]+1)*int64(c.BlockSize) - 1
	if end >= c.Length {
		end = c.Length - 1
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL, nil)
		if err != nil {
			return 0, err
		}
		req.Header.Set("User-Agent", "tipi")
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
		resp, err := z.http().Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode != http.StatusPartialContent {
			resp.Body.Close()
			return 0, fmt.Errorf("%s does not support ranged downloads (%s)", c.URL, resp.Status)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, end-start+2))
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		if int64(len(data)) != end-start+1 {
			lastErr = errors.New("short ranged download")
			continue
		}
		if _, err := out.WriteAt(data, start); err != nil {
			return 0, err
		}
		return int64(len(data)), nil
	}
	return 0, lastErr
}
