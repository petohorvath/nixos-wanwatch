package rtnl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// mkRouteUpdate builds a RouteUpdate shaped like one of the
// kernel's RTM_NEWROUTE/RTM_DELROUTE messages, so handleUpdate
// can be driven without a real netlink socket.
func mkRouteUpdate(msgType uint16, family int, table int, gw net.IP, ifindex int, dst *net.IPNet) netlink.RouteUpdate {
	return netlink.RouteUpdate{
		Type: msgType,
		Route: netlink.Route{
			Family:    family,
			Table:     table,
			Gw:        gw,
			LinkIndex: ifindex,
			Dst:       dst,
		},
	}
}

// mkSub builds a RouteSubscriber whose ifaceLookup resolves
// indexes via `idx2name`. Tests that pass an empty map will not
// resolve any interface — the handler should drop those events.
func mkSub(watched map[string]struct{}, idx2name map[int]string) *RouteSubscriber {
	return &RouteSubscriber{
		Interfaces: watched,
		ifaceLookup: func(idx int) (string, error) {
			if name, ok := idx2name[idx]; ok {
				return name, nil
			}
			return "", netlink.LinkNotFoundError{}
		},
	}
}

func TestRouteFamilyStrings(t *testing.T) {
	t.Parallel()
	if RouteFamilyV4.String() != "v4" {
		t.Errorf("RouteFamilyV4 = %q, want v4", RouteFamilyV4.String())
	}
	if RouteFamilyV6.String() != "v6" {
		t.Errorf("RouteFamilyV6 = %q, want v6", RouteFamilyV6.String())
	}
}

func TestRouteEventOpStrings(t *testing.T) {
	t.Parallel()
	if RouteEventAdd.String() != "add" {
		t.Errorf("RouteEventAdd = %q, want add", RouteEventAdd.String())
	}
	if RouteEventDel.String() != "del" {
		t.Errorf("RouteEventDel = %q, want del", RouteEventDel.String())
	}
}

func TestIsDefaultRouteAcceptsNilDst(t *testing.T) {
	t.Parallel()
	if !isDefaultRoute(netlink.Route{Dst: nil}) {
		t.Error("Dst==nil not recognized as default")
	}
}

func TestIsDefaultRouteAcceptsZeroIP(t *testing.T) {
	t.Parallel()
	r := netlink.Route{Dst: &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}}
	if !isDefaultRoute(r) {
		t.Error("0.0.0.0/0 not recognized as default")
	}
}

func TestIsDefaultRouteRejectsSpecific(t *testing.T) {
	t.Parallel()
	_, dst, _ := net.ParseCIDR("192.0.2.0/24")
	if isDefaultRoute(netlink.Route{Dst: dst}) {
		t.Error("192.0.2.0/24 misclassified as default")
	}
}

func TestIsDefaultRouteAcceptsNilDstIP(t *testing.T) {
	t.Parallel()
	// A Dst present but carrying no address names no prefix, so it
	// reads as the default route, like Dst==nil.
	if !isDefaultRoute(netlink.Route{Dst: &net.IPNet{}}) {
		t.Error("Dst with nil IP not recognized as default")
	}
}

func TestRouteFamilyFromAFV4(t *testing.T) {
	t.Parallel()
	if routeFamilyFromAF(unix.AF_INET) != RouteFamilyV4 {
		t.Error("AF_INET did not map to RouteFamilyV4")
	}
}

func TestRouteFamilyFromAFV6(t *testing.T) {
	t.Parallel()
	if routeFamilyFromAF(unix.AF_INET6) != RouteFamilyV6 {
		t.Error("AF_INET6 did not map to RouteFamilyV6")
	}
}

func TestRouteFamilyFromAFDefaultsV4(t *testing.T) {
	t.Parallel()
	// Unknown AF (future-proofing): default to v4 rather than
	// panicking. Caller drops events of any family it doesn't
	// understand at the next layer.
	if routeFamilyFromAF(99) != RouteFamilyV4 {
		t.Error("unknown AF did not default to v4")
	}
}

// handleRoute runs handleUpdate on a single-path route update, which
// yields at most one candidate, and returns that candidate's event.
func handleRoute(t *testing.T, s *RouteSubscriber, upd netlink.RouteUpdate) (RouteEvent, bool) {
	t.Helper()
	candidates, err := s.handleUpdate(upd)
	if err != nil {
		t.Fatalf("handleUpdate = %v, want nil", err)
	}
	if len(candidates) > 1 {
		t.Fatalf("handleUpdate = %d candidates for a single-path route, want at most 1", len(candidates))
	}
	if len(candidates) == 0 {
		return RouteEvent{}, false
	}
	return candidates[0].RouteEvent, true
}

func TestRouteHandleUpdateEmitsAdd(t *testing.T) {
	t.Parallel()
	s := mkSub(map[string]struct{}{"eth0": {}}, map[int]string{3: "eth0"})
	gw := net.ParseIP("192.0.2.1")
	upd := mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET, unix.RT_TABLE_MAIN, gw, 3, nil)

	ev, ok := handleRoute(t, s, upd)
	if !ok {
		t.Fatal("default-route add did not emit")
	}
	if ev.Op != RouteEventAdd {
		t.Errorf("Op = %v, want Add", ev.Op)
	}
	if ev.Iface != "eth0" {
		t.Errorf("Iface = %q, want eth0", ev.Iface)
	}
	if ev.Family != RouteFamilyV4 {
		t.Errorf("Family = %v, want v4", ev.Family)
	}
	if !ev.Gateway.Equal(gw) {
		t.Errorf("Gateway = %v, want %v", ev.Gateway, gw)
	}
	if ev.Time.IsZero() {
		t.Error("Time = zero; want stamped")
	}
}

func TestRouteHandleUpdateEmitsDel(t *testing.T) {
	t.Parallel()
	s := mkSub(map[string]struct{}{"eth0": {}}, map[int]string{3: "eth0"})
	upd := mkRouteUpdate(unix.RTM_DELROUTE, unix.AF_INET, unix.RT_TABLE_MAIN, net.ParseIP("192.0.2.1"), 3, nil)

	ev, ok := handleRoute(t, s, upd)
	if !ok {
		t.Fatal("default-route del did not emit")
	}
	if ev.Op != RouteEventDel {
		t.Errorf("Op = %v, want Del", ev.Op)
	}
}

func TestRouteHandleUpdateEmitsV6(t *testing.T) {
	t.Parallel()
	s := mkSub(map[string]struct{}{"eth0": {}}, map[int]string{3: "eth0"})
	gw := net.ParseIP("2001:db8::1")
	upd := mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET6, unix.RT_TABLE_MAIN, gw, 3, nil)

	ev, ok := handleRoute(t, s, upd)
	if !ok {
		t.Fatal("v6 default-route add did not emit")
	}
	if ev.Family != RouteFamilyV6 {
		t.Errorf("Family = %v, want v6", ev.Family)
	}
	if !ev.Gateway.Equal(gw) {
		t.Errorf("Gateway = %v, want %v", ev.Gateway, gw)
	}
}

