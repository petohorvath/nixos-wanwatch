package probe

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// fakeReply pairs an ICMP packet with the peer address ReadFrom returns.
type fakeReply struct {
	from net.Addr
	data []byte
}

// fakeConn is an in-memory pingConn. WriteTo records the outgoing
// bytes and, with echo set, queues the matching reply (echoing the
// request payload from the destination address, as a real kernel
// does); ReadFrom drains the reply queue. Read deadlines behave as
// on a real socket: a passed deadline fails ReadFrom even with a
// reply queued, ReadFrom with no reply queued blocks until the
// deadline, and a deadline moved while ReadFrom blocks takes effect
// at once.
type fakeConn struct {
	mu       sync.Mutex
	sent     [][]byte
	replies  []fakeReply
	echo     bool  // if set, WriteTo queues the echo reply for each request
	writeErr error // if set, WriteTo returns it
	// writeErrTo, if set, fails WriteTo to the listed addresses only.
	writeErrTo map[string]error
	// onWrite, if set, runs for each successful WriteTo and appends
	// any returned replies to the queue.
	onWrite  func(b []byte, dst net.Addr) []fakeReply
	readErr  error // if set, ReadFrom returns it instead of draining replies
	deadline time.Time
	moved    chan struct{} // closed and replaced by each SetReadDeadline
	// onSetReadDeadline, if set, runs once, at the start of the
	// first SetReadDeadline call and before its deadline is stored.
	onSetReadDeadline func()
	closed            bool
}

func (f *fakeConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.writeErr != nil {
		return 0, f.writeErr
	}
	if err := f.writeErrTo[addr.String()]; err != nil {
		return 0, err
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	f.sent = append(f.sent, cp)
	if f.echo {
		family := FamilyV4
		if b[0] == icmpv6EchoRequest {
			family = FamilyV6
		}
		ident := binary.BigEndian.Uint16(b[4:6])
		seq := binary.BigEndian.Uint16(b[6:8])
		f.replies = append(f.replies, fakeReply{
			from: addr,
			data: echoReplyFor(family, ident, seq, cp[8:]),
		})
		f.wakeLocked()
	}
	if f.onWrite != nil {
		if extra := f.onWrite(cp, addr); len(extra) > 0 {
			f.replies = append(f.replies, extra...)
			f.wakeLocked()
		}
	}
	return len(b), nil
}

func (f *fakeConn) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		f.mu.Lock()
		if f.readErr != nil {
			f.mu.Unlock()
			return 0, nil, f.readErr
		}
		if !f.deadline.IsZero() && !time.Now().Before(f.deadline) {
			f.mu.Unlock()
			return 0, nil, os.ErrDeadlineExceeded
		}
		if len(f.replies) > 0 {
			reply := f.replies[0]
			f.replies = f.replies[1:]
			n := copy(b, reply.data)
			f.mu.Unlock()
			return n, reply.from, nil
		}
		if f.moved == nil {
			f.moved = make(chan struct{})
		}
		moved := f.moved
		var expired <-chan time.Time
		if !f.deadline.IsZero() {
			timer := time.NewTimer(time.Until(f.deadline))
			defer timer.Stop()
			expired = timer.C
		}
		f.mu.Unlock()
		select {
		case <-expired:
		case <-moved:
		}
	}
}

func (f *fakeConn) SetReadDeadline(t time.Time) error {
	f.mu.Lock()
	hook := f.onSetReadDeadline
	f.onSetReadDeadline = nil
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deadline = t
	f.wakeLocked()
	return nil
}

// wakeLocked wakes a blocked ReadFrom. The caller holds f.mu.
func (f *fakeConn) wakeLocked() {
	if f.moved != nil {
		close(f.moved)
	}
	f.moved = make(chan struct{})
}

func (f *fakeConn) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *fakeConn) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func (f *fakeConn) queued() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.replies)
}

// dialer is a scripted dialFn: each call returns the next step,
// and the last step repeats.
type dialer struct {
	mu    sync.Mutex
	steps []dialStep
	calls int
}

type dialStep struct {
	conn    *fakeConn
	ifindex int
	err     error
}

func (d *dialer) dial(Family, string) (pingConn, int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	step := d.steps[min(d.calls, len(d.steps)-1)]
	d.calls++
	if step.err != nil {
		return nil, 0, step.err
	}
	return step.conn, step.ifindex, nil
}

func (d *dialer) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

// ifindexIs returns an ifindex lookup that reports the interface
// at index ifindex.
func ifindexIs(ifindex int) func(string) (int, error) {
	return func(string) (int, error) { return ifindex, nil }
}

// runUntil runs p over sock until a ProbeResult satisfies done,
// then cancels the run and checks that it stopped cleanly. It
// returns every ProbeResult received.
func runUntil(t *testing.T, p *Pinger, sock *socket, done func(ProbeResult) bool) []ProbeResult {
	t.Helper()
	out := make(chan ProbeResult)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- p.run(ctx, sock, out) }()

	var results []ProbeResult
	deadline := time.After(5 * time.Second)
	for {
		select {
		case r := <-out:
			results = append(results, r)
			if !done(r) {
				continue
			}
			cancel()
			if err := <-errCh; !errors.Is(err, context.Canceled) {
				t.Errorf("run err = %v, want context.Canceled", err)
			}
			return results
		case err := <-errCh:
			t.Fatalf("run returned %v before the expected ProbeResult", err)
		case <-deadline:
			cancel()
			<-errCh
			t.Fatalf("no expected ProbeResult within 5s; got %d results", len(results))
		}
	}
}

