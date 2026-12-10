package accel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Tuning. Each connection fetches pieces of at most chunkSize bytes, and at
// most a window of Connections+1 chunks is held in memory ahead of what
// yt-dlp has read.
var (
	chunkSize   int64 = 4 << 20
	minSplit    int64 = 512 << 10 // a piece with less than twice this left is not split
	splitAlign  int64 = 64 << 10
	blockSize         = 256 << 10
	stealAge          = 3 * time.Second // a connection is judged slow after this long
	stealIdle         = 2 * time.Second // … or when no data came for this long
	stealMin    int64 = 64 << 10
	slowBps           = 150 << 10 // below this for slowWindow: switch address
	slowWindow        = 8 * time.Second
	readTimeout       = 20 * time.Second
	probeBytes  int64 = 1 << 20
	probeTime         = 4 * time.Second
	waitTick          = 250 * time.Millisecond
)

var (
	errSlow    = errors.New("连接太慢")
	errNoRange = errors.New("服务器没有按分段返回")
	errShort   = errors.New("连接提前断开")
	errTaken   = errors.New("这一段已由其他连接接管")
)

type httpError struct{ code int }

func (e *httpError) Error() string { return fmt.Sprintf("HTTP %d", e.code) }

// stream is a format registered with the server.
type stream struct {
	client *http.Client
	name   string // the format id, for the log
	urls   []string
	header http.Header
	conns  int
	log    func(string)

	mu       sync.Mutex
	ranked   bool
	closed   bool
	sessions map[*session]struct{}
}

func (st *stream) close() {
	st.mu.Lock()
	st.closed = true
	for s := range st.sessions {
		s.cancel()
	}
	st.mu.Unlock()
}

