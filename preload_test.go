package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestProxyPreloadUsesCachedPrefix(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef"), (3<<20)/16)
	var requests atomic.Int64
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		start, end := int64(0), int64(len(data)-1)
		if h := r.Header.Get("Range"); h != "" {
			var err error
			spec, ok := strings.CutPrefix(h, "bytes=")
			if !ok {
				http.Error(w, "bad range", http.StatusBadRequest)
				return
			}
			first, last, ok := strings.Cut(spec, "-")
			if !ok || first == "" {
				http.Error(w, "bad range", http.StatusBadRequest)
				return
			}
			start, err = strconv.ParseInt(first, 10, 64)
			if err != nil || start < 0 {
				http.Error(w, "bad range", http.StatusBadRequest)
				return
			}
			if last != "" {
				if end, err = strconv.ParseInt(last, 10, 64); err != nil {
					http.Error(w, "bad range", http.StatusBadRequest)
					return
				}
			}
			if start < 0 || start >= int64(len(data)) || end < start {
				http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
				return
			}
			end = min(end, int64(len(data)-1))
			w.Header().Set("Content-Range", "bytes "+strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(end, 10)+"/"+strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		}
		_, _ = w.Write(data[start : end+1])
	}))
	defer cdn.Close()

	p, err := newProxy(nil)
	if err != nil {
		t.Fatal(err)
	}
	src := p.add([]string{cdn.URL + "/episode.mp4"}, nil, nil)
	select {
	case err := <-p.preload(context.Background(), src):
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("preload did not finish")
	}
	s, ok := p.streamForURL(src)
	if !ok {
		t.Fatal("preloaded stream was discarded")
	}
	s.mu.Lock()
	if len(s.cache) != preloadBytes {
		t.Fatalf("cached %d bytes, want %d", len(s.cache), preloadBytes)
	}
	s.mu.Unlock()
	before := requests.Load()

	body, err := p.open(context.Background(), s, 0, 4095)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(body)
	body.Close()
	if err != nil || !bytes.Equal(got, data[:4096]) {
		t.Fatalf("cached range: %v, %d bytes", err, len(got))
	}
	if requests.Load() != before {
		t.Fatal("a fully cached range went to the CDN")
	}

	body, err = p.open(context.Background(), s, 0, preloadBytes+4095)
	if err != nil {
		t.Fatal(err)
	}
	got, err = io.ReadAll(body)
	body.Close()
	if err != nil || !bytes.Equal(got, data[:preloadBytes+4096]) {
		t.Fatalf("partially cached range: %v, %d bytes", err, len(got))
	}
	if requests.Load() != before+1 {
		t.Fatalf("partial cache made %d CDN requests, want 1", requests.Load()-before)
	}
}
