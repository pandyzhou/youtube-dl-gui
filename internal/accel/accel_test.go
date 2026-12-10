package accel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// origin is a file server that answers ranges, optionally slowly.
type origin struct {
	data    []byte
	noRange bool
	status  int
	delay   time.Duration // per 16 KiB block
	stall   atomic.Int32  // stall the first n requests after their headers

	mu       sync.Mutex
	requests []string // Range headers
	active   int
	peak     int
}

func (o *origin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	o.requests = append(o.requests, r.Header.Get("Range"))
	o.active++
	o.peak = max(o.peak, o.active)
	o.mu.Unlock()
	defer func() {
		o.mu.Lock()
		o.active--
		o.mu.Unlock()
	}()
	if o.status != 0 {
		http.Error(w, "nope", o.status)
		return
	}
	start, end := int64(0), int64(len(o.data))
	if a, b, ranged, err := parseRange(r.Header.Get("Range")); ranged && err == nil && !o.noRange {
		if a >= end {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", end))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		start = a
		if b >= 0 && b < end {
			end = b
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end-1, len(o.data)))
		w.Header().Set("Content-Length", strconv.FormatInt(end-start, 10))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.Header().Set("Content-Length", strconv.Itoa(len(o.data)))
		w.WriteHeader(http.StatusOK)
	}
	http.NewResponseController(w).Flush()
	if o.stall.Add(-1) >= 0 {
		<-r.Context().Done()
		return
	}
	for pos := start; pos < end; {
		n := min(end-pos, 16<<10)
		if _, err := w.Write(o.data[pos : pos+n]); err != nil {
			return
		}
		pos += n
		if o.delay > 0 {
			select {
			case <-time.After(o.delay):
			case <-r.Context().Done():
				return
			}
		}
	}
}

func (o *origin) peakConnections() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.peak
}

func randomData(n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(int64(n))).Read(b)
	return b
}

// small makes the pieces small, so a test file is split many ways.
func small(t *testing.T) {
	t.Helper()
	saved := []any{chunkSize, minSplit, splitAlign, blockSize, stealAge, stealIdle, waitTick, readTimeout, probeTime}
	chunkSize, minSplit, splitAlign, blockSize = 256<<10, 32<<10, 4<<10, 32<<10
	stealAge, stealIdle, waitTick, readTimeout, probeTime = 300*time.Millisecond, 150*time.Millisecond, 10*time.Millisecond, 5*time.Second, time.Second
	t.Cleanup(func() {
		chunkSize, minSplit, splitAlign = saved[0].(int64), saved[1].(int64), saved[2].(int64)
		blockSize = saved[3].(int)
		stealAge, stealIdle, waitTick, readTimeout, probeTime = saved[4].(time.Duration), saved[5].(time.Duration),
			saved[6].(time.Duration), saved[7].(time.Duration), saved[8].(time.Duration)
	})
}

func newServer() *Server {
	return New(func() *http.Client {
		return ConfigureClient(&http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()})
	})
}

// prepare registers a format at urls and returns its local address.
func prepare(t *testing.T, s *Server, urls []string, conns int, log func(string)) string {
	t.Helper()
	f := map[string]any{"format_id": "v", "url": urls[0], "protocol": "https", "ext": "mp4",
		"http_headers":       map[string]any{"User-Agent": "test", "Referer": "https://site/"},
		"downloader_options": map[string]any{"http_chunk_size": 10485760}}
	if len(urls) > 1 {
		f["url_candidates"] = urls
	}
	info, _ := json.Marshal(map[string]any{"id": "x", "title": "t", "formats": []any{f}, "format_id": "v", "url": urls[0]})
	p, err := s.Prepare(info, []string{"v"}, Options{Connections: conns, Log: log})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Release)
	var out struct {
		Formats []map[string]any `json:"formats"`
	}
	if err := json.Unmarshal(p.Info, &out); err != nil || len(out.Formats) != 1 {
		t.Fatalf("prepared %s, %v", p.Info, err)
	}
	return out.Formats[0]["url"].(string)
}

func get(t *testing.T, addr, rng string) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, addr, nil)
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read: %v (got %d bytes)", err, len(body))
	}
	return resp, body
}