// serve answers one request of yt-dlp for bytes [start, end) (end -1: to the
// end of the file).
func (st *stream) serve(w http.ResponseWriter, r *http.Request, start, end int64, ranged bool) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		http.Error(w, "stream closed", http.StatusGone)
		return
	}
	urls := slices.Clone(st.urls)
	rank := !st.ranked && len(urls) > 1
	st.ranked = true
	st.mu.Unlock()
	if rank {
		urls = st.rank(ctx, urls)
		st.mu.Lock()
		st.urls = urls
		st.mu.Unlock()
	}

	s := &session{st: st, ctx: ctx, cancel: cancel, urls: urls, wake: make(chan struct{})}
	st.mu.Lock()
	if st.sessions == nil {
		st.sessions = map[*session]struct{}{}
	}
	st.sessions[s] = struct{}{}
	st.mu.Unlock()
	defer func() {
		st.mu.Lock()
		delete(st.sessions, s)
		st.mu.Unlock()
	}()

	first, err := s.open(start, end)
	if err != nil {
		if ctx.Err() == nil {
			st.log(fmt.Sprintf("%s：连接失败：%v", st.name, err))
			http.Error(w, err.Error(), http.StatusBadGateway)
		}
		return
	}
	resp := first.resp
	switch resp.StatusCode {
	case http.StatusPartialContent:
		rs, _, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if !ok || rs != start || total <= 0 {
			first.close()
			http.Error(w, "unexpected Content-Range", http.StatusBadGateway)
			return
		}
		if end < 0 || end > total {
			end = total
		}
		h := w.Header()
		if ct := resp.Header.Get("Content-Type"); ct != "" {
			h.Set("Content-Type", ct)
		}
		h.Set("Accept-Ranges", "bytes")
		h.Set("Content-Length", strconv.FormatInt(end-start, 10))
		if ranged {
			h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end-1, total))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.WriteHeader(http.StatusOK)
		}
		if err := s.run(w, first, start, end, total); err != nil && ctx.Err() == nil {
			st.log(fmt.Sprintf("%s：%v，交给 yt-dlp 重试", st.name, err))
			panic(http.ErrAbortHandler) // yt-dlp sees a short read and resumes
		}
	case http.StatusOK:
		// The server ignores ranges: pass its whole response on, over one
		// connection. yt-dlp restarts from zero on a 200 to a range request.
		defer first.close()
		st.log(st.name + "：服务器不支持分段下载，改用单连接")
		for _, k := range []string{"Content-Type", "Content-Length"} {
			if v := resp.Header.Get(k); v != "" {
				w.Header().Set(k, v)
			}
		}
		w.WriteHeader(http.StatusOK)
		idle := time.AfterFunc(readTimeout, first.cancel)
		defer idle.Stop()
		_, _ = io.Copy(w, readerFunc(func(p []byte) (int, error) {
			n, err := resp.Body.Read(p)
			idle.Reset(readTimeout)
			return n, err
		}))
	default:
		// Errors (403, 404, 416…) go to yt-dlp as they are.
		defer first.close()
		for _, k := range []string{"Content-Type", "Content-Range"} {
			if v := resp.Header.Get(k); v != "" {
				w.Header().Set(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, io.LimitReader(resp.Body, 64<<10))
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// rank measures how fast each address delivers its first bytes and orders
// them fastest first; failed ones go last.
func (st *stream) rank(ctx context.Context, urls []string) []string {
	ctx, cancel := context.WithTimeout(ctx, probeTime+1500*time.Millisecond)
	defer cancel()
	speeds := make([]float64, len(urls))
	var wg sync.WaitGroup
	for i, u := range urls {
		speeds[i] = -1
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, err := st.request(ctx, u, 0, probeBytes)
			if err != nil {
				return
			}
			began := time.Now()
			resp, err := st.client.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
				return
			}
			buf := make([]byte, 64<<10)
			var got int64
			for got < probeBytes && time.Since(began) < probeTime {
				n, err := resp.Body.Read(buf)
				got += int64(n)
				if err != nil {
					break
				}
			}
			speeds[i] = float64(got) / max(time.Since(began).Seconds(), 1e-3)
		}()
	}
	wg.Wait()
	order := make([]int, len(urls))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return speeds[order[a]] > speeds[order[b]] })
	out := make([]string, len(urls))
	for i, k := range order {
		out[i] = urls[k]
	}
	if speeds[order[0]] > 0 {
		st.log(fmt.Sprintf("%s：%d 个下载地址测速，选用 %s（%.1f MB/s）", st.name, len(urls), host(out[0]), speeds[order[0]]/(1<<20)))
	}
	return out
}

func host(u string) string {
	if p, err := url.Parse(u); err == nil && p.Host != "" {
		return p.Host
	}
	return u
}

// request is a GET of bytes [start, end) of u with the format's headers.
func (st *stream) request(ctx context.Context, u string, start, end int64) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header = st.header.Clone()
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end-1))
	return req, nil
}

// upstream is an open response from the real server.
type upstream struct {
	resp   *http.Response
	url    int // index in session.urls
	cancel context.CancelFunc
}

func (u *upstream) close() {
	u.resp.Body.Close()
	u.cancel()
}

// session serves one request of yt-dlp: workers fetch pieces of the file
// over several connections into chunks, and the request handler writes the
// chunks out in order.
type session struct {
	st     *stream
	ctx    context.Context
	cancel context.CancelFunc
	urls   []string

	mu       sync.Mutex
	wake     chan struct{} // closed and replaced on every change
	pos      int64         // next byte to hand to yt-dlp
	end      int64
	total    int64
	next     int64 // first byte not in a chunk yet
	window   int64
	chunks   []*chunk // from pos on, in order
	alive    int
	err      error
	began    time.Time
	received int64
	splits   int
	steals   int
	switches int
}

// chunk is a part of the file held in memory until yt-dlp has read it.
type chunk struct {
	start, end int64
	buf        []byte
	pieces     []*piece // tile [start, end), by start
}

