package ui

import (
	"encoding/base64"
	"fmt"
	"sort"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/netimage"

	pancore "github.com/pandyzhou/youtube-dl-gui/internal/pan/core"
	"github.com/pandyzhou/youtube-dl-gui/internal/pan/provider/telegram"
	"github.com/pandyzhou/youtube-dl-gui/internal/pan/queue"
	"github.com/pandyzhou/youtube-dl-gui/internal/pan/share"
)

// PanSource downloads cloud drive shares, magnet links and torrents
// (core.Pan), as the 网盘与磁力 page drives it. Methods taking done call it
// on the main thread.
type PanSource interface {
	Detect(text string) share.DetectResult
	Open(link share.Link, pwd string, done func(pancore.OpenResult, error))
	List(sid, dirID string, done func([]share.Entry, error))
	Add(sid string, entries []share.Entry, done func(pancore.AddResult, error))
	CloseShare(sid string)
	Accounts() []pancore.AccountView
	StartQR(provider string, done func(pancore.QRView, error))
	PollQR(provider, id string, done func(pancore.QRPoll, error))
	Logout(provider string) error
	Tasks() []queue.TaskView
	Pause(id string)
	Resume(id string)
	Remove(id string, deleteFile bool)
	PauseAll()
	ResumeAll()
	ClearCompleted()
	RetryFailed() int
	Captchas() []pancore.CaptchaView
	SubmitCaptcha(id, code string) error
	CancelCaptcha(id string) error
	TelegramSource
}

const panTitle = "网盘与磁力"

// panState is the page's own state.
type panState struct {
	link    string
	notice  string
	busy    string       // what is being waited for, shown with a spinner
	pending []share.Link // links to open after the current one

	// A link waiting for its extraction code.
	pwdLink  *share.Link
	pwdLabel string
	pwdWrong bool
	pwd      string

	share *panShare // the share being browsed, in place of the tasks

	accountsOpen bool
	qr           *panQR

	captchaID  string
	captchaBmp *ui.Bitmap
	captcha    string

	list ui.ListState
}

// panShare is an open share: the folder shown and the files chosen.
type panShare struct {
	link    share.Link
	res     pancore.OpenResult
	path    []share.Entry // the folders entered, from the top
	entries []share.Entry
	loading bool
	err     string
	checked map[string]share.Entry // by ID, in any folder
	list    ui.ListState
}

// panQR is a sign-in by QR code in progress.
type panQR struct {
	provider string
	view     pancore.QRView
	bmp      *ui.Bitmap
	state    string // waiting, scanned, confirmed, expired or rejected
	err      string
}

// openPanLinks opens share, magnet and torrent links one after another on
// the 网盘与磁力 page.
func (a *App) openPanLinks(links []share.Link) {
	a.pan.pending = append(a.pan.pending, links...)
	a.panOpenNext()
}

func (a *App) panOpenNext() {
	if a.deps.Pan == nil || a.pan.share != nil || a.tg.ch != nil || a.pan.pwdLink != nil || a.pan.busy != "" || len(a.pan.pending) == 0 {
		return
	}
	link := a.pan.pending[0]
	a.pan.pending = a.pan.pending[1:]
	a.panOpen(link, "")
}

func (a *App) panOpen(link share.Link, pwd string) {
	name := share.ProviderName(link.Provider)
	a.pan.busy = "正在解析" + name + "链接…"
	a.deps.Pan.Open(link, pwd, func(res pancore.OpenResult, err error) {
		a.pan.busy = ""
		switch {
		case err != nil:
			a.pan.notice = name + "：" + err.Error()
			a.panOpenNext()
		case res.NeedPassword:
			l := link
			a.pan.pwdLink, a.pan.pwdLabel, a.pan.pwdWrong, a.pan.pwd = &l, res.PasswordLabel, res.WrongPassword, ""
		default:
			a.pan.share = &panShare{link: link, res: res, entries: res.Entries, checked: map[string]share.Entry{}}
		}
	})
}

// addPanText opens the links typed on the page.
func (a *App) addPanText() {
	res := a.deps.Pan.Detect(a.pan.link)
	tg := a.deps.Pan.TelegramLinks(a.pan.link)
	if len(res.Shares) == 0 && len(tg) == 0 {
		a.pan.notice = "没有找到网盘分享、磁力链接、种子或 Telegram 链接。视频链接请到“下载队列”粘贴。"
		return
	}
	a.pan.link, a.pan.notice = "", ""
	a.openPanLinks(res.Shares)
	a.openTelegramLinks(tg)
}