func newPinger(targets []string) *Pinger {
	return &Pinger{
		Wan:        "primary",
		Family:     FamilyV4,
		Interface:  "eth0",
		Targets:    targets,
		Ident:      0x1234,
		Interval:   10 * time.Millisecond,
		Timeout:    20 * time.Millisecond,
		WindowSize: 4,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func TestResolveTargetsAcceptsV4Literals(t *testing.T) {
	t.Parallel()
	p := newPinger([]string{"1.1.1.1", "8.8.8.8"})
	addrs, err := p.resolveTargets()
	if err != nil {
		t.Fatalf("resolveTargets: %v", err)
	}
	if len(addrs) != 2 {
		t.Errorf("len = %d, want 2", len(addrs))
	}
}

func TestResolveTargetsRejectsHostnames(t *testing.T) {
	t.Parallel()
	// docs/specs/daemon-config.md — probe.targets are IP literals; DNS happens at
	// config-render time, not in the daemon.
	p := newPinger([]string{"example.com"})
	if _, err := p.resolveTargets(); err == nil {
		t.Error("resolveTargets(hostname) = nil, want validation error")
	}
}

func TestResolveTargetsRejectsFamilyMismatch(t *testing.T) {
	t.Parallel()
	p := newPinger([]string{"2001:db8::1"}) // v6 ip, FamilyV4 default
	err := p.resolveTargets
	if _, gotErr := err(); gotErr == nil || !strings.Contains(gotErr.Error(), "not v4") {
		t.Errorf("resolveTargets(v6 under v4) = %v, want family-mismatch error", gotErr)
	}
}

func TestCycleRecordsRTTOnMatchedReply(t *testing.T) {
	t.Parallel()
	p := newPinger([]string{"1.1.1.1"})
	addrs, _ := p.resolveTargets()
	windows := map[string]*WindowStats{"1.1.1.1": mustNewWindow(t, p.WindowSize)}
	conn := &fakeConn{echo: true}

	buf := make([]byte, 1500)
	nextSeq, _, err := p.cycle(context.Background(), conn, addrs, windows, buf, 0)
	if err != nil {
		t.Fatalf("cycle: %v", err)
	}

	if nextSeq != 1 {
		t.Errorf("nextSeq = %d, want 1 (one target ⇒ one seq consumed)", nextSeq)
	}
	if windows["1.1.1.1"].Len() != 1 {
		t.Errorf("window len = %d, want 1", windows["1.1.1.1"].Len())
	}
	if lost, total := windows["1.1.1.1"].LossCounts(); lost != 0 || total != 1 {
		t.Errorf("loss = %d of %d, want 0 of 1 (reply was matched)", lost, total)
	}
}

func TestCycleSendsFreshNoncePayload(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		family  Family
		targets []string
	}{
		{"v4", FamilyV4, []string{"1.1.1.1", "8.8.8.8"}},
		{"v6", FamilyV6, []string{"2001:db8::1", "2001:db8::2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newPinger(tc.targets)
			p.Family = tc.family
			addrs, err := p.resolveTargets()
			if err != nil {
				t.Fatalf("resolveTargets: %v", err)
			}
			windows := map[string]*WindowStats{}
			for _, target := range p.Targets {
				windows[target] = mustNewWindow(t, p.WindowSize)
			}
			conn := &fakeConn{echo: true}
			buf := make([]byte, 1500)

			seq, _, err := p.cycle(context.Background(), conn, addrs, windows, buf, 0)
			if err != nil {
				t.Fatalf("cycle 1: %v", err)
			}
			if _, _, err := p.cycle(context.Background(), conn, addrs, windows, buf, seq); err != nil {
				t.Fatalf("cycle 2: %v", err)
			}

			if len(conn.sent) != 4 {
				t.Fatalf("sent %d requests, want 4", len(conn.sent))
			}
			seen := make(map[string]struct{}, len(conn.sent))
			for i, pkt := range conn.sent {
				if len(pkt) != 8+nonceSize {
					t.Fatalf("req %d len = %d, want %d", i, len(pkt), 8+nonceSize)
				}
				payload := pkt[8:]
				if bytes.Equal(payload, make([]byte, nonceSize)) {
					t.Errorf("req %d nonce is all zeros", i)
				}
				if _, dup := seen[string(payload)]; dup {
					t.Errorf("req %d reused nonce %x", i, payload)
				}
				seen[string(payload)] = struct{}{}
				if tc.family == FamilyV4 {
					if csum := internetChecksum(pkt); csum != 0 {
						t.Errorf("req %d v4 checksum = %#x, want 0", i, csum)
					}
				} else if csum := binary.BigEndian.Uint16(pkt[2:4]); csum != 0 {
					t.Errorf("req %d v6 checksum field = %#x, want 0", i, csum)
				}
			}
			for _, target := range p.Targets {
				if lost, total := windows[target].LossCounts(); lost != 0 || total != 2 {
					t.Errorf("%s loss = %d of %d, want 0 of 2", target, lost, total)
				}
			}
		})
	}
}

func TestCycleRecordsLossOnNoReply(t *testing.T) {
	t.Parallel()
	p := newPinger([]string{"1.1.1.1"})
	addrs, _ := p.resolveTargets()
	windows := map[string]*WindowStats{"1.1.1.1": mustNewWindow(t, p.WindowSize)}
	conn := &fakeConn{} // no replies queued

	buf := make([]byte, 1500)
	if _, _, err := p.cycle(context.Background(), conn, addrs, windows, buf, 0); err != nil {
		t.Fatalf("cycle: %v", err)
	}

	if lost, total := windows["1.1.1.1"].LossCounts(); lost != 1 || total != 1 {
		t.Errorf("loss = %d of %d, want 1 of 1 (no reply ⇒ lost)", lost, total)
	}
}

// TestCycleCreditsEachTarget pins how one cycle with several Targets
// credits replies: by sequence number, to the Target that was sent
// that sequence, whatever order replies arrive in, across the uint16
// wrap, at most once per sequence, and with a failed send recorded as
// that Target's loss alone.
func TestCycleCreditsEachTarget(t *testing.T) {
	t.Parallel()
	type counts struct{ lost, total int }
	for _, tc := range []struct {
		name string
		// startSeq is the first sequence the cycle sends; 1.1.1.1
		// gets startSeq and 8.8.8.8 startSeq+1.
		startSeq   uint16
		replies    []uint16
		writeErrTo map[string]error
		want       map[string]counts
		wantSeq    uint16
		wantFailed bool
	}{
		{
			name:    "both reply, in send order",
			replies: []uint16{0, 1},
			want:    map[string]counts{"1.1.1.1": {0, 1}, "8.8.8.8": {0, 1}},
			wantSeq: 2,
		},
		{
			name:    "both reply, out of order",
			replies: []uint16{1, 0},
			want:    map[string]counts{"1.1.1.1": {0, 1}, "8.8.8.8": {0, 1}},
			wantSeq: 2,
		},
		{
			name:    "only the second Target replies",
			replies: []uint16{1},
			want:    map[string]counts{"1.1.1.1": {1, 1}, "8.8.8.8": {0, 1}},
			wantSeq: 2,
		},
		{
			name:     "sequence wraps inside the cycle",
			startSeq: 65535,
			replies:  []uint16{0},
			want:     map[string]counts{"1.1.1.1": {1, 1}, "8.8.8.8": {0, 1}},
			wantSeq:  1,
		},
		{
			name:    "duplicate reply counts once",
			replies: []uint16{0, 0},
			want:    map[string]counts{"1.1.1.1": {0, 1}, "8.8.8.8": {1, 1}},
			wantSeq: 2,
		},
		{
			name:       "one send fails",
			replies:    []uint16{1},
			writeErrTo: map[string]error{"1.1.1.1": unix.ENETUNREACH},
			want:       map[string]counts{"1.1.1.1": {1, 1}, "8.8.8.8": {0, 1}},
			wantSeq:    2,
			wantFailed: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newPinger([]string{"1.1.1.1", "8.8.8.8"})
			addrs, err := p.resolveTargets()
			if err != nil {
				t.Fatalf("resolveTargets: %v", err)
			}
			windows := map[string]*WindowStats{}
			for _, target := range p.Targets {
				windows[target] = mustNewWindow(t, p.WindowSize)
			}
			bySeq := make(map[uint16]fakeReply)
			conn := &fakeConn{
				writeErrTo: tc.writeErrTo,
				onWrite: func(b []byte, dst net.Addr) []fakeReply {
					seq := binary.BigEndian.Uint16(b[6:8])
					bySeq[seq] = fakeReply{
						from: dst,
						data: echoReplyFor(p.Family, p.Ident, seq, b[8:]),
					}
					return nil
				},
			}
			conn.onSetReadDeadline = func() {
				conn.mu.Lock()
				defer conn.mu.Unlock()
				for _, seq := range tc.replies {
					if r, ok := bySeq[seq]; ok {
						conn.replies = append(conn.replies, r)
					}
				}
			}

			nextSeq, sendFailed, err := p.cycle(context.Background(), conn, addrs, windows, make([]byte, 1500), tc.startSeq)
			if err != nil {
				t.Fatalf("cycle: %v", err)
			}

			if nextSeq != tc.wantSeq {
				t.Errorf("nextSeq = %d, want %d", nextSeq, tc.wantSeq)
			}
			if sendFailed != tc.wantFailed {
				t.Errorf("sendFailed = %v, want %v", sendFailed, tc.wantFailed)
			}
			for target, want := range tc.want {
				if lost, total := windows[target].LossCounts(); lost != want.lost || total != want.total {
					t.Errorf("%s loss = %d of %d, want %d of %d", target, lost, total, want.lost, want.total)
				}
			}
		})
	}
}

