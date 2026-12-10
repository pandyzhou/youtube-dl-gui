// Package accel downloads the direct (single file) formats of a video over
// several connections at once.
//
// yt-dlp downloads such a format over a single connection, which often stays
// far below the line's speed: servers limit each connection, and some CDN
// nodes are slow. The accelerator sits between yt-dlp and the server as a
// local HTTP server. Prepare rewrites yt-dlp's information dump (-J) so the
// chosen formats point at it; yt-dlp then downloads them with
// --load-info-json as usual, writing, resuming, merging and post-processing
// the files itself, while the accelerator fetches each format from the real
// server in pieces over several connections and hands yt-dlp the bytes in
// order.
//
// The way connections share the work follows link-downloader
// (github.com/MoyerZhang-Claude/link-downloader), itself after AB Download
// Manager: a connection that runs out of work splits the largest piece left
// and takes its second half, a connection that falls far behind the others
// has the rest of its piece taken over, and one that stays slow switches to
// the next of the format's addresses.
package accel

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// Server is the local HTTP server yt-dlp downloads the prepared formats
// from. Its methods are safe from any goroutine.
type Server struct {
	// Client returns the client for the real servers; it is asked once per
	// Prepare, so proxy changes apply to the next download.
	Client func() *http.Client

	mu      sync.Mutex
	addr    string
	streams map[string]*stream
	err     error
}

// New returns a server that is started on first use.
func New(client func() *http.Client) *Server {
	return &Server{Client: client, streams: map[string]*stream{}}
}

// start listens on a free local port, once.
func (s *Server) start() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.addr != "" || s.err != nil {
		return s.addr, s.err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		s.err = fmt.Errorf("无法启动多连接下载：%w", err)
		return "", s.err
	}
	s.addr = ln.Addr().String()
	go http.Serve(ln, s) //nolint:errcheck // runs for the life of the app
	return s.addr, nil
}

// register adds a stream and returns its address on the server.
func (s *Server) register(st *stream) (string, error) {
	addr, err := s.start()
	if err != nil {
		return "", err
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	token := hex.EncodeToString(b)
	s.mu.Lock()
	s.streams[token] = st
	s.mu.Unlock()
	return "http://" + addr + "/s/" + token, nil
}

// unregister removes streams and stops their transfers.
func (s *Server) unregister(tokens []string) {
	s.mu.Lock()
	var gone []*stream
	for _, t := range tokens {
		if st := s.streams[t]; st != nil {
			gone = append(gone, st)
			delete(s.streams, t)
		}
	}
	s.mu.Unlock()
	for _, st := range gone {
		st.close()
	}
}

// ServeHTTP answers yt-dlp's requests for a stream, with or without a Range.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(r.URL.Path, "/s/")
	s.mu.Lock()
	st := s.streams[token]
	s.mu.Unlock()
	if !ok || st == nil || r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	start, end, ranged, err := parseRange(r.Header.Get("Range"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusRequestedRangeNotSatisfiable)
		return
	}
	st.serve(w, r, start, end, ranged)
}

// parseRange reads "bytes=N-" or "bytes=N-M"; end is exclusive, -1 for the
// end of the file.
func parseRange(h string) (start, end int64, ranged bool, err error) {
	if h == "" {
		return 0, -1, false, nil
	}
	spec, ok := strings.CutPrefix(strings.TrimSpace(h), "bytes=")
	if !ok || strings.Contains(spec, ",") {
		return 0, 0, false, errors.New("unsupported range")
	}
	a, b, _ := strings.Cut(spec, "-")
	start, err = strconv.ParseInt(strings.TrimSpace(a), 10, 64)
	if err != nil || start < 0 {
		return 0, 0, false, errors.New("unsupported range")
	}
	end = -1
	if b = strings.TrimSpace(b); b != "" {
		last, err := strconv.ParseInt(b, 10, 64)
		if err != nil || last < start {
			return 0, 0, false, errors.New("unsupported range")
		}
		end = last + 1
	}
	return start, end, true, nil
}