// ready is how many bytes from the start of the chunk are in.
func (c *chunk) ready() int64 {
	pos := c.start
	for _, p := range c.pieces {
		if p.start != pos {
			break
		}
		pos = p.pos()
		if p.remaining() > 0 {
			break
		}
	}
	return pos - c.start
}

func (c *chunk) insert(p *piece) {
	i := sort.Search(len(c.pieces), func(i int) bool { return c.pieces[i].start > p.start })
	c.pieces = slices.Insert(c.pieces, i, p)
}

// piece is the part of a chunk one connection fetches: [start, end), with
// done bytes in. writing is the end of the block being copied in, which a
// split must leave to it.
type piece struct {
	c          *chunk
	start, end int64
	done       int64
	writing    int64
	busy       bool
	began      time.Time
	last       time.Time
	recv       int64
	abort      context.CancelFunc // ends the connection fetching it
}

func (p *piece) pos() int64       { return p.start + p.done }
func (p *piece) remaining() int64 { return p.end - p.pos() }
func (p *piece) splittable() int64 {
	return p.end - max(p.pos(), p.writing)
}

func (s *session) broadcastLocked() {
	close(s.wake)
	s.wake = make(chan struct{})
}

// wait blocks until something changes, the session ends or d passes.
func (s *session) wait(d time.Duration) {
	s.mu.Lock()
	ch := s.wake
	s.mu.Unlock()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ch:
	case <-s.ctx.Done():
	case <-t.C:
	}
}

func (s *session) stoppingLocked() bool { return s.err != nil || s.ctx.Err() != nil }

func (s *session) fail(err error) {
	s.mu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.broadcastLocked()
	s.mu.Unlock()
	s.cancel()
}

// open sends the first request, for the first chunk, trying the addresses
// in turn while they fail.
func (s *session) open(start, end int64) (*upstream, error) {
	first := start + chunkSize
	if end >= 0 {
		first = min(first, end)
	}
	var lastErr error
	for i, u := range s.urls {
		ctx, cancel := context.WithCancel(s.ctx)
		req, err := s.st.request(ctx, u, start, first)
		if err != nil {
			cancel()
			lastErr = err
			continue
		}
		resp, err := s.st.client.Do(req)
		if err != nil {
			cancel()
			lastErr = err
			if s.ctx.Err() != nil {
				return nil, s.ctx.Err()
			}
			continue
		}
		up := &upstream{resp: resp, url: i, cancel: cancel}
		retry := resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound ||
			resp.StatusCode == http.StatusGone || resp.StatusCode >= 500
		if retry && i < len(s.urls)-1 {
			up.close()
			lastErr = &httpError{resp.StatusCode}
			continue
		}
		return up, nil
	}
	return nil, lastErr
}

// run fetches [start, end) of a file of total bytes and writes it to w;
// first is the open response for the first chunk.
func (s *session) run(w http.ResponseWriter, first *upstream, start, end, total int64) error {
	conns := max(1, min(s.st.conns, int((end-start)/minSplit)))
	s.mu.Lock()
	s.pos, s.next, s.end, s.total = start, start, end, total
	s.window = int64(conns+1) * chunkSize
	s.began = time.Now()
	p := s.newChunkLocked()
	s.alive = conns
	s.mu.Unlock()

	go s.worker(p, first)
	for i := 1; i < conns; i++ {
		go s.worker(nil, nil)
	}
	err := s.deliver(w)
	s.cancel()
	if err == nil {
		elapsed := time.Since(s.began).Seconds()
		s.mu.Lock()
		size, splits, steals, switches := end-start, s.splits, s.steals, s.switches
		s.mu.Unlock()
		if size >= 4<<20 {
			s.st.log(fmt.Sprintf("%s：多连接下载完成，%d 条连接，%.1f MB 用时 %.1f 秒（%.1f MB/s），%d 次拆分，%d 次接管，%d 次换地址",
				s.st.name, conns, float64(size)/(1<<20), elapsed, float64(size)/(1<<20)/max(elapsed, 1e-3), splits, steals, switches))
		}
	}
	return err
}

