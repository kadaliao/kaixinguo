package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kadaliao/kaixinguo/internal/cenc"
)

// proxy serves the player page and the episodes to the web view, from
// 127.0.0.1. Episodes are decrypted as they stream from the CDN, a range
// at a time, so the player starts at once and seeks anywhere.
type proxy struct {
	host    string // 127.0.0.1:port
	base    string // http://127.0.0.1:port/<secret>
	client  *http.Client
	onEvent func(url.Values)

	mu      sync.Mutex
	streams map[string]*stream
	order   []string
	soft    *softSession // what decodes the picture, where the web view can't
}

// stream is one episode's file on the CDN.
const preloadBytes = 2 << 20

type stream struct {
	urls []string
	key  []byte // nil for a clear file

	soft *stream // the same episode at the size the app decodes itself; nil for this one

	cache []byte // the prefix fetched for the optional next-episode preload

	mu     sync.Mutex
	ready  bool
	size   int64
	layout *cenc.Layout
	good   int          // the URL that answered
	video  *cenc.Video  // the pictures, once the app decodes them itself,
	sound  *cenc.Layout // and the layout that hides them from the web view
}

// forSoft is the stream the app decodes itself.
func (s *stream) forSoft() *stream {
	if s.soft != nil {
		return s.soft
	}
	return s
}

func newProxy(onEvent func(url.Values)) (*proxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &proxy{
		host:    ln.Addr().String(),
		client:  &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 20 * time.Second, MaxIdleConnsPerHost: 8}},
		onEvent: onEvent,
		streams: map[string]*stream{},
	}
	p.base = "http://" + p.host + "/" + randomHex(12)
	srv := &http.Server{Handler: p, ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln)
	return p, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (p *proxy) playerURL() string { return p.base + "/player" }

// add makes the file at urls (a CDN URL and its backup) playable, and
// returns the URL the web view plays it from. soft, when it is not empty,
// is the episode's file to decode where the web view cannot.
func (p *proxy) add(urls, soft []string, key []byte) string {
	token := randomHex(8)
	p.mu.Lock()
	defer p.mu.Unlock()
	s := &stream{urls: urls, key: key}
	if len(soft) > 0 {
		s.soft = &stream{urls: soft, key: key}
	}
	p.streams[token] = s
	p.order = append(p.order, token)
	// Keep the last few: the one playing, and one the player may still read.
	for len(p.order) > 4 {
		delete(p.streams, p.order[0])
		p.order = p.order[1:]
	}
	return p.base + "/v/" + token + ".mp4"
}

func (p *proxy) tokenForURL(src string) (string, bool) {
	prefix := p.base + "/"
	if !strings.HasPrefix(src, prefix) || !strings.HasSuffix(src, ".mp4") {
		return "", false
	}
	rest := strings.TrimPrefix(src, prefix)
	if len(rest) < 3 || (rest[0] != 'v' && rest[0] != 's') || rest[1] != '/' {
		return "", false
	}
	return strings.TrimSuffix(rest[2:], ".mp4"), true
}

func (p *proxy) streamForURL(src string) (*stream, bool) {
	token, ok := p.tokenForURL(src)
	if !ok {
		return nil, false
	}
	p.mu.Lock()
	s := p.streams[token]
	p.mu.Unlock()
	return s, s != nil
}

func (p *proxy) sameSource(a, b string) bool {
	at, aok := p.tokenForURL(a)
	bt, bok := p.tokenForURL(b)
	return aok && bok && at == bt
}

// discard removes a stream and its optional preload cache. In-flight requests
// keep their stream value, but no later player request can find it again.
func (p *proxy) discard(src string) {
	token, ok := p.tokenForURL(src)
	if !ok {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.streams[token]; !ok {
		return
	}
	delete(p.streams, token)
	for i, t := range p.order {
		if t == token {
			p.order = append(p.order[:i], p.order[i+1:]...)
			break
		}
	}
}

// preload fetches the beginning of a stream without making it part of the
// current playback. The returned channel reports the background fetch.
func (p *proxy) preload(ctx context.Context, src string) <-chan error {
	done := make(chan error, 1)
	go func() {
		s, ok := p.streamForURL(src)
		if !ok {
			done <- errors.New("unknown stream")
			return
		}
		soft := strings.Contains(src, p.base+"/s/")
		if soft {
			s = s.forSoft()
			if err := p.prepareSoft(ctx, s); err != nil {
				done <- err
				return
			}
		} else if err := p.prepare(ctx, s); err != nil {
			done <- err
			return
		}
		n := min(preloadBytes, s.size)
		body, err := p.open(ctx, s, 0, n-1)
		if err != nil {
			done <- err
			return
		}
		data, readErr := io.ReadAll(io.LimitReader(body, n))
		body.Close()
		if len(data) > 0 && ctx.Err() == nil {
			s.mu.Lock()
			if len(data) > len(s.cache) {
				s.cache = append(s.cache[:0], data...)
			}
			s.mu.Unlock()
		}
		if readErr == nil && len(data) < int(n) {
			readErr = io.ErrUnexpectedEOF
		}
		done <- readErr
	}()
	return done
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Host != p.host {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	prefix := strings.TrimPrefix(p.base, "http://"+p.host)
	rest, ok := strings.CutPrefix(r.URL.Path, prefix+"/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	switch {
	case rest == "player":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		io.WriteString(w, playerHTML)
	case rest == "event":
		if p.onEvent != nil {
			p.onEvent(r.URL.Query())
		}
		w.WriteHeader(http.StatusNoContent)
	case len(rest) > 2 && rest[1] == '/' && strings.HasSuffix(rest, ".mp4"):
		p.mu.Lock()
		s := p.streams[strings.TrimSuffix(rest[2:], ".mp4")]
		p.mu.Unlock()
		if s == nil {
			http.NotFound(w, r)
			return
		}
		switch rest[0] {
		case 'v': // the episode
			if err := p.prepare(r.Context(), s); err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			p.serveStream(w, r, s, s.layout)
		case 's': // its sound alone
			s = s.forSoft()
			if err := p.prepareSoft(r.Context(), s); err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			p.serveStream(w, r, s, s.sound)
		case 'f': // its pictures, decoded
			p.serveFrames(w, r, s.forSoft())
		default:
			http.NotFound(w, r)
		}
	default:
		http.NotFound(w, r)
	}
}

// serveStream answers with the range of s the request asks for, as layout,
// if any, makes it.
func (p *proxy) serveStream(w http.ResponseWriter, r *http.Request, s *stream, layout *cenc.Layout) {
	ctx := r.Context()
	start, end, partial, ok := parseRange(r.Header.Get("Range"), s.size)
	if !ok {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", s.size))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	var body io.ReadCloser
	if r.Method != http.MethodHead {
		var err error
		if body, err = p.open(ctx, s, start, end); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer body.Close()
	}
	h := w.Header()
	h.Set("Content-Type", "video/mp4")
	h.Set("Accept-Ranges", "bytes")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	if partial {
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, s.size))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	if body == nil {
		return
	}
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 64<<10)
	for pos := start; pos <= end; {
		n, err := body.Read(buf[:min(int64(len(buf)), end-pos+1)])
		if n > 0 {
			chunk := buf[:n]
			if layout != nil {
				layout.Decrypt(chunk, pos)
			}
			if _, werr := w.Write(chunk); werr != nil {
				return // the player let go of this range
			}
			if flusher != nil {
				flusher.Flush()
			}
			pos += int64(n)
		}
		if err != nil {
			return
		}
	}
}

// prepare learns the file's size and, for an encrypted one, its layout.
func (p *proxy) prepare(ctx context.Context, s *stream) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ready {
		return nil
	}
	var lastErr error
	for i, u := range s.urls {
		head, total, err := p.fetch(ctx, u, 0, 64<<10-1)
		if err != nil {
			lastErr = err
			continue
		}
		s.size, s.good = total, i
		if s.key != nil {
			read := func(off, n int64) ([]byte, error) {
				if off+n <= int64(len(head)) {
					return head[off : off+n], nil
				}
				b, _, err := p.fetch(ctx, u, off, off+n-1)
				return b, err
			}
			l, err := cenc.Open(read, total, s.key)
			if err != nil {
				return err
			}
			s.layout = l
		}
		s.ready = true
		return nil
	}
	if lastErr == nil {
		lastErr = errors.New("no stream URL")
	}
	return lastErr
}

