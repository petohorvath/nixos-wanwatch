# nixos-wanwatch

`nixos-wanwatch` monitors a host's WANs and fails traffic over to a healthy one. It provides a NixOS module, `services.wanwatch`, and a daemon, `wanwatchd`, that probes each WAN with ICMP, derives its Health, and rewrites policy-routing tables when the preferred WAN fails or recovers. It serves NixOS routers and gateways with a backup connection, such as an LTE modem behind a fixed-line link.

## Overview

A WAN is an egress interface plus a Probe: the Targets it pings, the interval, and the loss and RTT thresholds. The daemon keeps a sliding Window of Samples per Target and turns them into a healthy or unhealthy verdict per IP Family. Hysteresis requires several consecutive cycles before Health flips, and carrier loss reported by the kernel makes a WAN unhealthy immediately.

A Group holds WANs as Members, keyed by WAN name, each with a `priority`. The `primary-backup` Strategy selects the healthy Member with the lowest `priority` value, breaking ties by WAN name.

Each Group owns an fwmark and a routing table. At startup, the daemon installs `ip rule` entries that send marked packets to the table. When the Selection moves to a Member, the daemon writes that Member's default route into the table; when traffic moves to another WAN, it also flushes conntrack entries for the vacated WAN. It then publishes the new State and runs Hooks.

Only packets that carry a Group's mark follow its routing table. The daemon leaves the main table alone, so a firewall rule must mark the traffic to steer; see [Steer traffic into a Group](#steer-traffic-into-a-group).

[`docs/wan-monitoring.md`](./docs/wan-monitoring.md) introduces the concepts in more depth, and [`GLOSSARY.md`](./GLOSSARY.md) defines each term.

## Contents

The flake exposes these outputs:

| Output                                                          | Contents                                                                                                                                       |
| --------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------- |
| `nixosModules.default`, also `nixosModules.wanwatch`            | The `services.wanwatch` module: options, rendered daemon config, a `wanwatch` system user, and a hardened systemd service                      |
| `nixosModules.telegraf`                                         | Optional `services.wanwatch.telegraf` module that scrapes the daemon's metrics with Telegraf                                                   |
| `packages.<system>.wanwatchd`, also `packages.<system>.default` | The Go daemon, for `x86_64-linux` and `aarch64-linux`                                                                                          |
| `lib`                                                           | The pure-Nix library behind the module: validated WAN, Probe, Member, Group, and global-settings values, option types, and the config renderer |

The sources live in [`nixos/`](./nixos/), [`daemon/`](./daemon/), and [`lib/`](./lib/); [`docs/architecture.md`](./docs/architecture.md) describes how the layers fit together.

## Requirements

The module needs NixOS with flakes enabled. The daemon runs on Linux only, so the flake supports `x86_64-linux` and `aarch64-linux`; CI builds and tests both.

## Install

Add the flake as an input and import its module into the host's configuration:

```nix
{
  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.05";
    wanwatch = {
      url = "github:petohorvath/nixos-wanwatch/v0.1.0";
      inputs = {
        nixpkgs.follows = "nixpkgs";
        treefmt-nix.follows = "";
        nix-unit.follows = "";
        nix-nftypes.follows = "";
        nixos-nftzones.follows = "";
      };
    };
  };

  outputs =
    { nixpkgs, wanwatch, ... }:
    {
      nixosConfigurations.router = nixpkgs.lib.nixosSystem {
        system = "x86_64-linux";
        modules = [
          wanwatch.nixosModules.default
          ./configuration.nix
        ];
      };
    };
}
```

The `url` pins the `v0.1.0` release. To upgrade, change the tag after reading the release's entry in [`CHANGELOG.md`](./CHANGELOG.md).

In `v0.1.0`, `treefmt-nix`, `nix-unit`, `nix-nftypes`, and `nixos-nftzones` are root inputs that serve only the flake's checks, so setting their `follows` to `""` keeps them out of the host's `flake.lock`. On `main` (and releases after `v0.1.0`), those inputs live in `dev/_inputs/flake.nix` and the four `follows` lines are no longer needed.

## Usage

Declare the WANs and a Group that fails over between them:

```nix
{
  services.wanwatch = {
    enable = true;

    wans.primary = {
      interface = "eth0";
      probe.targets = {
        v4 = [ "1.1.1.1" "8.8.8.8" ];
        v6 = [ "2606:4700:4700::1111" ];
      };
    };

    wans.backup = {
      interface = "wwan0";
      pointToPoint = true;
      probe.targets.v4 = [ "1.1.1.1" ];
    };

    groups.home-uplink = {
      members = {
        primary.priority = 1;
        backup.priority = 2;
      };
      mark = 1000;
      table = 1000;
    };
  };
}
```

A WAN serves the Families that have Targets, so `primary` is dual-stack and `backup` is IPv4-only. For broadcast links, the daemon discovers each Family's Gateway from the main routing table. Point-to-point links such as PPP, WireGuard, GRE, and tun set `pointToPoint = true` and get a `scope link` default route instead. Each Group needs a `mark` and a `table` in `1000..32767`, unique across Groups.

After `nixos-rebuild switch`, the daemon publishes its State to `/run/wanwatch/state.json`:

```sh
jq '.groups' /run/wanwatch/state.json
```

```json
{
  "home-uplink": {
    "selection": "primary",
    "selectionSince": "2026-10-13T09:12:04.118204511Z",
    "decisionsTotal": 1,
    "strategy": "primary-backup"
  }
}
```

`ip rule show` includes a `fwmark 0x3e8 lookup 1000` rule, and `ip route show table 1000` holds the default route through `eth0`. When `primary` fails, the daemon replaces that route with `default dev wwan0 scope link`.

[`docs/wan-monitoring.md`](./docs/wan-monitoring.md) covers every Probe option and its default, and [`docs/selector.md`](./docs/selector.md) explains thresholds, Hysteresis, and the Strategy.

## Steer traffic into a Group

The module publishes each Group's mark and table as the read-only options `services.wanwatch.marks.<group>` and `services.wanwatch.tables.<group>`. Firewall rules reference these names instead of repeating the integers.

With plain nftables, mark the forwarded LAN traffic before the routing decision:

```nix
{ config, ... }:
let
  mark = config.services.wanwatch.marks.home-uplink;
in
{
  networking.nftables = {
    enable = true;
    tables.wanwatch-steering = {
      family = "inet";
      content = ''
        chain prerouting {
          type filter hook prerouting priority mangle; policy accept;
          iifname "br-lan" meta mark set ${toString mark}
        }
      '';
    };
  };
}
```

Most routers also apply source NAT on the Group's WAN interfaces; because it matches every interface in the Group, it follows the route to whichever Member is selected. [`docs/nftzones-integration.md`](./docs/nftzones-integration.md) shows the complete setup with [nixos-nftzones](https://github.com/petohorvath/nixos-nftzones), including SNAT and what changes on a failover.

### Failover, not confinement

Policy routing steers marked traffic to the Group's Selection; it does not stop marked packets from leaving through an interface outside the Group.

At startup, `wanwatchd` installs each Group's fwmark rule for both IPv4 and IPv6, regardless of which Families its Members serve. On a Decision, Apply writes default routes into the Group's routing table only for the Families the selected WAN serves (and skips a Family whose broadcast WAN has no discovered Gateway yet). Whenever the Group's routing table has no matching route for a packet's Family, Linux policy routing continues past the Group's rule to the main table and sends the packet by its route there, normally the main table's default route.

A Group's routing table has no route for a Family in cases such as:

- **Unserved Family:** no Member selected so far serves that Family. Because the `inet` prerouting rule above marks IPv4 and IPv6 packets alike, a VPN-only Group whose Members serve only IPv4 sends marked IPv6 traffic out through the main table's default route.
- **No route written yet:** no earlier route exists for that Family in the table, and Apply has not written one — before the Group's first Decision, while no Member is healthy from startup, while a failed route write keeps the initial Decision pending, or while the selected broadcast WAN has no discovered Gateway yet.
- **Kernel-dropped route:** the kernel removes a route that Apply previously wrote — for example when the interface is removed, taken administratively down, or loses its IPv4 address — and no subsequent Decision or main-table default-route observation rewrites it.

