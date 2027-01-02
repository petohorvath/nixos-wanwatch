package rtnl

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// errOverrunText matches the un-wrapped error string vishvananda/netlink
// passes to ErrorCallback on an ENOBUFS receive failure.
var errOverrunText = errors.New("netlink: receive failed: no buffer space available")

// closeWithOverrun mimics a netlink subscription receive goroutine
// dying on ENOBUFS: it reports errOverrunText via cb and closes ch.
func closeWithOverrun[T any](ch chan<- T, cb func(error)) {
	go func() {
		cb(errOverrunText)
		close(ch)
	}()
}

// TestLinkSubscriberResyncsAfterClosedSubscription pins recovery when a
// live link subscription closes (e.g. ENOBUFS): the subscriber closes
// the dead subscription, logs the ErrorCallback cause, waits its
// backoff, opens a new subscription BEFORE taking a fresh LinkList
// snapshot, emits changed links and removed state for vanished links,
// logs the Resync, and resumes live updates.
func TestLinkSubscriberResyncsAfterClosedSubscription(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, nil))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		up := func(name string) netlink.Link { return mkLink(name, unix.IFF_LOWER_UP, netlink.OperUp) }
		down := func(name string) netlink.Link { return mkLink(name, 0, netlink.OperDown) }

		var (
			subCalls   int
			listCalls  int
			firstDone  <-chan struct{}
			secondCh   chan<- netlink.LinkUpdate
			secondDone <-chan struct{}
			order      []string
			mu         sync.Mutex
		)
		triggerClose := make(chan struct{})
		subscribe := func(ch chan<- netlink.LinkUpdate, done <-chan struct{}, opts netlink.LinkSubscribeOptions) error {
			mu.Lock()
			subCalls++
			call := subCalls
			order = append(order, "subscribe")
			mu.Unlock()
			if call == 1 {
				firstDone = done
				go func() {
					<-triggerClose
					opts.ErrorCallback(errOverrunText)
					close(ch)
				}()
				return nil
			}
			secondCh = ch
			secondDone = done
			closeLinkUpdatesOnStop(ch, done)
			return nil
		}
		listFn := func() ([]netlink.Link, error) {
			mu.Lock()
			listCalls++
			call := listCalls
			order = append(order, "list")
			mu.Unlock()
			if call == 1 {
				return []netlink.Link{up("eth0"), up("wwan0"), up("wg0")}, nil
			}
			// While down: eth0 stayed up, wwan0 lost carrier, wg0 disappeared, eth1 appeared.
			return []netlink.Link{up("eth0"), down("wwan0"), up("eth1")}, nil
		}
		current := map[string]netlink.Link{
			"eth0":  up("eth0"),
			"wwan0": down("wwan0"),
			"eth1":  up("eth1"),
		}
		getFn := func(name string) (netlink.Link, error) {
			mu.Lock()
			l, ok := current[name]
			mu.Unlock()
			if ok {
				return l, nil
			}
			return nil, netlink.LinkNotFoundError{}
		}

		s := &LinkSubscriber{
			Interfaces: map[string]struct{}{"eth0": {}, "wwan0": {}, "wg0": {}, "eth1": {}},
			Logger:     logger,
		}
		out := make(chan []LinkEvent, 8)
		snapshot, exited, err := s.StartWith(ctx, subscribe, listFn, getFn, out)
		if err != nil {
			t.Fatalf("StartWith = %v", err)
		}
		if got := linkEventStrings(snapshot); !slices.Equal(got, []string{"eth0 up/up", "wwan0 up/up", "wg0 up/up"}) {
			t.Fatalf("startup snapshot = %v", got)
		}

		// Kill the first subscription.
		close(triggerClose)
		synctest.Wait()

		// Dead subscription's done channel must be closed so the socket isn't leaked.
		select {
		case <-firstDone:
		default:
			t.Fatal("first subscription's done channel not closed after failure")
		}

		// Still running (not exited) while waiting out backoff and after Resync.
		select {
		case err := <-exited:
			t.Fatalf("subscriber exited on closed subscription: %v", err)
		default:
		}

		// Advance fake clock past initial backoff so reopen runs.
		time.Sleep(time.Second)
		synctest.Wait()

		if subCalls != 2 || listCalls != 2 {
			t.Fatalf("subCalls=%d listCalls=%d, want 2, 2", subCalls, listCalls)
		}
		if wantOrder := []string{"subscribe", "list", "subscribe", "list"}; !slices.Equal(order, wantOrder) {
			t.Errorf("call order = %v, want %v (must subscribe before snapshot on reopen)", order, wantOrder)
		}

		// The daemon folds a batch before it recomputes any Group, so the
		// Resync must arrive as one batch.
		if n := len(out); n != 1 {
			t.Fatalf("resync sent %d batches, want 1", n)
		}
		resynced := <-out
		wantResync := []string{"wwan0 down/down", "eth1 up/up", "wg0 down/notpresent"}
		if got := linkEventStrings(resynced); !slices.Equal(got, wantResync) {
			t.Errorf("resync events = %v, want %v", got, wantResync)
		}

		// Live updates work on the reopened subscription.
		mu.Lock()
		current["eth0"] = down("eth0")
		mu.Unlock()
		secondCh <- mkUpdate("eth0", 0, netlink.OperDown)
		synctest.Wait()
		select {
		case batch := <-out:
			if got := linkEventStrings(batch); !slices.Equal(got, []string{"eth0 down/down"}) {
				t.Errorf("post-resync live event = %v, want [eth0 down/down]", got)
			}
		default:
			t.Fatal("no live event emitted after resync")
		}

		cancel()
		synctest.Wait()
		select {
		case err := <-exited:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("exit err = %v, want context.Canceled", err)
			}
		default:
			t.Fatal("subscriber did not exit on cancel")
		}
		select {
		case <-secondDone:
		default:
			t.Error("second subscription not closed on cancel")
		}

		logs := logBuf.String()
		if !strings.Contains(logs, errOverrunText.Error()) {
			t.Errorf("logs missing failure cause %q:\n%s", errOverrunText, logs)
		}
		if !strings.Contains(logs, "resynced") {
			t.Errorf("logs missing resync confirmation:\n%s", logs)
		}
	})
}