func TestRouteHandleUpdateEmitsScopeLink(t *testing.T) {
	t.Parallel()
	// Point-to-point links install scope-link defaults with no
	// Gw set — the subscriber must still surface them (Gateway
	// = nil signals "interface, no next-hop").
	s := mkSub(map[string]struct{}{"wg0": {}}, map[int]string{5: "wg0"})
	upd := mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET, unix.RT_TABLE_MAIN, nil, 5, nil)

	ev, ok := handleRoute(t, s, upd)
	if !ok {
		t.Fatal("scope-link default did not emit")
	}
	if ev.Gateway != nil {
		t.Errorf("Gateway = %v, want nil for point-to-point", ev.Gateway)
	}
}

func TestRouteHandleUpdateFiltersNonMainTable(t *testing.T) {
	t.Parallel()
	// Routes the daemon itself writes go to per-group tables.
	// Without this filter, the daemon would see its own writes
	// echoed back as discovery events and could loop.
	s := mkSub(map[string]struct{}{"eth0": {}}, map[int]string{3: "eth0"})
	upd := mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET, 100, net.ParseIP("192.0.2.1"), 3, nil)

	if _, ok := handleRoute(t, s, upd); ok {
		t.Error("table=100 emitted; want filtered")
	}
}

func TestRouteHandleUpdateFiltersNonDefault(t *testing.T) {
	t.Parallel()
	s := mkSub(map[string]struct{}{"eth0": {}}, map[int]string{3: "eth0"})
	_, dst, _ := net.ParseCIDR("192.0.2.0/24")
	upd := mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET, unix.RT_TABLE_MAIN, net.ParseIP("192.0.2.1"), 3, dst)

	if _, ok := handleRoute(t, s, upd); ok {
		t.Error("specific-prefix route emitted; want filtered")
	}
}

func TestRouteHandleUpdateFiltersByInterfaceSet(t *testing.T) {
	t.Parallel()
	s := mkSub(map[string]struct{}{"eth0": {}}, map[int]string{3: "eth0", 4: "wwan0"})
	upd := mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET, unix.RT_TABLE_MAIN, net.ParseIP("100.64.0.1"), 4, nil)

	if _, ok := handleRoute(t, s, upd); ok {
		t.Error("wwan0 emitted despite not being in watched set")
	}
}

func TestRouteHandleUpdateNilInterfaceSetMatchesAll(t *testing.T) {
	t.Parallel()
	s := mkSub(nil, map[int]string{3: "eth0"})
	upd := mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET, unix.RT_TABLE_MAIN, net.ParseIP("192.0.2.1"), 3, nil)

	if _, ok := handleRoute(t, s, upd); !ok {
		t.Error("nil Interfaces set did not match every interface")
	}
}

func TestRouteHandleUpdateDropsUnknownIfindex(t *testing.T) {
	t.Parallel()
	// LinkByIndex fails for ifindex with no live link. The handler
	// drops these silently — we can't safely emit an event without
	// a name to attribute it to.
	s := mkSub(map[string]struct{}{"eth0": {}}, map[int]string{})
	upd := mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET, unix.RT_TABLE_MAIN, net.ParseIP("192.0.2.1"), 99, nil)

	if _, ok := handleRoute(t, s, upd); ok {
		t.Error("update with unresolvable ifindex emitted; want dropped")
	}
}

func TestRouteHandleUpdateIgnoresUnknownMsgType(t *testing.T) {
	t.Parallel()
	s := mkSub(map[string]struct{}{"eth0": {}}, map[int]string{3: "eth0"})
	upd := mkRouteUpdate(unix.RTM_GETROUTE, unix.AF_INET, unix.RT_TABLE_MAIN, net.ParseIP("192.0.2.1"), 3, nil)

	if _, ok := handleRoute(t, s, upd); ok {
		t.Error("RTM_GETROUTE emitted; want ignored")
	}
}

func TestRouteHandleUpdateCachesIfaceLookup(t *testing.T) {
	t.Parallel()
	// Each lookup call increments `calls`. After two updates on
	// the same ifindex, ifaceLookup must have been invoked once.
	var calls int
	s := &RouteSubscriber{
		Interfaces: map[string]struct{}{"eth0": {}},
		ifaceLookup: func(int) (string, error) {
			calls++
			return "eth0", nil
		},
	}
	upd := mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET, unix.RT_TABLE_MAIN, net.ParseIP("192.0.2.1"), 3, nil)

	if _, ok := handleRoute(t, s, upd); !ok {
		t.Fatal("first update did not emit")
	}
	if _, ok := handleRoute(t, s, upd); !ok {
		t.Fatal("second update did not emit")
	}
	if calls != 1 {
		t.Errorf("ifaceLookup called %d times, want 1 (cache miss only on first)", calls)
	}
}

func TestRouteRunLoopForwardsEvent(t *testing.T) {
	t.Parallel()
	updates := make(chan netlink.RouteUpdate, 1)
	out := make(chan RouteEvent, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s := mkSub(map[string]struct{}{"eth0": {}}, map[int]string{3: "eth0"})
	updates <- mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET, unix.RT_TABLE_MAIN, net.ParseIP("192.0.2.1"), 3, nil)

	errCh := make(chan error, 1)
	listFn := func(netlink.Link, int) ([]netlink.Route, error) {
		return []netlink.Route{mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET, unix.RT_TABLE_MAIN, net.ParseIP("192.0.2.1"), 3, nil).Route}, nil
	}
	go func() { errCh <- s.runLoop(ctx, updates, listFn, map[routeKey]struct{}{}, out) }()

	select {
	case ev := <-out:
		if ev.Iface != "eth0" || ev.Op != RouteEventAdd {
			t.Errorf("event = %+v, want eth0/add", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for runLoop to forward event")
	}

	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

func TestRouteRunLoopReturnsOnUpdatesClosed(t *testing.T) {
	t.Parallel()
	updates := make(chan netlink.RouteUpdate)
	out := make(chan RouteEvent, 1)
	close(updates)

	err := (&RouteSubscriber{}).runLoop(context.Background(), updates, emptyRouteList, map[routeKey]struct{}{}, out)
	if !errors.Is(err, errSubscriptionClosed) {
		t.Fatalf("runLoop on closed channel = %v, want errSubscriptionClosed", err)
	}
}

func TestRouteRunLoopCancelsBetweenUpdates(t *testing.T) {
	t.Parallel()
	updates := make(chan netlink.RouteUpdate)
	out := make(chan RouteEvent, 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := (&RouteSubscriber{}).runLoop(ctx, updates, emptyRouteList, map[routeKey]struct{}{}, out)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

// TestRouteRunLoopSkipsNonMatchingUpdate: a live update that
// handleUpdate filters out triggers no route read and no RouteEvent.
// The daemon's own Group-table writes arrive as such updates; reading
// routes for them would feed each Apply back into reconcile, refresh,
// and another rewrite.
func TestRouteRunLoopSkipsNonMatchingUpdate(t *testing.T) {
	t.Parallel()
	const groupTable = 100
	gw4, gw6 := net.ParseIP("192.0.2.1"), net.ParseIP("2001:db8::1")
	_, specific, _ := net.ParseCIDR("198.51.100.0/24")
	for _, tc := range []struct {
		name string
		upd  netlink.RouteUpdate
	}{
		{"default route added to a Group table", mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET, groupTable, gw4, 3, nil)},
		{"default route deleted from a Group table", mkRouteUpdate(unix.RTM_DELROUTE, unix.AF_INET, groupTable, gw4, 3, nil)},
		{"IPv6 default route added to a Group table", mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET6, groupTable, gw6, 3, nil)},
		{"non-default route in the main table", mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET, unix.RT_TABLE_MAIN, gw4, 3, specific)},
		{"default route on an unwatched interface", mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET, unix.RT_TABLE_MAIN, gw4, 4, nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := mkSub(map[string]struct{}{"eth0": {}}, map[int]string{3: "eth0", 4: "lan0"})
			updates := make(chan netlink.RouteUpdate, 1)
			updates <- tc.upd
			close(updates)
			listCalls := 0
			listFn := func(netlink.Link, int) ([]netlink.Route, error) {
				listCalls++
				return []netlink.Route{tc.upd.Route}, nil
			}
			out := make(chan RouteEvent, 1)

			err := s.runLoop(t.Context(), updates, listFn, map[routeKey]struct{}{}, out)
			if !errors.Is(err, errSubscriptionClosed) {
				t.Fatalf("runLoop = %v, want errSubscriptionClosed", err)
			}
			if listCalls != 0 {
				t.Errorf("RouteList calls = %d, want 0", listCalls)
			}
			if len(out) != 0 {
				t.Errorf("runLoop emitted %+v, want no RouteEvent", <-out)
			}
		})
	}
}