// takePanLinks opens the share, magnet and torrent links among text on the
// 网盘与磁力 page and returns the other links, for yt-dlp; took reports
// whether there were any.
func (a *App) takePanLinks(text string, urls []string) (rest []string, took bool) {
	if a.deps.Pan == nil {
		return urls, false
	}
	res := a.deps.Pan.Detect(text)
	// Telegram links need the account; signed out, yt-dlp still gets the
	// videos of public posts.
	var tg []telegram.Link
	if a.deps.Pan.TelegramStatus().LoggedIn {
		tg = a.deps.Pan.TelegramLinks(text)
	}
	if len(res.Shares) == 0 && len(tg) == 0 {
		return urls, false
	}
	for _, u := range urls {
		if len(a.deps.Pan.Detect(u).Shares) == 0 && (len(tg) == 0 || len(a.deps.Pan.TelegramLinks(u)) == 0) {
			rest = append(rest, u)
		}
	}
	a.openPanLinks(res.Shares)
	a.openTelegramLinks(tg)
	a.router.Push("/pan")
	return rest, true
}

func (a *App) panPage(c *ui.Context, p palette) {
	if a.deps.Pan == nil {
		a.page(c, p, panTitle, nil, func() {
			ui.Text(c, "网盘下载未启动。").TextColor(p.muted)
		})
		return
	}
	tasks := a.deps.Pan.Tasks()
	a.page(c, p, panTitle, func() {
		ui.Text(c, fmt.Sprintf("%d 个任务", len(tasks))).FontSize(12).TextColor(p.muted)
	}, func() {
		a.panLinkBar(c, p)
		if a.pan.busy != "" {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Spinner(c).Size(14, 14).Label(a.pan.busy)
				ui.Text(c, a.pan.busy).FontSize(12).TextColor(p.muted)
			})
		}
		if a.pan.notice != "" {
			ui.Text(c, a.pan.notice).FontSize(12).TextColor(c.Theme().Warning).Wrap()
		}
		if a.pan.pwdLink != nil {
			a.panPassword(c, p)
		}
		switch {
		case a.pan.share != nil:
			a.panShareView(c, p)
		case a.tg.ch != nil:
			a.tgChannelView(c, p)
		default:
			a.panTasks(c, p, tasks)
		}
	})
	a.panAccountsDialog(c, p)
	a.tgLoginDialog(c, p)
	a.tgDialogsDialog(c, p)
	a.panQRDialog(c, p)
	a.panCaptchaDialog(c, p)
}

func (a *App) panLinkBar(c *ui.Context, p palette) {
	ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
		input := ui.TextInput(c, &a.pan.link).Placeholder("粘贴网盘分享、磁力链接、种子地址或 Telegram 频道链接").
			Label("网盘链接").Height(controlHeight).Grow(1)
		if input.Submitted() {
			a.addPanText()
		}
		if ui.PrimaryButton(c, "解析").Height(controlHeight).Padding(0, 16).Clicked() {
			a.addPanText()
		}
		if ui.Button(c, "Telegram").Height(controlHeight).Padding(0, 16).Clicked() {
			a.tgShowDialogs()
		}
		if ui.Button(c, "网盘账号").Height(controlHeight).Padding(0, 16).Clicked() {
			a.pan.accountsOpen = true
		}
	})
}

// panPassword asks for the extraction code of a link that needs one.
func (a *App) panPassword(c *ui.Context, p palette) {
	link := *a.pan.pwdLink
	label := a.pan.pwdLabel
	if label == "" {
		label = "提取码"
	}
	a.card(c, p, func() {
		ui.Text(c, share.ProviderName(link.Provider)+"分享需要"+label).FontSize(14).Bold()
		if a.pan.pwdWrong {
			ui.Text(c, label+"不对，请重新输入。").FontSize(12).TextColor(c.Theme().Danger)
		}
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			submit := func() {
				pwd := strings.TrimSpace(a.pan.pwd)
				if pwd == "" {
					return
				}
				a.pan.pwdLink = nil
				a.panOpen(link, pwd)
			}
			if ui.TextInput(c, &a.pan.pwd).Placeholder(label).Label(label).Height(controlHeight).Width(220).Submitted() {
				submit()
			}
			if ui.PrimaryButton(c, "确定").Height(controlHeight).Padding(0, 16).Clicked() {
				submit()
			}
			if ui.Button(c, "取消").Height(controlHeight).Padding(0, 16).Clicked() {
				a.pan.pwdLink = nil
				a.panOpenNext()
			}
		})
	})
}