func TestCycleIgnoresWrongIdent(t *testing.T) {
	t.Parallel()
	// Reply from another pinger (different Ident) must not be
	// consumed as ours — would mis-attribute RTT.
	p := newPinger([]string{"1.1.1.1"})
	addrs, _ := p.resolveTargets()
	windows := map[string]*WindowStats{"1.1.1.1": mustNewWindow(t, p.WindowSize)}
	conn := &fakeConn{
		onWrite: func(b []byte, dst net.Addr) []fakeReply {
			seq := binary.BigEndian.Uint16(b[6:8])
			return []fakeReply{{
				from: dst,
				data: echoReplyFor(p.Family, p.Ident^0xFFFF, seq, b[8:]),
			}}
		},
	}

	buf := make([]byte, 1500)
	if _, _, err := p.cycle(context.Background(), conn, addrs, windows, buf, 0); err != nil {
		t.Fatalf("cycle: %v", err)
	}

	if lost, total := windows["1.1.1.1"].LossCounts(); lost != 1 || total != 1 {
		t.Errorf("loss = %d of %d, want 1 of 1 (stranger reply must be ignored)", lost, total)
	}
}

// TestCycleValidatesReplySourceAndNonce pins the reply-matching rules
// for both Families: a reply counts only when ident, seq, source IP,
// and exact nonce payload all match a pending request; any reply that
// fails a check is ignored and leaves the pending entry intact so a
// genuine reply arriving later in the same cycle still counts.
func TestCycleValidatesReplySourceAndNonce(t *testing.T) {
	t.Parallel()
	type familyFixture struct {
		name      string
		family    Family
		target    string
		wrongSrc  net.Addr
		kernelSrc net.Addr // simulates Linux ReadFrom IP representation
	}
	families := []familyFixture{
		{
			name:      "v4",
			family:    FamilyV4,
			target:    "1.1.1.1",
			wrongSrc:  &net.IPAddr{IP: net.IPv4(8, 8, 8, 8)},
			kernelSrc: &net.IPAddr{IP: net.IP{1, 1, 1, 1}}, // 4-byte slice as ReadFrom returns
		},
		{
			name:      "v6",
			family:    FamilyV6,
			target:    "2001:db8::1",
			wrongSrc:  &net.IPAddr{IP: net.ParseIP("2001:db8::2")},
			kernelSrc: &net.IPAddr{IP: net.ParseIP("2001:db8::1"), Zone: "eth0"},
		},
	}

	type testCase struct {
		name       string
		makeReply  func(fx familyFixture, ident, seq uint16, nonce []byte) fakeReply
		wantAccept bool
	}

	cases := []testCase{
		{
			name: "genuine reply",
			makeReply: func(fx familyFixture, ident, seq uint16, nonce []byte) fakeReply {
				return fakeReply{from: fx.kernelSrc, data: echoReplyFor(fx.family, ident, seq, nonce)}
			},
			wantAccept: true,
		},
		{
			name: "wrong source with matching nonce",
			makeReply: func(fx familyFixture, ident, seq uint16, nonce []byte) fakeReply {
				return fakeReply{from: fx.wrongSrc, data: echoReplyFor(fx.family, ident, seq, nonce)}
			},
			wantAccept: false,
		},
		{
			name: "nil source address",
			makeReply: func(fx familyFixture, ident, seq uint16, nonce []byte) fakeReply {
				return fakeReply{from: nil, data: echoReplyFor(fx.family, ident, seq, nonce)}
			},
			wantAccept: false,
		},
		{
			name: "non-IPAddr source address",
			makeReply: func(fx familyFixture, ident, seq uint16, nonce []byte) fakeReply {
				return fakeReply{from: &net.UDPAddr{IP: net.ParseIP(fx.target), Port: 0}, data: echoReplyFor(fx.family, ident, seq, nonce)}
			},
			wantAccept: false,
		},
		{
			name: "wrong nonce (one bit flipped)",
			makeReply: func(fx familyFixture, ident, seq uint16, nonce []byte) fakeReply {
				bad := append([]byte(nil), nonce...)
				bad[len(bad)-1] ^= 0x01
				return fakeReply{from: fx.kernelSrc, data: echoReplyFor(fx.family, ident, seq, bad)}
			},
			wantAccept: false,
		},
		{
			name: "missing payload",
			makeReply: func(fx familyFixture, ident, seq uint16, _ []byte) fakeReply {
				return fakeReply{from: fx.kernelSrc, data: echoReplyFor(fx.family, ident, seq, nil)}
			},
			wantAccept: false,
		},
		{
			name: "truncated payload",
			makeReply: func(fx familyFixture, ident, seq uint16, nonce []byte) fakeReply {
				return fakeReply{from: fx.kernelSrc, data: echoReplyFor(fx.family, ident, seq, nonce[:nonceSize-1])}
			},
			wantAccept: false,
		},
		{
			name: "oversized payload (one extra byte)",
			makeReply: func(fx familyFixture, ident, seq uint16, nonce []byte) fakeReply {
				over := append(append([]byte(nil), nonce...), 0x00)
				return fakeReply{from: fx.kernelSrc, data: echoReplyFor(fx.family, ident, seq, over)}
			},
			wantAccept: false,
		},
		{
			name: "oversized payload (fills receive buffer)",
			makeReply: func(fx familyFixture, ident, seq uint16, nonce []byte) fakeReply {
				over := make([]byte, 1500)
				copy(over, nonce)
				return fakeReply{from: fx.kernelSrc, data: echoReplyFor(fx.family, ident, seq, over)}
			},
			wantAccept: false,
		},
	}

	runValidationCycle := func(t *testing.T, fx familyFixture, onWrite func(b []byte, dst net.Addr) []fakeReply) (*WindowStats, *fakeConn) {
		t.Helper()
		p := newPinger([]string{fx.target})
		p.Family = fx.family
		addrs, err := p.resolveTargets()
		if err != nil {
			t.Fatalf("resolveTargets: %v", err)
		}
		windows := map[string]*WindowStats{fx.target: mustNewWindow(t, p.WindowSize)}
		conn := &fakeConn{onWrite: onWrite}
		if _, _, err := p.cycle(context.Background(), conn, addrs, windows, make([]byte, 1500), 0); err != nil {
			t.Fatalf("cycle: %v", err)
		}
		return windows[fx.target], conn
	}

	for _, fx := range families {
		t.Run(fx.name, func(t *testing.T) {
			t.Parallel()
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					t.Parallel()
					w, _ := runValidationCycle(t, fx, func(b []byte, _ net.Addr) []fakeReply {
						ident := binary.BigEndian.Uint16(b[4:6])
						seq := binary.BigEndian.Uint16(b[6:8])
						return []fakeReply{tc.makeReply(fx, ident, seq, b[8:])}
					})

					wantLost := 1
					if tc.wantAccept {
						wantLost = 0
					}
					if lost, total := w.LossCounts(); lost != wantLost || total != 1 {
						t.Errorf("loss = %d of %d, want %d of 1", lost, total, wantLost)
					}
				})

				if tc.wantAccept {
					continue
				}
				t.Run(tc.name+"_followed_by_genuine", func(t *testing.T) {
					t.Parallel()
					w, conn := runValidationCycle(t, fx, func(b []byte, _ net.Addr) []fakeReply {
						ident := binary.BigEndian.Uint16(b[4:6])
						seq := binary.BigEndian.Uint16(b[6:8])
						invalid := tc.makeReply(fx, ident, seq, b[8:])
						genuine := fakeReply{
							from: fx.kernelSrc,
							data: echoReplyFor(fx.family, ident, seq, b[8:]),
						}
						return []fakeReply{invalid, genuine}
					})

					if lost, total := w.LossCounts(); lost != 0 || total != 1 {
						t.Errorf("loss = %d of %d, want 0 of 1 (invalid reply must leave pending entry for genuine reply)", lost, total)
					}
					if conn.queued() != 0 {
						t.Errorf("queued replies left = %d, want 0", conn.queued())
					}
				})
			}
		})
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// TestRunFailsOnRandomReadError verifies that a failure to read a
// fresh nonce stops the Pinger without sending any echo request or
// falling back to a predictable payload.
func TestRunFailsOnRandomReadError(t *testing.T) {
	t.Parallel()
	boom := errors.New("entropy unavailable")
	cases := []struct {
		name    string
		targets []string
		reader  io.Reader
		wantErr error
	}{
		{
			name:    "read error",
			targets: []string{"1.1.1.1"},
			reader:  errReader{err: boom},
			wantErr: boom,
		},
		{
			name:    "empty reader (EOF)",
			targets: []string{"1.1.1.1"},
			reader:  bytes.NewReader(nil),
			wantErr: io.EOF,
		},
		{
			name:    "short read",
			targets: []string{"1.1.1.1"},
			reader:  bytes.NewReader(make([]byte, nonceSize-1)),
			wantErr: io.ErrUnexpectedEOF,
		},
		{
			name:    "second target short read sends nothing",
			targets: []string{"1.1.1.1", "8.8.8.8"},
			reader:  bytes.NewReader(make([]byte, nonceSize+4)),
			wantErr: io.ErrUnexpectedEOF,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newPinger(tc.targets)
			p.randReader = tc.reader
			conn := &fakeConn{echo: true}
			d := &dialer{steps: []dialStep{{conn: conn, ifindex: 1}}}
			sock := p.newSocket(d.dial, ifindexIs(1))
			out := make(chan ProbeResult, 4)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			err := p.run(ctx, sock, out)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("run err = %v, want %v", err, tc.wantErr)
			}
			conn.mu.Lock()
			sent := len(conn.sent)
			conn.mu.Unlock()
			if sent != 0 {
				t.Errorf("sent %d packets after nonce read failure, want 0", sent)
			}
			if got := len(out); got != 0 {
				t.Errorf("emitted %d ProbeResults after nonce read failure, want 0", got)
			}
		})
	}
}