// TestRouteRunLoopCancelsBlockedSend: cancellation while runLoop waits
// to queue a RouteEvent on an out nobody reads returns ctx's error.
func TestRouteRunLoopCancelsBlockedSend(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := mkSub(map[string]struct{}{"eth0": {}}, map[int]string{3: "eth0"})
	upd := mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET, unix.RT_TABLE_MAIN, net.ParseIP("192.0.2.1"), 3, nil)
	updates := make(chan netlink.RouteUpdate, 1)
	updates <- upd
	listed := make(chan struct{})
	listFn := func(netlink.Link, int) ([]netlink.Route, error) {
		close(listed)
		return []netlink.Route{upd.Route}, nil
	}
	out := make(chan RouteEvent) // No consumer: the send blocks.
	errCh := make(chan error, 1)
	go func() { errCh <- s.runLoop(ctx, updates, listFn, map[routeKey]struct{}{}, out) }()

	// After the read, runLoop's only exit is the send's cancellation.
	select {
	case <-listed:
	case <-time.After(time.Second):
		t.Fatal("runLoop did not read routes for the update")
	}
	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("runLoop = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("runLoop stayed blocked sending on out after cancellation")
	}
}

// TestRouteReconcileViaCancelledAtEntry: a cancelled ctx stops the
// reconcile before it reads any routes.
func TestRouteReconcileViaCancelledAtEntry(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	listCalls := 0
	listFn := func(netlink.Link, int) ([]netlink.Route, error) {
		listCalls++
		return nil, nil
	}
	s := mkSub(map[string]struct{}{"eth0": {}}, map[int]string{3: "eth0"})
	ev, err := s.reconcileVia(ctx, listFn, RouteEvent{Op: RouteEventAdd, Iface: "eth0", Family: RouteFamilyV4}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("reconcileVia = %v, want context.Canceled", err)
	}
	if listCalls != 0 {
		t.Errorf("RouteList calls = %d, want 0", listCalls)
	}
	if ev.Iface != "" || !ev.Time.IsZero() {
		t.Errorf("event = %+v, want zero RouteEvent", ev)
	}
}

func TestInterfaceNameByIndexResolvesLoopback(t *testing.T) {
	t.Parallel()
	// `lo` is on every Linux host. ifindex 1 is the kernel
	// convention but not a contract; lookup-by-name → ifindex →
	// lookup-by-index lets the test work regardless of the host's
	// interface enumeration order.
	lo, err := net.InterfaceByName("lo")
	if err != nil {
		t.Skipf("no `lo` interface on this host: %v", err)
	}
	name, err := interfaceNameByIndex(lo.Index)
	if err != nil {
		t.Fatalf("interfaceNameByIndex(%d) = %v, want nil", lo.Index, err)
	}
	if name != "lo" {
		t.Errorf("interfaceNameByIndex(%d) = %q, want %q", lo.Index, name, "lo")
	}
}

func TestInterfaceNameByIndexRejectsBogusIndex(t *testing.T) {
	t.Parallel()
	// 0x7fff_ffff is "highly unlikely to be a real ifindex"; the
	// kernel won't hand out an ifindex that large in any realistic
	// runner. interfaceNameByIndex must surface netlink.LinkNotFoundError
	// so callers can distinguish a vanished link from an OS error.
	_, err := interfaceNameByIndex(0x7fffffff)
	var notFound netlink.LinkNotFoundError
	if !errors.As(err, &notFound) {
		t.Errorf("interfaceNameByIndex(bogus) = %v, want LinkNotFoundError", err)
	}
}

// TestRouteSubscriberStartWrapsSubscribeError: same shape as the
// link-subscriber wrap-test — pin the `rtnl: RouteSubscribe:`
// prefix so logs name the layer.
func TestRouteSubscriberStartWrapsSubscribeError(t *testing.T) {
	t.Parallel()
	want := errors.New("netlink: route subscribe denied")
	subscribe := func(chan<- netlink.RouteUpdate, <-chan struct{}, netlink.RouteSubscribeOptions) error {
		return want
	}
	_, _, err := (&RouteSubscriber{}).StartWith(context.Background(), subscribe, emptyRouteList, make(chan RouteEvent, 1))
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want subscribe-error chained via %%w", err)
	}
	if !strings.Contains(err.Error(), "rtnl: RouteSubscribe") {
		t.Errorf("err = %q, want 'rtnl: RouteSubscribe' prefix", err.Error())
	}
}