func TestDownloadsOverSeveralConnections(t *testing.T) {
	small(t)
	o := &origin{data: randomData(5<<20 + 12345), delay: time.Millisecond}
	up := httptest.NewServer(o)
	defer up.Close()
	var logs []string
	var mu sync.Mutex
	addr := prepare(t, newServer(), []string{up.URL + "/f"}, 6, func(l string) { mu.Lock(); logs = append(logs, l); mu.Unlock() })

	resp, body := get(t, addr, "")
	if resp.StatusCode != http.StatusOK || resp.ContentLength != int64(len(o.data)) || !bytes.Equal(body, o.data) {
		t.Fatalf("status %d, length %d, %d bytes, equal %v", resp.StatusCode, resp.ContentLength, len(body), bytes.Equal(body, o.data))
	}
	if p := o.peakConnections(); p < 3 {
		t.Errorf("at most %d connections at once", p)
	}
	// The summary is logged just after the last byte went out.
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		mu.Lock()
		done := len(logs) > 0 && strings.Contains(logs[len(logs)-1], "多连接下载完成")
		got := append([]string(nil), logs...)
		mu.Unlock()
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("logs %q", got)
		}
	}
}

func TestResumesFromARange(t *testing.T) {
	small(t)
	o := &origin{data: randomData(1<<20 + 7)}
	up := httptest.NewServer(o)
	defer up.Close()
	addr := prepare(t, newServer(), []string{up.URL}, 4, nil)

	resp, body := get(t, addr, "bytes=300000-")
	want := fmt.Sprintf("bytes 300000-%d/%d", len(o.data)-1, len(o.data))
	if resp.StatusCode != http.StatusPartialContent || resp.Header.Get("Content-Range") != want || !bytes.Equal(body, o.data[300000:]) {
		t.Fatalf("status %d, range %q, %d bytes", resp.StatusCode, resp.Header.Get("Content-Range"), len(body))
	}
	resp, body = get(t, addr, "bytes=10-19")
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, o.data[10:20]) {
		t.Fatalf("closed range: status %d, %q", resp.StatusCode, body)
	}
	resp, _ = get(t, addr, fmt.Sprintf("bytes=%d-", len(o.data)))
	if resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Errorf("past the end: status %d", resp.StatusCode)
	}
}

func TestServerWithoutRangesGetsOneConnection(t *testing.T) {
	small(t)
	o := &origin{data: randomData(600 << 10), noRange: true}
	up := httptest.NewServer(o)
	defer up.Close()
	addr := prepare(t, newServer(), []string{up.URL}, 4, nil)
	resp, body := get(t, addr, "")
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, o.data) || o.peakConnections() != 1 {
		t.Fatalf("status %d, %d bytes, peak %d", resp.StatusCode, len(body), o.peakConnections())
	}
}

func TestErrorsPassThrough(t *testing.T) {
	small(t)
	up := httptest.NewServer(&origin{status: http.StatusForbidden})
	defer up.Close()
	addr := prepare(t, newServer(), []string{up.URL}, 4, nil)
	if resp, _ := get(t, addr, ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestStuckConnectionIsTakenOver(t *testing.T) {
	small(t)
	o := &origin{data: randomData(5 << 20)}
	o.stall.Store(1) // the first request sends headers, then nothing
	up := httptest.NewServer(o)
	defer up.Close()
	addr := prepare(t, newServer(), []string{up.URL}, 4, nil)
	began := time.Now()
	resp, body := get(t, addr, "")
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, o.data) {
		t.Fatalf("status %d, %d bytes", resp.StatusCode, len(body))
	}
	if d := time.Since(began); d > 4*time.Second {
		t.Errorf("took %v: the stuck connection was waited for", d)
	}
}

func TestFallsBackToTheNextAddress(t *testing.T) {
	small(t)
	bad := httptest.NewServer(&origin{status: http.StatusForbidden})
	defer bad.Close()
	o := &origin{data: randomData(700 << 10)}
	good := httptest.NewServer(o)
	defer good.Close()
	addr := prepare(t, newServer(), []string{bad.URL, good.URL}, 3, nil)
	resp, body := get(t, addr, "")
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, o.data) {
		t.Fatalf("status %d, %d bytes", resp.StatusCode, len(body))
	}
}

func TestReleaseStopsServing(t *testing.T) {
	s := newServer()
	info := []byte(`{"id":"x","formats":[{"format_id":"v","url":"https://cdn/v.mp4","protocol":"https"}]}`)
	p, err := s.Prepare(info, []string{"v"}, Options{Connections: 4})
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Formats []map[string]any `json:"formats"`
	}
	json.Unmarshal(p.Info, &out)
	p.Release()
	if resp, _ := get(t, out.Formats[0]["url"].(string), ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("status %d after release", resp.StatusCode)
	}
}

