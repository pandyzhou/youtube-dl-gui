package core

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pandyzhou/youtube-dl-gui/internal/config"
	"github.com/pandyzhou/youtube-dl-gui/internal/httpx"
	panconfig "github.com/pandyzhou/youtube-dl-gui/internal/pan/config"
	pancore "github.com/pandyzhou/youtube-dl-gui/internal/pan/core"
	"github.com/pandyzhou/youtube-dl-gui/internal/pan/provider/telegram"
	"github.com/pandyzhou/youtube-dl-gui/internal/pan/queue"
	"github.com/pandyzhou/youtube-dl-gui/internal/pan/share"
)

// Pan downloads cloud drive shares (Baidu, Quark, 123, Mega), magnet links
// and torrents with package pan/core, ported from link-downloader. Calls
// that go over the network run on goroutines and call done through onMain,
// which runs it on the main thread and redraws.
type Pan struct {
	c      *pancore.Core
	core   *Core
	onMain func(func())
}

// NewPan starts it, with its tasks, accounts and settings in <data>/pan;
// the app's download folder, connection count and proxy apply.
func NewPan(c *Core, appVersion string, onMain func(func()), changed func()) (*Pan, error) {
	dir := filepath.Join(c.Dirs.Data, "pan")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	defaults := panconfig.Defaults(c.downloadDir())
	syncPanSettings(dir, defaults, c.Settings())
	pc, err := pancore.New(pancore.Options{
		Interactive: true,
		DataDir:     dir,
		Defaults:    defaults,
		Events:      panEvents{changed},
		AppVersion:  appVersion,
	})
	if err != nil {
		return nil, err
	}
	pc.Telegram.SetProxy(telegramProxy(c.Settings()))
	pc.Start()
	return &Pan{c: pc, core: c, onMain: onMain}, nil
}

// syncPanSettings writes the app's download folder, connections and proxy
// into the engine's settings file before it starts (it reads the proxy only
// then).
func syncPanSettings(dir string, defaults panconfig.Settings, s config.Settings) {
	path := filepath.Join(dir, "settings.json")
	ps := defaults
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &ps)
	}
	ps.DownloadDir = defaults.DownloadDir
	ps.ConnsPerTask = max(1, s.Performance.ConcurrentFragments)
	ps.Proxy = ""
	if s.Network.EnableProxy {
		ps.Proxy = strings.TrimSpace(s.Network.Proxy)
	}
	ps.Normalize(defaults)
	data, err := json.MarshalIndent(ps, "", "  ")
	if err == nil {
		err = os.WriteFile(path, data, 0o644)
	}
	if err != nil {
		slog.Warn("pan settings", "err", err)
	}
}

// downloadDir is where downloads go: the settings' folder, or Downloads.
func (c *Core) downloadDir() string {
	if d := strings.TrimSpace(c.Settings().Output.DownloadDir); d != "" {
		return d
	}
	return c.Dirs.Downloads
}

// Close saves the tasks and stops the downloads; they continue at the next
// start.
func (p *Pan) Close() { p.c.Close() }

// async runs fn on a goroutine with a timeout and done on the main thread.
func async[T any](p *Pan, timeout time.Duration, fn func(ctx context.Context) (T, error), done func(T, error)) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		v, err := fn(ctx)
		p.onMain(func() { done(v, err) })
	}()
}

// Detect finds share links, magnet links and torrents in text.
func (p *Pan) Detect(text string) share.DetectResult { return p.c.Detect(text) }

// Open opens a share and lists its top folder; pwd is the extraction code
// typed by the user ("" for the one in the link).
func (p *Pan) Open(link share.Link, pwd string, done func(pancore.OpenResult, error)) {
	async(p, 2*time.Minute, func(ctx context.Context) (pancore.OpenResult, error) {
		return p.c.OpenShare(ctx, link, pwd)
	}, done)
}

// List lists a folder of an open share.
func (p *Pan) List(sid, dirID string, done func([]share.Entry, error)) {
	async(p, 5*time.Minute, func(ctx context.Context) ([]share.Entry, error) {
		return p.c.ListShareDir(ctx, sid, dirID)
	}, done)
}