// deliver writes the chunks to w in order as their bytes come in.
func (s *session) deliver(w http.ResponseWriter) error {
	rc := http.NewResponseController(w)
	for {
		c, data, err := s.take()
		if err != nil || c == nil {
			return err
		}
		if _, err := w.Write(data); err != nil {
			return err
		}
		_ = rc.Flush()
		s.mu.Lock()
		s.pos += int64(len(data))
		if s.pos >= c.end {
			s.chunks = s.chunks[1:]
			s.broadcastLocked() // room in the window
		}
		s.mu.Unlock()
	}
}

// take waits for bytes to hand over: the next bytes of the first chunk, an
// error, or nothing (a nil chunk) when all are handed over.
func (s *session) take() (*chunk, []byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		switch {
		case s.err != nil:
			return nil, nil, s.err
		case s.ctx.Err() != nil:
			return nil, nil, s.ctx.Err()
		case s.pos >= s.end:
			return nil, nil, nil
		}
		if len(s.chunks) > 0 {
			c := s.chunks[0]
			if r := c.start + c.ready(); r > s.pos {
				return c, c.buf[s.pos-c.start : r-c.start], nil
			}
		}
		ch := s.wake
		s.mu.Unlock()
		select {
		case <-ch:
		case <-s.ctx.Done():
		}
		s.mu.Lock()
	}
}

func (s *session) newChunkLocked() *piece {
	end := min(s.next+chunkSize, s.end)
	c := &chunk{start: s.next, end: end, buf: make([]byte, end-s.next)}
	p := &piece{c: c, start: c.start, end: c.end, busy: true}
	c.pieces = []*piece{p}
	s.chunks = append(s.chunks, c)
	s.next = end
	return p
}

// claim finds work for a connection: a piece nobody fetches, a new chunk,
// the second half of the largest piece of the earliest chunk, or the rest
// of a piece whose connection fell behind. Nothing with wait set means
// check again later; nothing without it means the work is done.
func (s *session) claim() (p *piece, wait bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stoppingLocked() {
		return nil, false
	}
	busy := false
	for _, c := range s.chunks {
		for _, q := range c.pieces {
			if q.remaining() <= 0 {
				continue
			}
			if !q.busy {
				q.busy = true
				return q, false
			}
			busy = true
		}
	}
	if s.next < s.end && s.next-s.pos < s.window {
		return s.newChunkLocked(), false
	}
	if !busy && s.next >= s.end {
		return nil, false
	}
	if q := s.splitLocked(); q != nil {
		return q, false
	}
	if q := s.takeOverLocked(); q != nil {
		return q, false
	}
	return nil, true
}

func (s *session) splitLocked() *piece {
	for _, c := range s.chunks {
		for _, q := range c.pieces {
			left := q.splittable()
			if !q.busy || left < 2*minSplit {
				continue
			}
			cur := q.end - left
			mid := cur + left/2
			mid -= mid % splitAlign
			if mid <= cur {
				continue
			}
			np := &piece{c: c, start: mid, end: q.end, busy: true}
			q.end = mid // its connection stops at mid
			c.insert(np)
			s.splits++
			return np
		}
	}
	return nil
}

