# Share a host with other workloads

Start with [one worker](../README.md#run-a-persistent-worker). The sample
`smolkite.service` loads `/etc/smolkite/smolkite.json` as its [project
map](projects.md). Use `{}` if you have no mapped repositories. Keep the
worker's private store on a local disk, separate from persistent data.

## Leave room for the next job

The example limits one worker and all its VMs to four CPUs, 5 GiB of RAM
and no swap. Choose thresholds for your host before starting the service:

- `--min-memory-mib 9216` requires 9 GiB of available host RAM: 4 GiB for
  other services plus the whole 5 GiB slot. It also watches swap traffic.
- `--min-free-gib 516` leaves a 500 GiB host reserve plus 16 GiB for
  preparation and job scratch space. It measures the filesystem under `TMPDIR`.
- `--max-store-gib 12` targets at most 12 GiB of allocated blocks in one
  worker's store, including the base, mirrors and project disks. It requires
  `--projects`. This is a retention target, not a filesystem quota.

The CLI leaves each limit off by default. The worker checks capacity before
setup, before registration and every ten seconds while polling. Insufficient
space or RAM, unreadable counters or at least 10 MiB of swap traffic since
the last memory sample cause a graceful drain. The agent finishes any job it
already accepted. Smolkite stays up, parks idle project VMs and registers
again after three healthy samples. A job can still arrive between samples.
The cgroup limit remains essential.

## Recover space and interrupted work

Between jobs, the worker evicts the least recently used project and its
mirror first until both disk thresholds hold or only the base remains.
If a new preparation is too large to keep, the job still gets its verified
checkout and uses archive caching. Allow extra space for in-flight writes.
Garage and the download cache have separate limits.

On idle ticks the worker removes abandoned children and incomplete parents.
It rebuilds a missing project parent on demand. A missing base or unreadable
inventory drains the agent and fails the service. On restart systemd removes
only that slot's disposable `run` directory before creating a fresh store.
Never point that directory at a shared cache. A restart loses warm parents.

## Add a second slot

First measure free disk and `MemAvailable` with live workloads running.
Budget for **all** slots to start together. These probes do not reserve
capacity. For two 5 GiB slots and an 8 GiB host reserve, set the memory
threshold on both to 18432 MiB. Include both slots' scratch space in the
disk threshold too. Check peak memory, swap, disk and application latency
under load before leaving another slot enabled.

Install the same worker unit as `smolkite@.service`. Give `smolkite@2.service`
its own `/etc/smolkite/smolkite@2.json`, using that unit's credential paths
for private checkouts. Start only the instances you sized. Each has a
separate cgroup, VM store, Git mirrors, job grants and sockets. The public
download cache and scoped Garage registry can be shared. Never use the
agent's `--spawn` flag with a shared worker home.

## Monitor a queue

Run one `smolkite-monitor` per queue, independently of the workers. It
reads the [Buildkite metrics API](https://buildkite.com/docs/apis/agent-api/metrics)
every minute and sends two up/down reports to Gatus. For `--queue ovh`:

- `smolkite_ovh-agents` is up when at least one agent is connected, even
  if every agent is busy. A drained worker no longer counts.
- `smolkite_ovh-queue` goes down after five minutes with scheduled jobs
  in every sample. This measures sustained backlog, not the age of an
  individual job. Jobs waiting on dependencies do not count.

Add these external endpoints to Gatus. Replace `ovh` in both names for a
different queue. Use lowercase letters, digits and hyphens for the key.

```yaml
external-endpoints:
  - group: Smolkite
    name: ovh agents
    token: "${SMOLKITE_HEARTBEAT_TOKEN}"
    heartbeat: {interval: 3m}
  - group: Smolkite
    name: ovh queue
    token: "${SMOLKITE_HEARTBEAT_TOKEN}"
    heartbeat: {interval: 3m}
```

Set `SMOLKITE_HEARTBEAT_TOKEN` to a fresh random value on Gatus and put
the same value in `/etc/smolkite/heartbeat.token` on the monitor host.
Create a separate [agent token](https://buildkite.com/docs/agent/self-hosted/scoped-agent-tokens)
in the queue's cluster with **only Read metrics**. Restrict its source IPs
and save it in `/etc/smolkite/metrics.token`. Keep both files root-only.
Do not grant the monitor permission to run jobs or pass either token to VMs.

Set the queue and HTTPS origin in `scripts/smolkite-monitor.service` before
installing it. Check both badges after starting the service. If Buildkite
rejects the token or returns unusable metrics, the monitor logs the error
and skips both reports. Three-minute heartbeats mark missed reports down
within three to six minutes. Check `journalctl -u smolkite-monitor` first.