// Add queues the chosen files and folders (with everything in them) into
// the download folder, keeping the share's folder structure.
func (p *Pan) Add(sid string, entries []share.Entry, done func(pancore.AddResult, error)) {
	dir := p.core.downloadDir()
	async(p, 30*time.Minute, func(ctx context.Context) (pancore.AddResult, error) {
		return p.c.AddShareTasks(ctx, sid, entries, dir)
	}, done)
}

// CloseShare forgets an open share.
func (p *Pan) CloseShare(sid string) { p.c.CloseShare(sid) }

// Accounts are the cloud drive accounts and their sign-in state.
func (p *Pan) Accounts() []pancore.AccountView { return p.c.Accounts() }

// StartQR makes a sign-in QR code for a cloud drive's app.
func (p *Pan) StartQR(provider string, done func(pancore.QRView, error)) {
	async(p, time.Minute, func(ctx context.Context) (pancore.QRView, error) {
		return p.c.StartQRLogin(ctx, provider)
	}, done)
}

// PollQR waits a moment, then asks whether the QR code was scanned and
// confirmed; the account is saved when it was. The page calls it again
// until the code is confirmed, expired or rejected.
func (p *Pan) PollQR(provider, id string, done func(pancore.QRPoll, error)) {
	async(p, time.Minute, func(ctx context.Context) (pancore.QRPoll, error) {
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return pancore.QRPoll{}, ctx.Err()
		}
		return p.c.PollQRLogin(ctx, provider, id)
	}, done)
}

// Logout forgets a cloud drive account.
func (p *Pan) Logout(provider string) error { return p.c.Logout(provider) }

// Tasks are the download tasks, in the order they were added.
func (p *Pan) Tasks() []queue.TaskView { return p.c.Queue.List() }

// Pause pauses a task.
func (p *Pan) Pause(id string) { logPanErr("pause", p.c.Queue.Pause(id)) }

// Resume continues a paused or failed task.
func (p *Pan) Resume(id string) { logPanErr("resume", p.c.Queue.Resume(id)) }

// Remove removes a task, and its file when deleteFile is set.
func (p *Pan) Remove(id string, deleteFile bool) {
	logPanErr("remove", p.c.Queue.Remove(id, deleteFile))
}

// PauseAll pauses every task.
func (p *Pan) PauseAll() { p.c.Queue.PauseAll() }

// ResumeAll continues every paused task.
func (p *Pan) ResumeAll() { p.c.Queue.ResumeAll() }

// ClearCompleted removes the finished tasks (not their files).
func (p *Pan) ClearCompleted() { p.c.Queue.ClearCompleted() }

// RetryFailed restarts the failed tasks and returns how many.
func (p *Pan) RetryFailed() int { return p.c.Queue.RetryFailed() }

// Captchas are the captchas waiting for an answer.
func (p *Pan) Captchas() []pancore.CaptchaView { return p.c.PendingCaptchas() }

// SubmitCaptcha answers a captcha.
func (p *Pan) SubmitCaptcha(id, code string) error { return p.c.SubmitCaptcha(id, code) }

// CancelCaptcha gives up on a captcha.
func (p *Pan) CancelCaptcha(id string) error { return p.c.CancelCaptcha(id) }

func logPanErr(op string, err error) {
	if err != nil {
		slog.Warn("pan "+op, "err", err)
	}
}

// panEvents redraws the window when the engine's tasks change.
type panEvents struct{ changed func() }

func (e panEvents) TaskUpdated(queue.TaskView) { e.changed() }
func (e panEvents) TaskRemoved(string)         { e.changed() }
func (e panEvents) Progress(queue.Progress)    { e.changed() }
func (e panEvents) CaptchaAsked()              { e.changed() }

// telegramProxy is the proxy for Telegram: the app's, else the system's
// (Telegram is blocked in places where the proxy tool sets only that).
func telegramProxy(s config.Settings) string {
	if s.Network.EnableProxy {
		return strings.TrimSpace(s.Network.Proxy)
	}
	return httpx.SystemProxyURL("https://web.telegram.org/")
}

