package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/beilunyang/openhongguo/sdk"
	"github.com/beilunyang/openhongguo/sdk/model"
	"github.com/egoist/mygo"
)

// playback is the episode the player shows. It belongs to the main thread.
type playback struct {
	seriesID string
	number   int
	start    float64 // where to start, in seconds
	gen      int     // tells this start from later ones
	state    playState
	msg      string
	pending  bool // waits for the series to load

	epID   string // the episode, once its series has loaded
	at     int64  // the playhead, in ms, as the page last told it
	onPage bool   // the page was told to play it
	dmSent int    // how many of its 弹幕 lines the page has

	src           string // the current proxy URL
	preloadSrc    string // the actual stream URL whose prefix was preloaded
	oldSrc        string // the previous source kept for picture in picture
	oldPreloadSrc string // the previous source's preload cache
	soft          bool   // the page is using the software-decoder stream
}

type playState int

const (
	playResolving playState = iota // finding the episode's file
	playBuffering                  // the video loads
	playPlaying
	playFailed
)

// future is an episode's playback model being resolved, shared by the
// start of the episode and the prefetch before it.
type future struct {
	done chan struct{}
	pb   *model.Playback
	err  error

	srcMu    sync.Mutex
	srcReady bool
	src      string
	srcErr   error
}

// preloadJob is the one optional video preloading task. It belongs to the
// main thread; only its context is handed to the proxy worker.
type preloadJob struct {
	gen      int
	seriesID string
	number   int
	epID     string
	ctx      context.Context
	cancel   context.CancelFunc
	src      string
}

// resolve returns the episode's playback model, resolving it unless a
// prefetch did or is doing it.
func (a *app) resolve(ep model.Episode) *future {
	if f := a.futures[ep.ID]; f != nil {
		select {
		case <-f.done:
			if f.err == nil && !expired(f.pb) {
				return f
			}
		default:
			return f
		}
	}
	f := &future{done: make(chan struct{})}
	a.futures[ep.ID] = f
	go func() {
		defer close(f.done)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		f.pb, f.err = a.client.ResolvePlayback(ctx, ep.ID, sdk.PlaybackOptions{})
		if errors.Is(f.err, sdk.ErrDRMProtected) && f.pb != nil {
			f.err = nil // ContentKey decrypts it
		}
	}()
	return f
}

// expired reports a model whose CDN URLs expire within a minute.
func expired(pb *model.Playback) bool {
	return pb == nil || pb.ExpiresAt > 0 && time.Unix(pb.ExpiresAt, 0).Before(time.Now().Add(time.Minute))
}

// play stops the current video when the viewer chooses an episode.
func (a *app) play(seriesID string, n int, start float64) {
	a.evalJS("kx.stop()")
	a.openEpisode(seriesID, n, start)
}

// openEpisode opens the player on episode n of the series, from start seconds in.
func (a *app) openEpisode(seriesID string, n int, start float64) {
	old := a.cur
	job := a.preloading
	keepPreload := job != nil && job.seriesID == seriesID && job.number == n
	keptPreloadSrc := ""
	if keepPreload {
		keptPreloadSrc = job.src
	}
	if job != nil {
		a.cancelPreload(keepPreload)
	}
	a.gen++
	p := &playback{seriesID: seriesID, number: n, start: start, gen: a.gen, preloadSrc: keptPreloadSrc}
	if old != nil {
		p.soft = old.soft
		p.oldSrc, p.oldPreloadSrc = old.src, old.preloadSrc
	}
	a.cur = p
	switch path := a.router.Path(); {
	case path == "/play/"+seriesID:
	case strings.HasPrefix(path, "/play/"):
		// Another season, in the same place: Back leaves the player.
		a.router.Replace("/play/" + seriesID)
	default:
		a.router.Push("/play/" + seriesID)
	}
	if a.ensureWebView(); a.cur.state == playFailed {
		return // no player to play it in; 重试 tries to make one again
	}
	if a.playerTutorialOn {
		a.evalJS("kx.setHold(true)") // before the episode resolves and plays
	}
	sp := a.seriesPage(seriesID)
	if sp.series == nil {
		a.cur.pending = true // fillPending starts it
		return
	}
	a.startEpisode(sp)
}