func TestRunEmitsProbeResultPerCycle(t *testing.T) {
	t.Parallel()
	p := newPinger([]string{"1.1.1.1"})
	p.Interval = 5 * time.Millisecond
	d := &dialer{steps: []dialStep{{conn: &fakeConn{}, ifindex: 1}}} // all cycles Lost — fine
	sock := p.newSocket(d.dial, ifindexIs(1))

	results := runUntil(t, p, sock, func(ProbeResult) bool { return true })
	if r := results[0]; r.Wan != "primary" || r.Family != FamilyV4 {
		t.Errorf("result = %+v, want primary/v4", r)
	}
}

// echoReplyFor constructs an ICMP echo-reply with the given ident,
// seq, and payload. Tests use it to feed the fakeConn's reply queue —
// mirrors what a kernel would return.
func echoReplyFor(family Family, ident, seq uint16, payload []byte) []byte {
	replyType := byte(icmpv4EchoReply)
	if family == FamilyV6 {
		replyType = icmpv6EchoReply
	}
	b := make([]byte, 8+len(payload))
	b[0] = replyType
	b[1] = 0
	// Checksum bytes 2-3 left zero; ParseEchoReply doesn't verify
	// checksum.
	binary.BigEndian.PutUint16(b[4:6], ident)
	binary.BigEndian.PutUint16(b[6:8], seq)
	copy(b[8:], payload)
	return b
}

