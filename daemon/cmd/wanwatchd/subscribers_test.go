package main

import (
	"testing"

	"github.com/petohorvath/nixos-wanwatch/daemon/internal/config"
	"github.com/petohorvath/nixos-wanwatch/daemon/internal/rtnl"
)

func TestWatchedInterfaces(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Wans: map[string]config.Wan{
			"primary": {Interface: "eth0"},
			"backup":  {Interface: "wwan0"},
		},
	}
	got := watchedInterfaces(cfg)
	if len(got) != 2 {
		t.Errorf("len = %d, want 2 (got %v)", len(got), got)
	}
	if _, ok := got["eth0"]; !ok {
		t.Error("eth0 missing from watched set")
	}
	if _, ok := got["wwan0"]; !ok {
		t.Error("wwan0 missing from watched set")
	}
}

func TestWatchedInterfacesCollapsesDuplicates(t *testing.T) {
	t.Parallel()
	// Two WANs on the same interface (not a useful config, but the
	// set-of-interfaces contract should collapse them to one entry).
	cfg := &config.Config{
		Wans: map[string]config.Wan{
			"alpha": {Interface: "eth0"},
			"beta":  {Interface: "eth0"},
		},
	}
	got := watchedInterfaces(cfg)
	if len(got) != 1 {
		t.Errorf("len = %d, want 1 (deduped to eth0); got %v", len(got), got)
	}
}

func TestWatchedInterfacesEmpty(t *testing.T) {
	t.Parallel()
	got := watchedInterfaces(&config.Config{})
	if len(got) != 0 {
		t.Errorf("empty cfg → %v, want empty map", got)
	}
}

// TestDaemonHandlesResyncDisappearances verifies that the events a
// subscriber Resync emits for state that disappeared while down —
// a RouteEventDel with nil Gateway and a LinkEvent with carrier=down /
// operstate=notpresent — clear stale Gateways in State and drive
// failover off the vanished WAN.
func TestDaemonHandlesResyncDisappearances(t *testing.T) {
	t.Parallel()
	h := startHarness(t, baseConfig())
	h.Trace()
	runSteps(t, h, []step{
		{name: "gateways cached", do: cachedGateways},
		{
			name: "both WANs gain carrier",
			do: func(h *harness) {
				h.Link(carrier("eth0", true))
				h.Link(carrier("wwan0", true))
			},
			want: []string{
				"route home v4 eth0 via 192.0.2.1",
				"route home v6 eth0 via 2001:db8::1",
				"hook up home →primary",
			},
			active: "primary",
		},
		{
			name: "resync clears disappeared v6 default on primary",
			do: func(h *harness) {
				h.Route(rtnl.RouteEvent{
					Op:     rtnl.RouteEventDel,
					Iface:  "eth0",
					Family: rtnl.RouteFamilyV6,
				})
			},
			active: "primary",
		},
	})
	if gw := h.State().Wans["primary"].Gateways.V6; gw != nil {
		t.Fatalf("primary v6 Gateway = %q after resync Del, want nil", *gw)
	}
	runSteps(t, h, []step{
		{
			name: "resync reports vanished primary link",
			do: func(h *harness) {
				h.Link(rtnl.LinkEvent{
					Name:      "eth0",
					Carrier:   rtnl.CarrierDown,
					Operstate: rtnl.OperstateNotPresent,
				})
			},
			want: []string{
				"route home v4 wwan0 via 198.51.100.1",
				"route home v6 wwan0 via 2001:db8:1::1",
				"flush v4 192.0.2.10",
				"flush v6 2001:db8::10",
				"hook switch home primary→backup",
			},
			active: "backup",
		},
	})
}
