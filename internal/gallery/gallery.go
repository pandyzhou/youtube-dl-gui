// Package gallery downloads the images of an image post (抖音、快手、小红书
// 图文, X and Instagram photo posts, TikTok photo posts), and the short
// videos of live photos, into a folder named after the post. The app's
// yt-dlp plugin (package sites) lists them; yt-dlp itself only downloads
// videos.
package gallery

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/pandyzhou/youtube-dl-gui/internal/ytdlp"
)

// parallel is how many files download at once.
const parallel = 4

// Download saves the images (and live photo videos) of a post titled name
// into a folder of that name under dir, skipping the files already there,
// and returns the folder. progress gets the files done out of all after
// each one. A file that failed from every address fails the download after
// the others are done; downloading again fetches only what is missing.
func Download(ctx context.Context, client *http.Client, dir, name string, images []ytdlp.GalleryImage, progress func(done, total int), log func(string)) (string, error) {
	if len(images) == 0 {
		return "", errors.New("图文作品里没有图片")
	}
	folder := filepath.Join(dir, SafeName(name, 80))
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return "", err
	}
	type file struct {
		urls    []string
		ext     string
		headers map[string]string
		base    string
	}
	stem := SafeName(name, 60)
	var files []file
	for i, img := range images {
		base := stem
		if len(images) > 1 {
			base = fmt.Sprintf("%s_%02d", stem, i+1)
		}
		files = append(files, file{append([]string{img.URL}, img.AltURLs...), img.Ext, img.Headers, base})
		if img.Live != nil && img.Live.URL != "" {
			ext := img.Live.Ext
			if ext == "" {
				ext = "mp4"
			}
			files = append(files, file{[]string{img.Live.URL}, ext, img.Headers, base})
		}
	}

	var mu sync.Mutex
	done, failed := 0, 0
	var firstErr error
	jobs := make(chan file)
	var wg sync.WaitGroup
	for range min(parallel, len(files)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for f := range jobs {
				err := fetch(ctx, client, folder, f.base, f.ext, f.urls, f.headers)
				mu.Lock()
				done++
				if err != nil && ctx.Err() == nil {
					failed++
					if firstErr == nil {
						firstErr = err
					}
					log(fmt.Sprintf("[gallery] %s.%s：%v", f.base, f.ext, err))
				}
				progress(done, len(files)) // in order
				mu.Unlock()
			}
		}()
	}
	for _, f := range files {
		select {
		case jobs <- f:
		case <-ctx.Done():
		}
	}
	close(jobs)
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return folder, err
	}
	if failed > 0 {
		return folder, fmt.Errorf("%d 个文件下载失败：%w", failed, firstErr)
	}
	log(fmt.Sprintf("[gallery] 保存了 %d 个文件到 %s", len(files), folder))
	return folder, nil
}

// fetch downloads one file from the first address that works, unless a
// file with that name is there already.
func fetch(ctx context.Context, client *http.Client, folder, base, ext string, urls []string, headers map[string]string) error {
	video := ext == "mp4" || ext == "mov"
	if existing(folder, base, video) {
		return nil
	}
	var lastErr error
	for _, u := range urls {
		if u == "" {
			continue
		}
		if err := fetchOne(ctx, client, folder, base, ext, u, headers); err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return err
			}
			continue
		}
		return nil
	}
	if lastErr == nil {
		lastErr = errors.New("没有下载地址")
	}
	return lastErr
}

// existing reports whether the image (or the video) named base is there.
func existing(folder, base string, video bool) bool {
	entries, _ := os.ReadDir(folder)
	for _, e := range entries {
		ext := filepath.Ext(e.Name())
		if strings.TrimSuffix(e.Name(), ext) != base {
			continue
		}
		ext = strings.ToLower(strings.TrimPrefix(ext, "."))
		if ext == "part" || (ext == "mp4" || ext == "mov") != video {
			continue
		}
		if info, err := e.Info(); err == nil && info.Size() > 0 {
			return true
		}
	}
	return false
}

func fetchOne(ctx context.Context, client *http.Client, folder, base, ext, u string, headers map[string]string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	// The address may say jpg for a HEIC or PNG; the server knows better.
	if real := extFor(resp.Header.Get("Content-Type")); real != "" {
		ext = real
	}
	if ext == "" {
		ext = "jpg"
	}
	path := filepath.Join(folder, base+"."+ext)
	tmp := path + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// extFor is the extension of an image or video content type, or "".
func extFor(contentType string) string {
	t, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return ""
	}
	switch t {
	case "image/jpeg", "image/jpg":
		return "jpg"
	case "image/png":
		return "png"
	case "image/webp":
		return "webp"
	case "image/gif":
		return "gif"
	case "image/heic", "image/heif":
		return "heic"
	case "image/avif":
		return "avif"
	case "video/mp4":
		return "mp4"
	case "video/quicktime":
		return "mov"
	}
	return ""
}

// SafeName makes a title a Windows file name of at most limit characters.
func SafeName(title string, limit int) string {
	var b strings.Builder
	for _, r := range strings.Join(strings.Fields(title), " ") {
		switch {
		case r < 32 || strings.ContainsRune(`<>:"/\|?*`, r):
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}
	s := b.String()
	if utf8.RuneCountInString(s) > limit {
		s = string([]rune(s)[:limit])
	}
	s = strings.TrimRight(strings.TrimSpace(s), ". ")
	if s == "" {
		s = "图文"
	}
	return s
}
