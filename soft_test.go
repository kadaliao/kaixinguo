package main

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/beilunyang/openhongguo/sdk/model"
)

// softProxy is a proxy whose CDN serves testdata/episode.mp4: four seconds
// of 90×160 HEVC at 10 pictures a second, coded out of order, with a
// keyframe each second, and AAC. It returns the URL the web view plays.
func softProxy(t *testing.T) (*proxy, string) {
	t.Helper()
	cdn := httptest.NewServer(http.FileServer(http.Dir("testdata")))
	t.Cleanup(cdn.Close)
	p, err := newProxy(nil)
	if err != nil {
		t.Fatal(err)
	}
	return p, p.add([]string{cdn.URL + "/episode.mp4"}, nil, nil)
}

type testFrame struct {
	ms   float64
	w, h int
	data []byte
}

// askFrames asks for the next pictures of session id, as the page does.
func askFrames(t *testing.T, src string, id int, from float64) (frames []testFrame, end bool) {
	t.Helper()
	resp, err := http.Get(strings.Replace(src, "/v/", "/f/", 1) + "?id=" + strconv.Itoa(id) + "&t=" + strconv.FormatFloat(from, 'f', 3, 64))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("frames: %s: %s", resp.Status, b)
	}
	for len(b) > 0 {
		f := testFrame{ms: math.Float64frombits(binary.LittleEndian.Uint64(b)),
			w: int(binary.LittleEndian.Uint16(b[8:])), h: int(binary.LittleEndian.Uint16(b[10:]))}
		n := softHeader + f.w*f.h*3/2
		f.data = b[softHeader:n]
		frames, b = append(frames, f), b[n:]
	}
	return frames, resp.Header.Get("X-End") == "1"
}

// The app decodes an episode's pictures in the order they show, from the
// second the page asks for, to the end.
func TestSoftFrames(t *testing.T) {
	_, src := softProxy(t)
	for i, c := range []struct {
		from  float64
		first float64
		count int
	}{{0, 0, 40}, {1.5, 1500, 25}, {3.95, 3900, 1}, {60, 3900, 1}} {
		var got []testFrame
		for end := false; !end; {
			var f []testFrame
			f, end = askFrames(t, src, i+1, c.from)
			if len(f) > softBatch {
				t.Fatalf("%d pictures in an answer", len(f))
			}
			got = append(got, f...)
		}
		if len(got) != c.count || math.Abs(got[0].ms-c.first) > 1 {
			t.Fatalf("from %v: %d pictures from %v ms, want %d from %v", c.from, len(got), got[0].ms, c.count, c.first)
		}
		for k, f := range got {
			if f.w != 90 || f.h != 160 {
				t.Fatalf("picture %d is %d×%d", k, f.w, f.h)
			}
			if want := c.first + 100*float64(k); math.Abs(f.ms-want) > 1 {
				t.Fatalf("from %v: picture %d at %v ms, want %v", c.from, k, f.ms, want)
			}
		}
		if flat(got[0].data[:90*160]) {
			t.Fatal("the picture is one flat color")
		}
	}
}

func flat(b []byte) bool {
	for _, v := range b {
		if v != b[0] {
			return false
		}
	}
	return true
}

// A page that went on to another session gets nothing of the one before,
// and does not bring it back.
func TestSoftSessionReplaced(t *testing.T) {
	_, src := softProxy(t)
	askFrames(t, src, 7, 0)
	askFrames(t, src, 8, 2)
	resp, err := http.Get(strings.Replace(src, "/v/", "/f/", 1) + "?id=7&t=0")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatal("the session before came back")
	}
	if f, _ := askFrames(t, src, 8, 2); len(f) == 0 || f[0].ms <= 2000 {
		t.Fatal("the session lost its place")
	}
}

// The sound alone is the same file, to the byte, but for its video track,
// which a player no longer sees.
func TestSoundAlone(t *testing.T) {
	_, src := softProxy(t)
	get := func(u, rng string) []byte {
		req, _ := http.NewRequest(http.MethodGet, u, nil)
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode/100 != 2 {
			t.Fatalf("%s: %v", resp.Status, err)
		}
		return b
	}
	whole, sound := get(src, ""), get(strings.Replace(src, "/v/", "/s/", 1), "")
	var differ []int
	for i := range whole {
		if whole[i] != sound[i] {
			differ = append(differ, i)
		}
	}
	if len(whole) != len(sound) || len(differ) == 0 || differ[len(differ)-1]-differ[0] > 3 ||
		string(whole[differ[0]:differ[0]+4]) != "trak" || string(sound[differ[0]:differ[0]+4]) != "free" {
		t.Fatalf("the sound differs from the episode at %v", differ)
	}
	if part := get(strings.Replace(src, "/v/", "/s/", 1), "bytes=100-5000"); string(part) != string(sound[100:5001]) {
		t.Fatal("a range of the sound is not that range of it")
	}

	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		return
	}
	path := t.TempDir() + "/sound.mp4"
	if err := os.WriteFile(path, sound, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(ffprobe, "-v", "error", "-show_entries", "stream=codec_type", "-of", "json", path).Output()
	if err != nil {
		t.Fatal(err)
	}
	var probe struct {
		Streams []struct {
			Type string `json:"codec_type"`
		}
	}
	if err := json.Unmarshal(out, &probe); err != nil || len(probe.Streams) != 1 || probe.Streams[0].Type != "audio" {
		t.Fatalf("a player sees %s (%v)", out, err)
	}
}

