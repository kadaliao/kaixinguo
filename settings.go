package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
)

// settingsForm is what the settings dialog edits, until it is saved.
type settingsForm struct {
	open        bool
	showBlocked bool
	danmakuSize int
	preloadNext bool
	url         string
	token       string
	checking    bool
	err         string // why the service did not answer as one should
	unsure      bool   // saving again saves it all the same
}

// openSettings shows the settings dialog with what is saved.
func (a *app) openSettings() {
	s := loadSignerSettings(a.dataDir)
	a.settings = &settingsForm{open: true, danmakuSize: a.danmakuSize, preloadNext: a.preloadNext, url: s.URL, token: s.Token}
}

// settingsDialog holds playback preferences, the fallback signing service and blocked series.
func (a *app) settingsDialog(c *ui.Context) {
	f := a.settings
	if f == nil || !f.open {
		return
	}
	t := c.Theme()
	ui.Modal(c, &f.open, func() {
		ui.Column(c).Width(min(440, pageWidth(c)-72)).Gap(14).Children(func() {
			if f.showBlocked {
				a.blockedSettings(c)
				return
			}
			ui.Text(c, "设置").FontSize(17).Bold()
			ui.Row(c).AlignItems(ui.Center).Children(func() {
				ui.Text(c, "弹幕字号").FontWeight(600)
				ui.Spacer(c)
				ui.Segmented(c.Key("danmaku-size"), &f.danmakuSize, "默认", "大", "特大").Label("弹幕字号").Disabled(f.checking)
			})
			ui.Row(c).AlignItems(ui.Center).Children(func() {
				ui.Column(c).Gap(3).Children(func() {
					ui.Text(c, "预加载下一集").FontWeight(600)
					ui.Text(c, "播放流畅时缓存下一集开头，最多约 2 MiB；切集、跳集或退出时清理").FontSize(12).TextColor(t.TextMuted).Wrap()
				})
				ui.Spacer(c)
				ui.Switch(c.Key("preload-next"), &f.preloadNext).Label("开启预加载下一集").Disabled(f.checking)
			})
			ui.Column(c).Gap(4).Children(func() {
				ui.Text(c, "签名服务").FontWeight(600)
				ui.Text(c, "红果改了签名校验时，内置签名可能暂时播不了。这时开心果会改用你部署的 openhongguo-signer 签名服务取播放地址，其他请求不经过它。不需要时留空。").
					FontSize(12).TextColor(t.TextMuted).Wrap()
			})
			urlErr := checkSignerURL(strings.TrimSpace(f.url))
			ui.Form(c, func() {
				ui.Field(c, "地址", func() {
					if ui.TextInput(c, &f.url).Placeholder("https://signer.example.com").Changed() {
						f.err, f.unsure = "", false
					}
				}).Error(urlErr)
				ui.Field(c, "Token", func() {
					if ui.TextInput(c, &f.token).Password().Placeholder("签名服务没有设 token 时留空").Changed() {
						f.err, f.unsure = "", false
					}
				})
			})
			if f.err != "" {
				ui.Text(c, f.err).FontSize(12).TextColor(t.Danger).Wrap()
			}
			ui.Row(c).Gap(8).Children(func() {
				ui.Button(c, "已屏蔽的短剧").Disabled(f.checking).OnClick(func() { f.showBlocked = true })
				ui.Spacer(c)
				if ui.Button(c, "取消").Clicked() {
					f.open = false
				}
				label := "保存"
				switch {
				case f.checking:
					label = "正在检查…"
				case f.unsure:
					label = "仍然保存"
				}
				if ui.PrimaryButton(c, label).Disabled(f.checking || urlErr != "").Clicked() {
					a.saveSettings()
				}
			})
		})
	})
}

func (a *app) blockedSettings(c *ui.Context) {
	ui.Text(c, "已屏蔽的短剧").FontSize(17).Bold()
	if len(a.blocked.list) == 0 {
		ui.Text(c, "还没有屏蔽的短剧").TextColor(c.Theme().TextMuted)
	} else {
		ui.Scroll(c).MaxHeight(280).Children(func() {
			for _, k := range a.blocked.list {
				ui.Row(c.Key(k.ID)).Height(40).Shrink(0).AlignItems(ui.Center).Gap(12).Children(func() {
					title := k.Title
					if title == "" {
						title = k.ID
					}
					ui.Text(c, title).SingleLine().MinWidth(0).Grow(1).Tooltip(title)
					ui.Button(c, "解除屏蔽").Label("解除屏蔽：" + title).OnClick(func() { a.blocked.remove(k.ID) })
				})
			}
		})
	}
	ui.Row(c).Justify(ui.End).Children(func() {
		ui.Button(c, "返回设置").OnClick(func() { a.settings.showBlocked = false })
	})
}

// saveSettings checks that the service answers as one, then saves it and
// has playback fall back to it. A second save keeps one that did not.
func (a *app) saveSettings() {
	f := a.settings
	s := signerSettings{URL: strings.TrimSpace(f.url), Token: strings.TrimSpace(f.token)}
	if s.URL == "" {
		s.Token = ""
	}
	if s == loadSignerSettings(a.dataDir) {
		a.finishSettings()
		return
	}
	if s.URL == "" || f.unsure {
		a.applySettings(s)
		return
	}
	f.checking, f.err = true, ""
	go func() {
		ctx, cancel := contextTimeout(20 * time.Second)
		defer cancel()
		err := probeSigner(ctx, s.URL, s.Token)
		a.update(func() {
			f.checking = false
			if !f.open || a.settings != f {
				return
			}
			if err != nil {
				f.err, f.unsure = err.Error(), true
				return
			}
			a.applySettings(s)
		})
	}()
}

func (a *app) applySettings(s signerSettings) {
	f := a.settings
	if err := saveSignerSettings(a.dataDir, s); err != nil {
		f.err = "保存失败：" + err.Error()
		return
	}
	if err := a.client.setSigner(s.URL, s.Token); err != nil {
		f.err = "签名服务的地址用不了：" + err.Error()
		return
	}
	a.finishSettings()
}

func (a *app) finishSettings() {
	f := a.settings
	if err := a.saveDanmakuSize(f.danmakuSize); err != nil {
		f.err = "保存弹幕字号失败：" + err.Error()
		return
	}
	if err := savePreloadNext(a.dataDir, f.preloadNext); err != nil {
		f.err = "保存预加载设置失败：" + err.Error()
		return
	}
	was := a.preloadNext
	a.preloadNext = f.preloadNext
	f.open = false
	if was && !a.preloadNext {
		a.cancelPreload(false)
	} else if !was && a.preloadNext && a.cur != nil && a.cur.state == playPlaying {
		a.prepareFollowing()
	}
}

const preloadNextFile = "preload-next"

func loadPreloadNext(dir string) bool { return markerSeen(dir, preloadNextFile) }

func savePreloadNext(dir string, on bool) error {
	path := filepath.Join(dir, preloadNextFile)
	if !on {
		err := os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := os.WriteFile(path+".tmp", []byte("1"), 0o644); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}
