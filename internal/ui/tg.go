package ui

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	pancore "github.com/pandyzhou/youtube-dl-gui/internal/pan/core"
	"github.com/pandyzhou/youtube-dl-gui/internal/pan/provider/telegram"
)

// TelegramSource is Telegram as the 网盘与磁力 page drives it (core.Pan):
// signing in, opening channels and groups, and downloading their files
// into the same task list. Methods taking done call it on the main thread.
type TelegramSource interface {
	TelegramLinks(text string) []telegram.Link
	TelegramStatus() telegram.Status
	TelegramSetAPI(id int, hash string, done func(error))
	TelegramLoginQR(done func(telegram.LoginState, error))
	TelegramPollLogin(done func(telegram.LoginState, error))
	TelegramSendCode(phone string, done func(telegram.LoginState, error))
	TelegramSignIn(code string, done func(telegram.LoginState, error))
	TelegramPassword(password string, done func(telegram.LoginState, error))
	TelegramCancelLogin()
	TelegramLogout(done func(error))
	TelegramDialogs(done func([]telegram.Dialog, error))
	TelegramOpen(link telegram.Link, done func(*telegram.OpenResult, error))
	TelegramScan(sid, kind string, limit int, done func(*telegram.ScanResult, error))
	TelegramDownload(sid string, ids []string, done func(pancore.AddResult, error))
	TelegramClose(sid string)
}

// tgState is the Telegram part of the page.
type tgState struct {
	pending []telegram.Link // links to open, once signed in
	ch      *tgChannel

	// The sign-in dialog.
	loginOpen bool
	mode      int // 0: QR code, 1: phone number
	apiID     string
	apiHash   string
	phone     string
	code      string
	password  string
	login     telegram.LoginState
	qrSeq     int
	qrBmp     *ui.Bitmap
	err       string
	waiting   bool // a request is out
	polling   bool

	// The channels the account joined.
	dialogsOpen    bool
	dialogs        []telegram.Dialog
	dialogsLoading bool
	dialogsErr     string
}

// tgChannel is an open channel or group: its files by kind.
type tgChannel struct {
	res     *telegram.OpenResult
	kinds   []string // "post" (the linked message) first, then the kinds with files
	kind    int
	items   map[string][]*telegram.Item
	scans   map[string]*telegram.ScanResult
	loading bool
	err     string
	checked map[string]*telegram.Item
	thumbs  map[string]*ui.Bitmap // decoded once
	list    ui.ListState
}

const tgPost = "post"

var tgKindNames = map[string]string{
	tgPost: "这条消息", telegram.KindVideo: "视频", telegram.KindAudio: "音频", telegram.KindVoice: "语音",
	telegram.KindRound: "圆形视频", telegram.KindFile: "文件",
}

// openTelegramLinks opens Telegram links, after signing in when needed.
func (a *App) openTelegramLinks(links []telegram.Link) {
	a.tg.pending = append(a.tg.pending, links...)
	a.tgOpenNext()
}

func (a *App) tgOpenNext() {
	if a.deps.Pan == nil || a.tg.ch != nil || a.pan.share != nil || a.pan.busy != "" || len(a.tg.pending) == 0 {
		return
	}
	if !a.deps.Pan.TelegramStatus().LoggedIn {
		a.tgShowLogin()
		return
	}
	link := a.tg.pending[0]
	a.tg.pending = a.tg.pending[1:]
	a.tgOpen(link)
}

