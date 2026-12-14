//go:build e2e

package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/beilunyang/openhongguo/sdk/model"
	"github.com/egoist/mygo"
)

// KX_SELFTEST=<directory> has an e2e build walk through the app by itself,
// on a catalog and episodes of its own, so that a machine that can't reach
// Hongguo, such as a CI runner, shows whether the app works there: covers,
// the player's page, the picture and its clock, seeking, the next episode.
// It leaves report.json and screenshots in the directory, logs the report,
// and quits with 1 if a step failed.
func init() {
	// On Android the environment comes after init, by the time of main.
	appDirs = func() (string, string, error) {
		dir := os.Getenv("KX_SELFTEST")
		if dir == "" {
			return userDirs()
		}
		onStart = func(a *app) { selfTest(a, dir) }
		files := filepath.Join(dir, "files")
		return files, filepath.Join(files, "cache"), os.RemoveAll(files)
	}
}

//go:embed testdata/episode-720p.mp4
var selfTestEpisode []byte

//go:embed testdata/cover.heic
var selfTestCover []byte

// probeJS answers with what the player's page is doing, watched for two
// seconds: how far its clock went, how many pictures it drew, and whether
// they changed.
const probeJS = `(async () => {
  const look = () => {
    const c = document.createElement('canvas'); c.width = 36; c.height = 64;
    const x = c.getContext('2d'); x.drawImage(soft ? pic : v, 0, 0, 36, 64);
    return x.getImageData(0, 0, 36, 64).data;
  };
  // The clock of a video that says it plays may take a while to run.
  for (let i = 0, t = v.currentTime; i < 50 && !v.paused && v.currentTime - t < 0.1; i++) await new Promise(r => setTimeout(r, 100));
  let drawn = 0, stalls = 0;
  const paint = sfPaint; sfPaint = f => { drawn++; paint(f) };
  const q = () => v.getVideoPlaybackQuality ? v.getVideoPlaybackQuality().totalVideoFrames : 0;
  const a = look(), t0 = v.currentTime, q0 = q(), w0 = performance.now();
  for (let i = 0; i < 20; i++) { await new Promise(r => setTimeout(r, 100)); if (sfStall) stalls++ }
  const b = look(), secs = (performance.now() - w0) / 1000;
  sfPaint = paint;
  let moved = 0, light = 0;
  for (let i = 0; i < a.length; i += 4) { moved += Math.abs(a[i] - b[i]); light += b[i] + b[i+1] + b[i+2] }
  return JSON.stringify({soft, touch, plain: sfPlain, hevc: v.canPlayType('video/mp4; codecs="hvc1.1.6.L93.B0"'),
    aac: v.canPlayType('audio/mp4; codecs="mp4a.40.2"'), at: v.currentTime, went: (v.currentTime - t0) / secs,
    fps: (soft ? drawn : q() - q0) / secs, stalls, moved: moved / (a.length / 4), light: light / (a.length / 4 * 3),
    size: soft ? [pic.width, pic.height] : [v.videoWidth, v.videoHeight], paused: v.paused, agent: navigator.userAgent});
})()`

type probe struct {
	Soft   bool    `json:"soft"`
	Touch  bool    `json:"touch"`
	Plain  bool    `json:"plain"`
	HEVC   string  `json:"hevc"`
	AAC    string  `json:"aac"`
	At     float64 `json:"at"`
	Went   float64 `json:"went"` // seconds of the episode to a second
	FPS    float64 `json:"fps"`
	Stalls int     `json:"stalls"`
	Moved  float64 `json:"moved"`
	Light  float64 `json:"light"`
	Size   [2]int  `json:"size"`
	Paused bool    `json:"paused"`
	Agent  string  `json:"agent"`
}

type selfTestStep struct {
	Name  string `json:"name"`
	Error string `json:"error,omitempty"`
	Probe *probe `json:"probe,omitempty"`
	Took  string `json:"took"`
}

func selfTest(a *app, dir string) {
	_ = os.MkdirAll(dir, 0o755)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	mux := http.NewServeMux()
	serve := func(path, kind string, data []byte) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", kind)
			http.ServeContent(w, r, path, time.Time{}, bytes.NewReader(data))
		})
	}
	serve("/episode.mp4", "video/mp4", selfTestEpisode)
	serve("/cover.heic", "image/heic", selfTestCover)
	serve("/cover2.heic", "image/heic", selfTestCover)
	go func() { _ = http.Serve(l, mux) }()
	base := "http://" + l.Addr().String()

	a.tutorialOn, a.playerTutorialOn = false, false
	a.home = newFeed(nil)
	a.home.add(page{cards: []card{
		{ID: "demo", Title: "自检短剧", Cover: base + "/cover.heic", Sub: "3 集", Episodes: 3},
		{ID: "demo2", Title: "第二部自检短剧", Cover: base + "/cover2.heic", Sub: "80 集", Episodes: 80},
	}})
	a.home.started, a.home.more = true, false
	sp := &seriesPage{id: "demo", series: &model.Series{
		SeriesSummary: model.SeriesSummary{ID: "demo", Title: "自检短剧", CoverURL: base + "/cover.heic",
			Description: "应用自带的一小段视频，用来检查这台机器能不能播放。", EpisodeCount: 3},
		Status: model.SeriesEnd, Platform: model.PlatformOuter,
	}}
	for n := 1; n <= 3; n++ {
		id := "demo-" + itoa(n)
		sp.episodes = append(sp.episodes, model.Episode{ID: id, SeriesID: "demo", Number: n, Playable: true})
		f := &future{done: make(chan struct{}), pb: &model.Playback{Streams: []model.Stream{
			{URL: base + "/episode.mp4", Width: 720, Height: 1280, Codec: "bytevc1", Definition: "720p"},
		}}}
		close(f.done)
		a.futures[id] = f
	}
	a.series["demo"] = sp
	go func() { os.Exit(a.runSelfTest(dir)) }()
}

