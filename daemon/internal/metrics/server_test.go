package metrics

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// scrapeSocket opens a single HTTP scrape against `socket` and returns
// the body. Mirrors what Telegraf does — keeps the test honest
// about the Unix-socket wire path, not just the in-memory handler.
func scrapeSocket(socket string) (string, error) {
	tr := &http.Transport{
		DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
			return net.Dial("unix", socket)
		},
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{
		Transport: tr,
		Timeout:   2 * time.Second,
	}
	// The "host" portion is irrelevant for unix-socket dials.
	resp, err := client.Get("http://wanwatch/metrics")
	if err != nil {
		return "", fmt.Errorf("GET /metrics: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("status = %d, want 200", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("ReadAll: %w", err)
	}
	return string(body), nil
}

// dialUnix is scrapeSocket for a server that runServer reports as serving.
func dialUnix(t *testing.T, socket string) string {
	t.Helper()
	body, err := scrapeSocket(socket)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// runServer starts Serve in a goroutine, waits until it answers a
// scrape, and returns the cancel func + the goroutine's error
// channel. Callers cancel to stop and read errCh for the result.
//
// The socket file appears at Listen, before Serve applies Mode and
// before a stale file is replaced; only an answered scrape shows
// that Serve has finished both.
func runServer(t *testing.T, s *Server) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- s.Serve(ctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for {
		_, err := scrapeSocket(s.Socket)
		if err == nil {
			return cancel, errCh
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("server on %s never served: %v", s.Socket, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestServeBindsAndServes(t *testing.T) {
	t.Parallel()
	r := New()
	r.WanCarrier.WithLabelValues("primary").Set(1)

	socket := filepath.Join(t.TempDir(), "metrics.sock")
	s := &Server{Socket: socket, Handler: r.Handler()}
	cancel, errCh := runServer(t, s)

	body := dialUnix(t, socket)
	if !strings.Contains(body, `wanwatch_wan_carrier{wan="primary"} 1`) {
		t.Errorf("scrape body missing the recorded gauge; got:\n%s", body)
	}

	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Errorf("Serve = %v, want context.Canceled", err)
	}
}

func TestServeAppliesSocketMode(t *testing.T) {
	t.Parallel()
	socket := filepath.Join(t.TempDir(), "metrics.sock")
	s := &Server{Socket: socket, Handler: New().Handler(), Mode: 0o600}
	cancel, errCh := runServer(t, s)
	defer func() {
		cancel()
		<-errCh
	}()

	info, err := os.Stat(socket)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("socket mode = %o, want 0600", got)
	}
}

func TestServeRemovesStaleSocket(t *testing.T) {
	t.Parallel()
	// A stale file at Socket from a prior crash must not block the
	// listener bind — Serve removes it before listen.
	socket := filepath.Join(t.TempDir(), "metrics.sock")
	if err := os.WriteFile(socket, []byte("stale"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	s := &Server{Socket: socket, Handler: New().Handler()}
	cancel, errCh := runServer(t, s)
	defer func() {
		cancel()
		<-errCh
	}()
	// Reaching runServer's socket-poll loop means listen succeeded
	// despite the stale file — the bare assertion is enough.
}

func TestServeRejectsEmptySocket(t *testing.T) {
	t.Parallel()
	s := &Server{Handler: New().Handler()}
	err := s.Serve(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Socket is empty") {
		t.Errorf("Serve(empty socket) = %v, want 'Socket is empty'", err)
	}
}

func TestServeRejectsNilHandler(t *testing.T) {
	t.Parallel()
	s := &Server{Socket: filepath.Join(t.TempDir(), "m.sock")}
	err := s.Serve(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Handler is nil") {
		t.Errorf("Serve(nil handler) = %v, want 'Handler is nil'", err)
	}
}

// openKeepAliveConn dials socket, completes one HTTP/1.1 GET /metrics
// request without closing the connection, and returns the live
// connection plus its buffered reader so tests know the server has
// accepted it and transitioned it to idle keep-alive.
func openKeepAliveConn(t *testing.T, socket string) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.DialTimeout("unix", socket, 2*time.Second)
	if err != nil {
		t.Fatalf("Dial unix: %v", err)
	}
	if _, err := io.WriteString(conn, "GET /metrics HTTP/1.1\r\nHost: wanwatch\r\n\r\n"); err != nil {
		_ = conn.Close()
		t.Fatalf("write request: %v", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		_ = conn.Close()
		t.Fatalf("ReadResponse: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = conn.Close()
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	return conn, br
}

func TestServeClosesIdleKeepAliveConnections(t *testing.T) {
	t.Parallel()
	socket := filepath.Join(t.TempDir(), "metrics.sock")
	s := &Server{
		Socket:      socket,
		Handler:     New().Handler(),
		idleTimeout: 50 * time.Millisecond,
	}
	cancel, errCh := runServer(t, s)
	defer func() {
		cancel()
		<-errCh
	}()

	conn, br := openKeepAliveConn(t, socket)
	defer func() { _ = conn.Close() }()

	_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	_, err := br.ReadByte()
	if err == nil {
		t.Fatal("expected idle connection to close, got data")
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("idle connection stayed open past IdleTimeout: %v", err)
	}
}

func TestServeTimesOutSlowRequestReads(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		server  func(socket string) *Server
		payload string
		drain   bool
	}{
		{
			name: "slow request headers",
			server: func(socket string) *Server {
				return &Server{
					Socket:            socket,
					Handler:           New().Handler(),
					readHeaderTimeout: 50 * time.Millisecond,
					readTimeout:       2 * time.Second,
					idleTimeout:       5 * time.Second,
				}
			},
			payload: "GET /metrics HTTP/1.1\r\n",
		},
		{
			name: "slow request body",
			server: func(socket string) *Server {
				return &Server{
					Socket:            socket,
					Handler:           New().Handler(),
					readHeaderTimeout: 2 * time.Second,
					readTimeout:       50 * time.Millisecond,
					idleTimeout:       5 * time.Second,
				}
			},
			payload: "POST /metrics HTTP/1.1\r\nHost: wanwatch\r\nContent-Length: 10\r\n\r\n",
			drain:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			socket := filepath.Join(t.TempDir(), "metrics.sock")
			cancel, errCh := runServer(t, tc.server(socket))
			defer func() {
				cancel()
				<-errCh
			}()

			conn, err := net.DialTimeout("unix", socket, 2*time.Second)
			if err != nil {
				t.Fatalf("Dial unix: %v", err)
			}
			defer func() { _ = conn.Close() }()

			if _, err := io.WriteString(conn, tc.payload); err != nil {
				t.Fatalf("write payload: %v", err)
			}

			_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			br := bufio.NewReader(conn)
			if tc.drain {
				resp, err := http.ReadResponse(br, nil)
				if err == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				} else if errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("slow request stayed open past timeout: %v", err)
				}
			}

			_, err = br.ReadByte()
			if err == nil {
				t.Fatal("expected slow request connection to close, got data")
			}
			if errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("slow request stayed open past timeout: %v", err)
			}
		})
	}
}

func TestServeTimesOutUnreadResponse(t *testing.T) {
	t.Parallel()
	var stream atomic.Bool
	writeErrCh := make(chan error, 1)
	chunk := make([]byte, 64*1024)

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !stream.Load() {
			w.WriteHeader(http.StatusOK)
			return
		}
		// Write enough data to fill the kernel Unix-socket send buffer
		// so Write blocks until WriteTimeout expires while the peer
		// refuses to read.
		for range 256 {
			if _, err := w.Write(chunk); err != nil {
				writeErrCh <- err
				return
			}
		}
		writeErrCh <- nil
	})

	socket := filepath.Join(t.TempDir(), "metrics.sock")
	s := &Server{
		Socket:       socket,
		Handler:      handler,
		writeTimeout: 50 * time.Millisecond,
		idleTimeout:  5 * time.Second,
	}
	cancel, errCh := runServer(t, s)
	defer func() {
		cancel()
		<-errCh
	}()

	stream.Store(true)
	conn, err := net.DialTimeout("unix", socket, 2*time.Second)
	if err != nil {
		t.Fatalf("Dial unix: %v", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := io.WriteString(conn, "GET /metrics HTTP/1.1\r\nHost: wanwatch\r\n\r\n"); err != nil {
		t.Fatalf("write request: %v", err)
	}

	select {
	case err := <-writeErrCh:
		if err == nil {
			t.Fatal("handler finished writing 16 MiB without peer reading")
		}
		var netErr net.Error
		if !errors.As(err, &netErr) || !netErr.Timeout() {
			t.Fatalf("write error = %v, want timeout net.Error", err)
		}
	case <-time.After(500 * time.Millisecond):
		_ = conn.Close()
		<-writeErrCh
		t.Fatal("unread response blocked past WriteTimeout")
	}
}

func scrapeSocketWithTimeout(socket string, timeout time.Duration) error {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: timeout}
	resp, err := client.Get("http://wanwatch/metrics")
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status = %d, want 200", resp.StatusCode)
	}
	return nil
}

func TestServeCapsSimultaneousConnectionsAndRecovers(t *testing.T) {
	t.Parallel()
	socket := filepath.Join(t.TempDir(), "metrics.sock")
	s := &Server{
		Socket:         socket,
		Handler:        New().Handler(),
		maxConnections: 2,
		idleTimeout:    5 * time.Second,
	}
	cancel, errCh := runServer(t, s)
	defer func() {
		cancel()
		<-errCh
	}()

	// Hold both connection slots with established keep-alive connections.
	c1, _ := openKeepAliveConn(t, socket)
	defer func() { _ = c1.Close() }()
	c2, _ := openKeepAliveConn(t, socket)
	defer func() { _ = c2.Close() }()

	// A third connection must not be served while both slots are held.
	if err := scrapeSocketWithTimeout(socket, 80*time.Millisecond); err == nil {
		t.Fatal("third concurrent connection succeeded while connection cap (2) was held")
	}

	// Queue a scrape, then release one held connection: the server must
	// accept again and complete the queued scrape.
	queuedErr := make(chan error, 1)
	go func() {
		queuedErr <- scrapeSocketWithTimeout(socket, 2*time.Second)
	}()
	time.Sleep(20 * time.Millisecond)
	_ = c1.Close()

	if err := <-queuedErr; err != nil {
		t.Fatalf("queued scrape after releasing one slot failed: %v", err)
	}
}

func TestLimitListenerReleasesSlotExactlyOnce(t *testing.T) {
	t.Parallel()
	socket := filepath.Join(t.TempDir(), "limit.sock")
	raw, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	limited := newLimitListener(raw, 2)
	defer func() { _ = limited.Close() }()

	dial := func() net.Conn {
		t.Helper()
		c, err := net.DialTimeout("unix", socket, 2*time.Second)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		return c
	}

	// Fill both slots.
	client1 := dial()
	defer func() { _ = client1.Close() }()
	srv1, err := limited.Accept()
	if err != nil {
		t.Fatalf("Accept 1: %v", err)
	}

	client2 := dial()
	defer func() { _ = client2.Close() }()
	srv2, err := limited.Accept()
	if err != nil {
		t.Fatalf("Accept 2: %v", err)
	}
	defer func() { _ = srv2.Close() }()

	// A third client must remain unaccepted while both slots are held.
	client3 := dial()
	defer func() { _ = client3.Close() }()
	accept3 := make(chan net.Conn, 1)
	go func() {
		c, err := limited.Accept()
		if err == nil {
			accept3 <- c
		}
	}()
	select {
	case c := <-accept3:
		_ = c.Close()
		t.Fatal("Accept returned a third connection while cap (2) was full")
	case <-time.After(50 * time.Millisecond):
	}

	// Close srv1 twice: it must release only one slot, not two.
	_ = srv1.Close()
	_ = srv1.Close()

	var srv3 net.Conn
	select {
	case srv3 = <-accept3:
		defer func() { _ = srv3.Close() }()
	case <-time.After(2 * time.Second):
		t.Fatal("Accept did not unblock after closing srv1")
	}

	// Both slots are now occupied again (srv2 and srv3), so a fourth
	// connection must block until another slot is released.
	client4 := dial()
	defer func() { _ = client4.Close() }()
	accept4 := make(chan net.Conn, 1)
	go func() {
		c, err := limited.Accept()
		if err == nil {
			accept4 <- c
		}
	}()
	select {
	case c := <-accept4:
		_ = c.Close()
		t.Fatal("double Close released more than one slot")
	case <-time.After(50 * time.Millisecond):
	}

	_ = srv2.Close()
	select {
	case srv4 := <-accept4:
		_ = srv4.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("Accept did not unblock after closing srv2")
	}

	// Closing the listener twice must be safe and idempotent.
	_ = limited.Close()
	_ = limited.Close()
}

func TestServeSupportsKeepAliveReuseAndMultipleScrapers(t *testing.T) {
	t.Parallel()
	r := New()
	r.WanCarrier.WithLabelValues("primary").Set(1)

	socket := filepath.Join(t.TempDir(), "metrics.sock")
	s := &Server{Socket: socket, Handler: r.Handler()}
	cancel, errCh := runServer(t, s)
	defer func() {
		cancel()
		<-errCh
	}()

	// A persistent client (mirroring Telegraf) reuses one keep-alive
	// connection across consecutive scrapes.
	var dials atomic.Int32
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			dials.Add(1)
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
	}
	defer tr.CloseIdleConnections()
	persistent := &http.Client{Transport: tr, Timeout: 2 * time.Second}

	for i := range 3 {
		resp, err := persistent.Get("http://wanwatch/metrics")
		if err != nil {
			t.Fatalf("keep-alive scrape %d: %v", i, err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("keep-alive read %d: %v", i, err)
		}
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `wanwatch_wan_carrier{wan="primary"} 1`) {
			t.Fatalf("keep-alive scrape %d unexpected response: status=%d", i, resp.StatusCode)
		}
	}
	if got := dials.Load(); got != 1 {
		t.Errorf("keep-alive dial count = %d, want 1", got)
	}

	// Multiple distinct scrapers succeed concurrently.
	var wg sync.WaitGroup
	errs := make([]error, 3)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = scrapeSocketWithTimeout(socket, 2*time.Second)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("concurrent scraper %d failed: %v", i, err)
		}
	}
}