// panShareView lists a folder of the open share, to choose what to
// download.
func (a *App) panShareView(c *ui.Context, p palette) {
	s := a.pan.share
	t := c.Theme()
	a.card(c, p, func() {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			title := s.res.ProviderName
			if s.res.Title != "" {
				title += "：" + s.res.Title
			}
			ui.Text(c, title).FontSize(14).Bold().SingleLine().Shrink(1).MinWidth(0)
			ui.Spacer(c)
			if ui.Button(c, "关闭").Height(30).Clicked() {
				a.closePanShare()
			}
		})
		if note := s.res.DownloadNote; note != "" {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Text(c, note).FontSize(12).TextColor(t.Warning).Wrap().Shrink(1)
				if a.canLogin(s.res.Provider) && ui.Button(c, "扫码登录").Height(30).Clicked() {
					a.panLogin(s.res.Provider)
				}
			})
		}
		// The folder path: the top, then each folder entered.
		ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
			crumb := func(label string, level int) {
				c.Key(fmt.Sprintf("crumb-%d", level))
				last := level == len(s.path)
				b := ui.ButtonBase(c).Label("打开 " + label).Children(func() {
					txt := ui.Text(c, label).FontSize(12).SingleLine()
					if last {
						txt.Bold()
					} else {
						txt.TextColor(t.Accent)
					}
				})
				if b.Clicked() && !last {
					a.panEnter(s, s.path[:level])
				}
			}
			crumb("全部文件", 0)
			for i, d := range s.path {
				ui.Text(c, "/").FontSize(12).TextColor(p.muted)
				crumb(d.Name, i+1)
			}
		})
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			if ui.Button(c, "全选").Height(30).Disabled(len(s.entries) == 0).Clicked() {
				for _, e := range s.entries {
					s.checked[e.ID] = e
				}
			}
			if ui.Button(c, "全不选").Height(30).Disabled(len(s.checked) == 0).Clicked() {
				s.checked = map[string]share.Entry{}
			}
			ui.Text(c, fmt.Sprintf("已选 %d 项", len(s.checked))).FontSize(12).TextColor(p.muted)
			ui.Spacer(c)
			if ui.PrimaryButton(c, "下载选中").Height(30).Padding(0, 14).
				Disabled(len(s.checked) == 0 || s.res.DownloadNote != "" || a.pan.busy != "").Clicked() {
				a.panDownloadChosen(s)
			}
		})
		if s.loading {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Spinner(c).Size(14, 14).Label("正在读取文件夹")
				ui.Text(c, "正在读取文件夹…").FontSize(12).TextColor(p.muted)
			})
		}
		if s.err != "" {
			ui.Text(c, s.err).FontSize(12).TextColor(t.Danger).Wrap()
		}
	})
	entries := s.entries
	s.list.Key = func(row int) any {
		if row < len(s.entries) {
			return s.entries[row].ID
		}
		return row
	}
	ui.List(c, &s.list, len(entries), func(i int) {
		a.panEntryRow(c, p, s, entries[i])
	}).Grow(1).Gap(4).Children(func() {
		if len(entries) == 0 && !s.loading {
			ui.Text(c, "这个文件夹是空的。").FontSize(13).TextColor(p.muted).Padding(24, 0)
		}
	})
}

func (a *App) panEntryRow(c *ui.Context, p palette, s *panShare, e share.Entry) {
	ui.Row(c).Gap(10).AlignItems(ui.Center).Padding(6, 10).Radius(6).Background(p.surface).Children(func() {
		_, was := s.checked[e.ID]
		on := was
		ui.Checkbox(c, &on, "")
		if on != was {
			if on {
				s.checked[e.ID] = e
			} else {
				delete(s.checked, e.ID)
			}
		}
		icon := iconFile
		if e.IsDir {
			icon = iconFolderItem
		}
		ui.Icon(c, icon).FontSize(16).TextColor(p.muted)
		if e.IsDir {
			b := ui.ButtonBase(c).Justify(ui.Start).Grow(1).Shrink(1).MinWidth(0).Label("打开 " + e.Name).Children(func() {
				ui.Text(c, e.Name).FontSize(13).SingleLine()
			})
			if b.Clicked() {
				a.panEnter(s, append(append([]share.Entry(nil), s.path...), e))
			}
		} else {
			ui.Text(c, e.Name).FontSize(13).SingleLine().Grow(1).Shrink(1).MinWidth(0)
		}
		if e.Size >= 0 && !e.IsDir {
			ui.Text(c, formatBytes(e.Size)).FontSize(12).TextColor(p.muted).SingleLine()
		}
	})
}

