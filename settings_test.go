package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

func settingsApp(t *testing.T) (*app, *ui.Tester) {
	t.Helper()
	a := testApp(t)
	a.client = withFallback(sdkClient(t), nil)
	a.client.dir = t.TempDir()
	tt := ui.NewTester(a.view, 1180, 760)
	tt.Frame()
	tt.Advance(time.Second)
	a.openSettings()
	tt.Frame()
	tt.Advance(time.Second)
	return a, tt
}

// The dialog shows what is saved, and refuses an address that is not one.
func TestSettingsDialog(t *testing.T) {
	a, tt := settingsApp(t)
	for _, s := range []string{"设置", "签名服务", "地址", "Token", "保存"} {
		if !tt.HasText(s) {
			t.Fatalf("no %q in the dialog: %q", s, tt.Texts())
		}
	}
	a.settings.url = "pp.example.com"
	tt.Frame()
	tt.Advance(time.Second)
	if !tt.HasText("请填写以 http:// 或 https:// 开头的地址") {
		t.Fatalf("no error for a bare host: %q", tt.Texts())
	}
	if err := tt.Click("保存"); err == nil && !a.settings.open {
		t.Fatal("saved an address that is not one")
	}
}

// Saving a size updates an open player without checking the saved signer.
// Canceling a later edit keeps the last saved choice across launches.
func TestSettingsDanmakuSize(t *testing.T) {
	a, tt := settingsApp(t)
	signer := signerSettings{URL: "https://unused.invalid"}
	if err := saveSignerSettings(a.dataDir, signer); err != nil {
		t.Fatal(err)
	}
	a.openSettings()
	tt.Frame()
	a.web, a.webReady, a.js = &mygo.WebView{}, true, make(chan string, 1)
	for _, tc := range []struct {
		label, js string
		index     int
	}{
		{"大", "kx.setDanmakuScale(1.25)", 1},
		{"默认", "kx.setDanmakuScale(1)", 0},
		{"特大", "kx.setDanmakuScale(1.5)", 2},
	} {
		click(t, tt, tc.label)
		click(t, tt, "保存")
		if a.settings.open || loadDanmakuSize(a.dataDir) != tc.index {
			t.Fatalf("saving %s did not persist the size and close the dialog", tc.label)
		}
		if len(a.js) != 1 || <-a.js != tc.js {
			t.Fatalf("the player did not receive %s", tc.js)
		}
		if got := loadSignerSettings(a.dataDir); got != signer {
			t.Fatal("saving the size changed the signer")
		}
		a.openSettings()
		tt.Frame()
		tt.Advance(time.Second)
		if a.settings.danmakuSize != tc.index {
			t.Fatalf("reopened with size %d, want %d", a.settings.danmakuSize, tc.index)
		}
	}
	click(t, tt, "默认")
	click(t, tt, "取消")
	if b := newApp(a.dataDir, t.TempDir()); b.danmakuSize != 2 || len(a.js) != 0 {
		t.Fatal("canceling changed the saved or live size")
	}
}

func TestSettingsPreloadNext(t *testing.T) {
	a, tt := settingsApp(t)
	if a.preloadNext || a.settings.preloadNext || !tt.HasText("预加载下一集") {
		t.Fatalf("preload starts enabled or is not shown: %v, %v, %q", a.preloadNext, a.settings.preloadNext, tt.Texts())
	}
	if err := tt.Click("开启预加载下一集"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	tt.Advance(time.Second)
	if !a.settings.preloadNext {
		t.Fatal("the switch did not turn on")
	}
	if err := tt.Click("保存"); err != nil {
		t.Fatal(err)
	}
	if a.settings.open || !a.preloadNext || !loadPreloadNext(a.dataDir) {
		t.Fatal("saving the switch did not enable it")
	}
	if b := newApp(a.dataDir, t.TempDir()); !b.preloadNext {
		t.Fatal("the switch was not persisted")
	}

	a.openSettings()
	tt.Frame()
	tt.Advance(time.Second)
	if err := tt.Click("开启预加载下一集"); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click("保存"); err != nil {
		t.Fatal(err)
	}
	if a.preloadNext || loadPreloadNext(a.dataDir) {
		t.Fatal("saving the switch did not disable it")
	}
}

func TestUnknownDanmakuSize(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, danmakuSizeFile), []byte("unknown"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := loadDanmakuSize(dir); got != 0 {
		t.Fatalf("unknown size loaded as %d, want the default", got)
	}
}

// A service that did not answer the check is saved by a second click, and
// playback then falls back to it; clearing the address turns it off.
func TestSettingsSave(t *testing.T) {
	a, tt := settingsApp(t)
	a.settings.url, a.settings.token = " https://signer.example.com ", "tok"
	a.settings.err, a.settings.unsure = "连不上签名服务", true
	tt.Frame()
	tt.Advance(time.Second)
	if !tt.HasText("连不上签名服务") || !tt.HasText("仍然保存") {
		t.Fatalf("the failed check does not show: %q", tt.Texts())
	}
	if err := tt.Click("仍然保存"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	tt.Advance(time.Second)
	if a.settings.open {
		t.Fatalf("the dialog stays open: %q", a.settings.err)
	}
	if got := loadSignerSettings(a.dataDir); got != (signerSettings{URL: "https://signer.example.com", Token: "tok"}) {
		t.Fatalf("saved %+v", got)
	}
	if a.client.remote == nil {
		t.Fatal("playback does not fall back to the service")
	}

	a.openSettings()
	tt.Frame()
	tt.Advance(time.Second)
	if a.settings.url != "https://signer.example.com" || a.settings.token != "tok" {
		t.Fatalf("the dialog opens with %q, %q", a.settings.url, a.settings.token)
	}
	a.settings.url = ""
	tt.Frame()
	tt.Advance(time.Second)
	if err := tt.Click("保存"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	tt.Advance(time.Second)
	if a.settings.open || a.client.remote != nil || loadSignerSettings(a.dataDir) != (signerSettings{}) {
		t.Fatal("clearing the address did not turn the service off")
	}
}