func TestServeShutsDownAtConnectionCap(t *testing.T) {
	t.Parallel()

	t.Run("idle connections at cap", func(t *testing.T) {
		t.Parallel()
		socket := filepath.Join(t.TempDir(), "metrics.sock")
		s := &Server{
			Socket:          socket,
			Handler:         New().Handler(),
			maxConnections:  2,
			idleTimeout:     10 * time.Second,
			shutdownTimeout: 500 * time.Millisecond,
		}
		cancel, errCh := runServer(t, s)

		c1, br1 := openKeepAliveConn(t, socket)
		defer func() { _ = c1.Close() }()
		c2, br2 := openKeepAliveConn(t, socket)
		defer func() { _ = c2.Close() }()

		cancel()
		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Serve = %v, want context.Canceled", err)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("Serve did not shut down while idle connections held the cap")
		}

		for i, pair := range []struct {
			c  net.Conn
			br *bufio.Reader
		}{{c1, br1}, {c2, br2}} {
			_ = pair.c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
			if _, err := pair.br.ReadByte(); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("idle conn %d stayed open after shutdown: err=%v", i, err)
			}
		}
	})

	t.Run("active connections at cap", func(t *testing.T) {
		t.Parallel()
		var block atomic.Bool
		started := make(chan struct{}, 2)
		release := make(chan struct{})
		defer close(release)

		handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if !block.Load() {
				w.WriteHeader(http.StatusOK)
				return
			}
			started <- struct{}{}
			<-release
			w.WriteHeader(http.StatusOK)
		})

		socket := filepath.Join(t.TempDir(), "metrics.sock")
		s := &Server{
			Socket:            socket,
			Handler:           handler,
			maxConnections:    2,
			readHeaderTimeout: 10 * time.Second,
			readTimeout:       10 * time.Second,
			writeTimeout:      10 * time.Second,
			idleTimeout:       10 * time.Second,
			shutdownTimeout:   80 * time.Millisecond,
		}
		cancel, errCh := runServer(t, s)

		block.Store(true)
		conns := make([]net.Conn, 2)
		for i := range conns {
			c, err := net.DialTimeout("unix", socket, 2*time.Second)
			if err != nil {
				t.Fatalf("Dial %d: %v", i, err)
			}
			defer func() { _ = c.Close() }()
			if _, err := io.WriteString(c, "GET /metrics HTTP/1.1\r\nHost: wanwatch\r\n\r\n"); err != nil {
				t.Fatalf("write %d: %v", i, err)
			}
			conns[i] = c
		}
		for range 2 {
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for active handlers to start")
			}
		}

		cancel()
		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Serve = %v, want context.Canceled", err)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("Serve did not finish within shutdownTimeout while active connections held the cap")
		}

		// Force-close after shutdownTimeout must tear down the stuck
		// peer sockets instead of leaking them.
		for i, c := range conns {
			_ = c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
			var buf [1]byte
			if _, err := c.Read(buf[:]); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("active conn %d stayed open after shutdownTimeout: err=%v", i, err)
			}
		}
	})
}
