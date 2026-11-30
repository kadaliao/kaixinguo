package main

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/beilunyang/openhongguo/sdk/model"
	"github.com/egoist/mygo/ui"
)

func TestBlockFromMenuAndRestoreInSettings(t *testing.T) {
	a := testApp(t)
	k, other := a.home.cards[0], a.home.cards[1]
	a.favs.add(favOf(k))
	for _, key := range []string{"search:短剧", "rank::", "new:"} {
		f := newFeed(nil)
		f.add(page{cards: []card{k, other}})
		f.started = true
		a.feeds[key] = f
	}
	tt := ui.NewTester(a.view, 1180, 760)
	if err := tt.RightClick(k.Title); err != nil {
		t.Fatal(err)
	}
	if err := tt.ChooseMenuItem("屏蔽这部剧"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/discover", "/search?q=短剧", "/rank", "/new"} {
		a.router.Push(path)
		tt.Advance(time.Second)
		if hasExact(tt, k.Title) || !hasExact(tt, other.Title) {
			t.Fatalf("%s after blocking: %q", path, tt.Texts())
		}
	}
	a.router.Push("/favorites")
	tt.Advance(time.Second)
	if !hasExact(tt, k.Title) {
		t.Fatalf("missing saved series: %q", tt.Texts())
	}
	a.hist.record(watch{SeriesID: k.ID, Title: k.Title, Episode: 1})
	a.router.Push("/discover")
	tt.Advance(time.Second)
	if !tt.HasText("最近播放") || !hasExact(tt, k.Title) {
		t.Fatalf("missing recent series: %q", tt.Texts())
	}
	a.recentOpen = false
	a.openSettings()
	tt.Frame()
	if err := tt.Click("已屏蔽的短剧"); err != nil {
		t.Fatal(err)
	}
	if !hasExact(tt, k.Title) {
		t.Fatalf("missing title in settings: %q", tt.Texts())
	}
	if err := tt.Click("解除屏蔽：" + k.Title); err != nil {
		t.Fatal(err)
	}
	if !tt.HasText("还没有屏蔽的短剧") {
		t.Fatalf("list after unblocking: %q", tt.Texts())
	}
	if err := tt.Click("返回设置"); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click("取消"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	if a.settings.open || !hasExact(tt, k.Title) {
		t.Fatalf("recommendations after unblocking: %q", tt.Texts())
	}
	a.blocked.store.flush()
	if len(loadBlocked(a.dataDir).list) != 0 {
		t.Fatal("the unblocked series is still on disk")
	}
}

func TestBlockedHotBoards(t *testing.T) {
	a := testApp(t)
	first := model.HotItem{SeriesID: "1", Title: "第一部", Position: 1}
	second := model.HotItem{SeriesID: "2", Title: "第二部", Position: 2}
	a.hot = &model.HotSearch{Boards: []model.HotBoard{
		{Name: "短剧热搜榜", Items: []model.HotItem{first, second}},
		{Name: "短剧新剧榜", Items: []model.HotItem{first}},
	}}
	a.router.Push("/search")
	tt := ui.NewTester(a.view, 1180, 760)
	r, ok := tt.Find(first.Title)
	if !ok {
		t.Fatal("missing first hot series")
	}
	if err := tt.RightClick(first.Title); err != nil {
		t.Fatal(err)
	}
	if err := tt.ChooseMenuItem("屏蔽这部剧"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(time.Second)
	next, ok := tt.Find(second.Title)
	if !ok || next.X != r.X || next.Y != r.Y || hasExact(tt, first.Title) || tt.HasText("短剧新剧榜") || !hasExact(tt, "2") {
		t.Fatalf("hot series moved from %v to %v, texts %q", r, next, tt.Texts())
	}
	a.blocked.add(card{ID: "2", Title: second.Title})
	tt.Frame()
	if !tt.HasText("暂无热搜短剧") {
		t.Fatalf("empty hot page: %q", tt.Texts())
	}
}

func TestBlockedPagination(t *testing.T) {
	hidden := card{ID: "1", Title: "同名短剧"}
	visible := card{ID: "2", Title: hidden.Title}
	for _, tc := range []struct {
		name string
		last page
		want string
	}{
		{"another series", page{cards: []card{visible}}, visible.Title},
		{"repeated series", page{cards: []card{hidden}, cursor: "later", more: true}, "没有找到“短剧”相关的短剧，换个词试试"},
		{"stalled cursor", page{cursor: "next", more: true}, "没有找到“短剧”相关的短剧，换个词试试"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := testApp(t)
			a.blocked.add(hidden)
			updates := make(chan func(), 4)
			a.update = func(fn func()) { updates <- fn }
			requests := make(chan string, 4)
			f := newFeed(func(_ context.Context, cursor string) (page, error) {
				requests <- cursor
				if cursor == "" {
					return page{cards: []card{hidden}, cursor: "next", more: true}, nil
				}
				return tc.last, nil
			})
			a.feeds["search:短剧"] = f
			a.router.Push("/search?q=短剧")
			tt := ui.NewTester(a.view, 1180, 760)
			for _, want := range []string{"", "next"} {
				tt.Frame()
				if hasExact(tt, hidden.Title) {
					t.Fatal("the blocked page was visible")
				}
				select {
				case fn := <-updates:
					if got := <-requests; got != want {
						t.Fatalf("requested cursor %q, want %q", got, want)
					}
					fn()
				case <-time.After(2 * time.Second):
					t.Fatalf("no page for cursor %q", want)
				}
			}
			tt.Frame()
			if f.loading || f.more || !hasExact(tt, tc.want) {
				t.Fatalf("loading %v, more %v, final page %q", f.loading, f.more, tt.Texts())
			}
		})
	}
}

func TestBlockedHomeCacheOnRestart(t *testing.T) {
	a := testApp(t)
	k, other := a.home.cards[0], a.home.cards[1]
	a.blocked.add(k)
	a.blocked.store.flush()
	data, err := json.Marshal(a.home.cards)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.homeCachePath(), data, 0o644); err != nil {
		t.Fatal(err)
	}
	restarted := newApp(a.dataDir, a.cacheDir)
	restarted.home.loading = true // The fresh recommendations have not arrived yet.
	tt := ui.NewTester(restarted.view, 1180, 760)
	if !restarted.home.stale || hasExact(tt, k.Title) || !hasExact(tt, other.Title) {
		t.Fatalf("cached recommendations: %q", tt.Texts())
	}
	if got := restarted.blocked.list; len(got) != 1 || got[0].Title != k.Title {
		t.Fatalf("settings read back %+v", got)
	}
}
