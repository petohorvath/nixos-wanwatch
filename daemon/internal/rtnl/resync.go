package rtnl

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// resyncBackoff bounds the delay before a subscriber reopens a failed
// rtnetlink subscription: it starts at min and doubles up to max, and
// resets after a run that lasted at least max.
type resyncBackoff struct {
	min, max time.Duration
}

// defaultResyncBackoff paces rtnetlink Resync retries: quick enough to
// recover from a transient ENOBUFS or dump-churn burst without leaving
// failover blind, capped so sustained churn neither hammers the kernel
// nor floods the journal.
var defaultResyncBackoff = resyncBackoff{min: 250 * time.Millisecond, max: 30 * time.Second}

// session holds one open rtnetlink subscription: its live event loop,
// the ErrorCallback slot that captures why the library closed the
// update channel, and its teardown function.
type session struct {
	run    func(context.Context) error
	subErr *atomic.Pointer[error]
	stop   func()
}

// isRecoverable reports whether err is a transient netlink or OS
// resource fault that reopening the subscription and reconciling from a
// fresh snapshot can heal after startup:
//   - errSubscriptionClosed: the subscription channel closed (for
//     example after ENOBUFS, which the netlink library formats with %v
//     in ErrorCallback before closing updates).
//   - netlink.ErrDumpInterrupted: a dump was interrupted by table churn
//     on all four attempts.
//   - unix.ENOBUFS, unix.ENOMEM, unix.EMFILE, unix.ENFILE, unix.EAGAIN,
//     unix.EINTR: transient buffer, memory, fd-limit, timeout, or
//     signal-interrupted errors.
//
// Errors that cannot heal by retrying, such as EPERM or EACCES, return
// false so the subscriber stops and the daemon exits.
func isRecoverable(err error) bool {
	return errors.Is(err, errSubscriptionClosed) ||
		errors.Is(err, netlink.ErrDumpInterrupted) ||
		errors.Is(err, unix.ENOBUFS) ||
		errors.Is(err, unix.ENOMEM) ||
		errors.Is(err, unix.EMFILE) ||
		errors.Is(err, unix.ENFILE) ||
		errors.Is(err, unix.EAGAIN) ||
		errors.Is(err, unix.EINTR)
}

// loggerOrDiscard returns l if non-nil, or a discard logger otherwise.
func loggerOrDiscard(l *slog.Logger) *slog.Logger {
	if l != nil {
		return l
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// startWithResync opens the initial subscription and snapshot
// synchronously, then spawns the background goroutine that drives the
// live loop and Resyncs on recoverable failures. deliver hands each
// Resync's events to the consumer.
func startWithResync[E any](
	ctx context.Context,
	logger *slog.Logger,
	label string,
	open func(context.Context) (session, []E, error),
	deliver func(context.Context, []E) error,
) ([]E, <-chan error, error) {
	sess, snapshot, err := open(ctx)
	if err != nil {
		return nil, nil, err
	}
	exited := make(chan error, 1)
	go func() {
		defer close(exited)
		exited <- runWithResync(ctx, loggerOrDiscard(logger), label, sess, open, deliver)
	}()
	return snapshot, exited, nil
}

// runWithResync runs cur's live loop and, on a recoverable failure,
// tears down the dead subscription, waits with capped backoff, opens a
// fresh subscription and snapshot via open, hands the reconciled
// snapshot events to deliver, and resumes. Cancellation and non-recoverable
// errors stop the loop cleanly with no open subscription left behind.
func runWithResync[E any](
	ctx context.Context,
	logger *slog.Logger,
	label string,
	cur session,
	open func(context.Context) (session, []E, error),
	deliver func(context.Context, []E) error,
) error {
	backoff := defaultResyncBackoff
	delay := backoff.min
	started := time.Now()
	for {
		err := cur.run(ctx)
		cur.stop()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		loggedErr := translateSubClose(err, cur.subErr, label)
		if !isRecoverable(err) {
			return loggedErr
		}
		if time.Since(started) >= backoff.max {
			delay = backoff.min
		}
		for {
			logger.Warn("rtnl subscriber failed; resyncing",
				"subscriber", label, "err", loggedErr, "retryIn", delay)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
			delay = min(2*delay, backoff.max)

			next, events, err := open(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if !isRecoverable(err) {
					return err
				}
				loggedErr = err
				continue
			}
			if err := deliver(ctx, events); err != nil {
				next.stop()
				return err
			}
			logger.Info("rtnl subscriber resynced",
				"subscriber", label, "events", len(events))
			cur = next
			started = time.Now()
			break
		}
	}
}

// emitEach returns a deliver function that forwards a Resync's events
// onto out one at a time, stopping promptly if ctx is cancelled.
func emitEach[E any](out chan<- E) func(context.Context, []E) error {
	return func(ctx context.Context, events []E) error {
		for _, ev := range events {
			if err := send(ctx, out, ev); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
}

// emitBatch returns a deliver function that forwards a Resync's events
// onto out as one batch, so the consumer can fold all of them before it
// acts on any. A Resync that changed nothing sends nothing.
func emitBatch[E any](out chan<- []E) func(context.Context, []E) error {
	return func(ctx context.Context, events []E) error {
		if len(events) == 0 {
			return ctx.Err()
		}
		return send(ctx, out, events)
	}
}

// send delivers v onto out unless ctx is cancelled first. A ctx that is
// already cancelled sends nothing, even when out has room.
func send[T any](ctx context.Context, out chan<- T, v T) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case out <- v:
		return nil
	}
}
