package main

import (
	"strings"
	"testing"
	"time"

	"github.com/beilunyang/openhongguo/sdk/model"
	"github.com/egoist/mygo/ui"
)

// phoneApp is a test app on a phone's screen, whose tabs all have what they
// show.
func phoneApp(t *testing.T) (*app, *ui.Tester) {
	a := testApp(t)
	a.touch = true
	for _, key := range []string{"rank::", "new:", "search:归聿"} {
		f := newFeed(nil)
		f.started, f.more = true, false
		f.add(page{cards: a.home.cards})
		a.feeds[key] = f
	}
	a.hot = &model.HotSearch{}
	tt := ui.NewTester(a.view, 390, 844)
	tt.SetInsets(47, 0, 34, 0)
	tt.Advance(time.Second)
	return a, tt
}

func pressTab(t *testing.T, tt *ui.Tester, label string) {
	t.Helper()
	n, ok := tt.AccessByRole(ui.RoleTab, label)
	if !ok {
		t.Fatalf("no tab %q", label)
	}
	tt.ClickAt(n.Bounds.X+n.Bounds.W/2, n.Bounds.Y+n.Bounds.H/2)
	tt.Advance(time.Second)
}

// A phone has tabs at the bottom rather than the sidebar, two posters fill
// its width, and nothing reaches past its edges.
func TestPhoneHome(t *testing.T) {
	_, tt := phoneApp(t)
	if tt.HasText("发现") || tt.HasText("搜索短剧") {
		t.Fatalf("the sidebar shows: %q", tt.Texts())
	}
	for _, tab := range phoneTabs {
		if _, ok := tt.AccessByRole(ui.RoleTab, tab.label); !ok {
			t.Errorf("no tab %q", tab.label)
		}
	}
	one, ok1 := tt.AccessByRole(ui.RoleButton, "浅浅归聿")
	two, ok2 := tt.AccessByRole(ui.RoleButton, "大唐第一军火商")
	if !ok1 || !ok2 || one.Bounds.Y != two.Bounds.Y {
		t.Fatalf("the first two series are not side by side: %v, %v", one.Bounds, two.Bounds)
	}
	if left, right := one.Bounds.X, 390-two.Bounds.X-two.Bounds.W; left < 0 || right < 0 || left != right {
		t.Fatalf("margins %v and %v", left, right)
	}
}

// Back goes from any tab to 推荐, however many were visited, and from a
// search's results to the search page.
func TestPhoneBack(t *testing.T) {
	a, tt := phoneApp(t)
	for _, tab := range []string{"排行榜", "新剧", "我的", "搜索"} {
		pressTab(t, tt, tab)
	}
	if got := a.router.Location(); got != "/search" {
		t.Fatalf("at %q", got)
	}
	a.query = "归聿"
	a.search(false)
	tt.Advance(time.Second)
	if _, ok := tt.AccessByRole(ui.RoleTab, "推荐"); ok {
		t.Error("the tabs show over a search's results")
	}
	click(t, tt, "返回")
	if got := a.router.Location(); got != "/search" || a.query != "" {
		t.Fatalf("at %q with %q in the field", got, a.query)
	}
	a.router.Back()
	if got := a.router.Location(); got != "/discover" || a.router.CanGoBack() {
		t.Fatalf("at %q", got)
	}
}

// A series' page and its episodes fit the width.
func TestPhoneSeries(t *testing.T) {
	a, tt := phoneApp(t)
	click(t, tt, "浅浅归聿")
	if got := a.router.Path(); got != "/series/1" {
		t.Fatalf("at %q", got)
	}
	for _, s := range []string{"播放第 1 集", "收藏这部剧", "第 1 集", "第 5 集"} {
		n, ok := tt.Access(s)
		if !ok || n.Bounds.X < phonePad-1 || n.Bounds.X+n.Bounds.W > 390-phonePad+1 {
			t.Errorf("%s at %v", s, n.Bounds)
		}
	}
	five, _ := tt.Access("第 5 集")
	if right := five.Bounds.X + five.Bounds.W; right < 390-phonePad-1 {
		t.Errorf("the first line of episodes ends at %v", right)
	}
}

