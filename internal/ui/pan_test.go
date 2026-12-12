package ui

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	pancore "github.com/pandyzhou/youtube-dl-gui/internal/pan/core"
	"github.com/pandyzhou/youtube-dl-gui/internal/pan/provider/telegram"
	"github.com/pandyzhou/youtube-dl-gui/internal/pan/queue"
	"github.com/pandyzhou/youtube-dl-gui/internal/pan/share"
)

// fakePan answers at once from canned data and records what was asked.
type fakePan struct {
	open     pancore.OpenResult
	needPwd  bool
	dirs     map[string][]share.Entry
	tasks    []queue.TaskView
	accounts []pancore.AccountView
	captchas []pancore.CaptchaView

	opened  []string // link URLs, with the code typed
	added   []share.Entry
	calls   []string
	polls   int
	qrShown bool

	tg           telegram.Status
	tgItems      map[string][]*telegram.Item
	tgDownloaded []string
}

func (f *fakePan) TelegramLinks(text string) []telegram.Link { return telegram.FindLinks(text) }

func (f *fakePan) TelegramStatus() telegram.Status { return f.tg }

func (f *fakePan) TelegramSetAPI(id int, hash string, done func(error)) {
	f.tg.HasAPI = true
	done(nil)
}

func (f *fakePan) TelegramLoginQR(done func(telegram.LoginState, error)) {
	done(telegram.LoginState{Stage: "qr", QRImage: testPNG(), QRSeq: 1}, nil)
}

func (f *fakePan) TelegramPollLogin(done func(telegram.LoginState, error)) {}

func (f *fakePan) TelegramSendCode(phone string, done func(telegram.LoginState, error)) {
	done(telegram.LoginState{Stage: "code", CodeVia: "app"}, nil)
}

func (f *fakePan) TelegramSignIn(code string, done func(telegram.LoginState, error)) {
	f.tg.LoggedIn, f.tg.User = true, &telegram.User{Name: "小周"}
	done(telegram.LoginState{Stage: "done", User: f.tg.User}, nil)
}

func (f *fakePan) TelegramPassword(password string, done func(telegram.LoginState, error)) {
	done(telegram.LoginState{Stage: "done"}, nil)
}

func (f *fakePan) TelegramCancelLogin() {}

func (f *fakePan) TelegramLogout(done func(error)) {
	f.tg.LoggedIn = false
	done(nil)
}

func (f *fakePan) TelegramDialogs(done func([]telegram.Dialog, error)) {
	done([]telegram.Dialog{{Title: "电影频道", Kind: "channel", URL: "https://t.me/movies", Members: 12000}}, nil)
}

func (f *fakePan) TelegramOpen(link telegram.Link, done func(*telegram.OpenResult, error)) {
	done(&telegram.OpenResult{SessionID: "tg1", Title: "电影频道", Members: 12000,
		Counts: map[string]int{telegram.KindVideo: 2, telegram.KindFile: 1}}, nil)
}

func (f *fakePan) TelegramScan(sid, kind string, limit int, done func(*telegram.ScanResult, error)) {
	done(&telegram.ScanResult{Kind: kind, Items: f.tgItems[kind], Loaded: len(f.tgItems[kind]), Done: true}, nil)
}

func (f *fakePan) TelegramDownload(sid string, ids []string, done func(pancore.AddResult, error)) {
	f.tgDownloaded = ids
	done(pancore.AddResult{Added: make([]queue.TaskView, len(ids))}, nil)
}

func (f *fakePan) TelegramClose(sid string) {}

func (f *fakePan) Detect(text string) share.DetectResult { return share.Detect(text) }

func (f *fakePan) Open(link share.Link, pwd string, done func(pancore.OpenResult, error)) {
	f.opened = append(f.opened, link.URL+"|"+pwd)
	if f.needPwd && pwd == "" {
		done(pancore.OpenResult{NeedPassword: true, PasswordLabel: "提取码"}, nil)
		return
	}
	res := f.open
	res.Provider, res.ProviderName = link.Provider, share.ProviderName(link.Provider)
	done(res, nil)
}

func (f *fakePan) List(sid, dirID string, done func([]share.Entry, error)) { done(f.dirs[dirID], nil) }