// TestWrapBindErrorNilPassthrough: nil in, nil out — no surprise.
func TestWrapBindErrorNilPassthrough(t *testing.T) {
	t.Parallel()
	if err := wrapBindError(nil); err != nil {
		t.Errorf("wrapBindError(nil) = %v, want nil", err)
	}
}

// TestWrapBindErrorWrapsEPERM: the production case — operator
// forgot to grant CAP_NET_RAW. wrapBindError must wrap the EPERM
// with a hint that names the missing capability, while still
// chaining the original error via %w so callers can `errors.Is`.
func TestWrapBindErrorWrapsEPERM(t *testing.T) {
	t.Parallel()
	err := wrapBindError(unix.EPERM)
	if err == nil {
		t.Fatal("wrapBindError(EPERM) = nil, want non-nil")
	}
	if !errors.Is(err, unix.EPERM) {
		t.Errorf("errors.Is(_, EPERM) = false; want chain via %%w")
	}
	if !strings.Contains(err.Error(), "CAP_NET_RAW") {
		t.Errorf("err = %q, want operator-facing CAP_NET_RAW hint", err.Error())
	}
}

// TestWrapBindErrorPassesThroughOther: a non-EPERM error must
// reach the caller as-is — the CAP_NET_RAW hint would mislead
// when the failure is, say, ENODEV.
func TestWrapBindErrorPassesThroughOther(t *testing.T) {
	t.Parallel()
	err := wrapBindError(unix.ENODEV)
	if !errors.Is(err, unix.ENODEV) {
		t.Errorf("err = %v, want ENODEV passthrough", err)
	}
	if strings.Contains(err.Error(), "CAP_NET_RAW") {
		t.Errorf("err = %q, must not carry the CAP_NET_RAW hint for non-EPERM", err.Error())
	}
}