// fillPending starts the episode that waited for its series.
func (a *app) fillPending(sp *seriesPage) {
	if p := a.cur; p != nil && p.pending && p.seriesID == sp.id {
		p.pending = false
		a.startEpisode(sp)
	}
}

func (a *app) startEpisode(sp *seriesPage) {
	p := a.cur
	ep, ok := sp.episode(p.number)
	if !ok {
		p.state, p.msg = playFailed, fmt.Sprintf("没有第 %d 集", p.number)
		return
	}
	if !ep.Playable {
		p.state, p.msg = playFailed, "这一集需要登录才能观看"
		return
	}
	if sp.series != nil && sp.series.Platform == model.PlatformUnknown {
		p.state, p.msg = playFailed, "这是小说或有声书，不能播放"
		return
	}
	p.state, p.msg = playResolving, ""
	p.epID, p.at = ep.ID, int64(p.start*1000)
	a.recordWatch(sp, p.number, p.start, 0, false)
	a.feedDanmaku() // as the episode resolves
	gen, start := p.gen, p.start
	f := a.resolve(ep)
	var attempt func(*future, bool)
	attempt = func(f *future, retried bool) {
		go func() {
			<-f.done
			if !retried && (f.err != nil || expired(f.pb)) {
				a.update(func() {
					if a.cur == nil || a.cur.gen != gen {
						return
					}
					a.cancelPreload(false)
					if a.futures[ep.ID] == f {
						delete(a.futures, ep.ID)
					}
					attempt(a.resolve(ep), true)
				})
				return
			}
			var src string
			var err error
			if f.err != nil || expired(f.pb) {
				err = f.err
				if err == nil {
					err = errors.New("播放地址已过期")
				}
			} else {
				src, err = a.sourceURL(f)
			}
			a.update(func() {
				if a.cur == nil || a.cur.gen != gen {
					return
				}
				if err != nil {
					a.cur.state, a.cur.msg = playFailed, friendly(err)
					delete(a.futures, ep.ID) // try afresh next time
					return
				}
				a.cur.state = playBuffering
				a.cur.src = src
				a.evalJS(fmt.Sprintf("kx.play(%q,%q,%s)", src, ep.ID, strconv.FormatFloat(start, 'f', 1, 64)))
				a.cur.onPage = true
				a.flushDanmaku()
			})
		}()
	}
	attempt(f, false)
}

// streamURL picks the best stream of the model and gives the proxy its
// key.
func (a *app) streamURL(f *future) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	pb, err := decodable(f.pb)
	if err != nil {
		return "", err
	}
	s, err := pb.Select("")
	if err != nil {
		return "", err
	}
	if s.HLS || s.Dash || pb.AudioURL != "" {
		return "", errors.New("暂不支持这种视频格式")
	}
	var key []byte
	if pb.Protected || s.Protected {
		k, err := sdk.ContentKey(pb)
		if err != nil {
			return "", err
		}
		if key, err = hex.DecodeString(k.Hex); err != nil {
			return "", err
		}
	}
	return a.proxy.add(streamURLs(s), streamURLs(softStream(pb, s)), key), nil
}

// sourceURL creates one proxy stream per resolved episode, even when the
// player and the optional preloader finish the same future concurrently.
func (a *app) sourceURL(f *future) (string, error) {
	f.srcMu.Lock()
	defer f.srcMu.Unlock()
	if f.srcReady && f.srcErr == nil {
		if _, ok := a.proxy.streamForURL(f.src); !ok {
			f.srcReady = false
		}
	}
	if !f.srcReady {
		f.src, f.srcErr = a.streamURL(f)
		f.srcReady = true
	}
	return f.src, f.srcErr
}

func (a *app) discardSource(src string) {
	if a.proxy == nil || src == "" {
		return
	}
	a.proxy.discard(src)
	for _, f := range a.futures {
		f.srcMu.Lock()
		if f.srcReady && a.proxy.sameSource(f.src, src) {
			f.src, f.srcErr, f.srcReady = "", nil, false
		}
		f.srcMu.Unlock()
	}
}

// preloadSource is the stream the player actually requests in software
// decoding mode; the normal URL is retained for the page's mode switch.
func preloadSource(src string, soft bool) string {
	if soft {
		return strings.Replace(src, "/v/", "/s/", 1)
	}
	return src
}