// TestRouteSubscriberResyncsAfterFailure pins route subscriber recovery
// on both recoverable post-startup failure modes: a closed subscription
// (ENOBUFS) and an exhausted dump retry (ErrDumpInterrupted). On reopen,
// it subscribes before taking the fresh v4+v6 snapshot, emits current
// defaults and deletions for watched (interface, Family) pairs whose
// default disappeared while down (including live-learned and scope-link
// routes), logs failure and recovery, and resumes live updates.
func TestRouteSubscriberResyncsAfterFailure(t *testing.T) {
	t.Parallel()
	for _, trigger := range []string{"closed subscription", "exhausted dump retry"} {
		t.Run(trigger, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var logBuf bytes.Buffer
				logger := slog.New(slog.NewTextHandler(&logBuf, nil))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				var (
					mu          sync.Mutex
					subCalls    int
					firstCh     chan<- netlink.RouteUpdate
					firstDone   <-chan struct{}
					secondCh    chan<- netlink.RouteUpdate
					secondDone  <-chan struct{}
					order       []string
					phase       atomic.Int32 // 0=startup, 1=live, 2=Resync
					triggerFail = make(chan struct{})
				)
				subscribe := func(ch chan<- netlink.RouteUpdate, done <-chan struct{}, opts netlink.RouteSubscribeOptions) error {
					mu.Lock()
					subCalls++
					call := subCalls
					order = append(order, "subscribe")
					mu.Unlock()
					if call == 1 {
						firstCh = ch
						firstDone = done
						if trigger == "closed subscription" {
							go func() {
								<-triggerFail
								opts.ErrorCallback(errOverrunText)
								close(ch)
							}()
						} else {
							closeRouteUpdatesOnStop(ch, done)
						}
						return nil
					}
					secondCh = ch
					secondDone = done
					closeRouteUpdatesOnStop(ch, done)
					return nil
				}

				// Startup routes:
				//   eth0/v4 -> 192.0.2.1 (will change to 192.0.2.2 while down)
				//   eth0/v6 -> 2001:db8::1 (will disappear while down)
				//   wg0/v4  -> scope-link nil (will disappear while down)
				// Live before failure:
				//   wwan0/v4 -> 198.51.100.1 (will disappear while down)
				// Resync routes:
				//   eth0/v4  -> 192.0.2.2 (changed)
				//   wwan0/v6 -> 2001:db8:1::1 (newly appeared)
				v4Startup := []netlink.Route{
					defaultVia("192.0.2.1", 3, 100),
					{Family: unix.AF_INET, Table: unix.RT_TABLE_MAIN, LinkIndex: 5}, // scope-link on wg0
				}
				v6Startup := []netlink.Route{
					defaultVia("2001:db8::1", 3, 100),
				}
				v4Live := append(slices.Clone(v4Startup), defaultVia("198.51.100.1", 4, 100))
				v4Resync := []netlink.Route{defaultVia("192.0.2.2", 3, 100)}
				v6Resync := []netlink.Route{defaultVia("2001:db8:1::1", 4, 100)}

				listFn := func(_ netlink.Link, family int) ([]netlink.Route, error) {
					p := phase.Load()
					if p == 0 || p == 2 {
						if family == unix.AF_INET {
							mu.Lock()
							order = append(order, "list")
							mu.Unlock()
						}
					}
					switch p {
					case 0:
						if family == unix.AF_INET {
							return v4Startup, nil
						}
						return v6Startup, nil
					case 1:
						if trigger == "exhausted dump retry" && family == unix.AF_INET6 {
							return nil, netlink.ErrDumpInterrupted
						}
						if family == unix.AF_INET {
							return v4Live, nil
						}
						return v6Startup, nil
					default:
						mu.Lock()
						defer mu.Unlock()
						if family == unix.AF_INET {
							return v4Resync, nil
						}
						return v6Resync, nil
					}
				}

				s := mkSub(
					map[string]struct{}{"eth0": {}, "wwan0": {}, "wg0": {}},
					map[int]string{3: "eth0", 4: "wwan0", 5: "wg0"},
				)
				s.Logger = logger
				out := make(chan RouteEvent, 16)
				snapshot, exited, err := s.StartWith(ctx, subscribe, listFn, out)
				if err != nil {
					t.Fatalf("StartWith = %v", err)
				}
				if got := routeEventStrings(snapshot); !slices.Equal(got, []string{
					"eth0 v4 add 192.0.2.1",
					"wg0 v4 add <nil>",
					"eth0 v6 add 2001:db8::1",
				}) {
					t.Fatalf("startup snapshot = %v", got)
				}

				// Learn wwan0/v4 live before the failure.
				phase.Store(1)
				firstCh <- netlink.RouteUpdate{Type: unix.RTM_NEWROUTE, Route: defaultVia("198.51.100.1", 4, 100)}
				synctest.Wait()
				select {
				case ev := <-out:
					if got := routeEventStrings([]RouteEvent{ev}); !slices.Equal(got, []string{"wwan0 v4 add 198.51.100.1"}) {
						t.Fatalf("live event = %v", got)
					}
				default:
					t.Fatal("missing live wwan0/v4 event")
				}

				// Trigger failure, then switch to Resync state.
				if trigger == "closed subscription" {
					close(triggerFail)
				} else {
					firstCh <- netlink.RouteUpdate{Type: unix.RTM_NEWROUTE, Route: defaultVia("2001:db8::9", 3, 100)}
				}
				synctest.Wait()

				// Dead subscription must be closed before reopen.
				select {
				case <-firstDone:
				default:
					t.Fatal("first subscription's done channel not closed after failure")
				}
				select {
				case err := <-exited:
					t.Fatalf("subscriber exited on %s: %v", trigger, err)
				default:
				}

				phase.Store(2)
				time.Sleep(time.Second)
				synctest.Wait()

				mu.Lock()
				gotOrder := slices.Clone(order)
				mu.Unlock()
				if subCalls != 2 {
					t.Fatalf("subCalls = %d, want 2", subCalls)
				}
				if wantOrder := []string{"subscribe", "list", "subscribe", "list"}; !slices.Equal(gotOrder, wantOrder) {
					t.Errorf("call order = %v, want %v (must subscribe before snapshot on reopen)", gotOrder, wantOrder)
				}

				var resynced []RouteEvent
				for len(out) > 0 {
					resynced = append(resynced, <-out)
				}
				wantResync := []string{
					"eth0 v4 add 192.0.2.2",
					"wwan0 v6 add 2001:db8:1::1",
					"eth0 v6 del <nil>",
					"wg0 v4 del <nil>",
					"wwan0 v4 del <nil>",
				}
				if got := routeEventStrings(resynced); !slices.Equal(got, wantResync) {
					t.Errorf("resync events = %v, want %v", got, wantResync)
				}

				// Live updates work on the reopened subscription.
				mu.Lock()
				v4Resync = []netlink.Route{defaultVia("192.0.2.3", 3, 100)}
				mu.Unlock()
				secondCh <- netlink.RouteUpdate{Type: unix.RTM_NEWROUTE, Route: defaultVia("192.0.2.3", 3, 100)}
				synctest.Wait()
				select {
				case ev := <-out:
					if got := routeEventStrings([]RouteEvent{ev}); !slices.Equal(got, []string{"eth0 v4 add 192.0.2.3"}) {
						t.Errorf("post-resync live event = %v, want [eth0 v4 add 192.0.2.3]", got)
					}
				default:
					t.Fatal("no live event emitted after resync")
				}

				cancel()
				synctest.Wait()
				select {
				case err := <-exited:
					if !errors.Is(err, context.Canceled) {
						t.Errorf("exit err = %v, want context.Canceled", err)
					}
				default:
					t.Fatal("subscriber did not exit on cancel")
				}
				select {
				case <-secondDone:
				default:
					t.Error("second subscription not closed on cancel")
				}

				logs := logBuf.String()
				wantLog := errOverrunText.Error()
				if trigger == "exhausted dump retry" {
					wantLog = netlink.ErrDumpInterrupted.Error()
				}
				if !strings.Contains(logs, wantLog) {
					t.Errorf("logs missing failure cause %q:\n%s", wantLog, logs)
				}
				if !strings.Contains(logs, "resynced") {
					t.Errorf("logs missing resync confirmation:\n%s", logs)
				}
			})
		})
	}
}

