package gallery

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pandyzhou/youtube-dl-gui/internal/ytdlp"
)

func TestDownload(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/broken.jpg":
			http.Error(w, "gone", http.StatusNotFound)
		case "/a.jpg":
			if r.Header.Get("Referer") != "https://site/" {
				http.Error(w, "no referer", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			w.Write([]byte("jpeg-a"))
		case "/b.jpg": // really a PNG
			w.Header().Set("Content-Type", "image/png")
			w.Write([]byte("png-b"))
		case "/live.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			w.Write([]byte("video"))
		}
	}))
	defer srv.Close()
	images := []ytdlp.GalleryImage{
		{URL: srv.URL + "/a.jpg", Ext: "jpg", Headers: map[string]string{"Referer": "https://site/"}},
		{URL: srv.URL + "/broken.jpg", AltURLs: []string{srv.URL + "/b.jpg"}, Ext: "jpg", Live: &ytdlp.GalleryLive{URL: srv.URL + "/live.mp4"}},
	}
	dir := t.TempDir()
	var last [2]int
	folder, err := Download(context.Background(), srv.Client(), dir, "春天：花/开了?", images,
		func(done, total int) { last = [2]int{done, total} }, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if folder != filepath.Join(dir, "春天：花_开了_") || last != [2]int{3, 3} {
		t.Fatalf("folder %q, progress %v", folder, last)
	}
	for name, want := range map[string]string{
		"春天：花_开了__01.jpg": "jpeg-a", "春天：花_开了__02.png": "png-b", "春天：花_开了__02.mp4": "video",
	} {
		if data, err := os.ReadFile(filepath.Join(folder, name)); err != nil || string(data) != want {
			t.Errorf("%s: %q, %v", name, data, err)
		}
	}

	// Again: everything is there, nothing is fetched.
	before := hits.Load()
	if _, err := Download(context.Background(), srv.Client(), dir, "春天：花/开了?", images, func(int, int) {}, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != before {
		t.Errorf("%d requests for files already there", hits.Load()-before)
	}
}

func TestDownloadReportsFailures(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	_, err := Download(context.Background(), srv.Client(), t.TempDir(), "x",
		[]ytdlp.GalleryImage{{URL: srv.URL + "/a.jpg"}}, func(int, int) {}, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "1 个文件下载失败") {
		t.Fatalf("err %v", err)
	}
}

func TestSafeName(t *testing.T) {
	for in, want := range map[string]string{
		"a/b\\c:d*e?f\"g<h>i|j": "a_b_c_d_e_f_g_h_i_j", "  多个   空格\n换行 ": "多个 空格 换行", "...": "图文", "结尾的点.": "结尾的点",
		strings.Repeat("长", 100): strings.Repeat("长", 80),
	} {
		if got := SafeName(in, 80); got != want {
			t.Errorf("SafeName(%q) = %q, want %q", in, got, want)
		}
	}
}
