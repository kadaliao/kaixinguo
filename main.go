// 开心果 is a small, fast desktop player for Hongguo short dramas, built on
// the openhongguo SDK and MyGo's native UI.
package main

import (
	"context"
	"log"
	"net/url"
	"path/filepath"

	"github.com/beilunyang/openhongguo/sdk"
	"github.com/beilunyang/openhongguo/sdk/model"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

const (
	titleBarHeight = 40
	sidebarWidth   = 220
)

// app is the state the window shows. Everything in it belongs to the main
// thread: work on other goroutines hands its results over with update.
type app struct {
	win     *mygo.Window
	ready   chan struct{} // closed once win is set
	update  func(func())  // queues a change and redraws on the main thread
	router  *ui.Router
	client  *client
	covers  *covers
	hist    *history
	favs    *favorites
	blocked *blocklist
	proxy   *proxy

	settings *settingsForm // the settings dialog

	// touch is whether fingers drive the app, as on phones and tablets;
	// phone is whether the window is as small as a phone's, as of the last
	// frame.
	touch, phone bool
	mine         string         // what a phone's 我的 page shows (mineFilters)
	histRevs     map[string]int // the history's rev each of its grids was built from
	refresh      ui.RefreshState

	cacheDir string
	dataDir  string

	// The first launch's tour, until it is finished or skipped.
	tutorialOn   bool
	tutorialStep int

	// The sidebar.
	query        string
	searchField  ui.Handle
	section      string // the sidebar's page the page shown belongs to
	recentOpen   bool
	recentFilter string // recent list filter: "", want, watching or done
	sideShown    float32

	// The catalog.
	home         *feed
	feeds        map[string]*feed
	rankContent  string
	rankBoard    string
	rankIdx      int
	rankContents []model.RankContent
	newDate      string
	newDates     []string
	newShown     string // the day last brought into view
	hot          *model.HotSearch
	hotLoading   bool
	hotErr       error
	favFeed      *feed
	favRev       int // the favorites' rev favFeed was built from

	// Series and playback.
	series      map[string]*seriesPage
	futures     map[string]*future
	cur         *playback
	gen         int
	preloadNext bool
	preloading  *preloadJob

	// The theater: the player filling the screen, its episodes a drawer
	// that follows the pointer to the right edge.
	fullscreen        bool
	theaterFullscreen bool // the theater entered full screen, so leaving may leave it
	theaterShown      bool
	panelOpen         bool
	panelSuppressed   bool // closed by hand, until the pointer leaves
	panelJustClosed   bool // the overlay is a frame behind the close
	panelReveal       bool // the next drawer scrolls to the episode playing
	panelPinned       bool // opened from the toolbar; stays until entered or closed

	// The player's first entry shows its own small tour.
	playerTutorialOn   bool
	playerTutorialStep int
	playerTutorialHeld bool

	// The appearance to go back to when the player closes.
	playerTheme mygo.ThemeSource

	// A newer version the updater found, and how to offer it again.
	newVersion   string
	checkUpdates func()

	// 弹幕: whether they show, the episodes' lines read so far, and how
	// to read more (the client's ListDanmaku; tests swap it).
	danmakuOn   bool
	danmakuSize int
	tracks      map[string]*danmakuTrack
	trackOrder  []string
	listDanmaku func(ctx context.Context, seriesID, episodeID string, opts sdk.DanmakuOptions) (*model.DanmakuPage, error)

	// How to make the player's web view: in the window, once there is one.
	// Tests, which have no window, swap it.
	newWebView func(mygo.WebViewOptions) (*mygo.WebView, error)

	// The player's web view.
	web       *mygo.WebView
	webReady  bool
	pendingJS []string    // what the page runs once it has loaded
	js        chan string // what the page runs, in order
	onPlayer  bool
	playerSet bool // the player page has its system settings
	// playerChrome is whether the page's bottom bar is showing. In the
	// theater the top buttons hide and come back with it.
	playerChrome bool
	// playerTopHovered is whether the pointer was over the top buttons,
	// which keeps them as the bar hides.
	playerTopHovered bool
}

func newApp(dataDir, cacheDir string) *app {
	a := &app{
		ready:        make(chan struct{}),
		router:       ui.NewRouter("/discover"),
		cacheDir:     cacheDir,
		dataDir:      dataDir,
		section:      "/discover",
		recentOpen:   true,
		sideShown:    1,
		touch:        touchOS,
		histRevs:     map[string]int{},
		feeds:        map[string]*feed{},
		series:       map[string]*seriesPage{},
		futures:      map[string]*future{},
		tracks:       map[string]*danmakuTrack{},
		danmakuOn:    danmakuOn(dataDir),
		danmakuSize:  loadDanmakuSize(dataDir),
		preloadNext:  loadPreloadNext(dataDir),
		hist:         loadHistory(dataDir),
		favs:         loadFavorites(dataDir),
		blocked:      loadBlocked(dataDir),
		playerChrome: true,
	}
	a.update = func(fn func()) {
		<-a.ready
		a.win.Update(fn)
	}
	a.covers = newCovers(filepath.Join(cacheDir, "covers"), a.update)
	a.home = newFeed(a.discover)
	// Last launch's recommendations show at once; fresh ones replace them.
	if cards := a.loadHomeCache(); len(cards) > 0 {
		a.home.add(page{cards: cards, more: true})
		a.home.stale = true
	}
	a.home.onPage = func(page) { a.saveHomeCache(a.home.cards) }
	return a
}

// An e2e build's self-test (selftest_e2e.go) sets these: where the app keeps
// its files, so that the viewer's own stay as they are, and what has the
// window before the app loads anything.
var (
	appDirs = userDirs
	onStart func(*app)
)

// userDirs are the app's directories in the user's: its data and its cache.
func userDirs() (data, cache string, err error) {
	if data, err = mygo.App.Path(mygo.PathUserData); err != nil {
		return "", "", err
	}
	cache, err = mygo.App.Path(mygo.PathCache)
	return data, cache, err
}

// windowSize is the size of the window at the first launch, on a screen
// with work to itself beside the taskbar: 1180 by 760, or what fits with a
// little room around. Windows centers a taller window with its title bar
// above the screen, as on a laptop of 1080 lines at 150%, which has 672.
func windowSize(work mygo.Rectangle) (width, height int) {
	fit := func(want, least, room int) int {
		if room <= 0 { // unknown
			return want
		}
		return max(least, min(want, room-40))
	}
	return fit(1180, 780, work.Width), fit(760, 520, work.Height)
}

func main() {
	dataDir, cacheDir, err := appDirs()
	if err != nil {
		log.Fatal(err)
	}
	a := newApp(dataDir, cacheDir)
	a.tutorialOn = !tutorialSeen(dataDir)
	a.playerTutorialOn = !playerTutorialSeen(dataDir)
	if a.client, err = newClient(dataDir); err != nil {
		log.Fatal(err)
	}
	if s := loadSignerSettings(dataDir); s.URL != "" {
		if err := a.client.setSigner(s.URL, s.Token); err != nil {
			log.Printf("signer: %v", err)
		}
	}
	a.listDanmaku = a.client.ListDanmaku
	if a.proxy, err = newProxy(func(q url.Values) { a.update(func() { a.onPlayerEvent(q) }) }); err != nil {
		log.Fatal(err)
	}
	// What was saved last, as the window closed, reaches the disk.
	mygo.App.OnQuit(func() {
		a.hist.store.flush()
		a.favs.store.flush()
		a.blocked.store.flush()
	})
	if !a.touch {
		useUpdater(a)
	}
	mygo.App.WhenReady(func() {
		width, height := windowSize(mygo.Screen.PrimaryDisplay().WorkArea)
		a.win = mygo.NewWindow(mygo.WindowOptions{
			Title:     "开心果",
			Width:     width,
			Height:    height,
			MinWidth:  780,
			MinHeight: 520,
			StateKey:  "main",
			// Hidden, not HiddenInset: the inset style adds a toolbar
			// taller than the title bar the app draws.
			TitleBarStyle:        mygo.TitleBarHidden,
			TrafficLightPosition: &mygo.Point{X: 20, Y: 13},
			TitleBarHeight:       titleBarHeight,
			Vibrancy:             mygo.VibrancySidebar,
			Content:              ui.View(a.view),
		})
		// A phone's or a tablet's window always fills the screen: there the
		// theater is the app's own, without the episodes beside the picture.
		a.fullscreen = a.win.IsFullScreen() && !a.touch
		a.newWebView = a.makeWebView
		close(a.ready)
		if !a.touch {
			a.watchUpdates()
		}
		// The theater follows the window: entering full screen with the
		// green button does what the theater button does.
		a.win.OnEnterFullScreen(func() {
			a.win.Update(func() { a.fullscreen = !a.touch })
		})
		a.win.OnLeaveFullScreen(func() {
			a.win.Update(func() {
				a.fullscreen = false
				a.theaterFullscreen = false
				a.panelOpen = false
				a.panelReveal = false
				a.panelPinned = false
				a.theaterShown = false
			})
		})
		if onStart != nil {
			onStart(a)
			return
		}
		a.loadMore(a.home)
	})
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}
