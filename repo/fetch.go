package repo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

var ErrNotModified = errors.New("not modified")

type Fetcher struct {
	Client   *http.Client
	Progress io.Writer
	Watch    func(label string, got, size int64, done bool)
	mu       sync.Mutex
	Bytes    int64
}

func NewFetcher() *Fetcher {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 30 * time.Second
	tr.MaxIdleConnsPerHost = 8
	return &Fetcher{Client: &http.Client{Transport: tr}}
}

type Request struct {
	URLs    []string
	Dest    string
	IfNewer bool
	Size    int64
	SHA256  string
	Label   string
}

func (f *Fetcher) Get(ctx context.Context, req Request) error {
	var errs []string
	for _, u := range req.URLs {
		err := f.getOne(ctx, u, req)
		if err == nil || errors.Is(err, ErrNotModified) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		errs = append(errs, err.Error())
	}
	if len(errs) == 0 {
		return fmt.Errorf("%s: no server to download from", req.Label)
	}
	return fmt.Errorf("%s: %s", req.Label, strings.Join(errs, "; "))
}

func fileSHA256(p string) string {
	fh, err := os.Open(p)
	if err != nil {
		return ""
	}
	defer fh.Close()
	h := sha256.New()
	io.Copy(h, fh)
	return hex.EncodeToString(h.Sum(nil))
}

func (f *Fetcher) getOne(ctx context.Context, rawURL string, req Request) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(req.Dest), 0o755); err != nil {
		return err
	}
	part := req.Dest + ".part"
	if u.Scheme == "file" {
		src, err := os.Open(u.Path)
		if err != nil {
			return err
		}
		defer src.Close()
		if req.IfNewer {
			if a, err := src.Stat(); err == nil {
				if b, err := os.Stat(req.Dest); err == nil && !a.ModTime().After(b.ModTime()) && a.Size() == b.Size() {
					return ErrNotModified
				}
			}
		}
		out, err := os.Create(part)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, src); err != nil {
			out.Close()
			return err
		}
		out.Close()
		return f.finish(part, req)
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	hreq.Header.Set("User-Agent", "tipi")
	var offset int64
	if req.IfNewer {
		if fi, err := os.Stat(req.Dest); err == nil {
			hreq.Header.Set("If-Modified-Since", fi.ModTime().UTC().Format(http.TimeFormat))
		}
	} else if fi, err := os.Stat(part); err == nil && fi.Size() > 0 && (req.Size == 0 || fi.Size() < req.Size) {
		offset = fi.Size()
		hreq.Header.Set("Range", "bytes="+strconv.FormatInt(offset, 10)+"-")
	}
	resp, err := f.Client.Do(hreq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	switch resp.StatusCode {
	case http.StatusNotModified:
		return ErrNotModified
	case http.StatusPartialContent:
		if offset == 0 {
			return fmt.Errorf("unexpected partial content")
		}
		flags = os.O_WRONLY | os.O_APPEND
	case http.StatusOK:
	default:
		return fmt.Errorf("%s: %s", rawURL, resp.Status)
	}
	out, err := os.OpenFile(part, flags, 0o644)
	if err != nil {
		return err
	}
	var body io.Reader = resp.Body
	size := req.Size
	if size == 0 && resp.ContentLength > 0 {
		size = offset + resp.ContentLength
	}
	if f.Watch != nil {
		body = &watched{r: resp.Body, got: offset, size: size, label: req.Label, watch: f.Watch}
		f.Watch(req.Label, offset, size, false)
	}
	n, err := io.Copy(out, body)
	f.mu.Lock()
	f.Bytes += n
	f.mu.Unlock()
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := f.finish(part, req); err != nil {
		return err
	}
	if t, err := http.ParseTime(resp.Header.Get("Last-Modified")); err == nil {
		os.Chtimes(req.Dest, t, t)
	}
	return nil
}

func (f *Fetcher) finish(part string, req Request) error {
	if req.Size > 0 {
		if fi, err := os.Stat(part); err != nil || fi.Size() != req.Size {
			os.Remove(part)
			return fmt.Errorf("%s: wrong size", req.Label)
		}
	}
	if req.SHA256 != "" && fileSHA256(part) != req.SHA256 {
		os.Remove(part)
		return fmt.Errorf("%s: wrong SHA-256, the download is damaged or tampered with", req.Label)
	}
	return os.Rename(part, req.Dest)
}

func (f *Fetcher) GetAll(ctx context.Context, reqs []Request, parallel int) []error {
	if parallel < 1 {
		parallel = 1
	}
	errs := make([]error, len(reqs))
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i := range reqs {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			errs[i] = f.Get(ctx, reqs[i])
			if f.Watch != nil {
				f.Watch(reqs[i].Label, -1, -1, true)
			}
			if f.Progress != nil && errs[i] == nil {
				fmt.Fprintf(f.Progress, "  got %s\n", reqs[i].Label)
			}
		}(i)
	}
	wg.Wait()
	return errs
}

type watched struct {
	r     io.Reader
	got   int64
	size  int64
	label string
	watch func(string, int64, int64, bool)
}

func (w *watched) Read(p []byte) (int, error) {
	n, err := w.r.Read(p)
	w.got += int64(n)
	w.watch(w.label, w.got, w.size, false)
	return n, err
}