func (a *App) tgOpen(link telegram.Link) {
	a.pan.busy = "正在打开 Telegram 频道…"
	a.deps.Pan.TelegramOpen(link, func(res *telegram.OpenResult, err error) {
		a.pan.busy = ""
		if err != nil {
			a.pan.notice = "Telegram：" + err.Error()
			a.tgOpenNext()
			return
		}
		ch := &tgChannel{res: res, items: map[string][]*telegram.Item{}, scans: map[string]*telegram.ScanResult{},
			checked: map[string]*telegram.Item{}, thumbs: map[string]*ui.Bitmap{}}
		if res.Post > 0 {
			ch.kinds = append(ch.kinds, tgPost)
			ch.items[tgPost] = res.PostItems
			for _, it := range res.PostItems {
				ch.checked[it.ID] = it
			}
		}
		for _, k := range telegram.Kinds {
			if res.Counts[k] > 0 {
				ch.kinds = append(ch.kinds, k)
			}
		}
		a.tg.ch = ch
		if len(ch.kinds) > 0 && ch.kinds[0] != tgPost {
			a.tgScan(ch, 100)
		}
	})
}

// tgScan reads more files of the chosen kind (limit 0: all of them).
func (a *App) tgScan(ch *tgChannel, limit int) {
	if len(ch.kinds) == 0 || ch.loading {
		return
	}
	kind := ch.kinds[ch.kind]
	if kind == tgPost {
		return
	}
	ch.loading, ch.err = true, ""
	a.deps.Pan.TelegramScan(ch.res.SessionID, kind, limit, func(r *telegram.ScanResult, err error) {
		ch.loading = false
		if err != nil {
			ch.err = "读取失败：" + err.Error()
			return
		}
		ch.items[kind] = append(ch.items[kind], r.Items...)
		ch.scans[kind] = r
	})
}

func (a *App) closeTelegram() {
	if ch := a.tg.ch; ch != nil {
		a.deps.Pan.TelegramClose(ch.res.SessionID)
	}
	a.tg.ch = nil
	a.tgOpenNext()
	a.panOpenNext()
}

// tgChannelView lists the files of the open channel, by kind.
func (a *App) tgChannelView(c *ui.Context, p palette) {
	ch := a.tg.ch
	t := c.Theme()
	a.card(c, p, func() {
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			title := "Telegram：" + ch.res.Title
			if ch.res.Members > 0 {
				title += fmt.Sprintf("（%d 人）", ch.res.Members)
			}
			ui.Text(c, title).FontSize(14).Bold().SingleLine().Shrink(1).MinWidth(0)
			ui.Spacer(c)
			if ui.Button(c, "关闭").Height(30).Clicked() {
				a.closeTelegram()
			}
		})
		if len(ch.kinds) == 0 {
			ui.Text(c, "这里没有可以下载的视频、音频或文件。").FontSize(12).TextColor(p.muted)
			return
		}
		labels := make([]string, len(ch.kinds))
		for i, k := range ch.kinds {
			n := len(ch.items[k])
			if k != tgPost {
				n = ch.res.Counts[k]
			}
			labels[i] = fmt.Sprintf("%s %d", tgKindNames[k], n)
		}
		before := ch.kind
		ui.Segmented(c, &ch.kind, labels...)
		if ch.kind != before && ch.items[ch.kinds[ch.kind]] == nil {
			a.tgScan(ch, 100)
		}
		kind := ch.kinds[ch.kind]
		items := ch.items[kind]
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			if ui.Button(c, "全选已读取的").Height(30).Disabled(len(items) == 0).Clicked() {
				for _, it := range items {
					ch.checked[it.ID] = it
				}
			}
			if ui.Button(c, "全不选").Height(30).Disabled(len(ch.checked) == 0).Clicked() {
				ch.checked = map[string]*telegram.Item{}
			}
			if r := ch.scans[kind]; kind != tgPost && (r == nil || !r.Done) {
				if ui.Button(c, "读取更多").Height(30).Disabled(ch.loading).Clicked() {
					a.tgScan(ch, 100)
				}
				if ui.Button(c, "读取全部").Height(30).Disabled(ch.loading).Clicked() {
					a.tgScan(ch, 0)
				}
			}
			ui.Text(c, fmt.Sprintf("已选 %d 个", len(ch.checked))).FontSize(12).TextColor(p.muted)
			ui.Spacer(c)
			if ui.PrimaryButton(c, "下载选中").Height(30).Padding(0, 14).
				Disabled(len(ch.checked) == 0 || a.pan.busy != "").Clicked() {
				a.tgDownloadChosen(ch)
			}
		})
		if ch.res.Noforwards {
			ui.Text(c, "这个频道禁止转发和保存，Telegram 网页版不让下载，这里可以照常下载。").FontSize(12).TextColor(p.muted).Wrap()
		}
		if ch.loading {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				ui.Spinner(c).Size(14, 14).Label("正在读取")
				ui.Text(c, "正在读取消息…").FontSize(12).TextColor(p.muted)
			})
		}
		if ch.err != "" {
			ui.Text(c, ch.err).FontSize(12).TextColor(t.Danger).Wrap()
		}
	})
	if len(ch.kinds) == 0 {
		return
	}
	items := ch.items[ch.kinds[ch.kind]]
	ch.list.Key = func(row int) any {
		if row < len(items) {
			return items[row].ID
		}
		return row
	}
	ui.List(c, &ch.list, len(items), func(i int) {
		a.tgItemRow(c, p, ch, items[i])
	}).Grow(1).Gap(4)
}