// TestDialICMPViaV4PicksIP4ICMP: the v4/v6 network-string branch
// is the only logic in dialICMP that isn't a syscall — pin it.
func TestDialICMPViaV4PicksIP4ICMP(t *testing.T) {
	t.Parallel()
	var gotNetwork string
	listen := func(network, _ string) (net.PacketConn, error) {
		gotNetwork = network
		return nil, errors.New("intentional")
	}
	_, _, _ = dialICMPVia(FamilyV4, "eth0", listen, nil)
	if gotNetwork != "ip4:icmp" {
		t.Errorf("v4 → network = %q, want ip4:icmp", gotNetwork)
	}
}

func TestDialICMPViaV6PicksIP6ICMP(t *testing.T) {
	t.Parallel()
	var gotNetwork string
	listen := func(network, _ string) (net.PacketConn, error) {
		gotNetwork = network
		return nil, errors.New("intentional")
	}
	_, _, _ = dialICMPVia(FamilyV6, "eth0", listen, nil)
	if gotNetwork != "ip6:ipv6-icmp" {
		t.Errorf("v6 → network = %q, want ip6:ipv6-icmp", gotNetwork)
	}
}

// TestDialICMPViaPropagatesListenError: a listen failure must
// bubble up unwrapped — the caller's error context already names
// the family and interface in the outer fmt.Errorf in Pinger.Run.
func TestDialICMPViaPropagatesListenError(t *testing.T) {
	t.Parallel()
	want := errors.New("listen exploded")
	listen := func(string, string) (net.PacketConn, error) { return nil, want }
	_, _, err := dialICMPVia(FamilyV4, "eth0", listen, nil)
	if !errors.Is(err, want) {
		t.Errorf("err = %v, want listen error passthrough", err)
	}
}