// panEnter shows the folder at the end of path (the top for none).
func (a *App) panEnter(s *panShare, path []share.Entry) {
	dirID := ""
	if len(path) > 0 {
		dirID = path[len(path)-1].ID
	}
	s.path, s.loading, s.err = path, true, ""
	a.deps.Pan.List(s.res.SessionID, dirID, func(entries []share.Entry, err error) {
		if a.pan.share != s {
			return
		}
		s.loading = false
		if err != nil {
			s.err = "读取文件夹失败：" + err.Error()
			return
		}
		s.entries = entries
	})
}

// panDownloadChosen queues the chosen files and folders.
func (a *App) panDownloadChosen(s *panShare) {
	entries := make([]share.Entry, 0, len(s.checked))
	for _, e := range s.checked {
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	a.pan.busy = "正在加入下载（文件夹要先读取里面的文件）…"
	a.deps.Pan.Add(s.res.SessionID, entries, func(res pancore.AddResult, err error) {
		a.pan.busy = ""
		if err != nil {
			a.pan.notice = "加入下载失败：" + err.Error()
			return
		}
		a.pan.notice = fmt.Sprintf("已加入 %d 个下载任务。", len(res.Added))
		if len(res.Errors) > 0 {
			a.pan.notice += fmt.Sprintf("另有 %d 项没加进来：%s", len(res.Errors), res.Errors[0])
		}
		if a.pan.share == s {
			a.closePanShare()
		}
	})
}

func (a *App) closePanShare() {
	if s := a.pan.share; s != nil {
		a.deps.Pan.CloseShare(s.res.SessionID)
	}
	a.pan.share = nil
	a.panOpenNext()
	a.tgOpenNext()
}

// canLogin reports whether the app can sign in to a provider and has not.
func (a *App) canLogin(provider string) bool {
	for _, acc := range a.deps.Pan.Accounts() {
		if acc.Provider == provider {
			return acc.CanLogin && !acc.LoggedIn
		}
	}
	return false
}

func (a *App) panTasks(c *ui.Context, p palette, tasks []queue.TaskView) {
	var running, paused, done, failed int
	for _, t := range tasks {
		switch t.Status {
		case queue.StatusQueued, queue.StatusRunning:
			running++
		case queue.StatusPaused:
			paused++
		case queue.StatusCompleted:
			done++
		case queue.StatusFailed:
			failed++
		}
	}
	if len(tasks) > 0 {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			if ui.Button(c, fmt.Sprintf("全部开始 (%d)", paused)).Disabled(paused == 0).Height(30).Clicked() {
				a.deps.Pan.ResumeAll()
			}
			if ui.Button(c, "全部暂停").Disabled(running == 0).Height(30).Clicked() {
				a.deps.Pan.PauseAll()
			}
			ui.Spacer(c)
			ui.MenuButton(c, "清理", func(m *ui.Menu) {
				if m.Item(fmt.Sprintf("重试出错的 (%d)", failed)).Disabled(failed == 0).Chosen() {
					a.deps.Pan.RetryFailed()
				}
				if m.Item(fmt.Sprintf("清除已完成 (%d)", done)).Disabled(done == 0).Chosen() {
					a.deps.Pan.ClearCompleted()
				}
			}).Height(30)
		})
	}
	a.pan.list.Key = func(row int) any {
		if row < len(tasks) {
			return tasks[row].ID
		}
		return row
	}
	ui.List(c, &a.pan.list, len(tasks), func(i int) {
		a.panTaskCard(c, p, tasks[i])
	}).Grow(1).Gap(10).Children(func() {
		if len(tasks) == 0 {
			ui.Column(c).Grow(1).Center().Gap(8).Padding(48, 0).Children(func() {
				ui.Icon(c, iconCloud).FontSize(32).TextColor(p.muted)
				ui.Text(c, "还没有网盘或磁力下载").FontSize(15).Bold()
				ui.Text(c, "粘贴分享链接后点“解析”，选好文件再下载。百度网盘、夸克网盘、123云盘要先在“网盘账号”里扫码登录。").
					FontSize(13).TextColor(p.muted).Wrap()
			})
		}
	})
}