func (a *App) tgItemRow(c *ui.Context, p palette, ch *tgChannel, it *telegram.Item) {
	ui.Row(c).Gap(10).AlignItems(ui.Center).Padding(6, 10).Radius(6).Background(p.surface).Children(func() {
		_, was := ch.checked[it.ID]
		on := was
		ui.Checkbox(c, &on, "")
		if on != was {
			if on {
				ch.checked[it.ID] = it
			} else {
				delete(ch.checked, it.ID)
			}
		}
		bmp, seen := ch.thumbs[it.ID]
		if !seen {
			bmp = decodeDataImage(it.Thumb)
			ch.thumbs[it.ID] = bmp
		}
		if bmp != nil {
			ui.Image(c, bmp).Size(48, 32).Fit(ui.Cover).Radius(4)
		}
		ui.Column(c).Grow(1).Shrink(1).MinWidth(0).Gap(2).Children(func() {
			title := it.Title
			if title == "" {
				title = it.Name
			}
			ui.Text(c, title).FontSize(13).SingleLine()
			ui.Text(c, tgItemMeta(it)).FontSize(11).TextColor(p.muted).SingleLine()
		})
	})
}

// tgItemMeta is "820.0 MB · 12:34 · 2026-12-01".
func tgItemMeta(it *telegram.Item) string {
	var parts []string
	if it.Size > 0 {
		parts = append(parts, formatBytes(it.Size))
	}
	if it.Duration > 0 {
		parts = append(parts, formatDuration(float64(it.Duration)))
	}
	if it.Date > 0 {
		parts = append(parts, time.Unix(it.Date, 0).Format("2006-01-02"))
	}
	if it.Name != "" && it.Title != "" && it.Title != it.Name {
		parts = append(parts, it.Name)
	}
	return strings.Join(parts, " · ")
}

func (a *App) tgDownloadChosen(ch *tgChannel) {
	ids := make([]string, 0, len(ch.checked))
	for id := range ch.checked {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		x, _ := strconv.Atoi(ids[i])
		y, _ := strconv.Atoi(ids[j])
		return x < y
	})
	a.pan.busy = "正在加入下载…"
	a.deps.Pan.TelegramDownload(ch.res.SessionID, ids, func(res pancore.AddResult, err error) {
		a.pan.busy = ""
		if err != nil {
			a.pan.notice = "加入下载失败：" + err.Error()
			return
		}
		a.pan.notice = fmt.Sprintf("已加入 %d 个下载任务。", len(res.Added))
		if len(res.Errors) > 0 {
			a.pan.notice += fmt.Sprintf("另有 %d 个没加进来：%s", len(res.Errors), res.Errors[0])
		}
		if a.tg.ch == ch {
			a.closeTelegram()
		}
	})
}