// TestRouteSubscriberStartWiresSubscribeToRunLoop: pushing a
// default-route update through the seam yields a RouteEvent.
// Uses an ifaceLookup stub so the test doesn't need real
// netlink-resolvable ifindices. The subscription also forces its
// receive buffer size past net.core.rmem_max.
func TestRouteSubscriberStartWiresSubscribeToRunLoop(t *testing.T) {
	t.Parallel()
	subscribed := make(chan struct{})
	subscribe := func(ch chan<- netlink.RouteUpdate, done <-chan struct{}, opts netlink.RouteSubscribeOptions) error {
		if opts.ReceiveBufferSize != netlinkRcvBufBytes || !opts.ReceiveBufferForceSize {
			t.Errorf("receive buffer = %d (force %t), want %d forced past net.core.rmem_max",
				opts.ReceiveBufferSize, opts.ReceiveBufferForceSize, netlinkRcvBufBytes)
		}
		ch <- mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET, unix.RT_TABLE_MAIN, net.ParseIP("192.0.2.1"), 7, nil)
		closeRouteUpdatesOnStop(ch, done)
		close(subscribed)
		return nil
	}
	s := &RouteSubscriber{
		ifaceLookup: func(idx int) (string, error) {
			if idx == 7 {
				return "eth0", nil
			}
			return "", netlink.LinkNotFoundError{}
		},
	}
	out := make(chan RouteEvent, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	listed := false
	listFn := func(_ netlink.Link, family int) ([]netlink.Route, error) {
		if family != unix.AF_INET {
			return nil, nil
		}
		if !listed {
			listed = true
			return nil, nil
		}
		return []netlink.Route{mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET, unix.RT_TABLE_MAIN, net.ParseIP("192.0.2.1"), 7, nil).Route}, nil
	}
	_, done, err := s.StartWith(ctx, subscribe, listFn, out)
	if err != nil {
		t.Fatal(err)
	}

	<-subscribed
	select {
	case ev := <-out:
		if ev.Iface != "eth0" || ev.Gateway.String() != "192.0.2.1" {
			t.Errorf("event = %+v, want eth0/192.0.2.1", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("no RouteEvent within 1s; subscribe→runLoop wiring broken")
	}

	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("subscriber returned %v, want context.Canceled", err)
	}
}

// TestRouteSubscriberReadSnapshotWrapsListError: a RouteList failure
// for either family must be wrapped with the daemon-side prefix.
func TestRouteSubscriberReadSnapshotWrapsListError(t *testing.T) {
	t.Parallel()
	want := errors.New("netlink: route list denied")
	listFn := func(netlink.Link, int) ([]netlink.Route, error) { return nil, want }

	s := &RouteSubscriber{}
	_, err := s.readSnapshot(t.Context(), listFn)
	if !errors.Is(err, want) {
		t.Errorf("err = %v, want list-error chained via %%w", err)
	}
	if !strings.Contains(err.Error(), "rtnl: RouteList") {
		t.Errorf("err = %q, want 'rtnl: RouteList' prefix", err.Error())
	}
}

// TestRouteSubscriberReadSnapshotEmitsPerFamilyDefaults: a non-empty
// RouteList for each family must return a RouteEvent per default
// route on a watched iface. The stub returns a single v4 default
// for the first call and nothing for v6 — assert one event.
func TestRouteSubscriberReadSnapshotEmitsPerFamilyDefaults(t *testing.T) {
	t.Parallel()
	calls := 0
	listFn := func(_ netlink.Link, family int) ([]netlink.Route, error) {
		calls++
		if family == unix.AF_INET {
			return []netlink.Route{{
				Table:     unix.RT_TABLE_MAIN,
				Family:    unix.AF_INET,
				LinkIndex: 7,
				Gw:        net.ParseIP("192.0.2.1"),
			}}, nil
		}
		return nil, nil
	}
	s := &RouteSubscriber{
		ifaceLookup: func(idx int) (string, error) {
			if idx == 7 {
				return "eth0", nil
			}
			return "", netlink.LinkNotFoundError{}
		},
	}
	snapshot, err := s.readSnapshot(t.Context(), listFn)
	if err != nil {
		t.Fatalf("readSnapshot = %v, want nil", err)
	}
	if calls != 2 {
		t.Errorf("RouteList calls = %d, want 2 (one per family)", calls)
	}
	if got := len(snapshot); got != 1 {
		t.Fatalf("len(snapshot) = %d, want 1 (v4 default on eth0)", got)
	}
	ev := snapshot[0]
	if ev.Iface != "eth0" || ev.Gateway.String() != "192.0.2.1" || ev.Family != RouteFamilyV4 {
		t.Errorf("event = %+v, want eth0/v4/192.0.2.1", ev)
	}
}

// TestRouteSubscriberStartSurfacesErrorCallbackCause: the route
// twin of the link-subscriber cause-surfacing test — a dead
// subscription must log the ErrorCallback's cause and resync rather
// than exiting.
func TestRouteSubscriberStartSurfacesErrorCallbackCause(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, nil))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		want := errors.New("netlink: receive failed: ENOBUFS")
		calls := 0
		subscribe := func(ch chan<- netlink.RouteUpdate, done <-chan struct{}, opts netlink.RouteSubscribeOptions) error {
			calls++
			if calls == 1 {
				opts.ErrorCallback(want)
				close(ch)
				return nil
			}
			closeRouteUpdatesOnStop(ch, done)
			return nil
		}
		s := &RouteSubscriber{Logger: logger}
		_, exited, err := s.StartWith(ctx, subscribe, emptyRouteList, make(chan RouteEvent, 1))
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case err := <-exited:
			t.Fatalf("subscriber exited on closed subscription: %v", err)
		default:
		}
		cancel()
		if err := <-exited; !errors.Is(err, context.Canceled) {
			t.Fatalf("exit err = %v, want context.Canceled", err)
		}
		logs := logBuf.String()
		if !strings.Contains(logs, want.Error()) {
			t.Errorf("logs missing ErrorCallback cause %q:\n%s", want, logs)
		}
		if !strings.Contains(logs, "subscription ended") {
			t.Errorf("logs missing 'subscription ended' context:\n%s", logs)
		}
	})
}

func emptyRouteList(netlink.Link, int) ([]netlink.Route, error) { return nil, nil }

// Model the library's channel closure when its subscription socket closes.
func closeRouteUpdatesOnStop(ch chan<- netlink.RouteUpdate, done <-chan struct{}) {
	go func() {
		<-done
		close(ch)
	}()
}

func TestRouteSubscriberStartCapturesGatewayDuringSnapshot(t *testing.T) {
	t.Parallel()
	s := mkSub(map[string]struct{}{"eth0": {}}, map[int]string{7: "eth0"})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	out := make(chan RouteEvent, 1)
	var updates chan<- netlink.RouteUpdate
	subscribe := func(ch chan<- netlink.RouteUpdate, done <-chan struct{}, _ netlink.RouteSubscribeOptions) error {
		updates = ch
		closeRouteUpdatesOnStop(ch, done)
		return nil
	}
	var installed []netlink.Route
	listFn := func(_ netlink.Link, family int) ([]netlink.Route, error) {
		if family != unix.AF_INET6 {
			return nil, nil
		}
		if installed == nil {
			// The IPv6 snapshot is empty. Install a route just after
			// that read; only the already-open subscription catches it.
			upd := mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET6, unix.RT_TABLE_MAIN, net.ParseIP("fd00:1::1"), 7, nil)
			installed = []netlink.Route{upd.Route}
			if updates != nil {
				updates <- upd
			}
			return nil, nil
		}
		return installed, nil
	}
	_, exited, err := s.StartWith(ctx, subscribe, listFn, out)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-exited:
		case <-time.After(time.Second):
			t.Error("subscriber did not stop after cancellation")
		}
	})
	select {
	case ev := <-out:
		if ev.Iface != "eth0" || ev.Family != RouteFamilyV6 || ev.Op != RouteEventAdd || ev.Gateway.String() != "fd00:1::1" {
			t.Errorf("event = %+v, want eth0/v6/add/fd00:1::1", ev)
		}
	case <-ctx.Done():
		t.Fatal("gateway stayed empty: route installed during subscriber startup was missed")
	}
}