// streamURLs are where a stream's file is: its URL and its backup.

// decodable is the model without its streams in bytevc2, ByteDance's H.266,
// which only its own apps decode: neither a web view nor the app itself
// does. It fails when no other stream came; asking the server again may
// bring another codec.
func decodable(pb *model.Playback) (*model.Playback, error) {
	out := *pb
	out.Streams = slices.DeleteFunc(slices.Clone(pb.Streams), func(s model.Stream) bool {
		return strings.EqualFold(s.Codec, "bytevc2")
	})
	if len(out.Streams) == 0 && len(pb.Streams) > 0 {
		return nil, errors.New("服务器这次只给了放不了的视频格式，请重试")
	}
	return &out, nil
}

func streamURLs(s model.Stream) []string {
	var urls []string
	if s.URL != "" {
		urls = append(urls, s.URL)
	}
	if s.BackupURL != "" && s.BackupURL != s.URL {
		urls = append(urls, s.BackupURL)
	}
	return urls
}

// softStream is the best of the model's streams the app can decode itself:
// the largest up to softHeight. It is the zero Stream when best, the one
// chosen for the web view, is it already or there is no other.
func softStream(pb *model.Playback, best model.Stream) model.Stream {
	side := func(s model.Stream) int { return min(s.Width, s.Height) }
	var soft model.Stream
	if side(best) <= softHeight {
		return soft
	}
	for _, s := range pb.Streams {
		if s.URL == "" || s.HLS || s.Dash || s.Protected != best.Protected || side(s) == 0 || side(s) > softHeight {
			continue
		}
		if side(s) > side(soft) || side(s) == side(soft) && s.Bitrate > soft.Bitrate {
			soft = s
		}
	}
	return soft
}

// prepareFollowing resolves the next playable episode, including the first
// episode of the next season once that season's episodes are available.
func (a *app) prepareFollowing() {
	p := a.cur
	if p == nil {
		return
	}
	sp := a.series[p.seriesID]
	if sp == nil {
		return
	}
	if next, ok := sp.episode(p.number + 1); ok {
		if next.Playable {
			f := a.resolve(next) // retain the resolved future
			if a.preloadNext {
				a.startPreload(p, next, f)
			}
		}
		return
	}
	ns, ok := sp.nextSeason()
	if !ok {
		return
	}
	nsp := a.series[ns.SeriesID]
	if nsp == nil || nsp.series == nil {
		a.seriesPage(ns.SeriesID)
		return
	}
	if first, ok := nsp.episode(1); ok && first.Playable {
		f := a.resolve(first)
		if a.preloadNext {
			a.startPreload(p, first, f)
		}
	}
}

func (a *app) startPreload(p *playback, ep model.Episode, f *future) {
	if a.preloading != nil && a.preloading.gen == p.gen && a.preloading.epID == ep.ID {
		return
	}
	a.cancelPreload(false)
	ctx, cancel := context.WithCancel(context.Background())
	seriesID := ep.SeriesID
	if seriesID == "" {
		seriesID = p.seriesID
	}
	job := &preloadJob{gen: p.gen, seriesID: seriesID, number: ep.Number, epID: ep.ID, ctx: ctx, cancel: cancel}
	a.preloading = job
	go func() {
		select {
		case <-f.done:
			timer := time.NewTimer(500 * time.Millisecond)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return
			}
			a.update(func() {
				if a.preloading != job || ctx.Err() != nil || a.cur == nil || a.cur.gen != job.gen || !a.preloadNext {
					return
				}
				if a.proxy == nil {
					a.preloading = nil
					return
				}
				src, err := a.sourceURL(f)
				if err != nil {
					f.srcMu.Lock()
					f.src, f.srcErr, f.srcReady = "", nil, false
					f.srcMu.Unlock()
					a.preloading = nil
					return
				}
				job.src = preloadSource(src, p.soft)
				a.proxy.preload(ctx, job.src)
			})
		case <-ctx.Done():
		}
	}()
}

func (a *app) cancelPreload(keepSource bool) {
	job := a.preloading
	if job == nil {
		return
	}
	job.cancel()
	a.preloading = nil
	if !keepSource && job.src != "" && a.proxy != nil {
		a.discardSource(job.src)
	}
}