// ---------------------------------------------------------------- sign-in

func (a *App) tgShowLogin() {
	a.tg.loginOpen, a.tg.err, a.tg.login = true, "", telegram.LoginState{}
	a.tg.code, a.tg.password, a.tg.qrBmp, a.tg.qrSeq = "", "", nil, 0
}

// tgLoginResult takes the state a sign-in step answered with.
func (a *App) tgLoginResult(st telegram.LoginState, err error) {
	a.tg.waiting = false
	if err != nil {
		a.tg.err = err.Error()
		return
	}
	a.tg.err = ""
	a.tg.login = st
	if st.QRImage != "" && st.QRSeq != a.tg.qrSeq {
		a.tg.qrSeq, a.tg.qrBmp = st.QRSeq, decodeDataImage(st.QRImage)
	}
	switch st.Stage {
	case "done":
		a.tg.loginOpen = false
		name := ""
		if st.User != nil {
			name = st.User.Name
		}
		a.pan.notice = "Telegram 已登录 " + name
		a.tgOpenNext()
	case "error":
		a.tg.err = st.Error
	case "qr":
		a.tgPoll()
	}
}

// tgPoll follows a QR sign-in until the phone app scans the code.
func (a *App) tgPoll() {
	if a.tg.polling || !a.tg.loginOpen {
		return
	}
	a.tg.polling = true
	a.deps.Pan.TelegramPollLogin(func(st telegram.LoginState, err error) {
		a.tg.polling = false
		if !a.tg.loginOpen || err != nil {
			return
		}
		a.tgLoginResult(st, nil)
	})
}

func (a *App) tgLoginDialog(c *ui.Context, p palette) {
	if !a.tg.loginOpen {
		return
	}
	status := a.deps.Pan.TelegramStatus()
	open := true
	ui.Modal(c, &open, func() {
		ui.Column(c).Width(440).Gap(12).Padding(20).AlignItems(ui.Stretch).Children(func() {
			ui.Text(c, "登录 Telegram").FontSize(16).Bold()
			switch {
			case !status.HasAPI:
				a.tgAPIForm(c, p)
			case a.tg.login.Stage == "qr":
				ui.Column(c).AlignItems(ui.Center).Gap(8).Children(func() {
					if a.tg.qrBmp != nil {
						ui.Image(c, a.tg.qrBmp).Size(220, 220).Fit(ui.Contain).Background(ui.Hex("#ffffff")).Radius(8)
					}
					ui.Text(c, "在手机 Telegram 里：设置 → 设备 → 连接桌面设备，扫这个二维码。").FontSize(12).TextColor(p.muted).Wrap()
				})
			case a.tg.login.Stage == "code":
				via := map[string]string{"app": "Telegram App", "sms": "短信", "call": "电话", "email": "邮箱"}[a.tg.login.CodeVia]
				if via == "" {
					via = "Telegram"
				}
				ui.Text(c, "验证码已发到你的"+via+"。").FontSize(13)
				a.tgField(c, &a.tg.code, "验证码", func() {
					a.tg.waiting = true
					a.deps.Pan.TelegramSignIn(strings.TrimSpace(a.tg.code), a.tgLoginResult)
				})
			case a.tg.login.Stage == "password":
				hint := "这个账号开了两步验证，请输入密码。"
				if a.tg.login.Hint != "" {
					hint += "提示：" + a.tg.login.Hint
				}
				ui.Text(c, hint).FontSize(13).Wrap()
				a.tgField(c, &a.tg.password, "两步验证密码", func() {
					a.tg.waiting = true
					a.deps.Pan.TelegramPassword(a.tg.password, a.tgLoginResult)
				})
			default:
				ui.Segmented(c, &a.tg.mode, "扫码登录", "手机号登录")
				if a.tg.mode == 0 {
					ui.Text(c, "用手机上已经登录的 Telegram 扫码，最快。").FontSize(12).TextColor(p.muted)
					ui.Row(c).Children(func() {
						if ui.PrimaryButton(c, "显示二维码").Height(controlHeight).Padding(0, 16).Disabled(a.tg.waiting).Clicked() {
							a.tg.waiting, a.tg.err = true, ""
							a.deps.Pan.TelegramLoginQR(a.tgLoginResult)
						}
					})
				} else {
					ui.Text(c, "带国家区号，例如 +86 13800138000。验证码会发到你的 Telegram App。").FontSize(12).TextColor(p.muted).Wrap()
					a.tgField(c, &a.tg.phone, "手机号", func() {
						a.tg.waiting, a.tg.err = true, ""
						a.deps.Pan.TelegramSendCode(strings.TrimSpace(a.tg.phone), a.tgLoginResult)
					})
				}
			}
			if a.tg.waiting {
				ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Spinner(c).Size(14, 14).Label("正在连接 Telegram")
					ui.Text(c, "正在连接 Telegram…").FontSize(12).TextColor(p.muted)
				})
			}
			if a.tg.err != "" {
				ui.Text(c, a.tg.err).FontSize(12).TextColor(c.Theme().Danger).Wrap()
			}
			ui.Text(c, "Telegram 在国内要通过代理连接：用的是设置里的代理，没设时用系统代理。").FontSize(11).TextColor(p.muted).Wrap()
			ui.Row(c).Gap(8).Justify(ui.End).Children(func() {
				if status.HasAPI && ui.Button(c, "API 凭据").Height(controlHeight).Padding(0, 16).Clicked() {
					a.tg.login.Stage = "api"
				}
				if ui.Button(c, "关闭").Height(controlHeight).Padding(0, 16).Clicked() {
					open = false
				}
			})
			if a.tg.login.Stage == "api" && status.HasAPI {
				a.tgAPIForm(c, p)
			}
		})
	})
	if !open {
		a.tg.loginOpen = false
		a.deps.Pan.TelegramCancelLogin()
		a.tg.pending = nil
	}
}