func (a *app) runSelfTest(dir string) int {
	var steps []selfTestStep
	failed := false
	step := func(name string, fn func() (*probe, error)) {
		start := time.Now()
		p, err := fn()
		for try := 1; err != nil && try < 3; try++ { // a busy machine is slow to start
			log.Printf("selftest: %s: %v; again", name, err)
			time.Sleep(time.Second)
			p, err = fn()
		}
		s := selfTestStep{Name: name, Probe: p, Took: time.Since(start).Round(time.Millisecond).String()}
		if err != nil {
			s.Error, failed = err.Error(), true
		}
		time.Sleep(300 * time.Millisecond)
		a.selfTestShot(filepath.Join(dir, fmt.Sprintf("%d-%s", len(steps)+1, name)))
		steps = append(steps, s)
		line, _ := json.Marshal(s)
		log.Printf("selftest: %s", line)
	}
	on := func(fn func() bool) func() bool { // runs on the main thread
		return func() bool {
			ok := make(chan bool, 1)
			a.update(func() { ok <- fn() })
			return <-ok
		}
	}
	do := func(fn func()) { on(func() bool { fn(); return true })() }
	wait := func(what string, limit time.Duration, fn func() bool) error {
		for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
			if fn() {
				return nil
			}
		}
		return fmt.Errorf("waited %v for %s", limit, what)
	}
	playing := on(func() bool { return a.cur != nil && a.cur.state == playPlaying })
	look := func(check func(*probe) error) (*probe, error) {
		got, err := a.web.Page().Eval("return await " + probeJS)
		if err != nil {
			return nil, err
		}
		p := &probe{}
		if err := json.Unmarshal([]byte(fmt.Sprint(got)), p); err != nil {
			return nil, fmt.Errorf("%v: %w", got, err)
		}
		return p, check(p)
	}
	moves := func(p *probe) error {
		switch {
		case p.Went < 0.5:
			return fmt.Errorf("the episode went %.2f s to a second", p.Went)
		case p.Light < 5:
			return fmt.Errorf("the picture is black")
		case p.Moved < 1:
			return fmt.Errorf("the picture stands still")
		case p.Size != [2]int{720, 1280}:
			return fmt.Errorf("the picture is %v", p.Size)
		}
		return nil
	}

	step("home", func() (*probe, error) {
		return nil, wait("the covers", 20*time.Second, func() bool {
			entries, _ := os.ReadDir(filepath.Join(a.cacheDir, "covers"))
			return len(entries) >= 2
		})
	})
	step("series", func() (*probe, error) {
		do(func() { a.router.Push("/series/demo") })
		time.Sleep(time.Second)
		return nil, nil
	})
	step("play", func() (*probe, error) {
		a.update(func() { a.play("demo", 1, 0) })
		if err := wait("the episode to play", 45*time.Second, playing); err != nil {
			return nil, err
		}
		return look(moves)
	})
	step("seek", func() (*probe, error) {
		if _, err := a.web.Page().Eval("v.currentTime = 1; return 1"); err != nil {
			return nil, err
		}
		time.Sleep(800 * time.Millisecond)
		return look(func(p *probe) error {
			if p.At < 1.5 || p.At > 5.5 {
				return fmt.Errorf("at %.2f s after a seek to 1", p.At)
			}
			return moves(p)
		})
	})
	step("next", func() (*probe, error) {
		// The first episode ends by itself, and the second comes.
		next := on(func() bool { return a.cur.number > 1 && a.cur.state == playPlaying })
		if err := wait("the second episode", 30*time.Second, next); err != nil {
			return nil, err
		}
		return look(moves)
	})
	step("leave", func() (*probe, error) {
		do(a.leavePlayer)
		time.Sleep(time.Second)
		return look(func(p *probe) error {
			if !p.Paused {
				return fmt.Errorf("it plays on behind the series' page")
			}
			return nil
		})
	})

	report, _ := json.MarshalIndent(map[string]any{
		"os": runtime.GOOS, "arch": runtime.GOARCH, "cpus": runtime.NumCPU(), "ok": !failed, "steps": steps,
	}, "", "  ")
	_ = os.WriteFile(filepath.Join(dir, "report.json"), report, 0o644)
	log.Printf("selftest: ok=%v", !failed)
	if failed {
		return 1
	}
	return 0
}

// selfTestShot saves the window's native UI and the player's page, each as
// it draws itself: neither holds the other.
func (a *app) selfTestShot(path string) {
	if b, err := a.win.CapturePage(); err == nil {
		_ = os.WriteFile(path+".png", b, 0o644)
	} else {
		log.Printf("selftest: capture: %v", err)
	}
	shown := make(chan *mygo.WebView, 1)
	a.update(func() {
		if a.onPlayer {
			shown <- a.web
		} else {
			shown <- nil
		}
	})
	if web := <-shown; web != nil {
		if b, err := web.CapturePage(); err == nil {
			_ = os.WriteFile(path+"-page.png", b, 0o644)
		} else {
			log.Printf("selftest: capture the page: %v", err)
		}
	}
}