// TestRouteSubscriberStartReconcilesQueuedChanges: notifications
// queued before or after the snapshot describe history it may already
// include. Each is read as the interface's current default route, so
// obsolete Gateways never reach out, whether the history was buffered
// during the snapshot or delivered after Start returned.
func TestRouteSubscriberStartReconcilesQueuedChanges(t *testing.T) {
	t.Parallel()
	for _, family := range []int{unix.AF_INET, unix.AF_INET6} {
		oldGw, newGw := net.ParseIP("192.0.2.1"), net.ParseIP("192.0.2.3")
		if family == unix.AF_INET6 {
			oldGw, newGw = net.ParseIP("fd00:1::1"), net.ParseIP("fd00:1::3")
		}
		old := mkRouteUpdate(unix.RTM_NEWROUTE, family, unix.RT_TABLE_MAIN, oldGw, 7, nil)
		removed := old
		removed.Type = unix.RTM_DELROUTE
		replacement := mkRouteUpdate(unix.RTM_NEWROUTE, family, unix.RT_TABLE_MAIN, newGw, 7, nil)
		for _, tc := range []struct {
			name         string
			snapshot     []netlink.Route
			current      []netlink.Route
			queued       []netlink.RouteUpdate
			wantSnapshot []string // the snapshot Start returns
			wantLive     []string // the events queued on out afterwards
		}{
			{
				name:         "delete after snapshot",
				snapshot:     []netlink.Route{old.Route},
				queued:       []netlink.RouteUpdate{removed},
				wantSnapshot: []string{"add " + oldGw.String()},
				wantLive:     []string{"del " + oldGw.String()},
			},
			{
				name:     "add then delete after empty snapshot",
				queued:   []netlink.RouteUpdate{old, removed},
				wantLive: []string{"del " + oldGw.String(), "del " + oldGw.String()},
			},
			{
				name:         "replacement after snapshot",
				snapshot:     []netlink.Route{old.Route},
				current:      []netlink.Route{replacement.Route},
				queued:       []netlink.RouteUpdate{removed, replacement},
				wantSnapshot: []string{"add " + oldGw.String()},
				wantLive:     []string{"add " + newGw.String(), "add " + newGw.String()},
			},
			{
				// The delete's read leaves the deleted route out even
				// though the same route is back; the re-add's own
				// notification restores it.
				name:         "delete then re-add after snapshot",
				snapshot:     []netlink.Route{old.Route},
				current:      []netlink.Route{old.Route},
				queued:       []netlink.RouteUpdate{removed, old},
				wantSnapshot: []string{"add " + oldGw.String()},
				wantLive:     []string{"del " + oldGw.String(), "add " + oldGw.String()},
			},
			{
				name:         "snapshot already includes queued changes",
				snapshot:     []netlink.Route{replacement.Route},
				current:      []netlink.Route{replacement.Route},
				queued:       []netlink.RouteUpdate{old, removed, replacement},
				wantSnapshot: []string{"add " + newGw.String()},
				wantLive:     []string{"add " + newGw.String(), "add " + newGw.String(), "add " + newGw.String()},
			},
		} {
			for _, afterStart := range []bool{false, true} {
				delivery := "buffered during snapshot"
				if afterStart {
					delivery = "delivered after Start"
				}
				t.Run(routeFamilyFromAF(family).String()+"/"+tc.name+"/"+delivery, func(t *testing.T) {
					t.Parallel()
					testRouteStartupHistory(t, family, tc.snapshot, tc.current, tc.queued, afterStart, tc.wantSnapshot, tc.wantLive)
				})
			}
		}
	}
}

// testRouteStartupHistory starts a RouteSubscriber on eth0 whose
// first family route list returns snapshot and every later one
// current. The queued updates reach the subscription either while
// the snapshot is read or after Start returns. It checks the snapshot
// Start returned and the events the live loop queued.
func testRouteStartupHistory(t *testing.T, family int, snapshot, current []netlink.Route, queued []netlink.RouteUpdate, afterStart bool, wantSnapshot, wantLive []string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := mkSub(map[string]struct{}{"eth0": {}}, map[int]string{7: "eth0"})
		var updates chan<- netlink.RouteUpdate
		subscribe := func(ch chan<- netlink.RouteUpdate, done <-chan struct{}, opts netlink.RouteSubscribeOptions) error {
			if opts.ListExisting {
				t.Error("ListExisting enabled despite malformed library dump request")
			}
			updates = ch
			closeRouteUpdatesOnStop(ch, done)
			return nil
		}
		sendHistory := func() {
			for _, upd := range queued {
				updates <- upd
			}
		}
		listed := false
		listFn := func(_ netlink.Link, af int) ([]netlink.Route, error) {
			if af != family {
				return nil, nil
			}
			if listed {
				return current, nil
			}
			listed = true
			if !afterStart {
				sendHistory()
			}
			return snapshot, nil
		}
		out := make(chan RouteEvent, len(wantLive))
		started, exited, err := s.StartWith(ctx, subscribe, listFn, out)
		if err != nil {
			t.Fatal(err)
		}
		if afterStart {
			sendHistory()
		}
		synctest.Wait()
		cancel()
		if err := <-exited; !errors.Is(err, context.Canceled) {
			t.Fatalf("subscriber = %v, want context.Canceled", err)
		}
		var live []RouteEvent
		for len(out) > 0 {
			live = append(live, <-out)
		}
		for _, check := range []struct {
			name   string
			events []RouteEvent
			want   []string
		}{
			{"snapshot", started, wantSnapshot},
			{"live events", live, wantLive},
		} {
			var got []string
			for _, ev := range check.events {
				if ev.Iface != "eth0" || ev.Family != routeFamilyFromAF(family) {
					t.Errorf("%s: event = %+v, want eth0/%v", check.name, ev, routeFamilyFromAF(family))
				}
				got = append(got, ev.Op.String()+" "+ev.Gateway.String())
			}
			if !slices.Equal(got, check.want) {
				t.Errorf("%s = %v, want %v", check.name, got, check.want)
			}
		}
	})
}