func routeEventStrings(events []RouteEvent) []string {
	var out []string
	for _, ev := range events {
		out = append(out, ev.Iface+" "+ev.Family.String()+" "+ev.Op.String()+" "+ev.Gateway.String())
	}
	return out
}

// TestResyncBackoffDoublesCapsAndResets pins the backoff schedule across
// closed subscriptions, transient subscribe ENOBUFS, and interrupted
// Resync snapshots: delays start at min, double up to max, stay capped
// across repeated failures (closing each failed reopen's subscription),
// and reset to min after a healthy run lasting at least max.
func TestResyncBackoffDoublesCapsAndResets(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, nil))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var (
			mu          sync.Mutex
			attemptAt   []time.Time
			failedDones []<-chan struct{}
			attempt     int
			// Close the healthy subscription on demand after sleeping >= max.
			closeHealthy = make(chan struct{})
			allDone      = make(chan struct{})
		)
		// Attempt plan after startup (attempt 0):
		//   1 (after 250ms): subscribe fails with ENOBUFS
		//   2 (after 500ms): subscribe ok, snapshot interrupted on all attempts (must close done!)
		//   3..8 (1s, 2s, 4s, 8s, 16s, 30s): subscribe succeeds, immediately closes
		//   9 (30s, proves cap): subscribe succeeds, runs healthy for >= max, then closes
		//  10 (250ms, proves reset): subscribe succeeds, signals allDone, waits for cancel
		subscribe := func(ch chan<- netlink.LinkUpdate, done <-chan struct{}, opts netlink.LinkSubscribeOptions) error {
			mu.Lock()
			n := attempt
			attempt++
			if n > 0 {
				attemptAt = append(attemptAt, time.Now())
			}
			mu.Unlock()

			switch {
			case n == 0:
				closeWithOverrun(ch, opts.ErrorCallback)
				return nil
			case n == 1:
				return unix.ENOBUFS
			case n == 2:
				mu.Lock()
				failedDones = append(failedDones, done)
				mu.Unlock()
				closeLinkUpdatesOnStop(ch, done)
				return nil
			case n >= 3 && n <= 8:
				closeWithOverrun(ch, opts.ErrorCallback)
				return nil
			case n == 9:
				go func() {
					<-closeHealthy
					opts.ErrorCallback(errOverrunText)
					close(ch)
				}()
				return nil
			default:
				close(allDone)
				closeLinkUpdatesOnStop(ch, done)
				return nil
			}
		}
		listFn := func() ([]netlink.Link, error) {
			mu.Lock()
			n := attempt - 1
			mu.Unlock()
			if n == 2 {
				return nil, netlink.ErrDumpInterrupted
			}
			return nil, nil
		}

		t0 := time.Now()
		s := &LinkSubscriber{Logger: logger}
		_, exited, err := s.StartWith(ctx, subscribe, listFn, unexpectedLinkByName(t), make(chan []LinkEvent, 1))
		if err != nil {
			t.Fatalf("StartWith = %v", err)
		}

		// Wait until attempt 9 is running (1+2+...+9 delays = 250ms+500ms+1+2+4+8+16+30+30 = 91.75s).
		time.Sleep(92 * time.Second)
		synctest.Wait()

		// Hold attempt 9 healthy for at least max (30s), then kill it.
		time.Sleep(defaultResyncBackoff.max)
		synctest.Wait()
		healthyClosedAt := time.Now()
		close(closeHealthy)

		// Wait for attempt 10 to open after the reset delay.
		<-allDone
		synctest.Wait()

		cancel()
		if err := <-exited; !errors.Is(err, context.Canceled) {
			t.Fatalf("exit err = %v, want context.Canceled", err)
		}

		mu.Lock()
		gotTimes := slices.Clone(attemptAt)
		dones := slices.Clone(failedDones)
		mu.Unlock()

		for _, d := range dones {
			select {
			case <-d:
			default:
				t.Error("subscription opened for failed resync snapshot was not closed")
			}
		}

		wantGaps := []time.Duration{
			250 * time.Millisecond,
			500 * time.Millisecond,
			1 * time.Second,
			2 * time.Second,
			4 * time.Second,
			8 * time.Second,
			16 * time.Second,
			30 * time.Second,
			30 * time.Second,
		}
		if len(gotTimes) != len(wantGaps)+1 {
			t.Fatalf("reopen attempts = %d, want %d", len(gotTimes), len(wantGaps)+1)
		}
		prev := t0
		for i, want := range wantGaps {
			if gap := gotTimes[i].Sub(prev); gap != want {
				t.Errorf("delay before reopen %d = %v, want %v", i+1, gap, want)
			}
			prev = gotTimes[i]
		}
		if resetGap := gotTimes[len(wantGaps)].Sub(healthyClosedAt); resetGap != defaultResyncBackoff.min {
			t.Errorf("delay after long healthy run = %v, want reset to %v", resetGap, defaultResyncBackoff.min)
		}

		logs := logBuf.String()
		if got := strings.Count(logs, "rtnl subscriber failed; resyncing"); got != len(wantGaps)+1 {
			t.Errorf("failure log count = %d, want %d:\n%s", got, len(wantGaps)+1, logs)
		}
		if got := strings.Count(logs, "rtnl subscriber resynced"); got != 8 {
			t.Errorf("resync log count = %d, want 8:\n%s", got, logs)
		}
	})
}