func TestPrepareRewritesOnlyDirectFormats(t *testing.T) {
	s := newServer()
	info := []byte(`{"id":"x","title":"t","timestamp":1733900000123,"format_id":"137+140","url":"https://cdn/137",
		"requested_formats":[{"format_id":"137"},{"format_id":"140"}],
		"formats":[
		{"format_id":"137","url":"https://cdn/137","protocol":"https","downloader_options":{"http_chunk_size":10485760},
		 "cookies":"SID=abc; Domain=.cdn; Path=/; Secure; HSID=\"x\\\"y\"","http_headers":{"User-Agent":"UA","Referer":"https://site/"}},
		{"format_id":"140","url":"https://cdn/140","protocol":"https"},
		{"format_id":"hls","url":"https://cdn/m.m3u8","protocol":"m3u8_native"},
		{"format_id":"frag","url":"https://cdn/d","protocol":"https","fragments":[{"url":"a"}]}]}`)
	p, err := s.Prepare(info, []string{"137", "140"}, Options{Connections: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Release()
	var out map[string]any
	dec := json.NewDecoder(bytes.NewReader(p.Info))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"requested_formats", "url", "format_id"} {
		if _, ok := out[k]; ok {
			t.Errorf("%s left in %s", k, p.Info)
		}
	}
	if out["timestamp"].(json.Number).String() != "1733900000123" {
		t.Errorf("number changed: %v", out["timestamp"])
	}
	fs := out["formats"].([]any)
	f137 := fs[0].(map[string]any)
	if u := f137["url"].(string); !strings.HasPrefix(u, "http://127.0.0.1:") || f137["downloader_options"] != nil || f137["cookies"] != nil {
		t.Errorf("format 137 %v", f137)
	}
	if u := fs[2].(map[string]any)["url"]; u != "https://cdn/m.m3u8" {
		t.Errorf("hls rewritten to %v", u)
	}

	s.mu.Lock()
	var st *stream
	for _, v := range s.streams {
		if v.urls[0] == "https://cdn/137" {
			st = v
		}
	}
	s.mu.Unlock()
	if st == nil || st.header.Get("Cookie") != `SID=abc; HSID=x"y` || st.header.Get("Referer") != "https://site/" ||
		st.header.Get("Accept-Encoding") != "identity" {
		t.Errorf("stream %+v", st)
	}

	for _, c := range []struct {
		ids  []string
		info string
	}{
		{[]string{"hls"}, string(info)},
		{[]string{"frag"}, string(info)},
		{[]string{"missing"}, string(info)},
		{[]string{"v"}, `{"is_live":true,"formats":[{"format_id":"v","url":"https://cdn/v"}]}`},
		{[]string{"v"}, `{"formats":[{"format_id":"v","url":"https://cdn/v","impersonate":true}]}`},
		{[]string{"v"}, `{"_type":"playlist","formats":[{"format_id":"v","url":"https://cdn/v"}]}`},
	} {
		if p, err := s.Prepare([]byte(c.info), c.ids, Options{Connections: 8}); err == nil {
			p.Release()
			t.Errorf("prepared %v of %.60s", c.ids, c.info)
		}
	}
	if _, err := s.Prepare(info, []string{"137"}, Options{Connections: 1}); err == nil {
		t.Error("prepared for one connection")
	}
}

func TestParseRanges(t *testing.T) {
	for _, c := range []struct {
		in         string
		start, end int64
		ranged, ok bool
	}{
		{"", 0, -1, false, true},
		{"bytes=0-", 0, -1, true, true},
		{"bytes=100-199", 100, 200, true, true},
		{"bytes=5-1", 0, 0, false, false},
		{"bytes=1-2,4-5", 0, 0, false, false},
		{"items=1-", 0, 0, false, false},
	} {
		start, end, ranged, err := parseRange(c.in)
		if (err == nil) != c.ok || (c.ok && (start != c.start || end != c.end || ranged != c.ranged)) {
			t.Errorf("parseRange(%q) = %d %d %v %v", c.in, start, end, ranged, err)
		}
	}
	if a, b, total, ok := parseContentRange("bytes 10-19/100"); !ok || a != 10 || b != 19 || total != 100 {
		t.Errorf("content range %d %d %d %v", a, b, total, ok)
	}
	if _, _, total, ok := parseContentRange("bytes 0-9/*"); !ok || total != 0 {
		t.Errorf("unknown total %d %v", total, ok)
	}
	if _, _, _, ok := parseContentRange("bytes */100"); ok {
		t.Error("unsatisfied range parsed")
	}
}

func TestCancelEndsTheUpstreamConnections(t *testing.T) {
	small(t)
	o := &origin{data: randomData(4 << 20), delay: 20 * time.Millisecond}
	up := httptest.NewServer(o)
	defer up.Close()
	addr := prepare(t, newServer(), []string{up.URL}, 4, nil)
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.ReadFull(resp.Body, make([]byte, 64<<10))
	cancel()
	resp.Body.Close()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		o.mu.Lock()
		active := o.active
		o.mu.Unlock()
		if active == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Error("upstream connections still open after the client left")
}
