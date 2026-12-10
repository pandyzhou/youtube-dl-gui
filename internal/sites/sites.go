// Package sites is LumaDL's yt-dlp plugin: extractors for Douyin, Kuaishou
// and Xiaohongshu videos, and the alternative addresses of bilibili streams
// for the multi-connection downloader (see the plugin file for the
// details). Install writes it out for yt-dlp's --plugin-dirs.
package sites

import (
	"bytes"
	"embed"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

//go:embed plugin
var plugin embed.FS

// MinYtdlp is the oldest yt-dlp that has --plugin-dirs.
const MinYtdlp = "2024.11.04"

// Supported reports whether a yt-dlp version ("2026.10.26", possibly with
// a ".N" build suffix) takes --plugin-dirs; an unknown version does not.
func Supported(version string) bool {
	version = strings.TrimSpace(version)
	return len(version) >= len(MinYtdlp) && version[:len(MinYtdlp)] >= MinYtdlp
}

// Install writes the plugin under dir, replacing what is there, and returns
// the folder to pass to --plugin-dirs.
func Install(dir string) (string, error) {
	want := map[string]bool{}
	err := fs.WalkDir(plugin, "plugin", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := plugin.ReadFile(path)
		if err != nil {
			return err
		}
		dest := filepath.Join(dir, filepath.FromSlash(strings.TrimPrefix(path, "plugin/")))
		want[dest] = true
		if old, err := os.ReadFile(dest); err == nil && bytes.Equal(old, data) {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		return os.WriteFile(dest, data, 0o644)
	})
	if err != nil {
		return "", err
	}
	// Remove modules of older versions, so yt-dlp does not load them.
	for dest := range want {
		entries, _ := os.ReadDir(filepath.Dir(dest))
		for _, e := range entries {
			p := filepath.Join(filepath.Dir(dest), e.Name())
			if strings.HasSuffix(e.Name(), ".py") && !want[p] {
				os.Remove(p)
			}
		}
	}
	return dir, nil
}