// TestRouteSubscriberStartReturnsSnapshotLargerThanOut: Start returns
// the snapshot instead of queuing it, so a dump with more default
// routes than out can hold cannot block startup before a consumer
// reads out.
func TestRouteSubscriberStartReturnsSnapshotLargerThanOut(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	subscribe := func(ch chan<- netlink.RouteUpdate, done <-chan struct{}, _ netlink.RouteSubscribeOptions) error {
		closeRouteUpdatesOnStop(ch, done)
		return nil
	}
	ifaces := make(map[int]string)
	var routes []netlink.Route
	for i := range 100 {
		ifaces[i+1] = fmt.Sprintf("wan%d", i)
		upd := mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET, unix.RT_TABLE_MAIN, net.ParseIP("192.0.2.1"), i+1, nil)
		routes = append(routes, upd.Route)
	}
	listFn := func(_ netlink.Link, family int) ([]netlink.Route, error) {
		if family == unix.AF_INET {
			return routes, nil
		}
		return nil, nil
	}
	s := mkSub(nil, ifaces)
	started := make(chan []RouteEvent, 1)
	go func() {
		snapshot, _, err := s.StartWith(ctx, subscribe, listFn, make(chan RouteEvent))
		if err != nil {
			t.Error(err)
		}
		started <- snapshot
	}()
	select {
	case snapshot := <-started:
		if len(snapshot) != len(routes) {
			t.Errorf("len(snapshot) = %d, want %d", len(snapshot), len(routes))
		}
	case <-ctx.Done():
		t.Fatal("Start blocked on a snapshot larger than out")
	}
}

func TestRouteSubscriberStartClosesSubscriptionOnSnapshotFailure(t *testing.T) {
	t.Parallel()
	for _, family := range []int{unix.AF_INET, unix.AF_INET6} {
		t.Run(routeFamilyFromAF(family).String(), func(t *testing.T) {
			t.Parallel()
			want := errors.New("route snapshot failed")
			var stopped <-chan struct{}
			subscribe := func(ch chan<- netlink.RouteUpdate, done <-chan struct{}, _ netlink.RouteSubscribeOptions) error {
				stopped = done
				closeRouteUpdatesOnStop(ch, done)
				return nil
			}
			listFn := func(_ netlink.Link, af int) ([]netlink.Route, error) {
				if af == family {
					return nil, want
				}
				return nil, nil
			}
			_, exited, err := (&RouteSubscriber{}).StartWith(context.Background(), subscribe, listFn, make(chan RouteEvent, 1))
			if !errors.Is(err, want) || exited != nil {
				t.Fatalf("Start = %v, %v; want no worker and wrapped snapshot failure", exited, err)
			}
			select {
			case <-stopped:
			default:
				t.Error("subscription left open after snapshot failure")
			}
		})
	}
}

func TestRouteSubscriberStartCancelsBlockedDelivery(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"snapshot", "live"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s := mkSub(map[string]struct{}{"eth0": {}}, map[int]string{7: "eth0"})
			upd := mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET, unix.RT_TABLE_MAIN, net.ParseIP("192.0.2.1"), 7, nil)
			var stopped <-chan struct{}
			subscribe := func(ch chan<- netlink.RouteUpdate, done <-chan struct{}, _ netlink.RouteSubscribeOptions) error {
				stopped = done
				ch <- upd
				closeRouteUpdatesOnStop(ch, done)
				return nil
			}
			listFn := func(_ netlink.Link, family int) ([]netlink.Route, error) {
				if phase == "snapshot" && family == unix.AF_INET {
					cancel()
					return []netlink.Route{upd.Route}, nil
				}
				return nil, nil
			}
			out := make(chan RouteEvent) // No consumer: every event send blocks.
			_, exited, err := s.StartWith(ctx, subscribe, listFn, out)
			if phase == "snapshot" {
				if !errors.Is(err, context.Canceled) || exited != nil {
					t.Fatalf("Start = %v, %v; want no worker and context.Canceled", exited, err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				cancel()
				select {
				case err := <-exited:
					if !errors.Is(err, context.Canceled) {
						t.Errorf("subscriber = %v, want context.Canceled", err)
					}
				case <-time.After(time.Second):
					t.Fatal("subscriber did not cancel while delivery was blocked")
				}
				if _, ok := <-exited; ok {
					t.Error("terminal error channel did not close")
				}
			}
			select {
			case <-stopped:
			default:
				t.Error("subscription left open after cancellation")
			}
			select {
			case <-out:
				t.Error("caller-owned event channel closed")
			default:
			}
		})
	}
}

func TestRouteSubscriberStartSnapshotFailureUnblocksReceiver(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"list error", "cancellation"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			want := errors.New("route snapshot failed")
			if failure == "cancellation" {
				want = context.Canceled
			}
			finished := make(chan struct{})
			release := make(chan struct{})
			defer close(release)
			subscribe := func(ch chan<- netlink.RouteUpdate, done <-chan struct{}, _ netlink.RouteSubscribeOptions) error {
				for range cap(ch) {
					ch <- netlink.RouteUpdate{}
				}
				go func() {
					defer close(finished)
					defer close(ch)
					// The vendored receiver cannot check done while sending
					// a batch of messages to a full update channel.
					select {
					case ch <- netlink.RouteUpdate{}:
					case <-release: // Release the fake receiver if this test fails.
					}
					<-done
				}()
				return nil
			}
			listFn := func(netlink.Link, int) ([]netlink.Route, error) {
				if failure == "cancellation" {
					cancel()
					upd := mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET, unix.RT_TABLE_MAIN, net.ParseIP("192.0.2.1"), 7, nil)
					return []netlink.Route{upd.Route}, nil
				}
				return nil, want
			}
			s := mkSub(map[string]struct{}{"eth0": {}}, map[int]string{7: "eth0"})
			_, _, err := s.StartWith(ctx, subscribe, listFn, make(chan RouteEvent))
			if !errors.Is(err, want) {
				t.Fatalf("Start = %v, want %v", err, want)
			}
			select {
			case <-finished:
			case <-time.After(time.Second):
				t.Fatal("netlink receiver stayed blocked after snapshot failure")
			}
		})
	}
}