func (a *app) discardPlaybackPreload(p *playback) {
	if p == nil || p.preloadSrc == "" || a.proxy == nil {
		return
	}
	a.discardSource(p.preloadSrc)
	p.preloadSrc = ""
}

// step plays the episode d after the one playing, if there is one.
func (a *app) step(d int) {
	p := a.cur
	if p == nil {
		return
	}
	sp := a.series[p.seriesID]
	if sp == nil {
		return
	}
	if d > 0 {
		if id, n, ok := a.following(sp, p.number); ok {
			a.play(id, n, 0)
		}
		return
	}
	if _, ok := sp.episode(p.number + d); ok {
		a.play(p.seriesID, p.number+d, 0)
	}
}

// onPlayerEvent hears what the player page's video did.
func (a *app) onPlayerEvent(q url.Values) {
	p := a.cur
	if p == nil {
		return
	}
	sp := a.series[p.seriesID]
	// Controls belong to the player, not the episode that sent them:
	// between stop and the next play the page still names the old one.
	switch q.Get("type") {
	case "theater":
		a.toggleTheater()
		return
	case "pip":
		if a.web != nil {
			a.web.Page().TogglePictureInPicture()
		}
		return
	case "chrome":
		a.playerChrome = q.Get("on") != "0"
		return
	case "danmaku":
		a.setDanmaku(q.Get("on") != "0")
		return
	case "next":
		a.step(1)
		return
	case "prev":
		a.step(-1)
		return
	}
	ep, _ := sp.episode(p.number)
	if id := q.Get("ep"); id != "" && id != ep.ID {
		return // an episode that played before
	}
	switch q.Get("type") {
	case "playing":
		p.state = playPlaying
		if p.oldSrc != "" {
			a.discardSource(p.oldSrc)
			p.oldSrc = ""
		}
		if p.oldPreloadSrc != "" {
			a.discardSource(p.oldPreloadSrc)
			p.oldPreloadSrc = ""
		}
		p.soft = q.Get("soft") == "1"
		a.prepareFollowing()
	case "waiting":
		a.cancelPreload(false)
		if p.state == playPlaying {
			p.state = playBuffering
		}
	case "progress":
		t, _ := strconv.ParseFloat(q.Get("t"), 64)
		d, _ := strconv.ParseFloat(q.Get("d"), 64)
		a.recordWatch(sp, p.number, t, d, false)
		p.at = int64(t * 1000)
		a.feedDanmaku()
	case "ended":
		a.recordWatch(sp, p.number, 0, 0, true)
		// Keep the ended video's source until the next one is ready.
		// Removing it would close WebKit's picture-in-picture window.
		if id, n, ok := a.following(sp, p.number); ok {
			a.openEpisode(id, n, 0)
		} else {
			a.discardPlaybackPreload(p)
		}
	case "error":
		a.cancelPreload(false)
		a.discardPlaybackPreload(p)
		p.state, p.msg = playFailed, "视频加载失败，请重试"
		if q.Get("aac") == "0" { // the picture the app can decode itself, the sound it can't
			p.msg = noSound(runtime.GOOS)
		}
		delete(a.futures, ep.ID)
	}
}

// noSound says what a system whose web view has no AAC decoder lacks.
func noSound(goos string) string {
	if goos == "linux" {
		return "系统缺少 AAC 解码器，装上 GStreamer 的 libav 插件（Debian、Ubuntu 上是 gstreamer1.0-libav）后重启开心果"
	}
	return "系统缺少 AAC 解码器；Windows N 版请在「可选功能」里装上媒体功能包"
}

func (a *app) recordWatch(sp *seriesPage, n int, pos, dur float64, finished bool) {
	if sp == nil || sp.series == nil {
		return
	}
	w, _ := a.hist.get(sp.id)
	w.SeriesID, w.Title, w.Cover = sp.id, sp.series.Title, sp.series.CoverURL
	w.Episode, w.Position, w.Duration, w.Total = n, pos, dur, len(sp.episodes)
	if season := sp.seasonIndex(); season > 0 {
		w.Season = season
	}
	w.Finished = finished
	w.Want = false
	// The store writes snapshots in the background; copy the map so this
	// update cannot race that write or change a snapshot after the fact.
	eps := make(map[int]episodeWatch, len(w.Episodes)+1)
	for i, ew := range w.Episodes {
		eps[i] = ew
	}
	w.Episodes = eps
	e := w.Episodes[n]
	e.Position = pos
	if dur > 0 {
		e.Duration = dur // a start of the episode has no duration yet
	}
	if finished || dur > 0 && pos >= dur*0.98 {
		e.Finished = true
	}
	w.Episodes[n] = e
	// A whole series is done when the last episode ends, or when every
	// episode has been watched.
	if finished && w.Total > 0 && n >= w.Total {
		w.Done = true
	}
	watched := 0
	for _, ew := range w.Episodes {
		if ew.Finished {
			watched++
		}
	}
	if w.Total > 0 && watched >= w.Total {
		w.Done = true
	}
	a.hist.record(w)
}

