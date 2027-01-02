# Metrics catalog

The daemon serves Prometheus metrics on the Unix socket `/run/wanwatch/metrics.sock`. The socket has mode `0660` and owner `wanwatch:wanwatch`; Telegraf reads it through supplementary group membership.

This catalog matches the series registered in `daemon/internal/metrics/metrics.go`. Every name has the `wanwatch_` prefix.

## Probe

| Metric                              | Type  | Labels                    | Meaning                                                                                      |
| ----------------------------------- | ----- | ------------------------- | -------------------------------------------------------------------------------------------- |
| `wanwatch_probe_rtt_seconds`        | gauge | `wan`, `family`           | Mean RTT over the Window, averaged across the Family's Targets.                              |
| `wanwatch_probe_jitter_seconds`     | gauge | `wan`, `family`           | Jitter, the standard deviation of RTT over the Window, averaged across the Family's Targets. |
| `wanwatch_probe_loss_ratio`         | gauge | `wan`, `family`           | Lost fraction of the Window in `[0, 1]`, averaged across the Family's Targets.               |
| `wanwatch_probe_target_rtt_seconds` | gauge | `wan`, `family`, `target` | One Target's mean RTT over its Window.                                                       |

The per-Family gauges report the values that `state.json` reports under `wans.<name>.families.<family>` and that the Probe thresholds compare, updated after every probe cycle rather than only at transitions. Each one averages over the Targets that have data for it, so a Target whose Samples were all lost does not pull the RTT toward 0.

A probe gauge reports NaN where `state.json` reports `null`: RTT and jitter until a Sample in the Window succeeds, and loss until the Window holds a Sample. A single successful Sample has a jitter of `0`. Every probe gauge is set for each (WAN, Family) and Target at daemon start, so the series exist and report NaN until the first probe cycle. NaN shows as a gap in a graph, and a comparison with NaN is false, so an RTT alert stays silent on a WAN whose Samples are all lost while the loss alerts fire.

## WAN

| Metric                               | Type    | Labels          | Meaning                                                        |
| ------------------------------------ | ------- | --------------- | -------------------------------------------------------------- |
| `wanwatch_wan_carrier`               | gauge   | `wan`           | `1` = carrier up (`IFF_LOWER_UP`), `0` = down, `-1` = unknown. |
| `wanwatch_wan_operstate`             | gauge   | `wan`, `state`  | Operstate as a state-set; see below.                           |
| `wanwatch_wan_family_healthy`        | gauge   | `wan`, `family` | `1` = healthy after thresholds and Hysteresis.                 |
| `wanwatch_wan_healthy`               | gauge   | `wan`           | WAN Health under `probe.familyHealthPolicy`.                   |
| `wanwatch_wan_carrier_changes_total` | counter | `wan`           | Carrier transitions.                                           |

Both gauges are set for every WAN at daemon start and report unknown until the kernel reports the interface's link state, for example while the interface does not exist. `wanwatch_wan_carrier` encodes unknown as `-1`, so an alert on `== 0` fires only on a carrier the kernel reports down.

`wanwatch_wan_operstate` has one series per WAN for each RFC 2863 operstate: `up`, `down`, `dormant`, `lowerlayerdown`, `notpresent`, `testing`, and `unknown`. The series of the current state is `1` and the others are `0`. A kernel value outside this set reports as `unknown`.

## Group

| Metric                           | Type    | Labels            | Meaning                                                                                                                                                                                                                            |
| -------------------------------- | ------- | ----------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `wanwatch_group_selected`        | gauge   | `group`, `wan`    | `1` for the Group's Selection, `0` for its other Members. Every Member is exposed at `0` from startup.                                                                                                                             |
| `wanwatch_group_decisions_total` | counter | `group`, `reason` | Decisions, counted when the Strategy chooses a new target, before its Apply converges, so a Decision whose Apply fails or is superseded still counts. `reason` is `health` or `carrier`; the startup Decision counts as `carrier`. |

## Apply

Apply metrics are split into per-Family and Family-agnostic series so no label is ever empty.