// takeOverLocked takes the rest of the piece of the connection that is far
// slower than the others, or got stuck, and ends that connection.
func (s *session) takeOverLocked() *piece {
	now := time.Now()
	elapsed := now.Sub(s.began).Seconds()
	if elapsed <= 0 {
		return nil
	}
	avg := float64(s.received) / elapsed / float64(max(1, s.alive))
	var worst *piece
	worstSpeed := 0.0
	for _, c := range s.chunks {
		for _, q := range c.pieces {
			if !q.busy || q.began.IsZero() || q.splittable() <= 0 {
				continue
			}
			age := now.Sub(q.began)
			if age < stealAge {
				continue
			}
			speed := float64(q.recv) / age.Seconds()
			idle := now.Sub(q.last) > stealIdle
			// A stuck connection loses its piece whatever is left of it; a
			// slow one only when enough is left to be worth a new request.
			slow := speed < avg/4 && q.splittable() >= stealMin
			if (idle || slow) && (worst == nil || speed < worstSpeed) {
				worst, worstSpeed = q, speed
			}
		}
	}
	if worst == nil {
		return nil
	}
	cur := worst.end - worst.splittable()
	np := &piece{c: worst.c, start: cur, end: worst.end, busy: true}
	worst.end = cur
	worst.c.insert(np)
	if worst.abort != nil {
		worst.abort()
	}
	s.steals++
	return np
}

func (s *session) release(p *piece) {
	s.mu.Lock()
	p.busy, p.began, p.abort = false, time.Time{}, nil
	s.broadcastLocked()
	s.mu.Unlock()
}

// worker is one connection: it claims pieces and fetches them until the
// work is done, the session ends or it gives up.
func (s *session) worker(p *piece, first *upstream) {
	counted := false
	defer func() {
		if first != nil {
			first.close()
		}
		s.mu.Lock()
		if !counted {
			s.alive--
		}
		if s.alive == 0 && s.err == nil && s.ctx.Err() == nil && s.pendingLocked() {
			s.err = errors.New("所有连接都断开了")
		}
		s.broadcastLocked()
		s.mu.Unlock()
	}()
	ui := 0
	if first != nil {
		ui = first.url
	}
	window := slowWindow
	failures, noRange := 0, 0
	for {
		if p == nil {
			var wait bool
			p, wait = s.claim()
			if p == nil {
				if !wait {
					return
				}
				s.wait(waitTick)
				continue
			}
		}
		got, err := s.fetch(p, ui%len(s.urls), first, window)
		first = nil
		s.release(p)
		p = nil
		if err == nil || errors.Is(err, errTaken) {
			failures, window = 0, slowWindow
			continue
		}
		s.mu.Lock()
		stopping := s.stoppingLocked()
		s.mu.Unlock()
		if stopping {
			return
		}
		switch {
		case errors.Is(err, errSlow):
			ui++
			window = min(window*2, 60*time.Second)
			s.mu.Lock()
			s.switches++
			s.mu.Unlock()
			continue
		case errors.Is(err, errNoRange):
			ui++
			if noRange++; noRange >= len(s.urls) {
				s.fail(err)
				return
			}
			continue
		}
		if got > 0 {
			failures = 0
		}
		failures++
		ui++
		code := 0
		var he *httpError
		if errors.As(err, &he) {
			code = he.code
		}
		s.mu.Lock()
		others := s.alive - 1
		if (failures >= 2 && (code == 403 || code == 429 || code == 503)) || failures >= 8 {
			if others > 0 { // the server dislikes this many connections: leave it to the rest
				s.alive--
				counted = true
				s.mu.Unlock()
				return
			}
			limit := 8
			if code == 403 || code == 404 || code == 410 {
				limit = 3
			}
			if failures >= limit {
				if s.err == nil {
					s.err = err
				}
				s.broadcastLocked()
				s.mu.Unlock()
				s.cancel()
				return
			}
		}
		s.mu.Unlock()
		s.wait(min(time.Duration(failures)*500*time.Millisecond, 3*time.Second))
	}
}

// pendingLocked reports whether bytes are left to fetch.
func (s *session) pendingLocked() bool {
	if s.next < s.end {
		return true
	}
	for _, c := range s.chunks {
		for _, q := range c.pieces {
			if q.remaining() > 0 {
				return true
			}
		}
	}
	return false
}