func (a *App) panTaskCard(c *ui.Context, p palette, t queue.TaskView) {
	ui.Row(c).Gap(cardPad).AlignItems(ui.Center).Padding(cardPad).Radius(10).Background(p.surface).Border(1, p.border).Children(func() {
		ui.Column(c).Size(40, 40).Radius(8).Background(p.control).Center().Children(func() {
			icon := iconFile
			if t.Files > 0 {
				icon = iconFolderItem
			}
			ui.Icon(c, icon).FontSize(18).TextColor(p.muted)
		})
		ui.Column(c).Grow(1).Shrink(1).MinWidth(0).Gap(4).AlignItems(ui.Stretch).Children(func() {
			ui.Text(c, t.Name).FontSize(14).Bold().SingleLine()
			ui.Text(c, panTaskMeta(t)).FontSize(12).TextColor(p.muted).SingleLine()
			a.panTaskStatus(c, p, t)
		})
		ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
			switch t.Status {
			case queue.StatusQueued, queue.StatusRunning:
				if iconButton(c, iconPause, "暂停").Clicked() {
					a.deps.Pan.Pause(t.ID)
				}
			case queue.StatusPaused:
				if iconButton(c, iconPlay, "继续").Clicked() {
					a.deps.Pan.Resume(t.ID)
				}
			case queue.StatusFailed:
				if iconButton(c, iconRetry, "重试").Clicked() {
					a.deps.Pan.Resume(t.ID)
				}
			case queue.StatusCompleted:
				if t.FilePath != "" && a.deps.ShowInFolder != nil && iconButton(c, iconFolderOpen, "在文件夹中显示").Clicked() {
					a.deps.ShowInFolder(t.FilePath)
				}
			}
			// A finished file stays; an unfinished task takes its partial file along.
			if iconButton(c, iconClose, "移除").Clicked() {
				a.deps.Pan.Remove(t.ID, t.Status != queue.StatusCompleted)
			}
		})
	})
}

// panTaskMeta is the card's second line: where it comes from and its size.
func panTaskMeta(t queue.TaskView) string {
	parts := []string{share.ProviderName(t.Provider)}
	if t.Files > 0 {
		parts = append(parts, fmt.Sprintf("%d 个文件", t.Files))
	}
	if t.Size > 0 {
		parts = append(parts, formatBytes(t.Size))
	}
	return strings.Join(parts, " · ")
}

func (a *App) panTaskStatus(c *ui.Context, p palette, t queue.TaskView) {
	th := c.Theme()
	line := func(text string, color ui.Color) {
		ui.Text(c, text).FontSize(12).TextColor(color).SingleLine()
	}
	switch t.Status {
	case queue.StatusQueued:
		line("等待中", p.muted)
	case queue.StatusRunning, queue.StatusPaused:
		frac := 0.0
		if t.Size > 0 {
			frac = float64(t.Downloaded) / float64(t.Size)
		}
		ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
			bar := ui.Progress(c, frac).Grow(1).Label("下载进度")
			if t.Status == queue.StatusPaused {
				bar.Opacity(0.5)
			}
			line(panProgressText(t, frac), p.muted)
		})
	case queue.StatusCompleted:
		text := "已完成"
		if t.Verified != "" {
			text += " · " + t.Verified + " 校验通过"
		}
		line(text, th.Success)
	case queue.StatusFailed:
		text := "出错：" + t.Error
		if t.RetryAt > 0 {
			text += "（稍后自动重试）"
		}
		ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Icon(c, iconAlert).FontSize(13).TextColor(th.Danger)
			line(text, th.Danger)
		})
	}
}

// panProgressText is "45% · 3.2 MB/s · 剩余 1:23 · 8 条连接", or the
// current step when there is no speed yet.
func panProgressText(t queue.TaskView, frac float64) string {
	var parts []string
	if t.Size > 0 {
		parts = append(parts, fmt.Sprintf("%.0f%%", frac*100))
	} else if t.Downloaded > 0 {
		parts = append(parts, formatBytes(t.Downloaded))
	}
	if t.Status == queue.StatusPaused {
		return strings.Join(append(parts, "已暂停"), " · ")
	}
	if t.Speed <= 0 && t.Phase != "" {
		return strings.Join(append(parts, t.Phase), " · ")
	}
	if s := formatSpeed(float64(t.Speed)); s != "" {
		parts = append(parts, s)
	}
	if e := formatEta(t.ETA); e != "" {
		parts = append(parts, e)
	}
	if t.Conns > 1 {
		parts = append(parts, fmt.Sprintf("%d 条连接", t.Conns))
	}
	return strings.Join(parts, " · ")
}