// The app decodes 720p where the episode has it, whichever way the picture
// stands, and the web view's own stream when that is no larger.
func TestSoftStream(t *testing.T) {
	st := func(w, h int) model.Stream {
		return model.Stream{Width: w, Height: h, URL: "https://cdn/" + strconv.Itoa(min(w, h))}
	}
	pb := &model.Playback{Streams: []model.Stream{st(360, 640), st(720, 1282), st(540, 962), st(1080, 1924)}}
	if s := softStream(pb, pb.Streams[3]); s.Height != 1282 {
		t.Errorf("decodes %d×%d", s.Width, s.Height)
	}
	if s := softStream(pb, pb.Streams[1]); s.URL != "" {
		t.Errorf("decodes %d×%d beside the same stream", s.Width, s.Height)
	}
	pb.Streams = []model.Stream{st(1920, 1080), st(1280, 720)}
	if s := softStream(pb, pb.Streams[0]); s.Width != 1280 {
		t.Errorf("decodes %d×%d", s.Width, s.Height)
	}
}

// A stream in bytevc2, which nothing here decodes, is neither played nor
// decoded by the app, and a model with nothing else asks to try again.
func TestDecodable(t *testing.T) {
	st := func(w, h int, codec string) model.Stream {
		return model.Stream{Width: w, Height: h, Codec: codec, URL: "https://cdn/" + codec + strconv.Itoa(w)}
	}
	pb := &model.Playback{EpisodeID: "e1", Streams: []model.Stream{
		st(540, 962, "bytevc1"), st(720, 1282, "bytevc2"), st(1080, 1924, "bytevc1"), st(1440, 2560, "ByteVC2"),
	}}
	got, err := decodable(pb)
	if err != nil {
		t.Fatal(err)
	}
	best, err := got.Select("")
	if err != nil || best.Width != 1080 {
		t.Errorf("plays %d×%d, %v", best.Width, best.Height, err)
	}
	if s := softStream(got, best); s.Width != 540 {
		t.Errorf("decodes %d×%d", s.Width, s.Height)
	}
	if len(pb.Streams) != 4 || pb.Streams[1].Codec != "bytevc2" || got.EpisodeID != "e1" {
		t.Error("the model itself changed")
	}
	pb.Streams = pb.Streams[1:2]
	if _, err := decodable(pb); err == nil || !strings.Contains(friendly(err), "请重试") {
		t.Errorf("only bytevc2: %v", err)
	}
	if _, err := testApp(t).streamURL(&future{pb: pb}); err == nil {
		t.Error("plays a stream in bytevc2")
	}
}

// Sound without a decoder is what the app cannot make up for: it says what
// to install. Other failures keep the general message.
func TestPlayerNamesMissingAAC(t *testing.T) {
	if !strings.Contains(playerHTML, `'&aac=0'`) {
		t.Fatal("the player page does not tell whether it decodes AAC")
	}
	a, tt := playerApp(t)
	a.onPlayerEvent(url.Values{"type": {"error"}, "ep": {"e1"}, "msg": {"4"}, "aac": {"0"}})
	tt.Frame()
	if a.cur.state != playFailed || !tt.HasText("AAC 解码器") {
		t.Fatalf("the missing decoder goes unnamed: %q", tt.Texts())
	}
	a.onPlayerEvent(url.Values{"type": {"error"}, "ep": {"e1"}, "msg": {"2"}})
	tt.Frame()
	if !tt.HasText("视频加载失败，请重试") || tt.HasText("AAC") {
		t.Fatalf("another failure blames the decoder: %q", tt.Texts())
	}
	if !strings.Contains(noSound("linux"), "gstreamer1.0-libav") || strings.Contains(noSound("windows"), "GStreamer") {
		t.Fatal("the message is another system's")
	}
}
