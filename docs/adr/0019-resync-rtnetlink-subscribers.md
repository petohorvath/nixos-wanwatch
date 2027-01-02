# Resync rtnetlink subscribers after transient failures

After a successful startup, the link and route rtnetlink subscribers recover in place via a Resync when a subscription closes (for example after an `ENOBUFS` receive-buffer overflow), a netlink dump is interrupted on all four attempts, or a netlink or interface-lookup call fails with a transient OS resource error (`ENOBUFS`, `ENOMEM`, `EMFILE`, `ENFILE`, `EAGAIN`, `EINTR`). Instead of returning and letting `superviseSubsystem` stop the daemon, the affected subscriber closes the dead subscription, backs off, opens a fresh subscription before taking a fresh snapshot, reconciles the snapshot against its last emitted view, and resumes live notifications.

Previously, any post-startup subscription closure or exhausted dump retry cancelled the daemon context so that systemd restarted the process. Under sustained route or link churn on one WAN, repeated restarts within 300 s could hit systemd's start limit (5 starts in 300 s) and leave `wanwatch.service` `failed`, halting failover for every WAN and Group until an operator restarted the unit.

The recovery loop stays inside `internal/rtnl` rather than restarting the whole daemon:

- **Subscribe before snapshot on every reopen.** Opening the subscription before calling `LinkList` or `RouteList` ensures no carrier or default-route change falls between the dump and the live stream, matching startup.
- **Report disappearances without fabricating them.** Reconciling a Resync snapshot emits not only current state but also what vanished while the subscription was down: `carrier=down, operstate=notpresent` for any previously seen watched link absent from the fresh link dump, and a `RouteEventDel` for any previously seen `(interface, Family)` whose default route is absent from the fresh route dump. Otherwise a stale carrier or Gateway would survive the Resync. On the route side, interface-less default routes (`LinkIndex == 0`, such as `unreachable`, `blackhole`, or unexpanded `nhid` routes) are ignored before lookup, and `LinkByIndex` distinguishes a vanished interface (`LinkNotFoundError`, dropped as unwatched) from a lookup failure (such as `EMFILE` or `ENOMEM`), which fails the snapshot for retry instead of emitting a false deletion.
- **Capped exponential backoff.** Retries start at 250 ms, double up to 30 s, and reset to 250 ms after a healthy run lasting at least 30 s, keeping recovery quick after a brief burst while preventing tight retry loops or journal floods under sustained churn.
- **Fail fast on startup or unrecoverable errors.** Startup failures and errors that cannot heal by retrying (such as `EPERM` or `EACCES`) still stop the subscriber and exit the daemon non-zero so systemd surfaces the failure. Context cancellation tears down any active subscription cleanly and returns without leaking sockets or goroutines.

## Consequences

Transient netlink overflows and interrupted dumps during route or link churn keep the daemon running, preserve active Probes and Selections for unaffected WANs and Groups, and avoid exhausting systemd's start limit.

Each failure and each successful Resync is logged (`Warn` on failure with the next retry delay, `Info` on Resync with the emitted event count). No new Prometheus metric is added, keeping the metrics catalog unchanged. While a subscriber is backing off between attempts, carrier or Gateway changes on the affected stream wait until the next successful Resync; Probes continue independently.