func (f *fakePan) Add(sid string, entries []share.Entry, done func(pancore.AddResult, error)) {
	f.added = append(f.added, entries...)
	done(pancore.AddResult{Added: make([]queue.TaskView, len(entries))}, nil)
}

func (f *fakePan) CloseShare(sid string) { f.calls = append(f.calls, "close "+sid) }

func (f *fakePan) Accounts() []pancore.AccountView { return f.accounts }

func (f *fakePan) Tasks() []queue.TaskView { return f.tasks }

func (f *fakePan) Pause(id string) { f.calls = append(f.calls, "pause "+id) }

func (f *fakePan) Resume(id string) { f.calls = append(f.calls, "resume "+id) }

func (f *fakePan) PauseAll() { f.calls = append(f.calls, "pause all") }

func (f *fakePan) ResumeAll() { f.calls = append(f.calls, "resume all") }

func (f *fakePan) ClearCompleted() { f.calls = append(f.calls, "clear") }

func (f *fakePan) RetryFailed() int {
	f.calls = append(f.calls, "retry failed")
	return 1
}

func (f *fakePan) Captchas() []pancore.CaptchaView { return f.captchas }

func (f *fakePan) CancelCaptcha(id string) error {
	f.captchas = nil
	return nil
}

func (f *fakePan) Logout(provider string) error {
	f.calls = append(f.calls, "logout "+provider)
	return nil
}

func (f *fakePan) SubmitCaptcha(id, code string) error {
	f.calls = append(f.calls, "captcha "+code)
	f.captchas = nil
	return nil
}

func (f *fakePan) Remove(id string, deleteFile bool) { f.calls = append(f.calls, "remove "+id) }

func (f *fakePan) StartQR(provider string, done func(pancore.QRView, error)) {
	f.qrShown = true
	done(pancore.QRView{ID: "q", Image: testPNG(), Hint: "首页右上角扫一扫"}, nil)
}

func (f *fakePan) PollQR(provider, id string, done func(pancore.QRPoll, error)) {
	f.polls++
	if f.polls == 1 {
		done(pancore.QRPoll{State: "scanned"}, nil)
	}
}

// testPNG is a small image as a data URL.
func testPNG() string {
	var b bytes.Buffer
	png.Encode(&b, image.NewGray(image.Rect(0, 0, 8, 8)))
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(b.Bytes())
}

func samplePan() *fakePan {
	return &fakePan{
		open: pancore.OpenResult{SessionID: "s1", Title: "学习资料", Entries: []share.Entry{
			{ID: "d1", Name: "第一章", IsDir: true, Size: -1, Path: "第一章"},
			{ID: "f1", Name: "说明.pdf", Size: 3 << 20, Path: "说明.pdf"},
		}},
		dirs: map[string][]share.Entry{"d1": {
			{ID: "f2", Name: "1-1 入门.mp4", Size: 820 << 20, Path: "第一章/1-1 入门.mp4"},
			{ID: "f3", Name: "1-2 进阶.mp4", Size: 1210 << 20, Path: "第一章/1-2 进阶.mp4"},
		}},
		tasks: []queue.TaskView{
			{ID: "t1", Provider: share.Quark, Name: "1-1 入门.mp4", Size: 820 << 20, Downloaded: 369 << 20, Status: queue.StatusRunning, Speed: 3 << 20, ETA: 150, Conns: 8},
			{ID: "t2", Provider: share.Baidu, Name: "说明.pdf", Size: 3 << 20, Status: queue.StatusFailed, Error: "需要登录百度网盘"},
			{ID: "t3", Provider: share.Torrent, Name: "Ubuntu 26.04", Files: 3, Size: 6 << 30, Status: queue.StatusCompleted, Verified: "SHA-1", FilePath: "/d/Ubuntu"},
			{ID: "t4", Provider: share.Mega, Name: "photos.zip", Size: 1 << 30, Downloaded: 200 << 20, Status: queue.StatusPaused},
		},
		tg: telegram.Status{HasAPI: true},
		tgItems: map[string][]*telegram.Item{telegram.KindVideo: {
			{ID: "12", MsgID: 12, Kind: telegram.KindVideo, Title: "第 1 集", Name: "ep01.mp4", Size: 1400 << 20, Duration: 2700, Date: 1765000000},
			{ID: "15", MsgID: 15, Kind: telegram.KindVideo, Title: "第 2 集", Name: "ep02.mp4", Size: 1350 << 20, Duration: 2640, Date: 1765100000},
		}},
		accounts: []pancore.AccountView{
			{Provider: share.Baidu, ProviderName: "百度网盘", CanLogin: true, LoggedIn: true, Nickname: "小周", VIP: "超级会员"},
			{Provider: share.Quark, ProviderName: "夸克网盘", CanLogin: true, Note: "下载时会临时转存到你的网盘"},
			{Provider: share.Mega, ProviderName: "Mega"},
		},
	}
}

