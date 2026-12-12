package core

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"
	"time"

	"github.com/pandyzhou/youtube-dl-gui/internal/accel"
	"github.com/pandyzhou/youtube-dl-gui/internal/engine"
	"github.com/pandyzhou/youtube-dl-gui/internal/gallery"
	"github.com/pandyzhou/youtube-dl-gui/internal/httpx"
	"github.com/pandyzhou/youtube-dl-gui/internal/proc"
	"github.com/pandyzhou/youtube-dl-gui/internal/secrets"
	"github.com/pandyzhou/youtube-dl-gui/internal/sites"
	"github.com/pandyzhou/youtube-dl-gui/internal/translate"
	"github.com/pandyzhou/youtube-dl-gui/internal/ytdlp"
)

// AuthSecrets reads the sign-in secrets for yt-dlp; a secret that cannot
// be read is logged and left out.
func (c *Core) AuthSecrets() ytdlp.AuthSecrets {
	get := func(key string) string {
		v, err := c.Secrets.Get(key)
		if err != nil {
			slog.Warn("read secret", "key", key, "err", err)
		}
		return v
	}
	return ytdlp.AuthSecrets{
		Username:      get(secrets.Username),
		Password:      get(secrets.Password),
		VideoPassword: get(secrets.VideoPassword),
		BearerToken:   get(secrets.BearerToken),
		Headers:       get(secrets.Headers),
	}
}

// pluginRunner runs yt-dlp with the app's plugin (package sites) when the
// installed yt-dlp can load it.
type pluginRunner struct {
	engine.YtdlpRunner
	dir   string
	tools *Tools
}

func (r pluginRunner) Run(ctx context.Context, args []string, onLine func(proc.Line)) (int, error) {
	if r.dir != "" {
		if meta, err := r.tools.Manager().LoadMetadata(); err == nil && sites.Supported(meta.Versions["yt-dlp"]) {
			args = append([]string{"--plugin-dirs", r.dir}, args...)
		}
	}
	return r.YtdlpRunner.Run(ctx, args, onLine)
}

// ytdlpRunner runs the installed yt-dlp with the plugin.
func ytdlpRunner(c *Core, tools *Tools) engine.Runner {
	c.pluginOnce.Do(func() {
		dir, err := sites.Install(filepath.Join(c.Dirs.Data, "yt-dlp-plugins"))
		if err != nil {
			slog.Warn("install yt-dlp plugin", "err", err)
		}
		c.pluginDir = dir
	})
	return pluginRunner{engine.YtdlpRunner{Path: tools.Manager().Path("yt-dlp"), BinDir: c.Dirs.Bin}, c.pluginDir, tools}
}

// accelerator is the multi-connection downloader for the engine's
// Accelerate: as many connections as the settings ask for, through the
// proxy, and none while yt-dlp must imitate a browser (the accelerator
// cannot).
func accelerator(c *Core) func(info []byte, ids []string, log func(string)) ([]byte, func(), error) {
	server := accel.New(func() *http.Client { return accel.ConfigureClient(downloadClient(c)) })
	return func(info []byte, ids []string, log func(string)) ([]byte, func(), error) {
		s := c.Settings()
		if imp := s.Network.Impersonate; imp != "" && imp != "none" {
			return nil, nil, errors.New("设置了模拟浏览器")
		}
		p, err := server.Prepare(info, ids, accel.Options{Connections: s.Performance.ConcurrentFragments, Log: log})
		if err != nil {
			return nil, nil, err
		}
		return p.Info, p.Release, nil
	}
}

// downloadClient is the client for downloads the app makes itself: through
// the proxy of the settings, else the system's, as yt-dlp goes.
func downloadClient(c *Core) *http.Client {
	network := c.Settings().Network
	client := httpx.Client(network, 0)
	if t, ok := client.Transport.(*http.Transport); ok && !network.EnableProxy {
		t.Proxy = httpx.SystemProxy
	}
	return client
}

// NewEngine starts the download queue on the installed yt-dlp; downloads
// wait while the tools are being installed or updated.
func NewEngine(c *Core, tools *Tools, changed func(), events func(engine.Event)) *engine.Engine {
	return engine.New(engine.Deps{
		Runner:      ytdlpRunner(c, tools),
		Accelerate:  accelerator(c),
		Settings:    c.Settings,
		Preferences: c.Preferences,
		Secrets:     c.AuthSecrets,
		FallbackDir: c.Dirs.Downloads,
		WaitTools: func(ctx context.Context) error {
			for !tools.Ready() || tools.Busy() {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(500 * time.Millisecond):
				}
			}
			return nil
		},
		BeforeDownload: func(ctx context.Context, st engine.Started, r engine.Reporter) any {
			if !c.Settings().Translation.Enabled {
				return nil
			}
			return translate.Prepare(ctx, translateEnv(c, tools), st, r)
		},
		AfterDownload: func(ctx context.Context, d engine.Finished, r engine.Reporter) {
			if !c.Settings().Translation.Enabled && !d.SubtitlesOnly {
				return
			}
			translate.AfterDownload(ctx, translateEnv(c, tools), d, r)
		},
		FFmpeg: engine.YtdlpRunner{Path: tools.Manager().Path("ffmpeg"), BinDir: c.Dirs.Bin},
		MergeTracks: func(ctx context.Context, d engine.Finished, dir string, r engine.Reporter) []engine.Track {
			return translate.Tracks(ctx, translateEnv(c, tools), d, dir, r)
		},
		// One step when the translated subtitles go into the video.
		OneStep: func() bool {
			t := c.Settings().Translation
			return t.Enabled && t.Output != translate.OutputFiles
		},
		Gallery: func(ctx context.Context, dir string, v *ytdlp.Video, progress func(int, int), log func(string)) (string, error) {
			return gallery.Download(ctx, downloadClient(c), dir, v.Title, v.Gallery, progress, log)
		},
		OnChange: changed,
		OnEvent:  events,
		Throttle: 100 * time.Millisecond,
	})
}

// translateEnv is what a translation needs, as the settings are now.
func translateEnv(c *Core, tools *Tools) translate.Env {
	settings := c.Settings()
	key, err := c.Secrets.Get(secrets.TranslationAPIKey)
	if err != nil {
		slog.Warn("read translation key", "err", err)
	}
	return translate.Env{
		Runner:   ytdlpRunner(c, tools),
		Settings: settings,
		Secrets:  c.AuthSecrets(),
		APIKey:   key,
		Client:   httpx.Client(settings.Network, 5*time.Minute),
		CacheDir: filepath.Join(c.Dirs.Data, "translate-cache"),
		FFmpeg:   tools.Manager().Path("ffmpeg"),
		FFprobe:  tools.Manager().Path("ffprobe"),
	}
}