// TestResyncStopsOnNonRecoverableErrors verifies that errors that cannot
// heal (such as EPERM) still stop the subscriber immediately, and that
// startup failures still fail StartWith synchronously for both
// subscribers.
func TestResyncStopsOnNonRecoverableErrors(t *testing.T) {
	t.Parallel()
	t.Run("link/startup dump exhausted fails synchronously", func(t *testing.T) {
		t.Parallel()
		var stopped <-chan struct{}
		subscribe := func(ch chan<- netlink.LinkUpdate, done <-chan struct{}, _ netlink.LinkSubscribeOptions) error {
			stopped = done
			closeLinkUpdatesOnStop(ch, done)
			return nil
		}
		listFn := func() ([]netlink.Link, error) { return nil, netlink.ErrDumpInterrupted }
		_, exited, err := (&LinkSubscriber{}).StartWith(t.Context(), subscribe, listFn, unexpectedLinkByName(t), make(chan []LinkEvent, 1))
		if !errors.Is(err, netlink.ErrDumpInterrupted) || exited != nil {
			t.Fatalf("StartWith = (%v, %v), want ErrDumpInterrupted and nil exited", exited, err)
		}
		select {
		case <-stopped:
		default:
			t.Error("subscription not closed on startup snapshot failure")
		}
	})

	t.Run("route/startup dump exhausted fails synchronously", func(t *testing.T) {
		t.Parallel()
		var stopped <-chan struct{}
		subscribe := func(ch chan<- netlink.RouteUpdate, done <-chan struct{}, _ netlink.RouteSubscribeOptions) error {
			stopped = done
			closeRouteUpdatesOnStop(ch, done)
			return nil
		}
		listFn := func(netlink.Link, int) ([]netlink.Route, error) { return nil, netlink.ErrDumpInterrupted }
		_, exited, err := (&RouteSubscriber{}).StartWith(t.Context(), subscribe, listFn, make(chan RouteEvent, 1))
		if !errors.Is(err, netlink.ErrDumpInterrupted) || exited != nil {
			t.Fatalf("StartWith = (%v, %v), want ErrDumpInterrupted and nil exited", exited, err)
		}
		select {
		case <-stopped:
		default:
			t.Error("subscription not closed on startup snapshot failure")
		}
	})

	for _, where := range []string{"live read", "reopen subscribe", "reopen snapshot"} {
		t.Run("link/"+where, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var (
					subCalls   int
					secondDone <-chan struct{}
				)
				subscribe := func(ch chan<- netlink.LinkUpdate, done <-chan struct{}, opts netlink.LinkSubscribeOptions) error {
					subCalls++
					if subCalls == 1 {
						if where == "live read" {
							ch <- mkUpdate("eth0", unix.IFF_LOWER_UP, netlink.OperUp)
							closeLinkUpdatesOnStop(ch, done)
						} else {
							closeWithOverrun(ch, opts.ErrorCallback)
						}
						return nil
					}
					if where == "reopen subscribe" {
						return unix.EPERM
					}
					secondDone = done
					closeLinkUpdatesOnStop(ch, done)
					return nil
				}
				listCalls := 0
				listFn := func() ([]netlink.Link, error) {
					listCalls++
					if listCalls > 1 && where == "reopen snapshot" {
						return nil, unix.EPERM
					}
					return nil, nil
				}
				getFn := func(string) (netlink.Link, error) {
					return nil, unix.EPERM
				}
				_, exited, err := (&LinkSubscriber{}).StartWith(ctx, subscribe, listFn, getFn, make(chan []LinkEvent, 1))
				if err != nil {
					t.Fatalf("StartWith = %v", err)
				}
				time.Sleep(time.Second)
				synctest.Wait()
				select {
				case err := <-exited:
					if !errors.Is(err, unix.EPERM) {
						t.Errorf("exit err = %v, want EPERM", err)
					}
				default:
					t.Fatal("subscriber did not stop on EPERM")
				}
				if secondDone != nil {
					select {
					case <-secondDone:
					default:
						t.Error("reopened subscription not closed on EPERM snapshot failure")
					}
				}
			})
		})

		t.Run("route/"+where, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var (
					subCalls   int
					secondDone <-chan struct{}
				)
				subscribe := func(ch chan<- netlink.RouteUpdate, done <-chan struct{}, opts netlink.RouteSubscribeOptions) error {
					subCalls++
					if subCalls == 1 {
						if where == "live read" {
							ch <- mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET, unix.RT_TABLE_MAIN, defaultVia("192.0.2.1", 3, 100).Gw, 3, nil)
							closeRouteUpdatesOnStop(ch, done)
						} else {
							closeWithOverrun(ch, opts.ErrorCallback)
						}
						return nil
					}
					if where == "reopen subscribe" {
						return unix.EPERM
					}
					secondDone = done
					closeRouteUpdatesOnStop(ch, done)
					return nil
				}
				listCalls := 0
				listFn := func(netlink.Link, int) ([]netlink.Route, error) {
					listCalls++
					if listCalls > 2 && (where == "live read" || where == "reopen snapshot") {
						return nil, unix.EPERM
					}
					return nil, nil
				}
				s := mkSub(map[string]struct{}{"eth0": {}}, map[int]string{3: "eth0"})
				_, exited, err := s.StartWith(ctx, subscribe, listFn, make(chan RouteEvent, 1))
				if err != nil {
					t.Fatalf("StartWith = %v", err)
				}
				time.Sleep(time.Second)
				synctest.Wait()
				select {
				case err := <-exited:
					if !errors.Is(err, unix.EPERM) {
						t.Errorf("exit err = %v, want EPERM", err)
					}
				default:
					t.Fatal("subscriber did not stop on EPERM")
				}
				if secondDone != nil {
					select {
					case <-secondDone:
					default:
						t.Error("reopened subscription not closed on EPERM snapshot failure")
					}
				}
			})
		})
	}
}