// 我的 has what was watched and what was saved, each with how far it got.
func TestPhoneMine(t *testing.T) {
	a, tt := phoneApp(t)
	pressTab(t, tt, "我的")
	if !strings.Contains(strings.Join(tt.Texts(), "\n"), "看过的剧会出现在这里") {
		t.Fatalf("texts %q", tt.Texts())
	}
	a.hist.record(watch{SeriesID: "1", Title: "浅浅归聿", Episode: 7, Total: 130})
	a.favs.toggle(favOf(card{ID: "2", Title: "大唐第一军火商"}))
	a.blocked.add(card{ID: "1", Title: "浅浅归聿"})
	tt.Frame()
	tt.Advance(time.Second)
	if !tt.HasText("浅浅归聿") || !tt.HasText("看到第 7 集") || tt.HasText("大唐第一军火商") {
		t.Fatalf("最近播放 shows %q", tt.Texts())
	}
	click(t, tt, "收藏")
	if !tt.HasText("大唐第一军火商") || tt.HasText("浅浅归聿") {
		t.Fatalf("收藏 shows %q", tt.Texts())
	}
	click(t, tt, "最近播放")
	a.hist.remove("1")
	tt.Frame()
	tt.Advance(time.Second)
	if tt.HasText("浅浅归聿") {
		t.Fatal("a series taken off the list still shows")
	}
}

// The player fills a phone's screen: its buttons come and go with the
// page's controls, and the episodes come up in a sheet.
func TestPhonePlayer(t *testing.T) {
	a, tt := phoneApp(t)
	a.cur = &playback{seriesID: "1", number: 2, state: playPlaying}
	a.fullscreen = true // as the system may say of a window that fills the screen
	a.router.Push("/play/1")
	tt.Advance(time.Second)
	if a.theaterShown || tt.HasText("影院") || tt.HasText("退出影院") {
		t.Fatal("a phone has no theater")
	}
	if _, ok := tt.Access("第 2 集"); ok {
		t.Fatal("the episodes show before they are asked for")
	}
	click(t, tt, "选集")
	n, ok := tt.Access("第 2 集")
	if !ok || !tt.HasText("第 2 集 / 共 130 集") {
		t.Fatalf("no episodes in %q", tt.Texts())
	}
	if n.Bounds.X < 0 || n.Bounds.X+n.Bounds.W > 390 {
		t.Fatalf("the episode is at %v", n.Bounds)
	}
	for _, s := range tt.Texts() {
		if strings.Contains(s, "空格") {
			t.Fatal("a phone has no keys to name")
		}
	}
	a.panelOpen = false
	a.playerChrome = false
	tt.Frame()
	tt.Advance(time.Second)
	if _, ok := tt.Access("退出播放"); ok {
		t.Fatal("the buttons stay over the picture")
	}
	a.playerChrome = true
	tt.Frame()
	tt.Advance(time.Second)
	click(t, tt, "退出播放")
	if got := a.router.Path(); got != "/discover" {
		t.Fatalf("at %q", got)
	}
}

// A tablet keeps the sidebar, with room for fingers; a phone on its side
// is a phone still.
func TestPhoneSized(t *testing.T) {
	for _, s := range []struct {
		w, h  int
		phone bool
	}{{390, 844, true}, {844, 390, true}, {834, 1194, false}, {780, 520, false}} {
		var got bool
		ui.NewTester(func(c *ui.Context) { got = phoneSized(c) }, s.w, s.h).Frame()
		if got != s.phone {
			t.Errorf("%d×%d: phone %v", s.w, s.h, got)
		}
	}
}

// The tours name what is there: no sidebar on a phone, no mouse in either.
func TestToursForFingers(t *testing.T) {
	a := testApp(t)
	a.touch, a.phone = true, true
	check := func(where string, steps []tutorialStep, not ...string) {
		for _, s := range steps {
			for _, word := range not {
				if strings.Contains(s.body, word) {
					t.Errorf("%s: %s names %s: %s", where, s.title, word, s.body)
				}
			}
		}
	}
	check("phone", a.tutorialSteps(), "侧栏", "右键", "Ctrl", "⌘", "鼠标")
	check("player", a.playerTutorialSteps(), "鼠标", "影院", "Esc")
	a.phone = false
	check("tablet", a.tutorialSteps(), "底部", "右键", "Ctrl", "⌘", "鼠标")
}

func TestChipWidth(t *testing.T) {
	for _, width := range []float32{280, 350, 390, 804} {
		w := chipWidth(width, 8, 56)
		n := int((width+8)/(w+8) + 0.5)
		if total := w*float32(n) + 8*float32(n-1); w < 56 || total > width+0.01 || total < width-0.01 {
			t.Errorf("chips %v wide, %d to a line, fill %v of %v", w, n, total, width)
		}
	}
}
