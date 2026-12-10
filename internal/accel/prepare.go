package accel

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Options of a prepared download.
type Options struct {
	// Connections per format; at least 2, or Prepare declines.
	Connections int
	// Log gets one line per notable event; nil drops them.
	Log func(string)
}

// Prepared is an information dump rewritten for the accelerator.
type Prepared struct {
	// Info is the dump to give yt-dlp with --load-info-json.
	Info []byte
	// Release stops serving the formats; call it when the download ends.
	Release func()
}

// Prepare rewrites info, yt-dlp's -J output for one video, so that the
// formats ids download through the server. It declines with an error,
// leaving the download to yt-dlp, unless every one of them is a single file
// over HTTP(S): not HLS or DASH fragments, not live, nothing that needs a
// special request.
func (s *Server) Prepare(info []byte, ids []string, o Options) (*Prepared, error) {
	if o.Connections < 2 {
		return nil, errors.New("单连接下载")
	}
	if len(ids) == 0 {
		return nil, errors.New("没有要下载的格式")
	}
	log := o.Log
	if log == nil {
		log = func(string) {}
	}
	dec := json.NewDecoder(bytes.NewReader(info))
	dec.UseNumber()
	var top map[string]any
	if err := dec.Decode(&top); err != nil {
		return nil, fmt.Errorf("读不懂视频信息：%w", err)
	}
	if t, _ := top["_type"].(string); t != "" && t != "video" {
		return nil, errors.New("不是单个视频")
	}
	if live(top) {
		return nil, errors.New("直播")
	}
	if top["section_start"] != nil || top["section_end"] != nil {
		return nil, errors.New("只下载片段")
	}
	formats, _ := top["formats"].([]any)
	byID := map[string]map[string]any{}
	for _, f := range formats {
		if m, ok := f.(map[string]any); ok {
			if id, _ := m["format_id"].(string); id != "" {
				byID[id] = m
			}
		}
	}
	type pick struct {
		f  map[string]any
		st *stream
	}
	var picks []pick
	for _, id := range ids {
		f := byID[id]
		if f == nil {
			return nil, fmt.Errorf("视频信息里没有格式 %s", id)
		}
		if err := eligible(f); err != nil {
			return nil, fmt.Errorf("格式 %s %w", id, err)
		}
		picks = append(picks, pick{f, &stream{
			client: s.Client(), name: "格式 " + id, urls: candidates(f), header: headers(f, top),
			conns: o.Connections, log: log,
		}})
	}
	var tokens []string
	release := func() { s.unregister(tokens) }
	for _, p := range picks {
		addr, err := s.register(p.st)
		if err != nil {
			release()
			return nil, err
		}
		tokens = append(tokens, addr[strings.LastIndex(addr, "/")+1:])
		p.f["url"] = addr
		for _, k := range []string{"downloader_options", "cookies", "url_candidates", "manifest_url"} {
			delete(p.f, k)
		}
	}
	for _, k := range []string{"requested_formats", "requested_downloads", "url", "format_id", "cookies"} {
		delete(top, k)
	}
	out, err := json.Marshal(top)
	if err != nil {
		release()
		return nil, err
	}
	return &Prepared{Info: out, Release: release}, nil
}

func live(top map[string]any) bool {
	if b, _ := top["is_live"].(bool); b {
		return true
	}
	switch top["live_status"] {
	case "is_live", "is_upcoming", "post_live":
		return true
	}
	return false
}

// eligible says why a format cannot download through the accelerator.
func eligible(f map[string]any) error {
	u, _ := f["url"].(string)
	if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
		return errors.New("不是 HTTP 地址")
	}
	switch p, _ := f["protocol"].(string); p {
	case "", "http", "https":
	default:
		return fmt.Errorf("是 %s 格式", p)
	}
	for _, k := range []string{"fragments", "fragment_base_url", "request_data"} {
		if f[k] != nil {
			return errors.New("是分片格式")
		}
	}
	if v := f["impersonate"]; v != nil && v != false {
		return errors.New("需要模拟浏览器")
	}
	if b, _ := f["has_drm"].(bool); b {
		return errors.New("有 DRM")
	}
	return nil
}

// candidates are the format's address and its alternatives (url_candidates,
// added by the app's yt-dlp plugin for sites such as bilibili).
func candidates(f map[string]any) []string {
	var out []string
	add := func(v any) {
		if u, _ := v.(string); (strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://")) && !slices.Contains(out, u) {
			out = append(out, u)
		}
	}
	add(f["url"])
	if list, ok := f["url_candidates"].([]any); ok {
		for _, v := range list {
			add(v)
		}
	}
	return out
}

// headers are the request headers yt-dlp would send for the format: its
// http_headers (the video's when it has none) and its cookies.
func headers(f, top map[string]any) http.Header {
	h := http.Header{}
	src, ok := f["http_headers"].(map[string]any)
	if !ok {
		src, _ = top["http_headers"].(map[string]any)
	}
	for k, v := range src {
		if s, ok := v.(string); ok {
			h.Set(k, s)
		}
	}
	h.Del("Range")
	h.Del("Cookie")
	h.Set("Accept-Encoding", "identity") // offsets are of the file as stored
	if c, _ := f["cookies"].(string); c != "" {
		if header := cookieHeader(c); header != "" {
			h.Set("Cookie", header)
		}
	}
	return h
}

// cookieHeader turns yt-dlp's cookies field ("a=1; Domain=.x; Path=/;
// Secure; b=2; …", the cookies its jar holds for the format's address) into
// a Cookie header ("a=1; b=2").
func cookieHeader(field string) string {
	var pairs []string
	for _, part := range strings.Split(field, ";") {
		part = strings.TrimSpace(part)
		name, value, hasValue := strings.Cut(part, "=")
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "", "domain", "path", "secure", "expires", "version", "max-age", "httponly", "samesite", "comment":
			continue
		}
		if !hasValue {
			continue
		}
		pairs = append(pairs, strings.TrimSpace(name)+"="+unquote(strings.TrimSpace(value)))
	}
	return strings.Join(pairs, "; ")
}

// unquote undoes the quoting of Python's SimpleCookie: "…" with \" \\ and
// \ooo octal escapes.
func unquote(v string) string {
	if len(v) < 2 || v[0] != '"' || v[len(v)-1] != '"' {
		return v
	}
	v = v[1 : len(v)-1]
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		if v[i] != '\\' || i+1 >= len(v) {
			b.WriteByte(v[i])
			continue
		}
		if i+3 < len(v) && isOctal(v[i+1]) && isOctal(v[i+2]) && isOctal(v[i+3]) {
			b.WriteByte((v[i+1]-'0')<<6 | (v[i+2]-'0')<<3 | (v[i+3] - '0'))
			i += 3
			continue
		}
		b.WriteByte(v[i+1])
		i++
	}
	return b.String()
}

func isOctal(c byte) bool { return c >= '0' && c <= '7' }

// ConfigureClient readies a client for the real servers: HTTP/1.1 only, so
// each connection is its own TCP connection (HTTP/2 would carry them all
// over one), with enough idle connections kept per host, and a timeout for
// response headers.
func ConfigureClient(c *http.Client) *http.Client {
	if t, ok := c.Transport.(*http.Transport); ok {
		t = t.Clone()
		t.ForceAttemptHTTP2 = false
		t.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
		t.MaxIdleConnsPerHost = 32
		t.ResponseHeaderTimeout = 30 * time.Second
		c = &http.Client{Transport: t, Timeout: c.Timeout, Jar: c.Jar}
	}
	return c
}
