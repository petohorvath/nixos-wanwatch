package main

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/petohorvath/nixos-wanwatch/daemon/internal/config"
	"github.com/petohorvath/nixos-wanwatch/daemon/internal/rtnl"
)

// startLinkSubscriber opens an rtnetlink subscription filtered to the
// daemon's WAN interfaces and returns the startup link snapshot and
// the channel of LinkEvent batches. After startup, the subscriber
// recovers from transient failures via Resync (reopening with capped
// backoff and reconciling from a fresh snapshot). An unrecoverable exit
// while ctx is live calls `cancel` with the cause, taking the daemon
// down for a systemd restart rather than running on blind
// (superviseSubsystem).
//
// Start establishes the live subscription before reading the link
// snapshot, so a carrier change during startup cannot be missed, and
// the channel carries only changes since the snapshot — see
// rtnl.LinkSubscriber.Start.
func startLinkSubscriber(ctx context.Context, cancel context.CancelCauseFunc, cfg *config.Config, logger *slog.Logger) ([]rtnl.LinkEvent, <-chan []rtnl.LinkEvent, error) {
	watched := watchedInterfaces(cfg)
	s := &rtnl.LinkSubscriber{Interfaces: watched, Logger: logger}
	events := make(chan []rtnl.LinkEvent, 64)
	snapshot, exited, err := s.Start(ctx, events)
	if err != nil {
		return nil, nil, fmt.Errorf("rtnl link subscriber start: %w", err)
	}
	superviseSubsystem(ctx, cancel, logger, "link subscriber", func() error { return <-exited })
	logger.Info("rtnl link subscriber started", "interfaces", len(watched), "snapshot", len(snapshot))
	return snapshot, events, nil
}

// startRouteSubscriber opens an rtnetlink route subscription filtered
// to the daemon's WAN interfaces and returns the startup route
// snapshot and the RouteEvent channel. The daemon uses these events to
// learn the current default-route gateway on each WAN's interface from
// the kernel's main RIB. After startup, the subscriber recovers from
// transient failures via Resync; an unrecoverable exit still stops the
// daemon via superviseSubsystem.
//
// Start establishes the live subscription before reading the route
// snapshot. Buffered and subsequent notifications trigger current-route
// reads, so startup captures new defaults without exposing obsolete
// route history to Apply or State.
func startRouteSubscriber(ctx context.Context, cancel context.CancelCauseFunc, cfg *config.Config, logger *slog.Logger) ([]rtnl.RouteEvent, <-chan rtnl.RouteEvent, error) {
	watched := watchedInterfaces(cfg)
	s := &rtnl.RouteSubscriber{Interfaces: watched, Logger: logger}
	events := make(chan rtnl.RouteEvent, 64)
	snapshot, exited, err := s.Start(ctx, events)
	if err != nil {
		return nil, nil, fmt.Errorf("rtnl route subscriber start: %w", err)
	}
	superviseSubsystem(ctx, cancel, logger, "route subscriber", func() error { return <-exited })
	logger.Info("rtnl route subscriber started", "interfaces", len(watched), "snapshot", len(snapshot))
	return snapshot, events, nil
}

// watchedInterfaces is the set of interface names the daemon
// subscribes to — both link and route channels filter through this.
func watchedInterfaces(cfg *config.Config) map[string]struct{} {
	out := make(map[string]struct{}, len(cfg.Wans))
	for _, wan := range cfg.Wans {
		out[wan.Interface] = struct{}{}
	}
	return out
}