// panAccountsDialog lists the cloud drive accounts, to sign in and out.
func (a *App) panAccountsDialog(c *ui.Context, p palette) {
	if !a.pan.accountsOpen {
		return
	}
	accounts := a.deps.Pan.Accounts()
	ui.Modal(c, &a.pan.accountsOpen, func() {
		ui.Column(c).Width(480).Gap(sectionGap).Padding(20).AlignItems(ui.Stretch).Children(func() {
			ui.Text(c, "网盘账号").FontSize(16).Bold()
			for _, acc := range accounts {
				c.Key("account-" + acc.Provider)
				ui.Row(c).Gap(12).AlignItems(ui.Center).Children(func() {
					ui.Column(c).Grow(1).Shrink(1).MinWidth(0).Gap(2).Children(func() {
						ui.Text(c, acc.ProviderName).FontSize(14).Bold()
						ui.Text(c, accountState(acc)).FontSize(12).TextColor(p.muted).Wrap()
						if acc.Note != "" && !acc.LoggedIn {
							ui.Text(c, acc.Note).FontSize(11).TextColor(p.muted).Wrap()
						}
					})
					switch {
					case acc.LoggedIn:
						if ui.Button(c, "退出登录").Height(30).Clicked() {
							if err := a.deps.Pan.Logout(acc.Provider); err != nil {
								a.pan.notice = "退出登录失败：" + err.Error()
							}
						}
					case acc.CanLogin:
						if ui.PrimaryButton(c, "扫码登录").Height(30).Clicked() {
							a.pan.accountsOpen = false
							a.panLogin(acc.Provider)
						}
					}
				})
			}
			a.tgAccountRow(c, p)
			ui.Text(c, "登录信息用 Windows 自带的加密保存在本机，只有当前用户能读取。").FontSize(12).TextColor(p.muted).Wrap()
			ui.Row(c).Justify(ui.End).Children(func() {
				if ui.Button(c, "关闭").Height(controlHeight).Padding(0, 16).Clicked() {
					a.pan.accountsOpen = false
				}
			})
		})
	})
}

func accountState(acc pancore.AccountView) string {
	if !acc.LoggedIn {
		if acc.CanLogin {
			return "未登录"
		}
		return "不需要登录"
	}
	s := "已登录"
	if acc.Nickname != "" {
		s += "：" + acc.Nickname
	}
	if acc.VIP != "" {
		s += "（" + acc.VIP + "）"
	}
	return s
}

// panLogin starts signing in to a provider with a QR code.
func (a *App) panLogin(provider string) {
	q := &panQR{provider: provider}
	a.pan.qr = q
	a.deps.Pan.StartQR(provider, func(v pancore.QRView, err error) {
		if a.pan.qr != q {
			return
		}
		if err != nil {
			q.err = err.Error()
			return
		}
		q.view, q.bmp, q.state, q.err = v, decodeDataImage(v.Image), "waiting", ""
		a.panPoll(q)
	})
}

func (a *App) panPoll(q *panQR) {
	a.deps.Pan.PollQR(q.provider, q.view.ID, func(r pancore.QRPoll, err error) {
		if a.pan.qr != q {
			return
		}
		if err != nil {
			q.err = err.Error()
			return
		}
		q.state = r.State
		switch r.State {
		case "confirmed":
			a.pan.qr = nil
			a.pan.notice = share.ProviderName(q.provider) + "已登录。"
			// An open share of that drive may be downloadable now.
			if s := a.pan.share; s != nil && s.res.Provider == q.provider && s.res.DownloadNote != "" {
				a.pan.share = nil
				a.deps.Pan.CloseShare(s.res.SessionID)
				a.panOpen(s.link, "")
			}
		case "expired", "rejected":
		default:
			a.panPoll(q)
		}
	})
}

