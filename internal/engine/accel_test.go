package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/pandyzhou/youtube-dl-gui/internal/config"
	"github.com/pandyzhou/youtube-dl-gui/internal/proc"
)

// accelYtdlp plays the download from a rewritten dump (--load-info-json),
// failing it when failLoad is set.
type accelYtdlp struct {
	*fakeYtdlp
	failLoad bool
	mu       sync.Mutex
	loads    [][]string
	loaded   []string // contents of the dumps
}

func (f *accelYtdlp) Run(ctx context.Context, args []string, onLine func(proc.Line)) (int, error) {
	if !contains(args, "--load-info-json") {
		return f.fakeYtdlp.Run(ctx, args, onLine)
	}
	data, _ := os.ReadFile(argAfter(args, "--load-info-json"))
	f.mu.Lock()
	f.loads = append(f.loads, append([]string(nil), args...))
	f.loaded = append(f.loaded, string(data))
	f.mu.Unlock()
	if f.failLoad {
		onLine(proc.Line{Stderr: true, Text: "ERROR: unable to download video data: HTTP Error 502: Bad Gateway"})
		return 1, nil
	}
	out := argAfter(args, "-o")
	onLine(proc.Line{Text: "[download] Destination: " + out + ".f137.mp4"})
	onLine(proc.Line{Text: `[Merger] Merging formats into "` + out + `.mp4"`})
	return 0, nil
}

// accelHarness is a harness whose engine accelerates with a fake that
// records what it was given.
func accelHarness(t *testing.T, failLoad bool, decline error) (*harness, *accelYtdlp, func() ([]string, int)) {
	h := newHarness(t, func(s *config.Settings) { s.Performance.ConcurrentFragments = 8 })
	run := &accelYtdlp{fakeYtdlp: h.fake, failLoad: failLoad}
	h.e.d.Runner = run
	var mu sync.Mutex
	var gotIDs []string
	released := 0
	h.e.d.Accelerate = func(info []byte, ids []string, log func(string)) ([]byte, func(), error) {
		mu.Lock()
		gotIDs = ids
		mu.Unlock()
		if decline != nil {
			return nil, nil, decline
		}
		log("prepared")
		return []byte(`{"rewritten":true}`), func() { mu.Lock(); released++; mu.Unlock() }, nil
	}
	return h, run, func() ([]string, int) {
		mu.Lock()
		defer mu.Unlock()
		return gotIDs, released
	}
}

// selectedJSON is a video's dump with the formats yt-dlp chose.
func selectedJSON(id, title, formatID string) string {
	var m map[string]any
	json.Unmarshal([]byte(videoJSON(id, title)), &m)
	m["format_id"] = formatID
	m["filename"] = "/downloads/" + title + ".mp4"
	b, _ := json.Marshal(m)
	return string(b)
}

func TestAcceleratedDownload(t *testing.T) {
	h, run, got := accelHarness(t, false, nil)
	h.fake.infos["https://v/a"] = selectedJSON("a", "Video A", "137+140")
	id := h.e.Add("https://v/a", AddOptions{Start: true})
	h.waitStatus(id, StatusDone)

	ids, released := got()
	if strings.Join(ids, "+") != "137+140" || released != 1 {
		t.Fatalf("accelerated %q, released %d times", ids, released)
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	if len(run.loads) != 1 || run.loaded[0] != `{"rewritten":true}` {
		t.Fatalf("loads %q %q", run.loads, run.loaded)
	}
	load := run.loads[0]
	if argAfter(load, "-f") != "137+140" && !strings.Contains(strings.Join(load, " "), "-f 137+140") {
		t.Errorf("load run without the chosen formats: %q", load)
	}
	if contains(load, "https://v/a") {
		t.Errorf("load run still has the URL: %q", load)
	}
	if _, err := os.Stat(argAfter(load, "--load-info-json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("dump file left: %v", err)
	}
	for _, c := range h.fake.downloads() {
		if strings.Contains(strings.Join(c, " "), "formats=dashy") {
			t.Errorf("accelerated download asked for DASH fragments: %q", c)
		}
	}
	if len(h.fake.downloads()) != 0 {
		t.Errorf("the usual download ran too: %q", h.fake.downloads())
	}
	log := strings.Join(h.e.Log(id), "\n")
	if !strings.Contains(log, "[accel] prepared") {
		t.Errorf("log %s", log)
	}
}

func TestAcceleratedDownloadFallsBack(t *testing.T) {
	h, _, _ := accelHarness(t, true, nil)
	h.fake.infos["https://v/a"] = selectedJSON("a", "Video A", "137+140")
	id := h.e.Add("https://v/a", AddOptions{Start: true})
	j := h.waitStatus(id, StatusDone) // the usual download succeeded
	if downs := h.fake.downloads(); len(downs) != 1 || !contains(downs[0], "https://v/a") {
		t.Fatalf("usual downloads %q", downs)
	}
	for _, d := range j.Items[0].Diagnostics {
		if strings.Contains(d.Message, "502") {
			t.Errorf("the failed attempt's error stayed: %+v", d)
		}
	}
}

func TestDeclinedAccelerationDownloadsAsUsual(t *testing.T) {
	h, run, got := accelHarness(t, false, errors.New("HLS"))
	h.fake.infos["https://v/a"] = selectedJSON("a", "Video A", "137+140")
	id := h.e.Add("https://v/a", AddOptions{Start: true})
	h.waitStatus(id, StatusDone)
	if ids, _ := got(); len(ids) != 2 {
		t.Errorf("not offered: %q", ids)
	}
	if n := run.loadCount(); n != 0 || len(h.fake.downloads()) != 1 {
		t.Errorf("%d loads, downloads %q", n, h.fake.downloads())
	}
	if !strings.Contains(strings.Join(h.fake.downloads()[0], " "), "formats=dashy") {
		t.Errorf("usual download lost the DASH fragments: %q", h.fake.downloads()[0])
	}
}

func TestOneConnectionDoesNotAccelerate(t *testing.T) {
	h, run, got := accelHarness(t, false, nil)
	h.s.Performance.ConcurrentFragments = 1
	h.fake.infos["https://v/a"] = selectedJSON("a", "Video A", "137+140")
	id := h.e.Add("https://v/a", AddOptions{Start: true})
	h.waitStatus(id, StatusDone)
	if ids, _ := got(); ids != nil || run.loadCount() != 0 {
		t.Errorf("accelerated with one connection: %q", ids)
	}
}

func (f *accelYtdlp) loadCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.loads)
}