// TestLinkSubscriberResyncsAfterExhaustedDumpRetry verifies that an
// exhausted dump retry on LinkByName triggers a full Resync instead of
// stopping the daemon.
func TestLinkSubscriberResyncsAfterExhaustedDumpRetry(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, nil))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var (
			mu        sync.Mutex
			subCalls  int
			listCalls int
			firstDone <-chan struct{}
		)
		subscribe := func(ch chan<- netlink.LinkUpdate, done <-chan struct{}, _ netlink.LinkSubscribeOptions) error {
			mu.Lock()
			subCalls++
			call := subCalls
			mu.Unlock()
			if call == 1 {
				firstDone = done
				ch <- mkUpdate("eth0", 0, netlink.OperDown)
			}
			closeLinkUpdatesOnStop(ch, done)
			return nil
		}
		listFn := func() ([]netlink.Link, error) {
			mu.Lock()
			listCalls++
			call := listCalls
			mu.Unlock()
			if call == 1 {
				return []netlink.Link{mkLink("eth0", unix.IFF_LOWER_UP, netlink.OperUp)}, nil
			}
			return []netlink.Link{mkLink("eth0", 0, netlink.OperDown)}, nil
		}
		getFn := func(string) (netlink.Link, error) {
			return nil, netlink.ErrDumpInterrupted
		}
		s := &LinkSubscriber{Interfaces: map[string]struct{}{"eth0": {}}, Logger: logger}
		out := make(chan []LinkEvent, 4)
		_, exited, err := s.StartWith(ctx, subscribe, listFn, getFn, out)
		if err != nil {
			t.Fatalf("StartWith = %v", err)
		}
		time.Sleep(time.Second)
		synctest.Wait()

		select {
		case <-firstDone:
		default:
			t.Fatal("first subscription not closed after exhausted LinkByName dump retry")
		}
		select {
		case batch := <-out:
			if got := linkEventStrings(batch); !slices.Equal(got, []string{"eth0 down/down"}) {
				t.Errorf("resync event = %v, want [eth0 down/down]", got)
			}
		default:
			t.Fatal("missing resync event after exhausted LinkByName dump retry")
		}

		cancel()
		if err := <-exited; !errors.Is(err, context.Canceled) {
			t.Errorf("exit err = %v, want context.Canceled", err)
		}
		if logs := logBuf.String(); !strings.Contains(logs, netlink.ErrDumpInterrupted.Error()) || !strings.Contains(logs, "resynced") {
			t.Errorf("logs missing failure or resync entry:\n%s", logs)
		}
	})
}