To confine marked traffic to a Group's Members, drop marked packets in the firewall when their egress interface is outside the Group, for both Families. Extending the `inet` table above with a `forward` chain applies the rule to both IPv4 and IPv6 forwarded traffic:

```nix
{ config, ... }:
let
  mark = config.services.wanwatch.marks.home-uplink;
in
{
  networking.nftables = {
    enable = true;
    tables.wanwatch-steering = {
      family = "inet";
      content = ''
        chain prerouting {
          type filter hook prerouting priority mangle; policy accept;
          iifname "br-lan" meta mark set ${toString mark}
        }

        chain forward {
          type filter hook forward priority filter; policy accept;
          meta mark ${toString mark} oifname != { "eth0", "wwan0" } drop
        }
      '';
    };
  };
}
```

Keep the `oifname` set in sync with the Group's Members; traffic routed to an unlisted Member interface is dropped.

The `prerouting` chain marks traffic arriving on `br-lan` (including packets addressed to the router itself, which match the `local` routing table and do not enter `forward`), and the `forward` chain filters only forwarded traffic. Neither covers packets originated by the router itself.

## Hooks

After each Decision, the daemon runs the executables in `/etc/wanwatch/hooks/{up,down,switch}.d/` in lexicographic order, passing the Group, the old and new WAN, their interfaces, Gateways, and Families, and a timestamp in `WANWATCH_*` environment variables:

```nix
{ pkgs, ... }:
{
  environment.etc."wanwatch/hooks/switch.d/log".source =
    pkgs.writeShellScript "wanwatch-log" ''
      ${pkgs.util-linux}/bin/logger -t wanwatch \
        "$WANWATCH_GROUP: $WANWATCH_WAN_OLD -> $WANWATCH_WAN_NEW on $WANWATCH_INTERFACE_NEW"
    '';
}
```

Hooks are notifications: a failing or timed-out Hook is logged and counted but never undoes a Decision. `services.wanwatch.global.hookTimeoutMs` sets the deadline. [`docs/specs/daemon-state.md`](./docs/specs/daemon-state.md) lists every variable and the execution rules.

Hooks run as the `wanwatch` user inside the daemon's systemd sandbox, which allows writes only under `/run/wanwatch` and a private `/tmp`. They keep the daemon's `CAP_NET_ADMIN` and `CAP_NET_RAW` capabilities, so a Hook can change routes, rules, and nft sets; treat every installed Hook as privileged. Hooks inherit only an allowlisted part of the daemon's environment, which the spec lists. To let Hooks reach another service, such as a socket owned by its group, add that group to `users.users.wanwatch.extraGroups`.

## Metrics

The daemon serves Prometheus metrics on the Unix socket `/run/wanwatch/metrics.sock`, readable by members of the `wanwatch` group. To scrape them with Telegraf, add `wanwatch.nixosModules.telegraf` to the host's modules next to `wanwatch.nixosModules.default`, then enable it:

```nix
{
  services.telegraf.enable = true;
  services.wanwatch.telegraf.enable = true;
}
```

[`docs/metrics.md`](./docs/metrics.md) catalogs the series and gives example PromQL queries.

## Global settings

`services.wanwatch.global` sets the daemon's log level and Hook timeout:

| Option          | Default |
| --------------- | ------- |
| `logLevel`      | `info`  |
| `hookTimeoutMs` | `5000`  |

## Paths

The daemon runs as the `wanwatch` user and group, which the module creates. Its systemd sandbox makes the file system read-only apart from `/run/wanwatch` and a private `/tmp`, so the module fixes the daemon's paths ([ADR-0014](./docs/adr/0014-module-owns-identity-and-paths.md)):

| Path                         | Contents                                                                                                        |
| ---------------------------- | --------------------------------------------------------------------------------------------------------------- |
| `/etc/wanwatch/config.json`  | The rendered configuration; [`docs/specs/daemon-config.md`](./docs/specs/daemon-config.md) specifies its format |
| `/etc/wanwatch/hooks/`       | Hook scripts in `up.d/`, `down.d/`, and `switch.d/`                                                             |
| `/run/wanwatch/state.json`   | State                                                                                                           |
| `/run/wanwatch/metrics.sock` | Prometheus metrics                                                                                              |