func TestRouteSubscriberReconcileFailureUnblocksReceiver(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		want        error
		recoverable bool
	}{
		{name: "fatal read error", want: errors.New("route read failed"), recoverable: false},
		{name: "interrupted dump triggers resync", want: netlink.ErrDumpInterrupted, recoverable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				finished := make(chan struct{})
				upd := mkRouteUpdate(unix.RTM_NEWROUTE, unix.AF_INET, unix.RT_TABLE_MAIN, net.ParseIP("192.0.2.1"), 7, nil)
				subCalls := 0
				subscribe := func(ch chan<- netlink.RouteUpdate, done <-chan struct{}, _ netlink.RouteSubscribeOptions) error {
					subCalls++
					if subCalls > 1 {
						closeRouteUpdatesOnStop(ch, done)
						return nil
					}
					ch <- upd
					for i := 1; i < cap(ch); i++ {
						ch <- netlink.RouteUpdate{}
					}
					go func() {
						defer close(finished)
						defer close(ch)
						// Two sends keep the receiver blocked after runLoop
						// takes the first update and the fresh read fails.
						for range 2 {
							select {
							case ch <- netlink.RouteUpdate{}:
							case <-ctx.Done():
								return
							}
						}
						<-done
					}()
					return nil
				}
				listed := false
				listFn := func(_ netlink.Link, family int) ([]netlink.Route, error) {
					if family != unix.AF_INET {
						return nil, nil
					}
					if !listed {
						listed = true
						return nil, nil
					}
					if subCalls > 1 {
						return nil, nil
					}
					// Interrupted dumps may return partial results with an
					// error. None of those routes may reach the consumer.
					return []netlink.Route{upd.Route}, tc.want
				}
				s := mkSub(map[string]struct{}{"eth0": {}}, map[int]string{7: "eth0"})
				out := make(chan RouteEvent, 1)
				_, exited, err := s.StartWith(ctx, subscribe, listFn, out)
				if err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				select {
				case <-finished:
				default:
					t.Fatal("netlink receiver stayed blocked after route read failure")
				}
				if tc.recoverable {
					select {
					case err := <-exited:
						t.Fatalf("subscriber exited on recoverable error: %v", err)
					default:
					}
					cancel()
					if err := <-exited; !errors.Is(err, context.Canceled) {
						t.Errorf("exit err = %v, want context.Canceled", err)
					}
				} else {
					select {
					case err := <-exited:
						if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), "rtnl: RouteList") {
							t.Errorf("subscriber = %v; want wrapped %v", err, tc.want)
						}
					default:
						t.Fatal("subscriber stayed blocked after fatal route read failure")
					}
				}
				if len(out) != 0 {
					t.Error("failed route read emitted a Gateway observation")
				}
			})
		})
	}
}

// defaultVia builds a main-table default route via gw out of ifindex
// with the given metric, as RouteList returns it.
func defaultVia(gw string, ifindex, metric int) netlink.Route {
	family := unix.AF_INET
	if ip := net.ParseIP(gw); ip.To4() == nil {
		family = unix.AF_INET6
	}
	return netlink.Route{
		Family:    family,
		Table:     unix.RT_TABLE_MAIN,
		Gw:        net.ParseIP(gw),
		LinkIndex: ifindex,
		Priority:  metric,
	}
}

// multipathDefault builds a main-table IPv4 default route with the
// given metric and one next-hop per ifindex/gateway pair, as RouteList
// returns it: no top-level gateway or link index.
func multipathDefault(metric int, nexthops ...any) netlink.Route {
	r := netlink.Route{Family: unix.AF_INET, Table: unix.RT_TABLE_MAIN, Priority: metric}
	for i := 0; i < len(nexthops); i += 2 {
		r.MultiPath = append(r.MultiPath, &netlink.NexthopInfo{
			LinkIndex: nexthops[i].(int),
			Gw:        net.ParseIP(nexthops[i+1].(string)),
		})
	}
	return r
}

// discoverDefaults returns the Gateways that readSnapshot selects
// from routes, and the events runLoop emits when upd arrives while
// routes are the kernel's current list. Each event reads
// "<iface> <family> <op> <gateway>".
func discoverDefaults(t *testing.T, s *RouteSubscriber, routes []netlink.Route, upd netlink.RouteUpdate) (snapshot, live []string) {
	t.Helper()
	listFn := func(_ netlink.Link, family int) ([]netlink.Route, error) {
		var matching []netlink.Route
		for _, r := range routes {
			if r.Family == family {
				matching = append(matching, r)
			}
		}
		return matching, nil
	}
	format := func(evs []RouteEvent) []string {
		var got []string
		for _, ev := range evs {
			got = append(got, fmt.Sprintf("%s %v %v %v", ev.Iface, ev.Family, ev.Op, ev.Gateway))
		}
		return got
	}
	started, err := s.readSnapshot(t.Context(), listFn)
	if err != nil {
		t.Fatalf("readSnapshot = %v", err)
	}
	updates := make(chan netlink.RouteUpdate, 1)
	updates <- upd
	close(updates)
	out := make(chan RouteEvent, 8)
	if err := s.runLoop(t.Context(), updates, listFn, map[routeKey]struct{}{}, out); !errors.Is(err, errSubscriptionClosed) {
		t.Fatalf("runLoop = %v, want errSubscriptionClosed", err)
	}
	close(out)
	var emitted []RouteEvent
	for ev := range out {
		emitted = append(emitted, ev)
	}
	return format(started), format(emitted)
}