// tgField is an input with a confirm button.
func (a *App) tgField(c *ui.Context, value *string, label string, submit func()) {
	ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
		in := ui.TextInput(c, value).Placeholder(label).Label(label).Height(controlHeight).Grow(1)
		ok := ui.PrimaryButton(c, "确定").Height(controlHeight).Padding(0, 16).Disabled(a.tg.waiting || strings.TrimSpace(*value) == "")
		if (in.Submitted() || ok.Clicked()) && !a.tg.waiting && strings.TrimSpace(*value) != "" {
			submit()
		}
	})
}

// tgAPIForm sets the api_id and api_hash every Telegram client needs.
func (a *App) tgAPIForm(c *ui.Context, p palette) {
	ui.Text(c, "Telegram 要求每个客户端软件有自己的 api_id 和 api_hash：登录 my.telegram.org，打开 API development tools，"+
		"随便填一个应用名就能拿到，然后填在这里。").FontSize(12).TextColor(p.muted).Wrap()
	ui.TextInput(c, &a.tg.apiID).Placeholder("api_id（数字）").Label("api_id").Height(controlHeight)
	ui.TextInput(c, &a.tg.apiHash).Placeholder("api_hash（32 位）").Label("api_hash").Height(controlHeight)
	ui.Row(c).Justify(ui.End).Children(func() {
		if ui.PrimaryButton(c, "保存").Height(controlHeight).Padding(0, 16).Disabled(a.tg.waiting).Clicked() {
			id, err := strconv.Atoi(strings.TrimSpace(a.tg.apiID))
			if err != nil || id <= 0 {
				a.tg.err = "api_id 应该是一串数字。"
				return
			}
			a.tg.waiting = true
			a.deps.Pan.TelegramSetAPI(id, a.tg.apiHash, func(err error) {
				a.tg.waiting = false
				if err != nil {
					a.tg.err = err.Error()
					return
				}
				a.tg.err, a.tg.login = "", telegram.LoginState{}
			})
		}
	})
}

