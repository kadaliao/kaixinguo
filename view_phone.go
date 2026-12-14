package main

import (
	"net/url"
	"runtime"
	"strings"

	"github.com/egoist/mygo/plugins/glass"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/mobile"
)

// touchOS is whether the system is a phone's or a tablet's, with fingers
// rather than a pointer and a keyboard.
const touchOS = runtime.GOOS == "ios" || runtime.GOOS == "android"

const (
	phoneBarHeight = 56 // a page's title on a phone
	phonePad       = 20 // the margin of a phone's pages
)

// phoneSized reports whether the window is too narrow, or too low, for the
// sidebar beside a page: a phone's, either way up. Desktop windows can't
// get that small.
func phoneSized(c *ui.Context) bool {
	w, h := c.Size()
	return w < 600 || h < 480
}

// phoneTab is a destination of the bar at the bottom of a phone's screen.
type phoneTab struct {
	path, label string
	icon        *ui.SVG
}

var phoneTabs = []phoneTab{
	{"/discover", "推荐", iconHome},
	{"/rank", "排行榜", iconChart},
	{"/new", "新剧", iconCalendar},
	{"/search", "搜索", iconSearch},
	{"/mine", "我的", iconPerson},
}

// phoneTabOf is the tab whose page shows at location, or -1 for a page over
// the tabs, which Back leaves: a series, the player, a search's results.
func phoneTabOf(location string) int {
	if location == "/favorites" { // the sidebar's, should the window have had one
		location = "/mine"
	}
	for i, tab := range phoneTabs {
		if tab.path == location {
			return i
		}
	}
	return -1
}

// phoneView is the window on a phone: a page over the tabs.
func (a *app) phoneView(c *ui.Context) {
	t := c.Theme()
	c.Root().Background(t.Background)
	if a.onPlayer {
		c.Root().Background(black) // under the system's bars too
	}
	ui.Column(c).Fill().AlignItems(ui.Stretch).Children(func() {
		a.router.View(c, func(r *ui.Route) { a.route(c, r) }).Grow(1).MinHeight(0).Background(t.Background)
		a.phoneTabBar(c)
	})
}

func (a *app) phoneTabBar(c *ui.Context) {
	tab := phoneTabOf(a.router.Location())
	if tab < 0 {
		return
	}
	buttons := make([]mobile.BarButton, len(phoneTabs))
	for i, p := range phoneTabs {
		buttons[i] = mobile.BarButton{Label: p.label, Icon: func(pt *ui.Painter, r ui.Rect, color ui.Color) {
			pt.Icon(p.icon, r, color)
		}}
	}
	if mobile.BottomBar(c, &tab, buttons...).Changed() {
		a.openTab(phoneTabs[tab].path)
	}
}

// openTab goes to a tab's page. 推荐 stays beneath the other tabs, so Back
// goes there from any of them, and from there leaves the app.
func (a *app) openTab(path string) {
	switch {
	case path == phoneTabs[0].path:
		if a.router.CanGoBack() {
			a.router.Back()
		}
		if a.router.Path() != path {
			a.router.Replace(path)
		}
	case a.router.Path() == phoneTabs[0].path:
		a.router.Push(path)
	default:
		a.router.Replace(path)
	}
}

// phoneHeader is a page's title on a phone, with what goes beside it.
func (a *app) phoneHeader(c *ui.Context, title string, right func()) {
	ui.Row(c).Height(phoneBarHeight).Shrink(0).AlignItems(ui.Center).Gap(12).Padding(0, phonePad).Children(func() {
		ui.Text(c, title).FontSize(26).Bold().SingleLine().MinWidth(0)
		ui.Spacer(c)
		if right != nil {
			right()
		}
	})
}

// phoneSearchHeader is the field that a phone's search page has for a
// title; over a search's results, beside the way back.
func (a *app) phoneSearchHeader(c *ui.Context, results bool) {
	ui.Row(c).Height(phoneBarHeight).Shrink(0).AlignItems(ui.Center).Gap(6).
		Padding(0, phonePad, 0, phonePad-8*b2f(results)).Children(func() {
		if results && a.iconButton(c, "back", iconBack, "返回") {
			a.query = ""
			a.router.Back()
		}
		field := ui.SearchField(c.Key("search"), &a.query).Placeholder("搜索短剧").Label("搜索短剧").
			Bind(&a.searchField).ReturnKey(ui.ReturnSearch).Autocorrect(false).Grow(1).MinWidth(0).Height(40)
		if field.Submitted() {
			a.searchField.CancelFocus(c) // the keyboard goes away
			a.search(results)
		}
	})
}