// TestRouteSubscriberResyncEdgeCases covers:
//   - Interfaces == nil still emits deletions for disappeared routes, in
//     deterministic (iface, family) order
//   - ifaceCache is cleared on reopen so a renamed/recreated ifindex resolves fresh
//   - a route change landing between subscribe and readSnapshot on reopen
//     is captured by the reopened subscription
func TestRouteSubscriberResyncEdgeCases(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var (
			mu         sync.Mutex
			subCalls   int
			phase      atomic.Int32 // 0=startup, 1=Resync, 2=post-Resync
			secondCh   chan<- netlink.RouteUpdate
			ifaceByIdx = map[int]string{3: "eth0", 4: "eth1"}
		)
		subscribe := func(ch chan<- netlink.RouteUpdate, done <-chan struct{}, opts netlink.RouteSubscribeOptions) error {
			mu.Lock()
			subCalls++
			call := subCalls
			mu.Unlock()
			if call == 1 {
				closeWithOverrun(ch, opts.ErrorCallback)
				return nil
			}
			secondCh = ch
			closeRouteUpdatesOnStop(ch, done)
			return nil
		}
		listFn := func(_ netlink.Link, family int) ([]netlink.Route, error) {
			switch phase.Load() {
			case 0:
				if family == unix.AF_INET {
					return []netlink.Route{
						defaultVia("192.0.2.1", 3, 100),
						defaultVia("198.51.100.1", 4, 100),
					}, nil
				}
				return []netlink.Route{defaultVia("2001:db8::1", 3, 100)}, nil
			case 1:
				if family == unix.AF_INET {
					// Simulate a route arriving right after the Resync dump reads empty:
					// only a subscription opened BEFORE the dump catches it.
					phase.Store(2)
					secondCh <- netlink.RouteUpdate{Type: unix.RTM_NEWROUTE, Route: defaultVia("192.0.2.9", 3, 100)}
				}
				return nil, nil
			default:
				if family == unix.AF_INET {
					return []netlink.Route{defaultVia("192.0.2.9", 3, 100)}, nil
				}
				return nil, nil
			}
		}
		s := &RouteSubscriber{
			// nil Interfaces: watches every interface.
			ifaceLookup: func(idx int) (string, error) {
				mu.Lock()
				defer mu.Unlock()
				if name, ok := ifaceByIdx[idx]; ok {
					return name, nil
				}
				return "", netlink.LinkNotFoundError{}
			},
		}
		out := make(chan RouteEvent, 8)
		_, exited, err := s.StartWith(ctx, subscribe, listFn, out)
		if err != nil {
			t.Fatalf("StartWith = %v", err)
		}

		// Rename ifindex 3 before Resync so we prove ifaceCache was cleared.
		mu.Lock()
		ifaceByIdx[3] = "wan0"
		mu.Unlock()
		phase.Store(1)

		time.Sleep(time.Second)
		synctest.Wait()

		cancel()
		if err := <-exited; !errors.Is(err, context.Canceled) {
			t.Fatalf("exit err = %v, want context.Canceled", err)
		}

		var events []RouteEvent
		for len(out) > 0 {
			events = append(events, <-out)
		}
		want := []string{
			"eth0 v4 del <nil>",
			"eth0 v6 del <nil>",
			"eth1 v4 del <nil>",
			"wan0 v4 add 192.0.2.9",
		}
		if got := routeEventStrings(events); !slices.Equal(got, want) {
			t.Errorf("events = %v, want %v", got, want)
		}
	})
}

// TestResyncCancellationCleansUp verifies cancellation during backoff,
// during a reopen snapshot, and while blocked emitting Resync events
// ends immediately with context.Canceled and leaves no subscription open.
func TestResyncCancellationCleansUp(t *testing.T) {
	t.Parallel()
	t.Run("during backoff", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			subCalls := 0
			subscribe := func(ch chan<- netlink.LinkUpdate, _ <-chan struct{}, opts netlink.LinkSubscribeOptions) error {
				subCalls++
				closeWithOverrun(ch, opts.ErrorCallback)
				return nil
			}
			_, exited, err := (&LinkSubscriber{}).StartWith(ctx, subscribe, emptyLinkList, unexpectedLinkByName(t), make(chan []LinkEvent, 1))
			if err != nil {
				t.Fatal(err)
			}
			synctest.Wait() // now sleeping in backoff
			start := time.Now()
			cancel()
			if err := <-exited; !errors.Is(err, context.Canceled) {
				t.Errorf("exit err = %v, want context.Canceled", err)
			}
			if waited := time.Since(start); waited != 0 {
				t.Errorf("waited %v after cancel during backoff, want 0", waited)
			}
			if subCalls != 1 {
				t.Errorf("subCalls = %d, want 1", subCalls)
			}
		})
	})

	t.Run("during reopen snapshot", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var (
				subCalls   int
				secondDone <-chan struct{}
			)
			subscribe := func(ch chan<- netlink.LinkUpdate, done <-chan struct{}, opts netlink.LinkSubscribeOptions) error {
				subCalls++
				if subCalls == 1 {
					closeWithOverrun(ch, opts.ErrorCallback)
					return nil
				}
				secondDone = done
				closeLinkUpdatesOnStop(ch, done)
				return nil
			}
			listCalls := 0
			listFn := func() ([]netlink.Link, error) {
				listCalls++
				if listCalls == 2 {
					cancel()
					return []netlink.Link{mkLink("eth0", unix.IFF_LOWER_UP, netlink.OperUp)}, nil
				}
				return nil, nil
			}
			_, exited, err := (&LinkSubscriber{}).StartWith(ctx, subscribe, listFn, unexpectedLinkByName(t), make(chan []LinkEvent, 1))
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Second)
			synctest.Wait()
			if err := <-exited; !errors.Is(err, context.Canceled) {
				t.Errorf("exit err = %v, want context.Canceled", err)
			}
			select {
			case <-secondDone:
			default:
				t.Error("reopened subscription not closed on cancel during snapshot")
			}
		})
	})

	t.Run("while emitting resync events", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var (
				subCalls   int
				secondDone <-chan struct{}
			)
			subscribe := func(ch chan<- netlink.LinkUpdate, done <-chan struct{}, opts netlink.LinkSubscribeOptions) error {
				subCalls++
				if subCalls == 1 {
					closeWithOverrun(ch, opts.ErrorCallback)
					return nil
				}
				secondDone = done
				closeLinkUpdatesOnStop(ch, done)
				return nil
			}
			listCalls := 0
			listFn := func() ([]netlink.Link, error) {
				listCalls++
				if listCalls == 2 {
					return []netlink.Link{mkLink("eth0", unix.IFF_LOWER_UP, netlink.OperUp)}, nil
				}
				return nil, nil
			}
			out := make(chan []LinkEvent) // unbuffered, no consumer: emit blocks
			_, exited, err := (&LinkSubscriber{}).StartWith(ctx, subscribe, listFn, unexpectedLinkByName(t), out)
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Second)
			synctest.Wait() // blocked sending eth0 on out
			cancel()
			if err := <-exited; !errors.Is(err, context.Canceled) {
				t.Errorf("exit err = %v, want context.Canceled", err)
			}
			select {
			case <-secondDone:
			default:
				t.Error("reopened subscription not closed on cancel during emit")
			}
		})
	})

	t.Run("on an already-cancelled context", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		links := make(chan []LinkEvent, 1)
		routes := make(chan RouteEvent, 1)
		for name, err := range map[string]error{
			"emitBatch":       emitBatch(links)(ctx, []LinkEvent{{Name: "eth0"}}),
			"emitBatch empty": emitBatch(links)(ctx, nil),
			"emitEach":        emitEach(routes)(ctx, []RouteEvent{{Iface: "eth0"}}),
			"emitEach empty":  emitEach(routes)(ctx, nil),
		} {
			if !errors.Is(err, context.Canceled) {
				t.Errorf("%s = %v, want context.Canceled", name, err)
			}
		}
		if len(links)+len(routes) != 0 {
			t.Error("sent events on an already-cancelled context")
		}
	})
}