| Metric                                  | Type      | Labels            | Meaning                                                                                 |
| --------------------------------------- | --------- | ----------------- | --------------------------------------------------------------------------------------- |
| `wanwatch_apply_route_duration_seconds` | histogram | `group`, `family` | Wall time of `RouteReplace`.                                                            |
| `wanwatch_apply_route_errors_total`     | counter   | `group`, `family` | Route writes that returned a netlink error.                                             |
| `wanwatch_apply_op_errors_total`        | counter   | `group`, `op`     | Family-agnostic errors. `op` is `conntrack_flush`, `ifindex_lookup`, or `rule_install`. |

A route write is one netlink round trip that usually takes well under a millisecond, so the `wanwatch_apply_route_duration_seconds` buckets run from 100 µs to 1 s: 0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.1, and 1 seconds.

## Daemon

| Metric                              | Type    | Labels                             | Meaning                                                                                              |
| ----------------------------------- | ------- | ---------------------------------- | ---------------------------------------------------------------------------------------------------- |
| `wanwatch_state_publications_total` | counter | —                                  | Successful atomic writes of `state.json`.                                                            |
| `wanwatch_hook_invocations_total`   | counter | `group`, `event`, `result`         | Hook runs. `event` is `up`, `down`, or `switch`; `result` is `ok`, `nonzero`, `timeout`, or `error`. |
| `wanwatch_build_info`               | gauge   | `version`, `revision`, `goversion` | `1`; the labels identify the binary.                                                                 |

A Hook result is `nonzero` when the Hook ran and exited non-zero, and `error` when it could not be run: its event directory could not be read, or exec failed. Every result except `ok` is logged. A Hook cancelled by daemon shutdown is not counted. The [Hook execution rules](./specs/daemon-state.md#hook-execution) define each result.

The `wanwatch_build_info` labels follow Prometheus's own `*_build_info` series. `revision` is the flake's short revision, its dirty short revision for a dirty tree, or `unknown` for a build without Git metadata. `goversion` is the Go toolchain version.

## Example PromQL

WAN flapping:

```promql
rate(wanwatch_wan_carrier_changes_total[5m]) > 0.05
```

WAN link down, without firing on an unknown carrier or operstate:

```promql
wanwatch_wan_carrier == 0 or wanwatch_wan_operstate{state="down"} == 1
```

Decisions per Group over the last hour:

```promql
sum by (group) (increase(wanwatch_group_decisions_total[1h]))
```

No metric records when a Decision happened. `state.json` records when each Group's Selection last changed, as `groups.<name>.selectionSince`: when the current Selection took over, or when the Group lost its last healthy Member.

Group without a Selection, including a Group that never had a healthy Member:

```promql
max by (group) (wanwatch_group_selected) == 0
```

Loss above 30% on any (WAN, Family):

```promql
wanwatch_probe_loss_ratio > 0.30
```

RTT of each Family on one WAN:

```promql
wanwatch_probe_rtt_seconds{wan="primary"}
```

Targets of one WAN with a mean RTT above 100 ms:

```promql
wanwatch_probe_target_rtt_seconds{wan="primary"} > 0.1
```

## Scrape configuration

Enable the companion Telegraf module:

```nix
services.wanwatch.telegraf.enable = true;
services.wanwatch.telegraf.interval = "10s";  # default
```

It adds the equivalent of:

```toml
[[inputs.prometheus]]
  urls = [ "unix:///run/wanwatch/metrics.sock" ]
  interval = "10s"
  namepass = [ "wanwatch_*" ]
```

Scrape manually with curl:

```sh
sudo -u telegraf curl --unix-socket /run/wanwatch/metrics.sock \
    http://wanwatch/metrics
```

Keep scrape intervals at 10 s or longer except when debugging; shorter intervals load the daemon without improving observability.

### Resource limits

The metrics server applies fixed internal limits so scraper traffic stays bounded within the daemon process:

- Up to 16 open connections at once; additional connections wait in the kernel listen backlog until an existing connection closes.
- Up to 4 concurrent scrapes in flight; excess concurrent scrapes receive `503 Service Unavailable`.
- Timeouts of 5 s for request headers, 10 s for full request reads, 5 s for scrape handling, 10 s for response writes, and 60 s for idle keep-alive connections.