// TestDialICMPViaRejectsNonIPConn: a packet conn that isn't a
// *net.IPConn would not expose SyscallConn → SO_BINDTODEVICE
// wouldn't work. dialICMP must close it and return a typed error
// so the failure mode is greppable in logs.
func TestDialICMPViaRejectsNonIPConn(t *testing.T) {
	t.Parallel()
	fake := &nonIPConn{}
	listen := func(string, string) (net.PacketConn, error) { return fake, nil }
	bind := func(*net.IPConn, string) (int, error) {
		t.Fatal("bind called despite type-assert failure")
		return 0, nil
	}
	_, _, err := dialICMPVia(FamilyV4, "eth0", listen, bind)
	if err == nil {
		t.Fatal("dialICMPVia(non-IPConn) = nil err, want type-assert failure")
	}
	if !strings.Contains(err.Error(), "*net.IPConn") {
		t.Errorf("err = %q, want it to name the expected concrete type", err.Error())
	}
	if !fake.closed {
		t.Error("non-IPConn was not closed")
	}
}

// TestDialICMPViaPropagatesBindError: a bind failure means the
// conn must be closed (no socket leak) and the bind err
// surfaced to the caller unchanged.
func TestDialICMPViaPropagatesBindError(t *testing.T) {
	t.Parallel()
	// Bypass: we can't construct a conn *net.IPConn without
	// opening a socket. Use a conn loopback UDP4 conn (no
	// privilege needed) and verify the path closes it on bind
	// failure. Skip on platforms where UDP isn't a *net.IPConn —
	// but on Linux, "udp4" returns *net.UDPConn, not *IPConn.
	// To genuinely test the bind-error path we need a conn
	// *net.IPConn; try the cheapest one we can open without
	// CAP_NET_RAW: there isn't one. So we drive the seam by
	// having `listen` return a *net.IPConn that's already been
	// closed — Control on it will fail, but that's
	// bindToDevice's path, not dialICMPVia's. The seam-injected
	// bindFn is the right substitution.
	bindErr := errors.New("bind exploded")
	// We still need a conn *net.IPConn to satisfy the type-assert
	// inside dialICMPVia. Open an unprivileged one against a
	// known-good address.
	conn, err := net.ListenIP("ip4:icmp", &net.IPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Skipf("ListenIP requires CAP_NET_RAW: %v", err)
	}
	defer func() { _ = conn.Close() }()

	listen := func(string, string) (net.PacketConn, error) { return conn, nil }
	bind := func(*net.IPConn, string) (int, error) { return 0, bindErr }
	_, _, gotErr := dialICMPVia(FamilyV4, "eth0", listen, bind)
	if !errors.Is(gotErr, bindErr) {
		t.Errorf("err = %v, want bind-error passthrough", gotErr)
	}
}

// nonIPConn is a net.PacketConn that is not a *net.IPConn — used
// to drive dialICMPVia's type-assert failure branch.
type nonIPConn struct {
	closed bool
}

func (n *nonIPConn) ReadFrom([]byte) (int, net.Addr, error) { return 0, nil, nil }
func (n *nonIPConn) WriteTo([]byte, net.Addr) (int, error)  { return 0, nil }
func (n *nonIPConn) Close() error                           { n.closed = true; return nil }
func (n *nonIPConn) LocalAddr() net.Addr                    { return nil }
func (n *nonIPConn) SetDeadline(time.Time) error            { return nil }
func (n *nonIPConn) SetReadDeadline(time.Time) error        { return nil }
func (n *nonIPConn) SetWriteDeadline(time.Time) error       { return nil }

// TestCycleRecordsLossOnSendFailure: when WriteTo fails the target
// is recorded as lost directly — no reply can come — without
// waiting out the read window.
func TestCycleRecordsLossOnSendFailure(t *testing.T) {
	t.Parallel()
	p := newPinger([]string{"1.1.1.1"})
	addrs, _ := p.resolveTargets()
	windows := map[string]*WindowStats{"1.1.1.1": mustNewWindow(t, p.WindowSize)}
	conn := &fakeConn{writeErr: errors.New("sendto: network is down")}

	buf := make([]byte, 1500)
	if _, _, err := p.cycle(context.Background(), conn, addrs, windows, buf, 0); err != nil {
		t.Fatalf("cycle: %v", err)
	}

	if lost, total := windows["1.1.1.1"].LossCounts(); lost != 1 || total != 1 {
		t.Errorf("loss = %d of %d, want 1 of 1 (send failure ⇒ lost)", lost, total)
	}
}

// TestCycleRecordsLossOnReadError: a non-deadline ReadFrom error is
// a real socket fault — cycle stops draining and records the
// inflight targets as lost rather than treating it as a clean
// end-of-cycle.
func TestCycleRecordsLossOnReadError(t *testing.T) {
	t.Parallel()
	p := newPinger([]string{"1.1.1.1"})
	addrs, _ := p.resolveTargets()
	windows := map[string]*WindowStats{"1.1.1.1": mustNewWindow(t, p.WindowSize)}
	conn := &fakeConn{readErr: errors.New("recvfrom: bad file descriptor")}

	buf := make([]byte, 1500)
	if _, _, err := p.cycle(context.Background(), conn, addrs, windows, buf, 0); err != nil {
		t.Fatalf("cycle: %v", err)
	}

	if lost, total := windows["1.1.1.1"].LossCounts(); lost != 1 || total != 1 {
		t.Errorf("loss = %d of %d, want 1 of 1 (read fault ⇒ inflight lost)", lost, total)
	}
}