// TelegramLinks finds Telegram channel, group and message links in text.
func (p *Pan) TelegramLinks(text string) []telegram.Link { return telegram.FindLinks(text) }

// TelegramStatus says whether there are API credentials and who is signed
// in, without going online.
func (p *Pan) TelegramStatus() telegram.Status { return p.c.Telegram.Status() }

// TelegramSetAPI sets the user's own api_id and api_hash (0 for the
// built-in ones).
func (p *Pan) TelegramSetAPI(id int, hash string, done func(error)) {
	async(p, time.Minute, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, p.c.Telegram.SetAPI(ctx, id, hash)
	}, func(_ struct{}, err error) { done(err) })
}

// TelegramLoginQR starts signing in with a QR code for the phone app.
func (p *Pan) TelegramLoginQR(done func(telegram.LoginState, error)) {
	async(p, time.Minute, p.c.Telegram.StartQR, done)
}

// TelegramPollLogin waits a second and reports the sign-in's state (the QR
// code is scanned on the phone, or refreshed).
func (p *Pan) TelegramPollLogin(done func(telegram.LoginState, error)) {
	async(p, 10*time.Second, func(ctx context.Context) (telegram.LoginState, error) {
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
		}
		return p.c.Telegram.LoginState(), nil
	}, done)
}

// TelegramSendCode sends a sign-in code to a phone number's Telegram.
func (p *Pan) TelegramSendCode(phone string, done func(telegram.LoginState, error)) {
	async(p, time.Minute, func(ctx context.Context) (telegram.LoginState, error) {
		return p.c.Telegram.SendCode(ctx, phone)
	}, done)
}

// TelegramSignIn signs in with the code that was sent.
func (p *Pan) TelegramSignIn(code string, done func(telegram.LoginState, error)) {
	async(p, time.Minute, func(ctx context.Context) (telegram.LoginState, error) {
		return p.c.Telegram.SignIn(ctx, code)
	}, done)
}

// TelegramPassword answers the two-step verification.
func (p *Pan) TelegramPassword(password string, done func(telegram.LoginState, error)) {
	async(p, time.Minute, func(ctx context.Context) (telegram.LoginState, error) {
		return p.c.Telegram.Password(ctx, password)
	}, done)
}

// TelegramCancelLogin gives up a sign-in.
func (p *Pan) TelegramCancelLogin() { p.c.Telegram.CancelLogin() }

// TelegramLogout signs out.
func (p *Pan) TelegramLogout(done func(error)) {
	async(p, time.Minute, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, p.c.Telegram.Logout(ctx)
	}, func(_ struct{}, err error) { done(err) })
}

// TelegramDialogs lists the channels and groups the account joined.
func (p *Pan) TelegramDialogs(done func([]telegram.Dialog, error)) {
	async(p, 2*time.Minute, p.c.Telegram.Dialogs, done)
}

// TelegramOpen opens a channel or group and counts its files by kind.
func (p *Pan) TelegramOpen(link telegram.Link, done func(*telegram.OpenResult, error)) {
	async(p, 2*time.Minute, func(ctx context.Context) (*telegram.OpenResult, error) {
		return p.c.Telegram.Open(ctx, link)
	}, done)
}

// TelegramScan reads more files of a kind, newest first; limit 0 reads
// them all.
func (p *Pan) TelegramScan(sid, kind string, limit int, done func(*telegram.ScanResult, error)) {
	async(p, 30*time.Minute, func(ctx context.Context) (*telegram.ScanResult, error) {
		return p.c.Telegram.Scan(ctx, sid, kind, limit)
	}, done)
}

// TelegramDownload queues files of an open channel into the download folder.
func (p *Pan) TelegramDownload(sid string, ids []string, done func(pancore.AddResult, error)) {
	dir := p.core.downloadDir()
	async(p, time.Minute, func(ctx context.Context) (pancore.AddResult, error) {
		return p.c.AddTelegramTasks(sid, ids, dir)
	}, done)
}

// TelegramClose forgets an open channel.
func (p *Pan) TelegramClose(sid string) { p.c.Telegram.CloseSession(sid) }