// ---------------------------------------------------------------- my channels

func (a *App) tgShowDialogs() {
	if !a.deps.Pan.TelegramStatus().LoggedIn {
		a.tgShowLogin()
		return
	}
	a.tg.dialogsOpen, a.tg.dialogsLoading, a.tg.dialogsErr = true, true, ""
	a.deps.Pan.TelegramDialogs(func(d []telegram.Dialog, err error) {
		a.tg.dialogsLoading = false
		if err != nil {
			a.tg.dialogsErr = err.Error()
			return
		}
		a.tg.dialogs = d
	})
}

func (a *App) tgDialogsDialog(c *ui.Context, p palette) {
	if !a.tg.dialogsOpen {
		return
	}
	ui.Modal(c, &a.tg.dialogsOpen, func() {
		ui.Column(c).Width(480).Height(520).Gap(12).Padding(20).AlignItems(ui.Stretch).Children(func() {
			ui.Text(c, "我加入的 Telegram 频道和群组").FontSize(16).Bold()
			if a.tg.dialogsLoading {
				ui.Spinner(c).Size(20, 20).Label("正在读取")
			}
			if a.tg.dialogsErr != "" {
				ui.Text(c, a.tg.dialogsErr).FontSize(12).TextColor(c.Theme().Danger).Wrap()
			}
			ui.Scroll(c).Grow(1).Children(func() {
				ui.Column(c).Gap(4).AlignItems(ui.Stretch).Children(func() {
					for _, d := range a.tg.dialogs {
						c.Key("dialog-" + d.URL)
						b := ui.ButtonBase(c).Justify(ui.Start).Padding(8, 10).Radius(6).Label("打开 " + d.Title).Children(func() {
							ui.Column(c).Gap(2).Children(func() {
								ui.Text(c, d.Title).FontSize(13).Bold().SingleLine()
								meta := map[string]string{"channel": "频道", "group": "群组", "chat": "群组"}[d.Kind]
								if d.Members > 0 {
									meta += fmt.Sprintf(" · %d 人", d.Members)
								}
								ui.Text(c, meta).FontSize(11).TextColor(p.muted)
							})
						})
						if b.Hovered() {
							b.Background(c.Theme().SurfaceHover)
						}
						if b.Clicked() {
							if l, ok := telegram.ParseLink(d.URL); ok {
								a.tg.dialogsOpen = false
								a.openTelegramLinks([]telegram.Link{l})
							}
						}
					}
				})
			})
		})
	})
}

// tgAccountRow is Telegram's row in the accounts dialog.
func (a *App) tgAccountRow(c *ui.Context, p palette) {
	st := a.deps.Pan.TelegramStatus()
	c.Key("account-telegram")
	ui.Row(c).Gap(12).AlignItems(ui.Center).Children(func() {
		ui.Column(c).Grow(1).Shrink(1).MinWidth(0).Gap(2).Children(func() {
			ui.Text(c, "Telegram").FontSize(14).Bold()
			state := "未登录：下载频道和群组里的视频、音频和文件要先登录"
			if st.LoggedIn && st.User != nil {
				state = "已登录：" + st.User.Name
				if st.User.Phone != "" {
					state += "（" + st.User.Phone + "）"
				}
			}
			ui.Text(c, state).FontSize(12).TextColor(p.muted).Wrap()
		})
		if st.LoggedIn {
			if ui.Button(c, "退出登录").Height(30).Clicked() {
				a.deps.Pan.TelegramLogout(func(err error) {
					if err != nil {
						a.pan.notice = "Telegram 退出登录失败：" + err.Error()
					}
				})
			}
		} else if ui.PrimaryButton(c, "登录").Height(30).Clicked() {
			a.pan.accountsOpen = false
			a.tgShowLogin()
		}
	})
}