// TestRouteSubscriberResyncHandlesIfaceLookupError verifies that when
// RouteList returns a default route during Resync, a failed interface
// lookup (other than LinkNotFoundError) does not drop the route and
// fabricate a RouteEventDel. Transient errors (EMFILE, ENOMEM) fail the
// snapshot and retry with backoff; permanent errors (EPERM) stop the
// subscriber.
func TestRouteSubscriberResyncHandlesIfaceLookupError(t *testing.T) {
	t.Parallel()
	t.Run("transient lookup error retries without false Del", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var logBuf bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logBuf, nil))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			var (
				mu         sync.Mutex
				subCalls   int
				lookupFail atomic.Bool
				failedDone <-chan struct{}
			)
			subscribe := func(ch chan<- netlink.RouteUpdate, done <-chan struct{}, opts netlink.RouteSubscribeOptions) error {
				mu.Lock()
				subCalls++
				call := subCalls
				mu.Unlock()
				if call == 1 {
					closeWithOverrun(ch, opts.ErrorCallback)
					return nil
				}
				if call == 2 {
					failedDone = done
				}
				closeRouteUpdatesOnStop(ch, done)
				return nil
			}
			listFn := func(_ netlink.Link, family int) ([]netlink.Route, error) {
				if family == unix.AF_INET {
					return []netlink.Route{defaultVia("192.0.2.1", 3, 100)}, nil
				}
				return nil, nil
			}
			s := &RouteSubscriber{
				Interfaces: map[string]struct{}{"eth0": {}},
				Logger:     logger,
				ifaceLookup: func(idx int) (string, error) {
					if lookupFail.Load() {
						lookupFail.Store(false)
						return "", unix.EMFILE
					}
					if idx == 3 {
						return "eth0", nil
					}
					return "", netlink.LinkNotFoundError{}
				},
			}
			out := make(chan RouteEvent, 8)
			snapshot, exited, err := s.StartWith(ctx, subscribe, listFn, out)
			if err != nil {
				t.Fatalf("StartWith = %v", err)
			}
			if got := routeEventStrings(snapshot); !slices.Equal(got, []string{"eth0 v4 add 192.0.2.1"}) {
				t.Fatalf("startup snapshot = %v", got)
			}

			// Fail the lookup on the first reopen attempt; succeed on the second.
			lookupFail.Store(true)
			time.Sleep(2 * time.Second)
			synctest.Wait()

			cancel()
			if err := <-exited; !errors.Is(err, context.Canceled) {
				t.Fatalf("exit err = %v, want context.Canceled", err)
			}

			if failedDone == nil {
				t.Fatal("expected failed reopen attempt")
			}
			select {
			case <-failedDone:
			default:
				t.Error("subscription opened for failed lookup attempt was not closed")
			}

			var events []RouteEvent
			for len(out) > 0 {
				events = append(events, <-out)
			}
			if got := routeEventStrings(events); !slices.Equal(got, []string{"eth0 v4 add 192.0.2.1"}) {
				t.Errorf("resync events = %v, want only [eth0 v4 add 192.0.2.1] (no false Del)", got)
			}
			if logs := logBuf.String(); !strings.Contains(logs, unix.EMFILE.Error()) {
				t.Errorf("logs missing EMFILE failure:\n%s", logs)
			}
		})
	})

	t.Run("permanent lookup error stops subscriber without false Del", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			var (
				subCalls   int
				lookupFail atomic.Bool
				secondDone <-chan struct{}
			)
			subscribe := func(ch chan<- netlink.RouteUpdate, done <-chan struct{}, opts netlink.RouteSubscribeOptions) error {
				subCalls++
				if subCalls == 1 {
					closeWithOverrun(ch, opts.ErrorCallback)
					return nil
				}
				secondDone = done
				closeRouteUpdatesOnStop(ch, done)
				return nil
			}
			listFn := func(_ netlink.Link, family int) ([]netlink.Route, error) {
				if family == unix.AF_INET {
					return []netlink.Route{defaultVia("192.0.2.1", 3, 100)}, nil
				}
				return nil, nil
			}
			s := &RouteSubscriber{
				Interfaces: map[string]struct{}{"eth0": {}},
				ifaceLookup: func(idx int) (string, error) {
					if lookupFail.Load() {
						return "", unix.EPERM
					}
					if idx == 3 {
						return "eth0", nil
					}
					return "", netlink.LinkNotFoundError{}
				},
			}
			out := make(chan RouteEvent, 8)
			_, exited, err := s.StartWith(ctx, subscribe, listFn, out)
			if err != nil {
				t.Fatalf("StartWith = %v", err)
			}
			lookupFail.Store(true)
			time.Sleep(time.Second)
			synctest.Wait()

			select {
			case err := <-exited:
				if !errors.Is(err, unix.EPERM) {
					t.Errorf("exit err = %v, want EPERM", err)
				}
			default:
				t.Fatal("subscriber did not stop on permanent lookup error EPERM")
			}
			if secondDone != nil {
				select {
				case <-secondDone:
				default:
					t.Error("reopened subscription not closed on EPERM lookup failure")
				}
			}
			if len(out) != 0 {
				t.Errorf("emitted %+v on failed lookup, want nothing", <-out)
			}
		})
	})
}