// search shows the results of what the field holds; from results already
// showing, in their place.
func (a *app) search(replace bool) {
	q := strings.TrimSpace(a.query)
	if q == "" {
		return
	}
	target := "/search?q=" + url.QueryEscape(q)
	if replace {
		a.router.Replace(target)
		return
	}
	a.router.Push(target)
}

// iconButton is a round button as large as a fingertip. It reports a click.
func (a *app) iconButton(c *ui.Context, key string, ic *ui.SVG, label string) bool {
	t := c.Theme()
	b := ui.ButtonBase(c.Key(key)).Size(40, 40).Radius(20).Center().Shrink(0).Label(label)
	if b.Pressed() {
		b.Background(t.Text.Alpha(0.1))
	}
	b.Children(func() { ui.Icon(c, ic).Size(21, 21) })
	return b.Clicked()
}

// mineFilters are what a phone's 我的 page shows: the series saved, and the
// recent list that the sidebar has on desktops.
var mineFilters = []struct{ id, label, empty string }{
	{"", "最近播放", "看过的剧会出现在这里，点一下接着看。"},
	{"fav", "收藏", "还没有收藏。在剧集页点「收藏」，想看的就存下来。"},
	{"want", "想看", "还没有想看的剧。"},
	{"watching", "正在看", "没有正在看的剧。"},
	{"done", "已看完", "还没有看完的剧。"},
}

func (a *app) minePage(c *ui.Context) {
	t := c.Theme()
	right := func() {
		if a.iconButton(c, "settings", iconGear, "设置") {
			a.openSettings()
		}
	}
	controls := func() {
		ui.ScrollHorizontal(c).Grow(1).Scrollbars(false).Children(func() {
			ui.Row(c).Gap(4).Children(func() {
				for _, f := range mineFilters {
					if a.chip(c, "mine:"+f.id, f.label, a.mine == f.id, t) {
						a.mine = f.id
					}
				}
			})
		})
	}
	empty := ""
	for _, f := range mineFilters {
		if f.id == a.mine {
			empty = f.empty
		}
	}
	f := a.mineFeed()
	a.gridPage(c, "我的", f, right, controls, 40, empty)
}

// mineFeed is the grid of what the 我的 page shows, built again when the
// list it is of changes.
func (a *app) mineFeed() *feed {
	if a.mine == "fav" {
		a.refreshFavFeed()
		return a.favFeed
	}
	key := "mine:" + a.mine
	f := a.feeds[key]
	if f == nil || a.histRevs[a.mine] != a.hist.rev {
		n := newFeed(nil)
		n.started, n.own = true, true
		if f != nil {
			n.grid = f.grid // stay where the viewer scrolled to
		}
		n.add(page{cards: historyCards(a.hist.filtered(a.mine))})
		a.feeds[key], a.histRevs[a.mine] = n, a.hist.rev
		f = n
	}
	return f
}

// historyCards are the series watched, as the grids show series.
func historyCards(list []watch) []card {
	cards := make([]card, 0, len(list))
	for _, w := range list {
		k := card{ID: w.SeriesID, Title: w.Title, Cover: w.Cover, Episodes: w.Total}
		if w.Total > 0 {
			k.Sub = itoa(w.Total) + " 集"
		}
		cards = append(cards, k)
	}
	return cards
}

