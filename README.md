# thrashguard

[![Helm](https://img.shields.io/badge/dynamic/yaml?url=https%3A%2F%2Fruakij.github.io%2Fthrashguard%2Findex.yaml&query=%24.entries%5B%27thrashguard%27%5D%5B0%5D.version&label=Helm&logo=helm&color=0F1689&prefix=v)](#helm)
[![Linux](https://img.shields.io/badge/Linux-5.14%2B-FCC624?logo=linux&logoColor=black)](#requirements)
[![License](https://img.shields.io/badge/License-GPL--3.0--or--later-blue)](LICENSE)

**Kills cgroups that thrash inside their own memory limit, which the kernel OOM
killer never does.**

A daemon for systemd hosts and a DaemonSet for Kubernetes nodes. It watches
every cgroup that has a `memory.max` or `memory.high` and kills the ones that
stall on memory and read their own working set from disk again and again,
for minutes on end.

## Contents
- [Why](#why)
- [Features](#features)
- [Requirements](#requirements)
- [Install](#install): [systemd](#systemd), [Helm](#helm)
- [Configuration](#configuration)
- [Exclusions](#exclusions)
- [How it works](#how-it-works)
- [Tuning](#tuning)
- [Limitations](#limitations)
- [Development](#development)
- [License](#license)

## Why

A cgroup whose limit is below its file-backed working set is never OOM killed.
At the limit the kernel drops file pages, the program's own code among them, and
the process reads them from disk again. That frees enough memory each time, so
`oom` in `memory.events` stays 0. A Go binary in a 50Mi limit does this for
hours: `max` climbs, `workingset_refault_file` is huge, `memory.pressure` shows
20 to 30 percent `full`, and the disk delivers tens of MB/s of reads.

Nothing else on the node acts on that:

- **systemd-oomd** needs `ManagedOOMMemoryPressure=` on each unit, and its
  default of 60 percent pressure for 30 seconds has no check for rereads, so it
  also kills a service that is only slow on a slow disk.
- **kubelet** exposes PSI metrics, which are observation only.
- **Kubernetes** has no per-container memory-pressure eviction. KEP-5986 proposed
  it, and SIG Node preferred an external controller
  ([kubernetes/enhancements#6398](https://github.com/kubernetes/enhancements/issues/6398)).
- **earlyoom** and **nohang** watch memory of the whole system, not of a cgroup
  below its limit.
- **memory.high** (set by the Kubernetes MemoryQoS feature) throttles a cgroup
  that exceeds it and never invokes the OOM killer, so a container can stay
  throttled in a livelock.

thrashguard kills only when stall, rereads and limit hits show up together
over a whole window, so a busy but healthy cgroup is left alone.

## Features

- Judges each limited cgroup on a sliding window (5 minutes by default), by its
  own cgroup ID: a restarted container starts a new window, and a cgroup is
  only judged once its samples span 95 percent of the window.
- Three conditions that all must hold: memory stall, rereads in relation to the
  limit, and hits of the cgroup's own limit.
- Kills with `cgroup.kill`, leaf cgroups only. A limit on the cgroup of a pod,
  or of a container with child cgroups, kills the leaf below it that rereads the
  most.
- Kills by default. `-kill=false` is a dry run that only logs the decisions.
- `-exclude` names cgroups and pods that are never killed. thrashguard never
  kills itself.
- On Kubernetes: names namespace, pod and container in the log and creates a
  `ThrashKilled` event on the pod.
- `-once` prints the cgroups with the highest stall and reread, for tuning.
- One static binary, standard library only.

## Requirements

- Linux 5.14 or newer for `cgroup.kill`, with cgroup v2 and PSI enabled.
  `workingset_refault_*` in `memory.stat` needs 5.9 or newer.
- systemd for the service, or Kubernetes with a node that mounts the cgroup tree
  at `/sys/fs/cgroup` (cgroup v2) for the DaemonSet.

## Install

### systemd

```sh
curl -fsSL https://raw.githubusercontent.com/Ruakij/thrashguard/main/install.sh | sudo sh
```

The script downloads the archive for the machine from the latest release,
checks it against `checksums.txt`, and installs `/usr/local/bin/thrashguard`,
the unit and `/etc/default/thrashguard`. `--binary PATH` installs a local
binary from a checkout, `--version X.Y.Z` pins a release and `--uninstall`
removes the service. A `.deb` is attached to each release as well. It enables
the service on the first install, also where systemd is not running, such as in
an image build. An upgrade keeps a disabled service disabled, and removing it
keeps whether the service is enabled until the package is purged. Removing 0.2.1
or older disables the service, so installing over such a removal enables it.

The service starts with the kills enabled and logs every decision:

```sh
journalctl -u thrashguard -f
```

To only log what it would kill, set `THRASHGUARD_ARGS=-kill=false` in
`/etc/default/thrashguard` and run `systemctl restart thrashguard`.

### Helm

```sh
helm repo add thrashguard https://ruakij.github.io/thrashguard
helm repo update
helm install thrashguard thrashguard/thrashguard -n kube-system
```

Or from the OCI registry, which is also where prereleases go:

```sh
helm install thrashguard oci://ghcr.io/ruakij/charts/thrashguard -n kube-system
```

The chart kills as well. `--set dryRun=true` only logs the decisions, and
thresholds are values, see [values.yaml](charts/thrashguard/values.yaml).

The DaemonSet runs as root with a read-only root filesystem and all
capabilities dropped except `DAC_OVERRIDE`. The capability is for cgroups
delegated to another uid: they are owned by that uid, and root without it gets
`EACCES` on their `cgroup.kill`. cgroups owned by root need no capability. The node's `/sys/fs/cgroup` is mounted at `/host/sys/fs/cgroup`,
which is the only view of the host's cgroup tree the pod has. It has no
`hostPID`. The ClusterRole can list pods and create events.

## Configuration

| Flag | Default | |
|---|---|---|
| `-cgroup-root` | `/sys/fs/cgroup` | root of the cgroup v2 hierarchy. The daemon refuses to start unless the path is on a `cgroup2` filesystem and has a readable `memory.pressure` (PSI enabled) |
| `-interval` | `10s` | time between two samples |
| `-window` | `5m` | time all conditions must hold for, on average and in its last fifth, at least two intervals |
| `-stall` | `10` | least share of the window in percent in which all tasks of the cgroup were stalled on memory (`memory.pressure`, `full`, `total`) |
| `-reread` | `1.0` | least refaulted memory per minute, in multiples of the limit |
| `-kill` | on | write to `cgroup.kill`, `-kill=false` only logs the decisions (dry run) |
| `-exclude` | none | glob of a cgroup path, or of a pod as `namespace/name`, that is never killed, repeatable, see [Exclusions](#exclusions) |
| `-once` | off | sample twice, print the table of the highest stall and reread, and exit |
| `-once-wait` | `20s` | time between the two samples of `-once` |
| `-kubernetes` | auto | fail unless Kubernetes enrichment works. Without the flag it is on when `KUBERNETES_SERVICE_HOST` and `NODE_NAME` are set |
| `-log-level` | `info` | `debug` also logs a `candidate` line per limited cgroup and poll |
| `-version` | | print the version |

The pod lookup uses the service account token and CA of the pod, a plain HTTP
client and a list of the pods of `NODE_NAME`, fetched at most once per poll with
a limit of 3 seconds.

## Exclusions

`-exclude` keeps a cgroup from being killed and may be given more than once. The
list is empty by default. Only the admin sets it: no pod annotation or label has
an effect, so a workload cannot exclude itself.

- A pattern that starts with `/` is a glob of a cgroup path below the cgroup
  root. It covers everything below a match. A `\` in it is a literal character,
  as in the `\x2d` of systemd unit names.
- Any other pattern is a glob of a pod as `namespace/name`.
- `*`, `?` and `[...]` do not match `/`. An invalid pattern stops the start.

etcd, the API server and sshd are typical entries. For the systemd service, in
`/etc/default/thrashguard`:

```sh
THRASHGUARD_ARGS=-exclude=/system.slice/ssh.service -exclude=/system.slice/sshd.service -exclude=/system.slice/etcd.service
```

systemd drops a single backslash of this file. A path with one, such as that of
the unit `pg@my\x2ddb.service`, is written with two and inside single quotes:

```sh
THRASHGUARD_ARGS='-exclude=/system.slice/system-pg.slice/pg@my\\x2ddb.service'
```

On the command line in single quotes and in the values of the chart the
backslash stays single.

In the values of the chart:

```yaml
exclude:
  - kube-system/etcd-*
  - kube-system/kube-apiserver-*
  - /system.slice/ssh*.service
```

An excluded cgroup that thrashes is logged as `thrashing, excluded, not killed`,
once per window. Below the limit of a pod or container, no other leaf is killed
in place of an excluded one that rereads the most. The cgroup of thrashguard
itself is always excluded.

With a `namespace/name` pattern the pod is looked up before the kill. While its
name is unknown, because the API server cannot be reached or Kubernetes
enrichment is off, no pod is killed, as it may be an excluded one. That includes
a thrashing API server. The log line
`thrashing, not killed: the pod is unknown and may be excluded` appears once per
cgroup with the error of the lookup, and every poll tries again. Cgroups outside
pods are not affected and are killed first.

The limit is read again before a kill. A limit that is raised or removed in the
meantime leads to no kill for its cgroup. A container below it that thrashes at
its own limit is still killed.

## How it works

1. At start the daemon checks that the cgroup root is on a cgroup2 filesystem
   and has a readable `memory.pressure`, and lowers its own `oom_score_adj` to -1000 where it may.
2. Every interval it walks the cgroup tree. A cgroup whose own `memory.max` or
   `memory.high` is not `max` is a candidate, and the smaller of the two is its
   limit. A limited cgroup with children is a candidate only when it is the
   cgroup of a pod or of a Kubernetes container. `kubepods.slice`, its qos
   slices, `system.slice` and other parents are skipped.
3. Per candidate it keeps samples, keyed by the inode of the cgroup directory
   as systemd reuses paths: the `total=` of the `full` line of `memory.pressure`,
   `workingset_refault_file` and `_anon` of `memory.stat` (a missing key counts
   as 0), and `max` plus `high` of `memory.events.local`, which counts only
   hits of the cgroup's own limit. The refault counters count every page that
   is read in again after the kernel evicted it. `workingset_restore_*` counts
   only the pages that were active before the eviction, which is less sensitive
   to a thrash of the whole working set, so it is not used.
4. A candidate thrashes when its samples cover at least 95 percent of the
   window and over that span the stall share reaches `-stall`, the refaulted
   pages times the page size reach `-reread` times the limit per minute, and
   the limit was hit at least once. All three must also be true over the last
   fifth of the window, so a cgroup that has recovered is left alone although
   its averages are still high. The `avg10` of the pressure is not used.
5. The target is the candidate itself when it is a leaf. Otherwise it is the
   leaf below it with the most refaulted pages over the window that has
   processes. Nothing is killed when the existing leaves account for less than
   half of the candidate's refaults, as then the thrasher is likely a cgroup
   that is gone, such as a restarted container. The root, cgroups with children and the Kubernetes `kubepods`
   and pod cgroups are never killed.
6. An excluded target is only logged, see [Exclusions](#exclusions). With
   `-kill=false` the daemon logs `thrashing, would kill (dry run)`. Otherwise it
   writes `1` to `cgroup.kill` of the target and logs `thrashing, killed` with
   cgroup, limit, stall, reread rate and window. The directory is opened first
   and its inode must still be the judged one, and `cgroup.kill` is opened
   relative to it, so a path that systemd reused is never killed. A cgroup that
   vanished in between is not an error.
7. On Kubernetes the cgroup path is mapped to pod UID and container ID, for the
   systemd driver (`kubepods-<qos>-pod<uid>.slice/<runtime>-<id>.scope` with
   `cri-containerd`, `crio` or `docker`) and the cgroupfs driver
   (`/kubepods/<qos>/pod<uid>/<id>`). A static pod is found by the
   `kubernetes.io/config.mirror` annotation of its mirror pod. A pod with the
   UID itself comes first, and two annotations with one hash name no pod. The log
   line gets namespace, pod and container, and a kill creates a `Warning` event
   with reason `ThrashKilled` on the pod. The lookup runs after the kill, and its
   failures never matter, except with a [pod exclusion](#exclusions).
8. After a decision the cgroup earns a new window, so a limit on a parent does
   not kill one leaf per poll.

## Tuning

```sh
thrashguard -once
```

samples twice, 20 seconds apart, and prints the limited cgroups with the
highest stall, their reread per minute, limit hits and whether all three
conditions hold. On a node with a healthy workload the rows should be far
below the thresholds. In a container, `-cgroup-root` points at the mounted host
tree.

A fast disk, such as a local NVMe drive, serves the rereads with little stall. A
process that reads a 150 MiB file in a loop under a 40 MiB limit can reread 188
times its limit per minute at 1.1 percent stall, which the default `-stall 10`
never reaches. A row with a very high `REREAD/MIN` next to a low `STALL%` is
such a case, and a lower `-stall` catches it. `-reread` then does more of the
work of telling it from a healthy cgroup, so the other rows are worth a check
before the threshold goes down.

## Limitations

- A cgroup with neither `memory.max` nor `memory.high` is never touched.
- The default `-stall` misses a thrash on a fast disk that stalls little, see
  [Tuning](#tuning).
- A limited cgroup with children is judged only as a Kubernetes pod or
  container. A limit on another parent, such as a systemd slice, a service with
  several cgroups below it or a Docker container with child cgroups outside
  Kubernetes, while the children are unlimited, is not covered.
- Only a leaf is killed. A container whose processes stay in its own cgroup
  beside child cgroups without a memory controller is not covered.
- A node-wide thrash under a global memory shortage is not covered. That is a
  job for earlyoom, nohang or systemd-oomd.
- A kill ends the processes with `SIGKILL`. Kubernetes shows exit code 137,
  not `OOMKilled`, and the usual restart back-off (`CrashLoopBackOff`)
  applies.
- A policy such as SELinux or AppArmor that denies the write to `cgroup.kill`
  shows up as a `kill failed` log line.

## Development

```sh
git config core.hooksPath .githooks   # once: gofmt, vet, tests of the changed packages and the linter on commit

make test         # go test -race ./...
make cover        # the same with a coverage profile in coverage.out and the total
make vet          # go vet for the host and for linux, including the test tags
make lint         # the golangci-lint version pinned in hack/golangci-lint.version, run for linux
make fuzz         # the parser fuzz targets, FUZZTIME=30s each
make build        # static binaries in bin/ for linux/amd64 and linux/arm64
make chart        # helm lint and template
make test-cgroup  # tests against real cgroups, in a privileged container
make e2e          # a real thrash and a healthy control, in a privileged container
```

`make test-cgroup` and `make e2e` need Docker and a Linux kernel with cgroup v2, `memory.pressure` and
`cgroup.kill` (5.14). On macOS Docker runs them inside Colima or Docker Desktop. The container is started with
`--privileged --cgroupns=host` so that the tests can create cgroups below `/sys/fs/cgroup`. Both tests skip
instead of failing when the host cannot do that.

The e2e test (`test/e2e`, build tag `e2e`) builds the binary and starts two processes in cgroups with a
`memory.max` of 40 MiB: one reads a 150 MiB file in a loop, the other an 8 MiB file. The guard runs with
`-window 20s -kill`. The first process must die by SIGKILL, the second must survive.

Releases are built by goreleaser (archives, `.deb`, checksums), the workflow
pushes the image to `ghcr.io/ruakij/thrashguard` and the chart to the OCI
registry and the Helm repository.

## License

GPL-3.0-or-later, see [LICENSE](LICENSE). Every Go file carries an
`SPDX-License-Identifier: GPL-3.0-or-later` header.