// TestCycleSkipsReadOnCancelledContext: a cycle entered with an
// already-cancelled context records loss without opening a read
// window — even a reply sitting ready in the conn is left
// unconsumed, so shutdown isn't delayed by a full Timeout.
func TestCycleSkipsReadOnCancelledContext(t *testing.T) {
	t.Parallel()
	p := newPinger([]string{"1.1.1.1"})
	addrs, _ := p.resolveTargets()
	windows := map[string]*WindowStats{"1.1.1.1": mustNewWindow(t, p.WindowSize)}
	conn := &fakeConn{replies: []fakeReply{{from: addrs["1.1.1.1"], data: echoReplyFor(p.Family, p.Ident, 0, nil)}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	buf := make([]byte, 1500)
	if _, _, err := p.cycle(ctx, conn, addrs, windows, buf, 0); err != nil {
		t.Fatalf("cycle: %v", err)
	}

	if lost, total := windows["1.1.1.1"].LossCounts(); lost != 1 || total != 1 {
		t.Errorf("loss = %d of %d, want 1 of 1 (cancelled ctx ⇒ read window skipped)", lost, total)
	}
	if conn.queued() != 1 {
		t.Errorf("queued reply was consumed (%d left, want 1) — read window not skipped", conn.queued())
	}
}

// TestCycleIgnoresUnknownSequence: a reply that matches our ident,
// source IP, and nonce but carries a seq we never sent (a stale
// reply from a previous cycle) must be consumed from the conn and
// dropped — not credited to an inflight entry.
func TestCycleIgnoresUnknownSequence(t *testing.T) {
	t.Parallel()
	p := newPinger([]string{"1.1.1.1"})
	addrs, _ := p.resolveTargets()
	windows := map[string]*WindowStats{"1.1.1.1": mustNewWindow(t, p.WindowSize)}
	// cycle issues seq=0 for our one target. Queue a reply carrying
	// the right ident, source IP, and payload but a different seq.
	conn := &fakeConn{
		onWrite: func(b []byte, dst net.Addr) []fakeReply {
			return []fakeReply{{
				from: dst,
				data: echoReplyFor(p.Family, p.Ident, 99, b[8:]),
			}}
		},
	}

	buf := make([]byte, 1500)
	if _, _, err := p.cycle(context.Background(), conn, addrs, windows, buf, 0); err != nil {
		t.Fatalf("cycle: %v", err)
	}

	if lost, total := windows["1.1.1.1"].LossCounts(); lost != 1 || total != 1 {
		t.Errorf("loss = %d of %d, want 1 of 1 (no matching-seq reply ⇒ inflight lost)", lost, total)
	}
	if conn.queued() != 0 {
		t.Errorf("stale reply still queued (%d left); the unknown-seq path didn't consume it", conn.queued())
	}
}

// TestResolveTargetsRejectsV4UnderV6: the symmetric case of
// TestResolveTargetsRejectsFamilyMismatch — a v4 literal placed
// under FamilyV6 must trip the validator. The two error branches
// in resolveTargets are independent code paths; the v4-under-v6
// branch was previously uncovered.
func TestResolveTargetsRejectsV4UnderV6(t *testing.T) {
	t.Parallel()
	p := newPinger([]string{"1.1.1.1"}) // v4 ip
	p.Family = FamilyV6                 // ... under v6 → mismatch
	_, err := p.resolveTargets()
	if err == nil {
		t.Fatal("resolveTargets(v4 under v6) = nil, want family-mismatch error")
	}
	if !strings.Contains(err.Error(), "is v4 but family=v6") {
		t.Errorf("err = %q, want it to name the mismatch direction", err.Error())
	}
}

// TestDialICMPViaReturnsConnWhenBindSucceeds: the happy-path
// return — listen yields a *net.IPConn, bind reports success,
// dialICMPVia returns the conn unchanged with the bound ifindex. Covers the
// `return ipConn, nil` line that the existing skip-on-no-CAP_NET_RAW
// test never reaches.
//
// Listen returns a typed-nil *net.IPConn so the type-assert
// succeeds without needing to actually open a raw socket; bind is
// stubbed to return nil so neither path touches the nil conn's
// methods.
func TestDialICMPViaReturnsConnWhenBindSucceeds(t *testing.T) {
	t.Parallel()
	var typedNil *net.IPConn
	listen := func(string, string) (net.PacketConn, error) {
		return typedNil, nil
	}
	var bindCalled bool
	bind := func(*net.IPConn, string) (int, error) {
		bindCalled = true
		return 7, nil
	}
	got, ifindex, err := dialICMPVia(FamilyV4, "eth0", listen, bind)
	if err != nil {
		t.Fatalf("dialICMPVia(bind-ok) = %v, want nil err", err)
	}
	if ifindex != 7 {
		t.Errorf("ifindex = %d, want 7 from bind", ifindex)
	}
	if !bindCalled {
		t.Error("bind was not invoked on the listen-success path")
	}
	if pc, ok := got.(*net.IPConn); !ok || pc != typedNil {
		t.Errorf("returned conn = %v (%T), want the listen-provided *net.IPConn", got, got)
	}
}