// fetch reads bytes a to b of u, and the file's size.
func (p *proxy) fetch(ctx context.Context, u string, a, b int64) ([]byte, int64, error) {
	resp, err := p.get(ctx, u, a, b)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	total := resp.ContentLength
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		if i := strings.LastIndexByte(cr, '/'); i >= 0 {
			total, _ = strconv.ParseInt(cr[i+1:], 10, 64)
		}
	}
	if resp.StatusCode == http.StatusOK && a > 0 {
		if _, err := io.CopyN(io.Discard, resp.Body, a); err != nil {
			return nil, 0, err
		}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, b-a+1))
	if err != nil {
		return nil, 0, err
	}
	if total <= 0 {
		return nil, 0, errors.New("the CDN did not tell the file's size")
	}
	return data, total, nil
}

// open streams bytes a to b of the stream, using the cached prefix first and
// then the URL that answered, else the other.
func (p *proxy) open(ctx context.Context, s *stream, a, b int64) (io.ReadCloser, error) {
	var cached []byte
	s.mu.Lock()
	if a < int64(len(s.cache)) {
		end := min(b+1, int64(len(s.cache)))
		cached = append([]byte(nil), s.cache[a:end]...)
		a = end
	}
	s.mu.Unlock()
	if a > b {
		return io.NopCloser(bytes.NewReader(cached)), nil
	}
	body, err := p.openRemote(ctx, s, a, b)
	if err != nil {
		return nil, err
	}
	if len(cached) == 0 {
		return body, nil
	}
	return &joinedBody{Reader: io.MultiReader(bytes.NewReader(cached), body), closer: body}, nil
}

// joinedBody closes the CDN response after its cached prefix has been read.
type joinedBody struct {
	io.Reader
	closer io.Closer
}

func (b *joinedBody) Close() error { return b.closer.Close() }

func (p *proxy) openRemote(ctx context.Context, s *stream, a, b int64) (io.ReadCloser, error) {
	s.mu.Lock()
	good := s.good
	urls := append([]string(nil), s.urls...)
	s.mu.Unlock()
	order := []int{good}
	for i := range urls {
		if i != good {
			order = append(order, i)
		}
	}
	var lastErr error
	for _, i := range order {
		resp, err := p.get(ctx, urls[i], a, b)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode == http.StatusOK && a > 0 {
			if _, err := io.CopyN(io.Discard, resp.Body, a); err != nil {
				resp.Body.Close()
				lastErr = err
				continue
			}
		}
		return resp.Body, nil
	}
	return nil, lastErr
}

func (p *proxy) get(ctx context.Context, u string, a, b int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", a, b))
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("CDN answered %s", resp.Status)
	}
	return resp, nil
}

// parseRange reads a Range header of one range against a file of size
// bytes; partial is false for no header.
func parseRange(h string, size int64) (start, end int64, partial, ok bool) {
	if h == "" {
		return 0, size - 1, false, size > 0
	}
	spec, found := strings.CutPrefix(h, "bytes=")
	if !found || strings.Contains(spec, ",") {
		return 0, 0, false, false
	}
	first, last, found := strings.Cut(strings.TrimSpace(spec), "-")
	if !found {
		return 0, 0, false, false
	}
	if first == "" { // the last n bytes
		n, err := strconv.ParseInt(last, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false, false
		}
		return max(0, size-n), size - 1, true, size > 0
	}
	start, err := strconv.ParseInt(first, 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, false, false
	}
	end = size - 1
	if last != "" {
		if end, err = strconv.ParseInt(last, 10, 64); err != nil || end < start {
			return 0, 0, false, false
		}
		end = min(end, size-1)
	}
	return start, end, true, true
}

