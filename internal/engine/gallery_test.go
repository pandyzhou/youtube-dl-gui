package engine

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/pandyzhou/youtube-dl-gui/internal/ytdlp"
)

func TestGalleryDownloadsWithoutYtdlp(t *testing.T) {
	h := newHarness(t, nil)
	b, _ := json.Marshal(map[string]any{
		"id": "n1", "title": "春天的花", "webpage_url": "https://xhs/n1",
		"formats": []map[string]any{{"format_id": "gallery", "url": "https://img/1.jpg", "ext": "jpg"}},
		"lumadl_gallery": []map[string]any{
			{"url": "https://img/1.jpg", "ext": "jpg", "http_headers": map[string]string{"Referer": "https://xhs/"}},
			{"url": "https://img/2.jpg", "ext": "jpg", "live": map[string]string{"url": "https://img/2.mp4"}},
		},
	})
	h.fake.infos["https://xhs/n1"] = string(b)
	var gotDir string
	var got []ytdlp.GalleryImage
	h.e.d.Gallery = func(ctx context.Context, dir string, v *ytdlp.Video, progress func(int, int), log func(string)) (string, error) {
		gotDir, got = dir, v.Gallery
		progress(3, 3)
		return dir + "/春天的花", nil
	}
	id := h.e.Add("https://xhs/n1", AddOptions{Start: true})
	j := h.waitStatus(id, StatusDone)
	if len(got) != 2 || got[0].Headers["Referer"] != "https://xhs/" || got[1].Live == nil || got[1].Live.URL != "https://img/2.mp4" {
		t.Fatalf("gallery %+v", got)
	}
	if gotDir != h.s.Output.DownloadDir || j.Items[0].Destination != gotDir+"/春天的花" || j.Items[0].Percent != 100 {
		t.Errorf("dir %q, item %+v", gotDir, j.Items[0])
	}
	if downs := h.fake.downloads(); len(downs) != 0 {
		t.Errorf("yt-dlp downloaded: %q", downs)
	}
}