## Documentation

- [`GLOSSARY.md`](./GLOSSARY.md): the terms used in options, State, metrics, and logs.
- [`docs/wan-monitoring.md`](./docs/wan-monitoring.md): WANs, Probes, Health, Groups, and Decisions, with the Probe defaults.
- [`docs/architecture.md`](./docs/architecture.md): layers, data flow, Families, and Gateways.
- [`docs/selector.md`](./docs/selector.md): thresholds, Hysteresis, and Strategy.
- [`docs/nftzones-integration.md`](./docs/nftzones-integration.md): firewall integration.
- [`docs/metrics.md`](./docs/metrics.md): the Prometheus catalog and Telegraf.
- [`docs/specs/`](./docs/specs/): the daemon config, State, failover, and probe-algorithm contracts.
- [`docs/adr/`](./docs/adr/): architectural decisions.

## Limitations

- Failover is single-active: each Group routes through one Member at a time, and `primary-backup` is the only Strategy. Load balancing is not supported.
- Probes use ICMP and ICMPv6 echo only; TCP, HTTP, and DNS probes are not available.
- The daemon does not reload its configuration; `nixos-rebuild switch` restarts the service whenever the rendered configuration changes ([ADR-0006](./docs/adr/0006-restart-only-reconfiguration.md)). During the restart, `/run/wanwatch`, with `state.json` and the metrics socket, is briefly absent.
- A Group provides failover, not confinement: marked traffic falls through to the main table whenever the Group's routing table has no route for its Family. Enforce confinement in the firewall; see [Failover, not confinement](#failover-not-confinement).
- When no Member of a Group is healthy, the daemon writes no routes and leaves any remaining routes in the Group's table untouched while the kernel keeps them; see [Failover, not confinement](#failover-not-confinement).
- When the Selection moves to a WAN that serves fewer Families, the daemon leaves any existing route for the dropped Family untouched until the kernel drops it or a later Apply writes one.
- The conntrack flush that runs when traffic moves to another WAN blocks the daemon's other work while it runs. On Linux 6.12 and later the kernel deletes the vacated WAN's IPv4 entries in one request, which took about 0.2 s for a full table on a fast x86 server. On older kernels, and for IPv6 on every kernel, the daemon reads the table and deletes each matching entry, which can take seconds on a large table.
- When traffic moves to another WAN, the daemon flushes conntrack entries by the vacated WAN's addresses. When several Groups share that WAN, the flush also resets the flows of the Groups that still route through it; those flows reconnect through the same WAN.
- Gateway discovery reads a default route that uses a next-hop object (`nhid`) only through the kernel's compatibility expansion. With `net.ipv4.nexthop_compat_mode = 0`, such a route gives its WAN no Gateway, and removing a member from a next-hop group does not update the Gateway until the next route change on the interface.
- On hosts that run systemd-networkd, the module defaults `ManageForeignRoutingPolicyRules` and `ManageForeignRoutes` to `false`, so networkd stops removing routes and rules it did not create.

## Stability

From v0.1.0, every 0.x release keeps these contracts compatible: `config.json` and `state.json` schema 1, the Hook variables, and the metric catalog. A release may add State fields, Hook variables, and metrics, so readers of `state.json` ignore the fields they do not know.

The `services.wanwatch` options and `lib` may still break in a 0.x minor release, with a migration note in [`CHANGELOG.md`](./CHANGELOG.md). In `lib`, only `lib.types.fwmark`, `lib.types.routingTableId`, `lib.config.paths`, and `lib.version` are stable; every other name is an unstable internal of the module.

[ADR-0018](./docs/adr/0018-0x-stability-promise.md) records the promise and its reasoning.

## Contributing

Ask questions and report bugs in [GitHub issues](https://github.com/petohorvath/nixos-wanwatch/issues). [`AGENTS.md`](./AGENTS.md) describes the development shell, checks, conventions, and commit format that pull requests follow.

## License

MIT; see [`LICENSE`](./LICENSE).