// playerHTML is the page of the web view: a video and the calls the app
// makes to it. It tells the app what the video does through /event.
const playerHTML = `<!doctype html>
<html><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1,maximum-scale=1,user-scalable=no">
<style>
html,body{margin:0;height:100%;background:#000;overflow:hidden;-webkit-user-select:none;cursor:default}
video,#pic{position:absolute;inset:0;width:100%;height:100%;object-fit:contain;background:#000;outline:none}
#pic{display:none;pointer-events:none}
body.soft #pic{display:block}
body.soft #pip{display:none}
#hud{position:fixed;top:64px;left:50%;transform:translateX(-50%);padding:7px 14px;border-radius:9px;
  background:rgba(18,18,20,.78);color:#fff;font:500 12px/1 -apple-system,BlinkMacSystemFont,"PingFang SC","Microsoft YaHei UI",sans-serif;
  letter-spacing:.02em;opacity:0;transition:opacity .16s ease;pointer-events:none;z-index:3;white-space:nowrap}
#hud.show{opacity:1}
#bar{position:fixed;left:50%;bottom:12px;width:min(680px,calc(100% - 24px));box-sizing:border-box;display:flex;flex-direction:column;gap:4px;
  padding:8px 14px 7px;border-radius:15px;background:rgba(24,24,26,.42);-webkit-backdrop-filter:blur(18px);
  backdrop-filter:blur(18px);box-shadow:0 8px 28px rgba(0,0,0,.26);color:#fff;z-index:2;
  opacity:0;transform:translate(-50%,8px);transition:opacity .18s ease,transform .18s ease;pointer-events:none}
body.controls #bar{opacity:1;transform:translate(-50%,0);pointer-events:auto}
body:not(.controls){cursor:none}
#transport{display:flex;align-items:center;justify-content:center;gap:10px;height:36px}
#track{display:flex;align-items:center;justify-content:center;gap:8px;height:28px}
#bar .ctl{width:28px;height:28px;flex:none;padding:0;border:0;border-radius:8px;background:transparent;
  color:rgba(255,255,255,.9);display:flex;align-items:center;justify-content:center;cursor:pointer}
#transport .ctl{width:32px;height:32px;border-radius:10px}
#transport #play{width:36px;height:36px;border-radius:12px;background:rgba(255,255,255,.1)}
#transport #play:hover{background:rgba(255,255,255,.17)}
#transport #play:active{background:rgba(255,255,255,.24)}
#bar .ctl:hover{background:rgba(255,255,255,.12)}
#bar .ctl:active{background:rgba(255,255,255,.2)}
#bar .ctl svg{width:18px;height:18px;fill:none;stroke:currentColor;stroke-width:1.7;stroke-linecap:round;stroke-linejoin:round}
#bar .time{min-width:32px;flex:none;text-align:center;color:rgba(255,255,255,.72);
  font:500 11px/1 -apple-system,BlinkMacSystemFont,"PingFang SC","Microsoft YaHei UI",sans-serif;font-variant-numeric:tabular-nums}
#play .pause{display:none}
body.playing #play .play{display:none}
body.playing #play .pause{display:block}
body.muted #mute .wave{opacity:.18}
input[type=range]{-webkit-appearance:none;appearance:none;height:4px;border-radius:2px;outline:none;margin:0;
  background:linear-gradient(to right,rgba(255,255,255,.92) var(--p,0%),rgba(255,255,255,.22) var(--p,0%))}
input[type=range]::-webkit-slider-thumb{-webkit-appearance:none;width:11px;height:11px;border-radius:50%;
  background:#fff;box-shadow:0 1px 4px rgba(0,0,0,.4);opacity:0;transition:opacity .12s}
#bar:hover input[type=range]::-webkit-slider-thumb{opacity:1}
#seek{flex:0 1 320px;width:320px;min-width:50px}
#vol{width:72px;flex:none}
#ratebox{position:relative;display:flex;flex:none}
#bar #rate{width:auto;min-width:46px;padding:0 6px;
  font:600 11px/1 -apple-system,BlinkMacSystemFont,"PingFang SC","Microsoft YaHei UI",sans-serif;font-variant-numeric:tabular-nums}
#rates{position:absolute;left:50%;bottom:calc(100% + 10px);transform:translateX(-50%);flex-direction:column;gap:2px;
  min-width:72px;padding:6px;border-radius:12px;background:rgba(24,24,26,.92);
  -webkit-backdrop-filter:blur(22px);backdrop-filter:blur(22px);box-shadow:0 10px 34px rgba(0,0,0,.38)}
#rates[hidden]{display:none}
#rates:not([hidden]){display:flex}
#rates button{height:28px;border:0;border-radius:8px;background:transparent;color:rgba(255,255,255,.9);
  font:500 12px/1 -apple-system,BlinkMacSystemFont,"PingFang SC","Microsoft YaHei UI",sans-serif;font-variant-numeric:tabular-nums;cursor:pointer}
#rates button:hover,#rates button.on{background:rgba(255,255,255,.14)}
#dm{position:absolute;left:0;top:0;width:0;height:0;overflow:hidden;pointer-events:none;z-index:1}
#dm .d,#dmruler{position:absolute;left:0;top:0;white-space:pre;color:#fff;opacity:.86;
  font-family:-apple-system,BlinkMacSystemFont,"PingFang SC","Microsoft YaHei UI",sans-serif;font-weight:500;line-height:1.3;
  text-shadow:0 0 1px rgba(0,0,0,.85),0 1px 2px rgba(0,0,0,.6);will-change:transform}
#dmruler{visibility:hidden}
body.dmoff #dm,body.pip #dm{display:none}
#bar #dmbtn svg text{font:600 10px -apple-system,BlinkMacSystemFont,"PingFang SC","Microsoft YaHei UI",sans-serif;fill:currentColor;stroke:none}
#dmbtn .slash{display:none}
body.dmoff #dmbtn{color:rgba(255,255,255,.5)}
body.dmoff #dmbtn .slash{display:block}
/* Fingers: larger targets, the progress on a row of its own, and no volume,
   which the phone's buttons set. */
body.touch{-webkit-touch-callout:none;-webkit-tap-highlight-color:transparent}
body.touch video{touch-action:none}
body.touch #bar{width:calc(100% - 20px);max-width:560px;padding:8px 12px;gap:2px;flex-direction:column-reverse;touch-action:none}
body.touch #transport{height:48px;gap:4px;justify-content:space-between}
body.touch #track{height:32px;gap:10px}
body.touch #bar .ctl{width:44px;height:44px}
body.touch #bar .ctl svg{width:22px;height:22px}
body.touch #transport #play{width:48px;height:48px;border-radius:24px}
body.touch #bar .time{font-size:12px;min-width:36px}
body.touch #seek{flex:1;width:auto;height:28px;background:transparent}
body.touch #seek::-webkit-slider-runnable-track{height:4px;border-radius:2px;
  background:linear-gradient(to right,rgba(255,255,255,.92) var(--p,0%),rgba(255,255,255,.22) var(--p,0%))}
body.touch #seek::-webkit-slider-thumb{width:18px;height:18px;margin-top:-7px;opacity:1}
body.touch #mute,body.touch #vol{display:none}
body.touch #rates{left:0;transform:none}
body.touch #rates button{height:40px;font-size:14px;min-width:84px}
</style></head>
<body><video id="v" playsinline webkit-playsinline preload="auto"></video>
<canvas id="pic" aria-hidden="true"></canvas>
<div id="dm" aria-hidden="true"><span id="dmruler"></span></div>
<div id="bar" role="group" aria-label="播放控制">
  <div id="transport" role="group" aria-label="播放与换集">
    <button id="prev" class="ctl" aria-label="上一集" title="上一集">
      <svg viewBox="0 0 24 24"><path d="M6 5v14"/><path d="M18 6.5 9.5 12 18 17.5z" fill="currentColor" stroke="none"/></svg>
    </button>
    <button id="rew" class="ctl" aria-label="快退 10 秒" title="快退 10 秒">
      <svg viewBox="0 0 24 24"><path d="M11 6 4 12l7 6zM20 6l-7 6 7 6z" fill="currentColor" stroke="none"/></svg>
    </button>
    <button id="play" class="ctl" aria-label="播放">
      <svg class="play" viewBox="0 0 24 24"><path d="M8 5.2v13.6L19 12z" fill="currentColor" stroke="none"/></svg>
      <svg class="pause" viewBox="0 0 24 24"><path d="M7 5h3.4v14H7zM13.6 5H17v14h-3.4z" fill="currentColor" stroke="none"/></svg>
    </button>
    <button id="fwd" class="ctl" aria-label="快进 10 秒" title="快进 10 秒">
      <svg viewBox="0 0 24 24"><path d="M13 6l7 6-7 6zM4 6l7 6-7 6z" fill="currentColor" stroke="none"/></svg>
    </button>
    <button id="next" class="ctl" aria-label="下一集" title="下一集">
      <svg viewBox="0 0 24 24"><path d="M18 5v14"/><path d="M6 6.5 14.5 12 6 17.5z" fill="currentColor" stroke="none"/></svg>
    </button>
  </div>
  <div id="track" role="group" aria-label="进度和音量">
    <span id="cur" class="time">0:00</span>
    <input id="seek" type="range" min="0" max="1000" step="1" value="0" aria-label="播放进度">
    <span id="dur" class="time">0:00</span>
    <button id="mute" class="ctl" aria-label="静音">
      <svg viewBox="0 0 24 24"><path d="M4 9h4l5-4v14l-5-4H4z" fill="currentColor" stroke="none"/><path class="wave" d="M16 9.2a4 4 0 0 1 0 5.6M18.6 6.8a7.5 7.5 0 0 1 0 10.4"/></svg>
    </button>
    <input id="vol" type="range" min="0" max="1" step="0.01" value="1" aria-label="音量">
    <div id="ratebox">
      <button id="rate" class="ctl" aria-label="播放速度 1.0×">1.0×</button>
      <div id="rates" role="menu" aria-label="播放速度" hidden>
        <button type="button" data-rate="0.5">0.5×</button>
        <button type="button" data-rate="0.75">0.75×</button>
        <button type="button" data-rate="1" class="on">1.0×</button>
        <button type="button" data-rate="1.25">1.25×</button>
        <button type="button" data-rate="1.5">1.5×</button>
        <button type="button" data-rate="2">2.0×</button>
      </div>
    </div>
    <button id="dmbtn" class="ctl" aria-label="关闭弹幕" title="弹幕（D）">
      <svg viewBox="0 0 24 24"><rect x="3.5" y="4.5" width="17" height="15" rx="4"/><text x="12" y="15.6" text-anchor="middle">弹</text><path class="slash" d="M5 19.5 19 4.5"/></svg>
    </button>
    <button id="pip" class="ctl" aria-label="小窗播放">
      <svg viewBox="0 0 24 24"><rect x="3" y="5" width="18" height="14" rx="2.2"/><rect x="12" y="12" width="7.5" height="5.5" rx="1.2" fill="currentColor" stroke="none"/></svg>
    </button>
  </div>
</div>
<div id="hud"></div>
<script>
const v = document.getElementById('v');
const hud = document.getElementById('hud');
const bar = document.getElementById('bar');
const seek = document.getElementById('seek');
const vol = document.getElementById('vol');
const cur = document.getElementById('cur');
const dur = document.getElementById('dur');
const playBtn = document.getElementById('play');
const prevBtn = document.getElementById('prev');
const rewBtn = document.getElementById('rew');
const fwdBtn = document.getElementById('fwd');
const nextBtn = document.getElementById('next');
const muteBtn = document.getElementById('mute');
const pipBtn = document.getElementById('pip');
const rateBtn = document.getElementById('rate');
const rateMenu = document.getElementById('rates');
const speeds = [0.5, 0.75, 1, 1.25, 1.5, 2];
const touch = /[?&]touch=1/.test(location.search) || matchMedia('(pointer: coarse)').matches;
let ep = '', last = 0, brightness = 1, hudTimer = 0, hideTimer = 0, seeking = false;
let rate = 1, boost = 0; // boost is the speed while a finger holds the picture
let hold = false, dblInterval = 500, chromeOn = false;
const hideAfter = touch ? 3500 : 2000;
function send(type, extra) {
  fetch('event?type=' + type + '&ep=' + encodeURIComponent(ep) + (extra || '')).catch(() => {});
}
function clamp(n, lo, hi) { return Math.max(lo, Math.min(hi, n)) }
function fmt(t) {
  if (!isFinite(t) || t < 0) t = 0;
  t = Math.floor(t);
  return Math.floor(t / 60) + ':' + (t % 60 < 10 ? '0' : '') + (t % 60);
}
function fill(el) {
  const lo = +el.min || 0, hi = +el.max || 1;
  el.style.setProperty('--p', ((+el.value - lo) / (hi - lo) * 100) + '%');
}
function syncTime() {
  if (!seeking && isFinite(v.duration) && v.duration > 0) {
    seek.value = Math.round(v.currentTime / v.duration * 1000);
  }
  fill(seek); fill(vol);
  cur.textContent = fmt(v.currentTime);
  dur.textContent = fmt(v.duration);
}
function syncVolume() {
  vol.value = v.muted ? 0 : v.volume;
  fill(vol);
  document.body.classList.toggle('muted', v.muted || v.volume === 0);
}
function syncPlay() {
  document.body.classList.toggle('playing', !v.paused);
  playBtn.setAttribute('aria-label', v.paused ? '播放' : '暂停');
}
function setChrome(on) {
  if (on === chromeOn) return;
  chromeOn = on;
  document.body.classList.toggle('controls', on);
  // The player's top buttons are native, so tell Go to hide and show them
  // with this bar.
  send('chrome', on ? '&on=1' : '&on=0');
}
function showControls() {
  setChrome(true);
  clearTimeout(hideTimer);
  if (!v.paused && rateMenu.hidden) hideTimer = setTimeout(hideControls, hideAfter);
}
function hideControls() {
  rateMenu.hidden = true;
  setChrome(false);
}
function rateLabel(r) { return r.toFixed(2).replace(/0$/, '') + '\u00d7' }
function applyRate() {
  v.defaultPlaybackRate = rate;
  v.playbackRate = soft && sfStall ? 0 : boost || rate;
  rateBtn.textContent = rateLabel(rate);
  rateBtn.setAttribute('aria-label', '播放速度 ' + rateLabel(rate));
  for (const b of rateMenu.children) b.classList.toggle('on', +b.dataset.rate === rate);
}
function setRate(r) {
  if (speeds.indexOf(r) < 0) return;
  rate = r;
  applyRate();
  rateMenu.hidden = true;
  showHud('速度 ' + rateLabel(rate));
  showControls();
}
function showHud(text) {
  hud.textContent = text;
  hud.classList.add('show');
  clearTimeout(hudTimer);
  hudTimer = setTimeout(() => hud.classList.remove('show'), 900);
}
// Where the web view has no decoder for HEVC, the app decodes the picture:
// v plays the episode's sound alone and keeps the clock, and pic shows the
// pictures as they come due. The page asks for a few at a time and holds
// less than a second of them. When none is there in time, the sound waits.
const pic = document.getElementById('pic');
const picCtx = pic.getContext('2d', {alpha: false});
const softFirst = !v.canPlayType('video/mp4; codecs="hvc1.1.6.L93.B0"') || /[?&]soft=1/.test(location.search);
const sfHold = 24, sfReady = 6; // pictures to keep, and to have before the sound goes on
let soft = softFirst, srcURL = '', startAt = 0;
let sfId = Date.now(), sfFrom = 0, sfFrames = [], sfAsk = null, sfEnd = false, sfFails = 0;
let sfStall = false, sfDrawn = false, sfAt = 0, sfWorked = false, sfTold = false;
let sfRaf = 0, sfSeek = 0, sfSlow = 0, sfPlain = typeof VideoFrame === 'undefined';
function load(src, start) {
  srcURL = src; startAt = start;
  sfReset();
  document.body.classList.toggle('soft', soft);
  v.src = soft ? src.replace('/v/', '/s/') : src;
  applyRate(); // a new src can clear the element's rate
  if (start > 0) v.addEventListener('loadedmetadata', () => { v.currentTime = start }, {once: true});
  if (soft) sfStart(start);
}
function start() {
  if (!hold) v.play().catch(e => {
    // A source without a decoder fails here and in the error event, which
    // decides what comes next.
    if (e.name !== 'AbortError' && e.name !== 'NotSupportedError') send('error', '&msg=' + encodeURIComponent(e.message));
  });
}
// goSoft plays on with the app's pictures, unless it does already.
function goSoft() {
  if (soft || !srcURL) return false;
  soft = true;
  load(srcURL, v.currentTime || startAt);
  start();
  return true;
}
function sfReset() {
  if (sfAsk) sfAsk.abort();
  clearTimeout(sfSeek); clearTimeout(sfSlow);
  sfAsk = null; sfFrames = []; sfEnd = false; sfDrawn = false; sfStall = false; sfTold = false;
}
function sfStart(t) {
  if (sfAsk) sfAsk.abort();
  sfAsk = null; sfFrames = []; sfEnd = false; sfDrawn = false;
  sfId++; sfFrom = sfAt = t;
  sfWait(true);
  sfFill(); sfRun();
}
function sfFill() {
  if (!soft || sfAsk || sfEnd || sfFrames.length >= sfHold) return;
  const id = sfId, ask = new AbortController();
  sfAsk = ask;
  fetch(srcURL.replace('/v/', '/f/') + '?id=' + id + '&t=' + sfFrom.toFixed(3), {signal: ask.signal}).then(r => {
    if (!r.ok) throw new Error('HTTP ' + r.status);
    return r.arrayBuffer().then(b => [b, r.headers.get('X-End') === '1']);
  }).then(([buf, end]) => {
    if (sfAsk !== ask) return;
    sfAsk = null; sfFails = 0; sfEnd = end;
    const d = new DataView(buf);
    for (let p = 0; p + 20 <= buf.byteLength;) {
      const w = d.getUint16(p + 8, true), h = d.getUint16(p + 10, true), n = w * h * 3 / 2;
      sfFrames.push({t: d.getFloat64(p, true), w, h, hd: d.getUint16(p + 12, true) === 1,
        full: d.getUint16(p + 14, true) === 1, data: new Uint8Array(buf, p + 20, n)});
      p += 20 + n;
    }
    sfRun(); sfFill();
  }).catch(e => {
    if (sfAsk !== ask) return;
    sfAsk = null;
    if (++sfFails > 3) { fail(e.message); return }
    sfSeek = setTimeout(() => sfStart(v.currentTime), 500 * sfFails);
  });
}
function sfRun() { if (soft && !sfRaf) sfRaf = requestAnimationFrame(sfTick) }
function sfTick() {
  sfRaf = 0;
  if (!soft || !srcURL) return;
  // Before its metadata the video is at 0, wherever it is to start.
  const t = (v.readyState > 0 && !v.seeking ? v.currentTime : sfFrom) * 1000;
  let f = null;
  while (sfFrames.length && sfFrames[0].t <= t + 8) f = sfFrames.shift();
  if (!f && !sfDrawn) f = sfFrames.shift(); // the picture where a start or a seek lands
  if (f) { sfPaint(f); sfAt = f.t / 1000; sfDrawn = sfWorked = true }
  sfFill();
  if (sfEnd || sfFrames.length >= sfReady) sfWait(false);
  else if (!sfFrames.length && t / 1000 - sfAt > 0.15) {
    // Far behind, as after the page was hidden: start again from here.
    if (t / 1000 - sfAt > 3 && !sfStall) sfStart(t / 1000); else sfWait(true);
  }
  if (!v.paused || sfStall || !sfDrawn) sfRun();
}
// sfWait holds the sound for the pictures, or lets it go on.
function sfWait(on) {
  if (on === sfStall) return;
  sfStall = on;
  applyRate();
  clearTimeout(sfSlow);
  if (on) sfSlow = setTimeout(() => { if (!v.paused) { sfTold = true; send('waiting') } }, 400);
  else if (sfTold) { sfTold = false; send('playing', '&soft=1') }
}
function sfPaint(f) {
  if (pic.width !== f.w || pic.height !== f.h) { pic.width = f.w; pic.height = f.h; dmLayout() }
  if (!sfPlain) {
    try {
      const vf = new VideoFrame(f.data, {format: 'I420', codedWidth: f.w, codedHeight: f.h, timestamp: Math.round(f.t * 1000),
        colorSpace: {matrix: f.hd ? 'bt709' : 'smpte170m', primaries: 'bt709', transfer: 'bt709', fullRange: f.full}});
      picCtx.drawImage(vf, 0, 0);
      vf.close();
      return;
    } catch (e) { sfPlain = true }
  }
  const {w, h, data} = f, img = picCtx.createImageData(w, h), out = img.data, cb = w * h, cr = cb + cb / 4;
  const [rv, gu, gv, bu] = f.hd ? [1.5748, 0.1873, 0.4681, 1.8556] : [1.402, 0.3441, 0.7141, 1.772];
  const ys = f.full ? 1 : 255 / 219, cs = f.full ? 1 : 255 / 224, y0 = f.full ? 0 : 16;
  for (let y = 0, i = 0, o = 0; y < h; y++) {
    for (let x = 0; x < w; x++, i++, o += 4) {
      const c = (y >> 1) * (w >> 1) + (x >> 1);
      const l = (data[i] - y0) * ys, u = (data[cb + c] - 128) * cs, r = (data[cr + c] - 128) * cs;
      out[o] = l + rv * r; out[o + 1] = l - gu * u - gv * r; out[o + 2] = l + bu * u; out[o + 3] = 255;
    }
  }
  picCtx.putImageData(img, 0, 0);
}
// fail tells the app that the episode does not play. Sound that has no
// decoder either, as AAC on a Linux without GStreamer's libav plugin, is
// what the app can name.
function fail(msg) {
  if (soft && !sfWorked) soft = softFirst; // the next try may do without
  send('error', '&msg=' + encodeURIComponent(msg) + (v.canPlayType('audio/mp4; codecs="mp4a.40.2"') ? '' : '&aac=0'));
}
// 弹幕 fly from the picture's right edge to its left, over its upper part,
// in lanes where no line catches up with the one ahead. Their clock is
// the video's: they pause, speed up and jump with it.
const dmLayer = document.getElementById('dm');
const dmRuler = document.getElementById('dmruler');
const dmBtn = document.getElementById('dmbtn');
const dmLate = 1500; // ms a line may come late and still fly
const dmWait = 2500; // ms a line waits for a free lane
const dmGap = 28; // px between two lines of a lane
let dmOn = true, dmLines = [], dmNext = 0, dmQueue = [], dmLanes = [], dmFly = new Set(), dmTimer = 0;
let dmBox = null, dmScale = 1;
function dmLayout() {
  const W = window.innerWidth, H = window.innerHeight;
  if (!W || !H) return;
  const pw = soft ? sfDrawn && pic.width : v.videoWidth, ph = soft ? pic.height : v.videoHeight;
  const ar = pw > 0 && ph > 0 ? pw / ph : 9 / 16;
  let w = W, h = H;
  if (W / H > ar) w = Math.round(H * ar); else h = Math.round(W / ar);
  const left = Math.round((W - w) / 2), top = Math.round((H - h) / 2);
  Object.assign(dmLayer.style, {left: left + 'px', top: top + 'px', width: w + 'px', height: h + 'px'});
  const baseSize = clamp(Math.round(h * 0.024), 13, 22);
  const fs = Math.round(baseSize * dmScale), lh = Math.round(fs * 1.6);
  const lanes = clamp(Math.floor(h * 0.3 / lh), dmScale === 1 ? 3 : 1, 6);
  // Flights measured at the old size no longer fit these lanes.
  if (dmBox && dmBox.fs !== fs) dmSeek();
  // Clear of the window's title bar, where the exit and toolbar sit.
  dmBox = {w, fs, lh, top: Math.max(48 - top, Math.round(h * 0.06)), dur: clamp(w * 13, 5500, 10000)};
  while (dmLanes.length < lanes) dmLanes.push({clear: -Infinity, exit: -Infinity});
  dmLanes.length = lanes;
}
function dmIndex(t) {
  let lo = 0, hi = dmLines.length;
  while (lo < hi) { const m = (lo + hi) >> 1; if (dmLines[m].t < t) lo = m + 1; else hi = m }
  return lo;
}
function dmClear() {
  for (const f of dmFly) { f.anim.cancel(); f.el.remove() }
  dmFly.clear();
  dmQueue = [];
  for (const l of dmLanes) { l.clear = -Infinity; l.exit = -Infinity }
}
// dmSeek starts over from the playhead: what is flying goes, and lines
// after it fly again.
function dmSeek() {
  dmClear();
  for (const l of dmLines) l.shown = false;
  dmNext = dmIndex(v.currentTime * 1000);
}
function dmReset() { dmClear(); dmLines = []; dmNext = 0 }
// The lines are let go on a timer rather than on frames, which the page
// stops drawing when the system deems it hidden; the flight itself is an
// animation.
function dmRun() {
  if (!dmTimer && dmShown() && !v.paused && dmLines.length) dmTimer = setInterval(dmTick, 100);
}
// dmShown reports whether 弹幕 can fly: on, and the picture in the page
// rather than in the small window.
function dmShown() { return dmOn && !document.body.classList.contains('pip') }
function dmTick() {
  if (!dmShown() || v.paused || !v.src) { clearInterval(dmTimer); dmTimer = 0; return }
  const t = v.currentTime * 1000;
  while (dmNext < dmLines.length && dmLines[dmNext].t <= t) {
    const l = dmLines[dmNext++];
    if (!l.shown && t - l.t <= dmLate) { l.shown = true; dmQueue.push(l) }
  }
  if (dmQueue.length) dmQueue = dmQueue.filter(l => t - l.t <= dmWait && !dmLaunch(l, t));
}
// dmLaunch flies l from now, t, if a lane has room, and reports whether
// it did.
function dmLaunch(l, t) {
  if (!dmBox) dmLayout();
  if (!dmBox) return false;
  const W = dmBox.w, D = dmBox.dur;
  if (l.fs !== dmBox.fs) {
    dmRuler.style.fontSize = dmBox.fs + 'px';
    dmRuler.textContent = l.s;
    l.w = dmRuler.offsetWidth; l.fs = dmBox.fs;
  }
  const speed = (W + l.w) / D; // px per ms of play
  let lane = -1;
  for (let i = 0; i < dmLanes.length; i++) {
    const n = dmLanes[i];
    // The lane's last line is all in, and this one, faster for being
    // longer, reaches the left edge only after it has gone.
    if (t >= n.clear && t + W / speed >= n.exit) { lane = i; break }
  }
  if (lane < 0) return false;
  dmLanes[lane].clear = t + (l.w + dmGap) / speed;
  dmLanes[lane].exit = t + D;
  const el = document.createElement('div');
  el.className = 'd';
  el.textContent = l.s;
  el.style.fontSize = dmBox.fs + 'px';
  el.style.top = (dmBox.top + lane * dmBox.lh) + 'px';
  dmLayer.appendChild(el);
  const anim = el.animate([{transform: 'translateX(' + W + 'px)'}, {transform: 'translateX(' + (-l.w) + 'px)'}],
    {duration: D, easing: 'linear'});
  anim.playbackRate = v.playbackRate;
  const f = {el, anim};
  dmFly.add(f);
  anim.onfinish = () => { el.remove(); dmFly.delete(f) };
  return true;
}
function dmPause() { for (const f of dmFly) f.anim.pause() }
function dmPlay() {
  for (const f of dmFly) { f.anim.playbackRate = v.playbackRate; f.anim.play() }
  dmRun();
}
window.kx = {
  play(src, id, at) {
    ep = id; last = 0; seeking = false;
    dmReset();
    load(src, at);
    start();
  },
  stop() { srcURL = ''; sfReset(); v.pause(); v.removeAttribute('src'); v.load(); dmReset() },
  // danmaku takes lines of episode id, each [ms, text]; they may come in
  // any order and while the episode plays.
  danmaku(id, lines) {
    if (id !== ep || !lines || !lines.length) return;
    dmLines = dmLines.concat(lines.map(l => ({t: l[0], s: l[1], w: 0, fs: 0, shown: false})));
    dmLines.sort((a, b) => a.t - b.t);
    // Lines that just came due still fly.
    dmNext = dmIndex(v.currentTime * 1000 - dmLate);
    dmRun();
  },
  setDanmakuScale(scale) {
    if (scale === dmScale) return;
    dmScale = scale;
    dmLayout();
  },
  setDanmaku(on, quiet) {
    on = !!on;
    if (on === dmOn) return;
    dmOn = on;
    document.body.classList.toggle('dmoff', !on);
    dmBtn.setAttribute('aria-label', on ? '关闭弹幕' : '打开弹幕');
    if (on) { dmSeek(); dmRun() } else dmClear();
    if (!quiet) { showHud(on ? '弹幕已开启' : '弹幕已关闭'); showControls() }
  },
  pause() { v.pause() },
  setHold(on) {
    hold = !!on;
    if (hold) v.pause();
    else if (v.src) v.play().catch(() => {});
  },
  setDoubleClickInterval(ms) {
    if (isFinite(ms) && ms >= 100 && ms <= 5000) dblInterval = ms;
  },
  toggle() { v.paused ? v.play() : v.pause() },
  seek(d) {
    v.currentTime = Math.max(0, Math.min(v.duration || Infinity, v.currentTime + d));
    showHud((d < 0 ? '快退 ' : '快进 ') + Math.abs(d) + ' 秒');
    showControls();
  },
  nudgeRate(d) {
    let i = speeds.indexOf(rate);
    if (i < 0) i = speeds.indexOf(1);
    const n = i + d;
    if (n < 0 || n >= speeds.length) return;
    setRate(speeds[n]);
  },
};
// The right half of the video scrolls the volume, the left half its
// brightness, by a mouse's wheel or a touchpad.
window.addEventListener('wheel', e => {
  const dy = e.deltaMode === 1 ? e.deltaY * 16 : e.deltaY;
  if (!v.src || Math.abs(dy) < 0.5) return;
  e.preventDefault();
  if (e.clientX >= window.innerWidth / 2) {
    const before = v.volume;
    v.volume = clamp(v.volume - dy / 800, 0, 1);
    if (v.volume === 0) v.muted = true;
    else if (v.volume > before) v.muted = false;
    syncVolume();
    showHud('音量 ' + Math.round(v.volume * 100) + '%');
  } else {
    brightness = clamp(brightness - dy / 1000, 0.25, 1.6);
    v.style.filter = pic.style.filter = 'brightness(' + brightness.toFixed(2) + ')';
    showHud('亮度 ' + Math.round(brightness * 100) + '%');
  }
}, {passive: false});
playBtn.addEventListener('click', () => kx.toggle());
prevBtn.addEventListener('click', () => { send('prev'); showHud('上一集') });
nextBtn.addEventListener('click', () => { send('next'); showHud('下一集') });
rewBtn.addEventListener('click', () => kx.seek(-10));
fwdBtn.addEventListener('click', () => kx.seek(10));
muteBtn.addEventListener('click', () => {
  if (v.volume === 0) { v.volume = 1; v.muted = false } else { v.muted = !v.muted }
  syncVolume();
});
pipBtn.addEventListener('click', () => {
  // The page's own API keeps the click's gesture; Go's toggle is the
  // fallback for a WebKit that doesn't expose it.
  if (document.pictureInPictureElement) {
    document.exitPictureInPicture().catch(() => send('pip'));
  } else if (v.requestPictureInPicture) {
    v.requestPictureInPicture().catch(() => send('pip'));
  } else {
    send('pip');
  }
});
vol.addEventListener('input', () => {
  v.volume = +vol.value;
  v.muted = v.volume === 0;
  syncVolume();
});
// Blur only when the pointer lets go, so the arrow keys keep working
// after a keyboard volume change.
vol.addEventListener('pointerup', () => vol.blur());
// A click on the picture plays or pauses it, as the video's controls do;
// a double click, held back until the system's double-click window has
// passed, changes to or from the theater instead.
let clickTimer = 0;
v.addEventListener('click', e => {
  clearTimeout(clickTimer);
  if (touch) {
    // A tap brings the controls out; with them out, it plays or pauses.
    if (Date.now() - gestureAt < 400) return;
    if (chromeOn) kx.toggle(); else showControls();
    return;
  }
  if (e.detail > 1) return;
  // A little past the system interval, so the dblclick still wins at the
  // boundary.
  clickTimer = setTimeout(() => kx.toggle(), dblInterval + 40);
});
v.addEventListener('dblclick', () => {
  clearTimeout(clickTimer);
  if (!touch) send('theater');
});
// Fingers on the picture: up goes to the next episode, down to the one
// before, and holding still plays at double speed until it lifts.
let gestureAt = 0, finger = null, holdTimer = 0;
function endBoost() {
  clearTimeout(holdTimer);
  if (!boost) return;
  boost = 0; gestureAt = Date.now();
  applyRate();
  hud.classList.remove('show');
}
if (touch) {
  document.body.classList.add('touch');
  const row = document.getElementById('transport');
  row.prepend(document.getElementById('ratebox'));
  row.append(document.getElementById('dmbtn'));
  document.getElementById('track').append(pipBtn);
  v.addEventListener('touchstart', e => {
    endBoost();
    finger = e.touches.length === 1 ? {x: e.touches[0].clientX, y: e.touches[0].clientY} : null;
    if (finger && !v.paused) holdTimer = setTimeout(() => {
      boost = 2; applyRate(); showHud('2\u00d7 速度'); clearTimeout(hudTimer);
    }, 450);
  }, {passive: true});
  v.addEventListener('touchmove', e => {
    if (finger && Math.hypot(e.touches[0].clientX - finger.x, e.touches[0].clientY - finger.y) > 12) clearTimeout(holdTimer);
  }, {passive: true});
  v.addEventListener('touchend', e => {
    const was = finger, up = e.changedTouches[0], boosted = boost > 0;
    finger = null;
    endBoost();
    if (!was || boosted) return;
    const dx = up.clientX - was.x, dy = up.clientY - was.y;
    if (Math.abs(dy) < 70 || Math.abs(dy) < Math.abs(dx) * 1.5) return;
    gestureAt = Date.now();
    send(dy < 0 ? 'next' : 'prev');
    showHud(dy < 0 ? '下一集' : '上一集');
  });
  v.addEventListener('touchcancel', () => { finger = null; endBoost() });
}
seek.addEventListener('input', () => {
  seeking = true;
  if (isFinite(v.duration)) v.currentTime = seek.value / 1000 * v.duration;
  fill(seek); cur.textContent = fmt(v.currentTime);
});
function endSeek(blur) {
  if (seeking) { seeking = false; syncTime() }
  if (blur) seek.blur();
}
seek.addEventListener('pointerup', () => endSeek(true));
seek.addEventListener('change', () => endSeek(false));
document.addEventListener('pointerup', () => { if (seeking) endSeek(true) });
v.addEventListener('loadedmetadata', () => { applyRate(); syncTime() });
v.addEventListener('durationchange', syncTime);
v.addEventListener('timeupdate', syncTime);
v.addEventListener('volumechange', syncVolume);
v.addEventListener('play', () => { syncPlay(); showControls() });
v.addEventListener('pause', () => { syncPlay(); showControls() });
window.addEventListener('mousemove', e => {
  if (touch) return; // a tap sends one too
  if (e.target && e.target.closest && e.target.closest('#bar')) {
    clearTimeout(hideTimer);
    setChrome(true);
    return;
  }
  showControls();
});
if (touch) bar.addEventListener('pointerdown', showControls);
else bar.addEventListener('mouseenter', () => { clearTimeout(hideTimer); setChrome(true) });
bar.addEventListener('mouseleave', () => { clearTimeout(hideTimer); if (!v.paused) hideTimer = setTimeout(hideControls, hideAfter) });
rateBtn.addEventListener('click', () => {
  rateMenu.hidden = !rateMenu.hidden;
  if (!rateMenu.hidden) { clearTimeout(hideTimer); setChrome(true) }
});
rateMenu.addEventListener('click', e => {
  const b = e.target.closest('button');
  if (b) setRate(+b.dataset.rate);
});
document.addEventListener('pointerdown', e => {
  if (rateMenu.hidden) return;
  if (e.target.closest('#rates') || e.target.closest('#rate')) return;
  rateMenu.hidden = true;
});
v.addEventListener('loadedmetadata', () => {
  // A file whose sound plays and whose picture has no decoder has no width.
  if (!soft && v.videoWidth === 0 && goSoft()) return;
  dmLayout();
});
v.addEventListener('play', sfRun);
v.addEventListener('seeking', () => {
  // The start's own seek lands where the pictures start already.
  if (!soft || Math.abs(v.currentTime - sfFrom) < 0.01 && sfAt - sfFrom < 0.1) return;
  clearTimeout(sfSeek);
  sfSeek = setTimeout(() => sfStart(v.currentTime), 120); // once a drag rests
});
window.addEventListener('resize', dmLayout);
v.addEventListener('playing', dmPlay);
v.addEventListener('pause', dmPause);
v.addEventListener('waiting', dmPause);
v.addEventListener('seeking', dmSeek);
// Tell the app where a seek landed now, not at the next progress, so
// the 弹幕 there are read.
v.addEventListener('seeked', () => { last = 0 });
v.addEventListener('ratechange', () => { for (const f of dmFly) f.anim.playbackRate = v.playbackRate });
// The small window shows only the picture; the 弹幕 wait for it to come
// back.
function dmPip(on) {
  if (on === document.body.classList.contains('pip')) return;
  document.body.classList.toggle('pip', on);
  if (on) dmClear(); else { dmSeek(); dmRun() }
}
v.addEventListener('enterpictureinpicture', () => dmPip(true));
v.addEventListener('leavepictureinpicture', () => dmPip(false));
v.addEventListener('webkitpresentationmodechanged', () => dmPip(v.webkitPresentationMode === 'picture-in-picture'));
dmBtn.addEventListener('click', () => {
  const on = !dmOn;
  kx.setDanmaku(on);
  send('danmaku', '&on=' + (on ? 1 : 0));
});
v.addEventListener('ended', () => send('ended'));
v.addEventListener('playing', () => { if (soft && sfStall) sfTold = true; else send('playing', soft ? '&soft=1' : '') });
v.addEventListener('waiting', () => send('waiting'));
v.addEventListener('error', () => { if (!goSoft()) fail(v.error ? String(v.error.code) : '') });
v.addEventListener('timeupdate', () => {
  const now = Date.now();
  if (now - last < 3000) return;
  last = now;
  send('progress', '&t=' + v.currentTime.toFixed(1) + '&d=' + (v.duration || 0).toFixed(1));
});
v.addEventListener('pause', () => {
  if (v.currentTime > 0) send('progress', '&t=' + v.currentTime.toFixed(1) + '&d=' + (v.duration || 0).toFixed(1));
});
document.addEventListener('keydown', e => {
  if (e.target && e.target.closest && e.target.closest('#bar')) return;
  if (e.key === ' ') { e.preventDefault(); kx.toggle() }
  else if (e.key === 'ArrowLeft') { e.preventDefault(); kx.seek(e.shiftKey ? -30 : -5) }
  else if (e.key === 'ArrowRight') { e.preventDefault(); kx.seek(e.shiftKey ? 30 : 5) }
  else if (e.key === '[') { e.preventDefault(); kx.nudgeRate(-1) }
  else if (e.key === ']') { e.preventDefault(); kx.nudgeRate(1) }
  else if ((e.key === 'd' || e.key === 'D') && !e.metaKey && !e.ctrlKey && !e.altKey) { e.preventDefault(); dmBtn.click() }
  else if (e.key === 'ArrowDown') { e.preventDefault(); send('next') }
  else if (e.key === 'ArrowUp') { e.preventDefault(); send('prev') }
});
syncPlay(); syncVolume(); syncTime(); showControls();
</script></body></html>`