// phoneSeries is a series' page on a phone: its poster beside its title,
// and all the rest under them.
func (a *app) phoneSeries(c *ui.Context, sp *seriesPage) {
	t := c.Theme()
	s := sp.series
	bmp, alpha := a.covers.get(c, s.CoverURL)
	const posterW, posterH = 120, 160
	ui.Scroll(c).Fill().Children(func() {
		ui.Box(c).Height(phoneBarHeight + 12 + posterH + 20).Shrink(0).Children(func() {
			ui.Box(c).Absolute().Top(0).Left(0).Right(0).Bottom(0).Clip().Children(func() {
				if bmp != nil {
					ui.Image(c, bmp).Absolute().Top(-60).Left(-60).Right(-60).Bottom(-60).Fit(ui.Cover).
						Blur(44).Opacity(alpha).Cache()
				}
			})
			ui.Box(c).Absolute().Top(0).Left(0).Right(0).Bottom(0).LinearGradient(ui.LinearGradient{
				From: t.Background.Alpha(0.2), To: t.Background, Angle: 180, Start: 0.1, End: 0.97, Oklab: true,
			})
			ui.Row(c).Absolute().Left(0).Right(0).Bottom(0).Padding(0, phonePad, 20, phonePad).Gap(18).AlignItems(ui.End).Children(func() {
				ui.Box(c).Size(posterW, posterH).Shrink(0).Radius(10).Clip().Background(placeholder(t)).
					Shadow(0, 10, 24, 0, ui.RGBA(0, 0, 0, 0.28)).Children(func() {
					if bmp != nil {
						ui.Image(c, bmp).Fill().Fit(ui.Cover).Opacity(alpha)
					}
				})
				ui.Column(c).Grow(1).MinWidth(0).Gap(8).Children(func() {
					ui.Text(c, s.Title).FontSize(22).Bold().MaxLines(3).LineHeight(1.25)
					ui.Text(c, metaLine(s)).FontSize(12).LineHeight(1.5).TextColor(t.TextMuted).MaxLines(2)
				})
			})
		})
		ui.Column(c).Padding(0, phonePad, 12, phonePad).Gap(18).Children(func() {
			if len(sp.episodes) > 0 {
				id, n, start, label := a.resumePoint(sp)
				if a.playButton(c, label) {
					a.play(id, n, start)
				}
			}
			ui.Row(c).Gap(10).Children(func() {
				a.favButton(c, sp)
				a.wantButton(c, sp)
			})
			if s.Description != "" {
				// A tap shows the whole of a long description.
				d := ui.Text(c, s.Description).FontSize(14).LineHeight(1.65).TextColor(t.Text.Alpha(0.8))
				if !sp.described {
					d.MaxLines(3)
				}
				if d.Clicked() {
					sp.described = !sp.described
				}
			}
		})
		a.episodeGrid(c, sp)
	})
}

// phonePlayer is the episode filling a phone's screen, with the episodes in
// a sheet. The buttons over it come and go with the page's controls.
func (a *app) phonePlayer(c *ui.Context, sp *seriesPage) {
	ui.Box(c).Fill().Background(black).Children(func() {
		if a.web != nil {
			ui.WebView(c, a.web).Fill()
		}
		a.playerOverlay(c)
		playing := a.cur != nil && a.cur.state == playPlaying
		if !playing || a.playerChrome {
			ui.Row(c).Absolute().Top(6).Left(12).Right(12).Height(44).AlignItems(ui.Center).Gap(10).Children(func() {
				exit := ui.ButtonBase(c.Key("exit")).Size(40, 40).Radius(20).Center().Shrink(0).
					Material(glass.Glass{Interactive: true}).Label("退出播放")
				exit.Children(func() { ui.Icon(c, iconBack).Size(18, 18) })
				if exit.Clicked() {
					a.leavePlayer()
				}
				title := ""
				if sp.series != nil && a.cur != nil {
					title = sp.series.Title + "  第 " + itoa(a.cur.number) + " 集"
				}
				ui.Text(c, title).FontSize(14).FontWeight(600).SingleLine().Grow(1).MinWidth(0)
				list := ui.ButtonBase(c.Key("episodes")).Height(40).Padding(0, 16).Radius(20).Center().Shrink(0).
					Material(glass.Glass{Interactive: true}).Label("选集")
				list.Children(func() {
					ui.Row(c).Gap(7).AlignItems(ui.Center).Children(func() {
						ui.Icon(c, iconList).Size(15, 15)
						ui.Text(c, "选集").FontSize(14).FontWeight(600)
					})
				})
				if list.Clicked() {
					a.panelOpen, a.panelReveal = true, true
				}
			})
		}
	})
	background := playerPanelColor
	mobile.Sheet(c, &a.panelOpen, mobile.SheetOptions{
		Detents: []float32{0.6, 0.92}, Background: &background, Label: "选集",
	}, func() {
		reveal := a.panelReveal
		a.panelReveal = false
		a.playerPanelBody(c, sp, true, reveal)
	})
}

// chipWidth is how wide an episode's number is, so that the numbers fill
// the lines of a page width wide with n or more to a line.
func chipWidth(width, gap, least float32) float32 {
	n := max(1, int((width+gap)/(least+gap)))
	return (width - gap*float32(n-1)) / float32(n)
}

// pageWidth is the width between what the system covers at a phone's sides.
func pageWidth(c *ui.Context) float32 {
	w, _ := c.Size()
	_, right, _, left := c.SafeArea()
	return w - left - right
}