func (a *App) panQRDialog(c *ui.Context, p palette) {
	q := a.pan.qr
	if q == nil {
		return
	}
	open := true
	name := share.ProviderName(q.provider)
	ui.Modal(c, &open, func() {
		ui.Column(c).Width(360).Gap(12).Padding(20).AlignItems(ui.Center).Children(func() {
			ui.Text(c, "用"+name+" App 扫码登录").FontSize(16).Bold()
			switch {
			case q.bmp != nil:
				ui.Image(c, q.bmp).Size(220, 220).Fit(ui.Contain).Background(ui.Hex("#ffffff")).Radius(8)
			case q.err == "":
				ui.Column(c).Size(220, 220).Center().Children(func() {
					ui.Spinner(c).Size(24, 24).Label("正在生成二维码")
				})
			}
			if q.view.Hint != "" {
				ui.Text(c, q.view.Hint).FontSize(12).TextColor(p.muted).Wrap()
			}
			state := map[string]string{
				"waiting": "等待扫码…", "scanned": "已扫码，请在手机上确认登录",
				"expired": "二维码已过期", "rejected": "已在手机上取消登录",
			}[q.state]
			if q.err != "" {
				ui.Text(c, q.err).FontSize(12).TextColor(c.Theme().Danger).Wrap()
			} else if state != "" {
				ui.Text(c, state).FontSize(13)
			}
			ui.Row(c).Gap(8).Children(func() {
				if (q.err != "" || q.state == "expired" || q.state == "rejected") && ui.Button(c, "重新生成").Height(controlHeight).Padding(0, 16).Clicked() {
					a.panLogin(q.provider)
				}
				if ui.Button(c, "关闭").Height(controlHeight).Padding(0, 16).Clicked() {
					a.pan.qr = nil
				}
			})
		})
	})
	if !open {
		a.pan.qr = nil
	}
}

// panCaptchaDialog asks for the captcha a cloud drive wants, one at a
// time.
func (a *App) panCaptchaDialog(c *ui.Context, p palette) {
	caps := a.deps.Pan.Captchas()
	if len(caps) == 0 {
		a.pan.captchaID, a.pan.captchaBmp = "", nil
		return
	}
	cv := caps[0]
	if cv.ID != a.pan.captchaID {
		a.pan.captchaID, a.pan.captcha, a.pan.captchaBmp = cv.ID, "", decodeDataImage(cv.Image)
	}
	open := true
	ui.Modal(c, &open, func() {
		ui.Column(c).Width(380).Gap(12).Padding(20).AlignItems(ui.Stretch).Children(func() {
			ui.Text(c, share.ProviderName(cv.Provider)+"需要输入验证码").FontSize(16).Bold()
			if cv.Prompt != "" {
				ui.Text(c, cv.Prompt).FontSize(12).TextColor(p.muted).Wrap()
			}
			switch {
			case a.pan.captchaBmp != nil:
				ui.Image(c, a.pan.captchaBmp).Height(80).Fit(ui.Contain)
			case strings.HasPrefix(cv.Image, "http"):
				netimage.Image(c, cv.Image, netimage.Options{MaxSide: 400}).Height(80)
			}
			submit := func() {
				if code := strings.TrimSpace(a.pan.captcha); code != "" {
					if err := a.deps.Pan.SubmitCaptcha(cv.ID, code); err != nil {
						a.pan.notice = "验证码提交失败：" + err.Error()
					}
				}
			}
			if ui.TextInput(c, &a.pan.captcha).Placeholder("验证码").Label("验证码").Height(controlHeight).Submitted() {
				submit()
			}
			ui.Row(c).Gap(8).Justify(ui.End).Children(func() {
				if ui.Button(c, "取消").Height(controlHeight).Padding(0, 16).Clicked() {
					_ = a.deps.Pan.CancelCaptcha(cv.ID)
				}
				if ui.PrimaryButton(c, "确定").Height(controlHeight).Padding(0, 16).Clicked() {
					submit()
				}
			})
		})
	})
	if !open {
		_ = a.deps.Pan.CancelCaptcha(cv.ID)
	}
}

// decodeDataImage decodes a "data:image/…;base64," image, or returns nil.
func decodeDataImage(src string) *ui.Bitmap {
	_, data, ok := strings.Cut(src, ";base64,")
	if !ok || !strings.HasPrefix(src, "data:") {
		return nil
	}
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return nil
	}
	bmp, err := ui.DecodeBitmap(raw)
	if err != nil {
		return nil
	}
	return bmp
}