// resumePoint is where to go on from: the series (this season or the
// next), the episode and the second.
func (a *app) resumePoint(sp *seriesPage) (id string, n int, start float64, label string) {
	w, ok := a.hist.get(sp.id)
	if !ok || w.Episode <= 0 || len(sp.episodes) == 0 {
		return sp.id, 1, 0, "播放第 1 集"
	}
	if w.Finished {
		if _, ok := sp.episode(w.Episode + 1); ok {
			return sp.id, w.Episode + 1, 0, fmt.Sprintf("播放第 %d 集", w.Episode+1)
		}
		if ns, ok := sp.nextSeason(); ok {
			return ns.SeriesID, 1, 0, "播放" + seasonLabel(ns)
		}
		return sp.id, 1, 0, "从头再看"
	}
	return sp.id, w.Episode, max(0, w.Position-3), fmt.Sprintf("继续看第 %d 集", w.Episode)
}

// errNoWebView is a system without the web view the player shows in: a
// Windows without the WebView2 Runtime.
var errNoWebView = errors.New("这台电脑缺少 Microsoft Edge WebView2 运行时，安装后点「重试」")

// makeWebView makes a web view in the window, if the system has them.
func (a *app) makeWebView(opts mygo.WebViewOptions) (*mygo.WebView, error) {
	if !mygo.WebViewAvailable() {
		return nil, errNoWebView
	}
	return a.win.NewWebView(opts)
}

// playerQuery is what the page can't find out, or finds out wrong: that
// fingers drive the app (an emulator says it has a mouse), and, with
// KX_SOFT=1, that it is to leave the picture to the app, as on systems
// without an HEVC decoder.
func (a *app) playerQuery() string {
	q := url.Values{}
	if a.touch {
		q.Set("touch", "1")
	}
	if os.Getenv("KX_SOFT") != "" {
		q.Set("soft", "1")
	}
	if len(q) == 0 {
		return ""
	}
	return "?" + q.Encode()
}

// ensureWebView makes the player's web view, once.
func (a *app) ensureWebView() {
	if a.web != nil || a.newWebView == nil {
		return
	}
	web, err := a.newWebView(mygo.WebViewOptions{
		URL:             a.proxy.playerURL() + a.playerQuery(),
		BackgroundColor: "#000000",
		Page: mygo.PageOptions{
			Autoplay:         mygo.AutoplayAllow,
			PictureInPicture: true,
		},
	})
	if err != nil {
		if a.cur != nil {
			a.cur.state, a.cur.msg = playFailed, "无法创建播放器："+err.Error()
		}
		return
	}
	a.web = web
	a.js = make(chan string, 16)
	a.evalJS(fmt.Sprintf("kx.setDanmaku(%t,true)", a.danmakuOn))
	a.syncDanmakuSize()
	go func(page *mygo.Page, q <-chan string) {
		for js := range q {
			_, _ = page.Eval(js) // one at a time, in order
		}
	}(web.Page(), a.js)
	web.Page().OnDidFinishLoad(func() {
		a.update(func() {
			a.webReady = true
			pending := a.pendingJS
			a.pendingJS = nil
			for _, js := range pending {
				a.evalJS(js)
			}
		})
	})
}

// evalJS runs js in the player page once it has loaded.
func (a *app) evalJS(js string) {
	if a.web == nil {
		return
	}
	if !a.webReady {
		a.pendingJS = append(a.pendingJS, js)
		return
	}
	select {
	case a.js <- js:
	default: // the page is stuck; drop it rather than block the UI
	}
}