func TestQueueHandsCloudLinksToThePanPage(t *testing.T) {
	q := &fakeQueue{}
	pan := samplePan()
	a := New(Deps{Queue: q, Pan: pan})
	tt := ui.NewTester(a.View, 1000, 760)
	if err := tt.Click("链接"); err != nil {
		t.Fatal(err)
	}
	tt.Type("https://pan.quark.cn/s/1a2b3c4d5e6f 和 https://v/1")
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if len(q.added) != 1 || q.added[0] != "https://v/1" {
		t.Fatalf("yt-dlp got %q", q.added)
	}
	if a.router.Path() != "/pan" || len(pan.opened) != 1 || !strings.Contains(pan.opened[0], "pan.quark.cn") {
		t.Fatalf("path %q, opened %q", a.router.Path(), pan.opened)
	}
	for _, want := range []string{"夸克网盘：学习资料", "第一章", "说明.pdf", "已选 0 项"} {
		if !tt.HasText(want) {
			t.Errorf("%q missing, texts %q", want, tt.Texts())
		}
	}
}

func TestPanBrowseAndDownload(t *testing.T) {
	pan := samplePan()
	a := New(Deps{Pan: pan})
	a.router.Replace("/pan")
	a.openPanLinks(share.Detect("https://pan.baidu.com/s/1AbCdEfGhIjK?pwd=abcd").Shares)
	tt := ui.NewTester(a.View, 1000, 760)
	if err := tt.Click("打开 第一章"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("1-2 进阶.mp4") || !tt.HasText("1.2 GB") {
		t.Fatalf("folder not shown, texts %q", tt.Texts())
	}
	if err := tt.Click("全选"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("已选 2 项") {
		t.Fatalf("selection, texts %q", tt.Texts())
	}
	if err := tt.Click("下载选中"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if len(pan.added) != 2 || pan.added[0].Path != "第一章/1-1 入门.mp4" {
		t.Fatalf("added %+v", pan.added)
	}
	if a.pan.share != nil || !tt.HasText("已加入 2 个下载任务。") || !tt.HasText("1-1 入门.mp4") {
		t.Fatalf("after adding, texts %q", tt.Texts())
	}
}

func TestPanAsksForTheCode(t *testing.T) {
	pan := samplePan()
	pan.needPwd = true
	a := New(Deps{Pan: pan})
	a.router.Replace("/pan")
	tt := ui.NewTester(a.View, 1000, 760)
	if err := tt.Click("网盘链接"); err != nil {
		t.Fatal(err)
	}
	tt.Type("https://pan.baidu.com/s/1AbCdEfGhIjK")
	if err := tt.Click("解析"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("百度网盘分享需要提取码") {
		t.Fatalf("no code prompt, texts %q", tt.Texts())
	}
	if err := tt.Click("提取码"); err != nil {
		t.Fatal(err)
	}
	tt.Type("x7k2")
	if err := tt.Click("确定"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if len(pan.opened) != 2 || !strings.HasSuffix(pan.opened[1], "|x7k2") || a.pan.share == nil {
		t.Fatalf("opened %q", pan.opened)
	}
}

func TestPanTaskCards(t *testing.T) {
	pan := samplePan()
	a := New(Deps{Pan: pan})
	a.router.Replace("/pan")
	tt := ui.NewTester(a.View, 1000, 900)
	for _, want := range []string{"4 个任务", "45% · 3.0 MB/s", "8 条连接", "出错：需要登录百度网盘", "已完成 · SHA-1 校验通过", "BT 种子", "3 个文件", "20% · 已暂停"} {
		if !tt.HasText(want) && !containsText(tt.Texts(), want) {
			t.Errorf("%q missing", want)
		}
	}
	if err := tt.Click("暂停"); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click("重试"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(pan.calls, ",") != "pause t1,resume t2" {
		t.Errorf("calls %q", pan.calls)
	}
}

func TestPanSignIn(t *testing.T) {
	pan := samplePan()
	a := New(Deps{Pan: pan})
	a.router.Replace("/pan")
	tt := ui.NewTester(a.View, 1000, 760)
	if err := tt.Click("网盘账号"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("已登录：小周（超级会员）") || !tt.HasText("未登录") {
		t.Fatalf("accounts, texts %q", tt.Texts())
	}
	if err := tt.Click("扫码登录"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !pan.qrShown || !tt.HasText("用夸克网盘 App 扫码登录") || !tt.HasText("已扫码，请在手机上确认登录") {
		t.Fatalf("QR dialog, texts %q", tt.Texts())
	}
}

func TestTelegramSignInAndDownload(t *testing.T) {
	pan := samplePan()
	a := New(Deps{Pan: pan})
	a.router.Replace("/pan")
	tt := ui.NewTester(a.View, 1000, 900)
	if err := tt.Click("网盘链接"); err != nil {
		t.Fatal(err)
	}
	tt.Type("https://t.me/movies")
	if err := tt.Click("解析"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !a.tg.loginOpen {
		t.Fatalf("no sign-in, texts %q", tt.Texts())
	}
	if err := tt.Click("手机号登录"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if err := tt.Click("手机号"); err != nil {
		t.Fatal(err)
	}
	tt.Type("+86 13800138000")
	if err := tt.Click("确定"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("验证码已发到你的Telegram App。") {
		t.Fatalf("no code step, texts %q", tt.Texts())
	}
	if err := tt.Click("验证码"); err != nil {
		t.Fatal(err)
	}
	tt.Type("24680")
	if err := tt.Click("确定"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if a.tg.loginOpen || a.tg.ch == nil || !tt.HasText("第 2 集") || !containsText(tt.Texts(), "视频 2") {
		t.Fatalf("channel not open, texts %q", tt.Texts())
	}
	if err := tt.Click("全选已读取的"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if err := tt.Click("下载选中"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if strings.Join(pan.tgDownloaded, ",") != "12,15" || a.tg.ch != nil || !tt.HasText("已加入 2 个下载任务。") {
		t.Fatalf("downloaded %q, texts %q", pan.tgDownloaded, tt.Texts())
	}
}

func containsText(texts []string, want string) bool {
	for _, s := range texts {
		if strings.Contains(s, want) {
			return true
		}
	}
	return false
}

func TestPanScreenshots(t *testing.T) {
	dir := os.Getenv("SCREENSHOT_DIR")
	if dir == "" {
		t.Skip("SCREENSHOT_DIR not set")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dark := range []bool{true, false} {
		scheme := map[bool]string{true: "dark", false: "light"}[dark]
		shots := []struct {
			name  string
			setup func(a *App)
		}{
			{"pan-tasks", func(a *App) {}},
			{"pan-share", func(a *App) {
				a.openPanLinks(share.Detect("https://pan.quark.cn/s/1a2b3c4d5e6f").Shares)
				a.pan.share.checked["f1"] = a.pan.share.entries[1]
			}},
			{"pan-accounts", func(a *App) { a.pan.accountsOpen = true }},
			{"pan-login", func(a *App) { a.panLogin(share.Quark) }},
			{"pan-telegram-login", func(a *App) { a.tgShowLogin() }},
			{"pan-telegram", func(a *App) {
				a.deps.Pan.(*fakePan).tg.LoggedIn = true
				a.openTelegramLinks(telegram.FindLinks("https://t.me/movies"))
			}},
		}
		for _, shot := range shots {
			a := New(Deps{Pan: samplePan(), Queue: &fakeQueue{}})
			a.router.Replace("/pan")
			shot.setup(a)
			tt := ui.NewTesterWith(a.View, 1000, 760, ui.TesterOptions{Dark: dark})
			tt.Frame()
			f, err := os.Create(filepath.Join(dir, scheme+"-"+shot.name+".png"))
			if err != nil {
				t.Fatal(err)
			}
			if err := png.Encode(f, tt.Image()); err != nil {
				t.Fatal(err)
			}
			f.Close()
		}
	}
}