// TestRouteSubscriberSelectsPreferredDefault: the snapshot and the
// reconcile path both report, per interface and Family, the preferred
// default: the lowest metric, ties to the first listed.
func TestRouteSubscriberSelectsPreferredDefault(t *testing.T) {
	t.Parallel()
	newRoute := func(r netlink.Route) netlink.RouteUpdate {
		return netlink.RouteUpdate{Type: unix.RTM_NEWROUTE, Route: r}
	}
	delRoute := func(r netlink.Route) netlink.RouteUpdate {
		return netlink.RouteUpdate{Type: unix.RTM_DELROUTE, Route: r}
	}
	low, high := defaultVia("192.0.2.1", 3, 100), defaultVia("192.0.2.2", 3, 200)
	for _, tc := range []struct {
		name     string
		routes   []netlink.Route
		upd      netlink.RouteUpdate
		snapshot []string
		live     []string
	}{
		{
			name:     "lower metric listed first",
			routes:   []netlink.Route{low, high},
			upd:      newRoute(high),
			snapshot: []string{"eth0 v4 add 192.0.2.1"},
			live:     []string{"eth0 v4 add 192.0.2.1"},
		},
		{
			name:     "lower metric listed second",
			routes:   []netlink.Route{high, low},
			upd:      newRoute(high),
			snapshot: []string{"eth0 v4 add 192.0.2.1"},
			live:     []string{"eth0 v4 add 192.0.2.1"},
		},
		{
			name:     "equal metrics",
			routes:   []netlink.Route{defaultVia("192.0.2.2", 3, 100), low},
			upd:      newRoute(low),
			snapshot: []string{"eth0 v4 add 192.0.2.2"},
			live:     []string{"eth0 v4 add 192.0.2.2"},
		},
		{
			// Router Advertisements from two routers on one link.
			name:     "equal IPv6 metrics",
			routes:   []netlink.Route{defaultVia("fe80::2", 3, 1024), defaultVia("fe80::1", 3, 1024)},
			upd:      newRoute(defaultVia("fe80::1", 3, 1024)),
			snapshot: []string{"eth0 v6 add fe80::2"},
			live:     []string{"eth0 v6 add fe80::2"},
		},
		{
			name:     "preferred default deleted",
			routes:   []netlink.Route{high},
			upd:      delRoute(low),
			snapshot: []string{"eth0 v4 add 192.0.2.2"},
			live:     []string{"eth0 v4 add 192.0.2.2"},
		},
		{
			name: "last default deleted",
			upd:  delRoute(low),
			live: []string{"eth0 v4 del 192.0.2.1"},
		},
		{
			// The kernel sends an IPv4 RTM_DELROUTE before it unlinks
			// the route, and its route dump doesn't take RTNL, so the
			// read can still list the route being deleted (#97).
			name:     "preferred default deleted but still listed",
			routes:   []netlink.Route{low, high},
			upd:      delRoute(low),
			snapshot: []string{"eth0 v4 add 192.0.2.1"},
			live:     []string{"eth0 v4 add 192.0.2.2"},
		},
		{
			name:     "last default deleted but still listed",
			routes:   []netlink.Route{low},
			upd:      delRoute(low),
			snapshot: []string{"eth0 v4 add 192.0.2.1"},
			live:     []string{"eth0 v4 del 192.0.2.1"},
		},
		{
			// The dump reads a route's offload flags afresh, so they
			// can differ from the notification's.
			name: "deleted default listed with other flags",
			routes: []netlink.Route{
				func() netlink.Route { r := low; r.Flags = unix.RTNH_F_OFFLOAD; return r }(),
				high,
			},
			upd:      delRoute(low),
			snapshot: []string{"eth0 v4 add 192.0.2.1"},
			live:     []string{"eth0 v4 add 192.0.2.2"},
		},
		{
			name: "multipath default deleted but still listed",
			routes: []netlink.Route{
				multipathDefault(100, 3, "192.0.2.1", 4, "198.51.100.1"),
				high,
			},
			upd:      delRoute(multipathDefault(100, 3, "192.0.2.1", 4, "198.51.100.1")),
			snapshot: []string{"eth0 v4 add 192.0.2.1", "eth1 v4 add 198.51.100.1"},
			live:     []string{"eth0 v4 add 192.0.2.2", "eth1 v4 del 198.51.100.1"},
		},
		{
			// Each listed ahead of the deleted route, a default that
			// differs from it in one identifying field stays.
			name:     "deleted default listed after one on another interface",
			routes:   []netlink.Route{defaultVia("192.0.2.1", 4, 100), low, high},
			upd:      delRoute(low),
			snapshot: []string{"eth1 v4 add 192.0.2.1", "eth0 v4 add 192.0.2.1"},
			live:     []string{"eth0 v4 add 192.0.2.2"},
		},
		{
			name:     "deleted default listed after one at another metric",
			routes:   []netlink.Route{defaultVia("192.0.2.1", 3, 300), low, high},
			upd:      delRoute(low),
			snapshot: []string{"eth0 v4 add 192.0.2.1"},
			live:     []string{"eth0 v4 add 192.0.2.2"},
		},
		{
			name: "deleted default listed after one in another table",
			routes: []netlink.Route{
				func() netlink.Route { r := low; r.Table = 100; return r }(),
				low,
				high,
			},
			upd:      delRoute(low),
			snapshot: []string{"eth0 v4 add 192.0.2.1"},
			live:     []string{"eth0 v4 add 192.0.2.2"},
		},
		{
			name: "deleted multipath default listed after one with another next-hop",
			routes: []netlink.Route{
				multipathDefault(100, 3, "192.0.2.1", 4, "198.51.100.2"),
				multipathDefault(100, 3, "192.0.2.1", 4, "198.51.100.1"),
				high,
			},
			upd:      delRoute(multipathDefault(100, 3, "192.0.2.1", 4, "198.51.100.1")),
			snapshot: []string{"eth0 v4 add 192.0.2.1", "eth1 v4 add 198.51.100.2"},
			live:     []string{"eth0 v4 add 192.0.2.1", "eth1 v4 add 198.51.100.2"},
		},
		{
			// An add's notification follows the insert, so its dump
			// is trusted to list the added route.
			name:     "added default listed",
			routes:   []netlink.Route{low, high},
			upd:      newRoute(low),
			snapshot: []string{"eth0 v4 add 192.0.2.1"},
			live:     []string{"eth0 v4 add 192.0.2.1"},
		},
		{
			name:     "multipath with one next-hop on the interface",
			routes:   []netlink.Route{multipathDefault(100, 5, "10.0.0.2", 3, "192.0.2.1")},
			upd:      newRoute(multipathDefault(100, 5, "10.0.0.2", 3, "192.0.2.1")),
			snapshot: []string{"eth0 v4 add 192.0.2.1"},
			live:     []string{"eth0 v4 add 192.0.2.1"},
		},
		{
			name:     "multipath with two next-hops on the interface",
			routes:   []netlink.Route{multipathDefault(100, 3, "192.0.2.2", 3, "192.0.2.1")},
			upd:      newRoute(multipathDefault(100, 3, "192.0.2.2", 3, "192.0.2.1")),
			snapshot: []string{"eth0 v4 add 192.0.2.2"},
			live:     []string{"eth0 v4 add 192.0.2.2"},
		},
		{
			name:     "multipath spanning two watched interfaces",
			routes:   []netlink.Route{multipathDefault(100, 3, "192.0.2.1", 4, "198.51.100.1")},
			upd:      newRoute(multipathDefault(100, 3, "192.0.2.1", 4, "198.51.100.1")),
			snapshot: []string{"eth0 v4 add 192.0.2.1", "eth1 v4 add 198.51.100.1"},
			live:     []string{"eth0 v4 add 192.0.2.1", "eth1 v4 add 198.51.100.1"},
		},
		{
			name: "multipath spanning two watched interfaces deleted",
			upd:  delRoute(multipathDefault(100, 3, "192.0.2.1", 4, "198.51.100.1")),
			live: []string{"eth0 v4 del 192.0.2.1", "eth1 v4 del 198.51.100.1"},
		},
		{
			name:   "multipath with no next-hop on a watched interface",
			routes: []netlink.Route{multipathDefault(100, 5, "10.0.0.2", 99, "10.0.1.2")},
			upd:    newRoute(multipathDefault(100, 5, "10.0.0.2", 99, "10.0.1.2")),
		},
		{
			name:     "multipath with a lower metric than a single-path default",
			routes:   []netlink.Route{high, multipathDefault(100, 5, "10.0.0.2", 3, "192.0.2.1")},
			upd:      newRoute(high),
			snapshot: []string{"eth0 v4 add 192.0.2.1"},
			live:     []string{"eth0 v4 add 192.0.2.1"},
		},
		{
			name: "other tables and non-default routes ignored",
			routes: []netlink.Route{
				func() netlink.Route { r := defaultVia("192.0.2.7", 3, 0); r.Table = 100; return r }(),
				func() netlink.Route {
					r := defaultVia("192.0.2.8", 3, 0)
					_, r.Dst, _ = net.ParseCIDR("198.51.100.0/24")
					return r
				}(),
				high,
			},
			upd:      newRoute(high),
			snapshot: []string{"eth0 v4 add 192.0.2.2"},
			live:     []string{"eth0 v4 add 192.0.2.2"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := mkSub(map[string]struct{}{"eth0": {}, "eth1": {}}, map[int]string{3: "eth0", 4: "eth1", 5: "lan0"})
			snapshot, live := discoverDefaults(t, s, tc.routes, tc.upd)
			if !slices.Equal(snapshot, tc.snapshot) {
				t.Errorf("snapshot = %q, want %q", snapshot, tc.snapshot)
			}
			if !slices.Equal(live, tc.live) {
				t.Errorf("live = %q, want %q", live, tc.live)
			}
		})
	}
}
