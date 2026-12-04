# iosmem

`iosmem` measures how much memory radiance uses under the iOS Network Extension
and compares two builds, so a change that would get the extension killed by
jetsam is caught before release. It needs no iPhone.

It builds radiance for `GOOS=ios` and runs that build in the iOS simulator.
The build uses the tags lantern ships with and the platform answers the
extension gives. The tunnel is a real utun, and traffic goes through local
samizdat servers. The simulator applies no memory limit, so `iosmem` reads the
extension's `phys_footprint`, the figure jetsam enforces, and gives radiance the
50 MiB budget a device reports. That lets memmon respond as it does on a phone.

Each run follows the pattern of a jetsam kill seen in the field:

1. connect and settle;
2. warm up with bulk downloads;
3. idle;
4. a burst of 52 connections to one domain within 130 ms, each held open for
   5 s;
5. drain.

## Setup (macOS, once)

You need an Apple silicon Mac with Xcode, an iOS simulator runtime and Go.

Creating a utun needs root, so a small helper does it and hands the descriptor
back. Install the helper:

```sh
go build -o /tmp/iosmem-tund ./cmd/iosmem/tund
sudo install -d -o root -g wheel -m 0755 /Library/PrivilegedHelperTools
sudo install -o root -g wheel -m 0755 /tmp/iosmem-tund /Library/PrivilegedHelperTools/iosmem-tund
```

Every directory above the helper must be owned by root and not writable by
you, or replacing the helper would let you run anything as root. That rules
out `/usr/local` on an Intel Mac with Homebrew.

`iosmem run` and `iosmem compare` run the helper through `sudo` once, at the
start, and every run of the command shares that utun. `sudo` asks for your
password then. To run without a terminal, for example `ssh host '...'`
without `-t` or from a script, allow the helper to run without a password:

```sh
echo "$USER ALL=(root) NOPASSWD: /Library/PrivilegedHelperTools/iosmem-tund \"\"" | sudo tee /etc/sudoers.d/iosmem-tund
sudo visudo -cf /etc/sudoers.d/iosmem-tund
```

The rule lets any process running as you get a utun without a password, and
with it write IP packets into the host's network stack and read traffic sent
to 198.18.0.0/15. Install it only on a machine where that is acceptable.

The helper refuses to run if IPv4 or IPv6 forwarding is on, or if anything
already uses 10.10.1.1 or 10.10.1.2. A connected Lantern VPN uses them, so
disconnect it first.

## Comparing two builds

```sh
go build -o iosmem ./cmd/iosmem
git worktree add ../radiance-main main
./iosmem build -src ../radiance-main -o target-main
./iosmem build -src . -o target-head
./iosmem compare -a target-main -b target-head
```

`compare` alternates A and B runs, five of each by default, which takes about
14 minutes. It writes each run's samples, logs and `result.json` under
`-out`, plus `report.txt`, and exits non-zero when B regresses on A.

B regresses when the whole 95% bootstrap interval of B−A is above the
threshold for any of these metrics. With five runs a side the interval is
narrower than its nominal 95%. The threshold absorbs that: across 400
resampled A/A comparisons of five runs a side, drawn from 12 identical runs on
an Apple silicon Mac, 1% were flagged. A shared CI runner may be noisier.

| metric | threshold flag | default |
|---|---|---|
| idle footprint | `-threshold-mib` | 1 MiB |
| burst peak | `-threshold-mib` | 1 MiB |
| burst rise | `-threshold-mib` | 1 MiB |
| run peak | `-threshold-mib` | 1 MiB |
| burst connections failed before their payload | `-threshold-conns` | 5 |
| burst connections closed during their 5 s hold | `-threshold-conns` | 5 |

B also regresses when B's runs cross the 50 MiB limit significantly more often
than A's (one-sided Fisher exact test, p < 0.05). With five runs a side, that
means B has at least four more runs over than A.

Connections count because memmon defends the limit by refusing new ones and
closing open ones. A build that uses more memory can therefore show a *lower*
burst peak and serve fewer of the burst's connections.

To measure one build, use `iosmem run -target FILE`.

To measure a server-side change, such as a samizdat setting, build `iosmem`
against the changed module with `go build -modfile`. Then pass that binary as
`-a-servers-bin` or `-b-servers-bin`.

## What it does not model

- Footprint in the simulator is not identical to footprint on a device. Use
  the comparison between builds, not the absolute numbers.
- The servers are samizdat only. A device's config also has other protocols
  and dozens of retained servers.
- Smart routing is on, as lantern's onboarding selects it. Ad blocking is
  off. Smart routing downloads its rule set from GitHub on each run, so the
  Mac needs internet access.
- Telemetry export is off.
- Config fetches are disabled; the config is `config_template.json` with
  generated outbounds.

## TODO

- Support the other protocols a device's config carries. Each needs its own
  local server, credentials and outbound options in `iosmem servers`, routed
  to the sink as samizdat's are. They are deferred to follow-up PRs to keep
  the first version to one protocol.