// TestIsRecoverableClassifiesErrors pins the boundary between transient
// faults that heal by resyncing and permanent errors that must stop the
// daemon.
func TestIsRecoverableClassifiesErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"closed subscription", errSubscriptionClosed, true},
		{"interrupted dump", netlink.ErrDumpInterrupted, true},
		{"ENOBUFS", unix.ENOBUFS, true},
		{"ENOMEM", unix.ENOMEM, true},
		{"EMFILE", unix.EMFILE, true},
		{"ENFILE", unix.ENFILE, true},
		{"EAGAIN", unix.EAGAIN, true},
		{"EINTR", unix.EINTR, true},
		{"EPERM", unix.EPERM, false},
		{"EACCES", unix.EACCES, false},
		{"EINVAL", unix.EINVAL, false},
		{"unexpected error", errors.New("unexpected"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := isRecoverable(tc.err); got != tc.want {
				t.Errorf("isRecoverable(%v) = %t, want %t", tc.err, got, tc.want)
			}
		})
	}
}

// TestRouteSubscriberIgnoresZeroLinkIndex verifies that interface-less
// default routes (LinkIndex == 0, such as unreachable, blackhole, or
// unexpanded nhid routes) are ignored at startup, on live notifications,
// during live reconcile, and during Resync — even though LinkByIndex(0)
// returns EINVAL.
func TestRouteSubscriberIgnoresZeroLinkIndex(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		unreachable := netlink.Route{
			Family:   unix.AF_INET,
			Table:    unix.RT_TABLE_MAIN,
			Priority: 4278198272,
			// LinkIndex == 0: no output interface.
		}
		eth0V4 := defaultVia("192.0.2.1", 3, 100)
		eth0V4Next := defaultVia("192.0.2.2", 3, 100)

		var (
			mu          sync.Mutex
			subCalls    int
			firstCh     chan<- netlink.RouteUpdate
			triggerFail = make(chan struct{})
			phase       atomic.Int32 // 0=startup, 1=live and Resync
		)
		subscribe := func(ch chan<- netlink.RouteUpdate, done <-chan struct{}, opts netlink.RouteSubscribeOptions) error {
			mu.Lock()
			subCalls++
			call := subCalls
			mu.Unlock()
			if call == 1 {
				firstCh = ch
				go func() {
					defer close(ch)
					select {
					case <-triggerFail:
						opts.ErrorCallback(errOverrunText)
					case <-done:
					}
				}()
				return nil
			}
			closeRouteUpdatesOnStop(ch, done)
			return nil
		}
		listFn := func(_ netlink.Link, family int) ([]netlink.Route, error) {
			if family != unix.AF_INET {
				return nil, nil
			}
			if phase.Load() == 0 {
				return []netlink.Route{unreachable, eth0V4}, nil
			}
			return []netlink.Route{unreachable, eth0V4Next}, nil
		}
		s := &RouteSubscriber{
			Interfaces: map[string]struct{}{"eth0": {}},
			ifaceLookup: func(idx int) (string, error) {
				// Mimic netlink.LinkByIndex(0), which fails with EINVAL.
				if idx <= 0 {
					return "", unix.EINVAL
				}
				if idx == 3 {
					return "eth0", nil
				}
				return "", netlink.LinkNotFoundError{}
			},
		}
		out := make(chan RouteEvent, 8)
		snapshot, exited, err := s.StartWith(ctx, subscribe, listFn, out)
		if err != nil {
			t.Fatalf("StartWith failed with LinkIndex=0 default present: %v", err)
		}
		if got := routeEventStrings(snapshot); !slices.Equal(got, []string{"eth0 v4 add 192.0.2.1"}) {
			t.Fatalf("startup snapshot = %v, want [eth0 v4 add 192.0.2.1]", got)
		}

		// Live notification for an interface-less default is ignored.
		phase.Store(1)
		firstCh <- netlink.RouteUpdate{Type: unix.RTM_NEWROUTE, Route: unreachable}
		synctest.Wait()
		if len(out) != 0 {
			t.Fatalf("interface-less notification emitted %+v, want nothing", <-out)
		}

		// Live reconcile for eth0 succeeds while unreachable default is listed.
		firstCh <- netlink.RouteUpdate{Type: unix.RTM_NEWROUTE, Route: eth0V4Next}
		synctest.Wait()
		select {
		case ev := <-out:
			if got := routeEventStrings([]RouteEvent{ev}); !slices.Equal(got, []string{"eth0 v4 add 192.0.2.2"}) {
				t.Fatalf("live reconcile = %v, want [eth0 v4 add 192.0.2.2]", got)
			}
		default:
			t.Fatal("missing live reconcile event")
		}

		// Resync succeeds while unreachable default is listed.
		close(triggerFail)
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case ev := <-out:
			if got := routeEventStrings([]RouteEvent{ev}); !slices.Equal(got, []string{"eth0 v4 add 192.0.2.2"}) {
				t.Fatalf("resync event = %v, want [eth0 v4 add 192.0.2.2]", got)
			}
		default:
			t.Fatal("missing resync event with LinkIndex=0 default present")
		}

		cancel()
		if err := <-exited; !errors.Is(err, context.Canceled) {
			t.Errorf("exit err = %v, want context.Canceled", err)
		}
	})
}
