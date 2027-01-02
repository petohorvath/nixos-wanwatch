package metrics

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync"
	"time"
)

// DefaultSocketMode is the file mode applied to the metrics socket
// when Server.Mode is zero. 0o660 lets the daemon's `wanwatch`
// group read it — Telegraf joins via supplementary group per
// docs/metrics.md.
const DefaultSocketMode os.FileMode = 0o660

// Server timeout and connection-cap defaults.
//   - ReadHeaderTimeout and ReadTimeout bound slow header and body
//     reads over the local Unix socket, where a normal bodyless
//     GET /metrics arrives in microseconds.
//   - WriteTimeout bounds writing the response so a client that stops
//     reading cannot pin a handler goroutine and connection
//     indefinitely, while leaving wide headroom over sub-millisecond
//     local scrapes.
//   - IdleTimeout lets Telegraf (default 10s scrape interval in
//     docs/metrics.md, 30s example in nixos/telegraf.nix) reuse
//     keep-alive connections across scrapes while reaping abandoned
//     idle connections.
//   - MaxConnections caps simultaneously accepted Unix-socket
//     connections, leaving headroom for Telegraf's reused connections,
//     additional scrapers, and manual curls while keeping excess
//     connections in the kernel backlog instead of consuming daemon
//     file descriptors.
const (
	defaultReadHeaderTimeout = 5 * time.Second
	defaultReadTimeout       = 10 * time.Second
	defaultWriteTimeout      = 10 * time.Second
	defaultIdleTimeout       = 60 * time.Second
	defaultMaxConnections    = 16
)

// defaultShutdownTimeout bounds how long Serve waits for in-flight
// scrapes to finish after ctx is cancelled. Prometheus scrapes are
// short (<1s typical) so 5s is generous.
const defaultShutdownTimeout = 5 * time.Second

// Server binds the metrics endpoint to a Unix domain socket. One
// per daemon instance — Serve blocks until ctx is cancelled, so
// the daemon usually runs it in its own goroutine.
type Server struct {
	// Socket is the filesystem path of the Unix socket — required.
	// Pre-existing files at this path are removed at Serve so a
	// stale socket from a crash doesn't block startup.
	Socket string
	// Mode is the chmod applied after bind. Zero → DefaultSocketMode.
	Mode os.FileMode
	// Handler is the HTTP handler mounted at /metrics — typically
	// Registry.Handler(). Required.
	Handler http.Handler

	// Unexported test overrides; zero values fall back to the package
	// default constants.
	readHeaderTimeout time.Duration
	readTimeout       time.Duration
	writeTimeout      time.Duration
	idleTimeout       time.Duration
	shutdownTimeout   time.Duration
	maxConnections    int
}

func (s *Server) httpServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: cmp.Or(s.readHeaderTimeout, defaultReadHeaderTimeout),
		ReadTimeout:       cmp.Or(s.readTimeout, defaultReadTimeout),
		WriteTimeout:      cmp.Or(s.writeTimeout, defaultWriteTimeout),
		IdleTimeout:       cmp.Or(s.idleTimeout, defaultIdleTimeout),
	}
}

// Serve listens on s.Socket and serves /metrics until ctx is
// cancelled or the listener errors. On ctx cancellation, in-flight
// requests get the shutdown bound to finish; any connections still
// active past that bound are force-closed. On a listener error, open
// connections are closed before Serve returns so a retry does not
// accumulate connections past the cap.
func (s *Server) Serve(ctx context.Context) error {
	if s.Socket == "" {
		return fmt.Errorf("metrics: Socket is empty")
	}
	if s.Handler == nil {
		return fmt.Errorf("metrics: Handler is nil")
	}
	mode := s.Mode
	if mode == 0 {
		mode = DefaultSocketMode
	}

	// Stale socket from a previous crash blocks bind with EADDRINUSE.
	// Remove unconditionally — operating-on-then-handling-error is
	// safer than pre-checking with os.Stat (TOCTOU).
	_ = os.Remove(s.Socket)

	listener, err := net.Listen("unix", s.Socket)
	if err != nil {
		return fmt.Errorf("metrics: listen %s: %w", s.Socket, err)
	}
	if err := os.Chmod(s.Socket, mode); err != nil {
		_ = listener.Close()
		return fmt.Errorf("metrics: chmod %s: %w", s.Socket, err)
	}
	return s.serveListener(ctx, listener)
}

func (s *Server) serveListener(ctx context.Context, listener net.Listener) error {
	limited := newLimitListener(listener, cmp.Or(s.maxConnections, defaultMaxConnections))

	mux := http.NewServeMux()
	mux.Handle("/metrics", s.Handler)
	srv := s.httpServer(mux)

	errCh := make(chan error, 1)
	go func() {
		err := srv.Serve(limited)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), cmp.Or(s.shutdownTimeout, defaultShutdownTimeout))
		defer cancel()
		if err := srv.Shutdown(shutCtx); err != nil {
			// Active connections did not drain within the shutdown
			// bound; force-close them so sockets and cap slots are
			// released promptly.
			_ = srv.Close()
		}
		// Joined with the cancellation, Serve's error still reads as an
		// orderly shutdown to the caller instead of being dropped.
		return errors.Join(ctx.Err(), <-errCh)
	case err := <-errCh:
		// Close connections accepted by this Serve call so a retry
		// cannot stack new connections on top of leaked ones.
		_ = srv.Close()
		return err
	}
}

// limitListener wraps a net.Listener so at most cap(sem) accepted
// connections are open simultaneously. Acquiring a slot before
// calling Accept keeps excess connections in the kernel listen
// backlog instead of allocating file descriptors in the daemon.
type limitListener struct {
	net.Listener
	sem       chan struct{}
	closeOnce sync.Once
	done      chan struct{}
}

func newLimitListener(l net.Listener, maxConns int) *limitListener {
	return &limitListener{
		Listener: l,
		sem:      make(chan struct{}, maxConns),
		done:     make(chan struct{}),
	}
}

func (l *limitListener) acquire() bool {
	select {
	case <-l.done:
		return false
	case l.sem <- struct{}{}:
		return true
	}
}

func (l *limitListener) release() {
	<-l.sem
}

func (l *limitListener) Accept() (net.Conn, error) {
	if !l.acquire() {
		return nil, net.ErrClosed
	}
	c, err := l.Listener.Accept()
	if err != nil {
		l.release()
		return nil, err
	}
	return &limitListenerConn{Conn: c, release: l.release}, nil
}

func (l *limitListener) Close() error {
	// Close the underlying listener before closing done so any
	// concurrent Accept that won the select against done sees an
	// already-closed listener and releases its slot immediately.
	err := l.Listener.Close()
	l.closeOnce.Do(func() { close(l.done) })
	return err
}

type limitListenerConn struct {
	net.Conn
	releaseOnce sync.Once
	release     func()
}

func (c *limitListenerConn) Close() error {
	// Close the descriptor before releasing the slot so the next
	// Accept cannot observe more than cap(sem) open descriptors.
	err := c.Conn.Close()
	c.releaseOnce.Do(c.release)
	return err
}