// fetch downloads the rest of p, until its end (which a split or a take-over
// may move closer). first, when set, is the response already open for it.
func (s *session) fetch(p *piece, ui int, first *upstream, window time.Duration) (int64, error) {
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	s.mu.Lock()
	start, end := p.pos(), p.end
	now := time.Now()
	p.began, p.last, p.recv, p.abort = now, now, 0, cancel
	s.mu.Unlock()
	if start >= end {
		return 0, nil
	}
	var resp *http.Response
	if first != nil {
		resp = first.resp
		context.AfterFunc(ctx, first.cancel)
	} else {
		req, err := s.st.request(ctx, s.urls[ui], start, end)
		if err != nil {
			return 0, err
		}
		if resp, err = s.st.client.Do(req); err != nil {
			return 0, s.taken(p, err)
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return 0, errNoRange
	}
	if resp.StatusCode != http.StatusPartialContent {
		return 0, &httpError{resp.StatusCode}
	}
	if rs, _, total, ok := parseContentRange(resp.Header.Get("Content-Range")); ok && (rs != start || total != s.total) {
		return 0, fmt.Errorf("服务器返回的分段位置不对（要 %d 起，给的是 %s）", start, resp.Header.Get("Content-Range"))
	}
	idle := time.AfterFunc(readTimeout, cancel)
	defer idle.Stop()

	buf := make([]byte, blockSize)
	var got, wBytes int64
	wStart := time.Now()
	for {
		n, rerr := resp.Body.Read(buf)
		idle.Reset(readTimeout)
		now := time.Now()
		if n > 0 {
			s.mu.Lock()
			wpos := p.pos()
			m := min(int64(n), min(p.end, end)-wpos)
			if m <= 0 {
				s.mu.Unlock()
				break // the rest of the piece went to another connection
			}
			p.writing = wpos + m
			s.mu.Unlock()
			copy(p.c.buf[wpos-p.c.start:], buf[:m])
			s.mu.Lock()
			p.writing = 0
			p.done += m
			p.recv += m
			p.last = now
			s.received += m
			s.broadcastLocked()
			full := p.pos() >= min(p.end, end)
			s.mu.Unlock()
			got += m
			wBytes += m
			if full {
				break
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				break
			}
			return got, s.taken(p, rerr)
		}
		if el := now.Sub(wStart); el >= window {
			if float64(wBytes)/el.Seconds() < float64(slowBps) && len(s.urls) > 1 {
				return got, errSlow
			}
			wStart, wBytes = now, 0
		}
	}
	s.mu.Lock()
	short := p.remaining() > 0 && p.pos() < end && !s.stoppingLocked()
	s.mu.Unlock()
	if short {
		return got, errShort
	}
	return got, nil
}

// taken turns the error of a connection whose piece was taken over (and so
// ended) into errTaken.
func (s *session) taken(p *piece, err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.remaining() <= 0 && !s.stoppingLocked() {
		return errTaken
	}
	return err
}

// parseContentRange reads "bytes A-B/T"; T "*" is unknown (0).
func parseContentRange(h string) (start, end, total int64, ok bool) {
	spec, found := strings.CutPrefix(strings.TrimSpace(h), "bytes ")
	if !found {
		return 0, 0, 0, false
	}
	rng, size, found := strings.Cut(spec, "/")
	if !found {
		return 0, 0, 0, false
	}
	a, b, found := strings.Cut(rng, "-")
	if !found {
		return 0, 0, 0, false
	}
	var err error
	if start, err = strconv.ParseInt(strings.TrimSpace(a), 10, 64); err != nil {
		return 0, 0, 0, false
	}
	if end, err = strconv.ParseInt(strings.TrimSpace(b), 10, 64); err != nil {
		return 0, 0, 0, false
	}
	if size = strings.TrimSpace(size); size != "*" {
		if total, err = strconv.ParseInt(size, 10, 64); err != nil {
			return 0, 0, 0, false
		}
	}
	return start, end, total, true
}
