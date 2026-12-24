# Running workers

Start with [one worker on a trusted queue](../README.md#run-a-buildkite-pipeline)
or [run one scheduled job](#run-one-scheduled-job) without polling a queue.
Each worker handles one job at a time. Send `SIGTERM` to Smolkite alone to
drain the active job. Allow the supervisor time for the longest job plus cleanup.

## Run a persistent cache worker

The [example systemd service](../scripts/smolkite.service) uses the `ovh`
queue. Adjust the queue, credentials, install paths and [host limits](#leave-room-for-the-next-job)
before enabling it. Keep the worker's private store on a local disk, separate
from persistent data.

1. Keep `scripts/` alongside `bin/` in the release. From the release root,
   run `bash scripts/guest-tools` to bundle the tools for the guest.
2. Configure [Garage](caching.md#store-buildkite-archives-in-garage) and install
   the [Garage](../scripts/smolkite-garage.service) and [download cache](../scripts/smolkite-downloads.service)
   units. The latter serves public Go and npm downloads on loopback port 18134.
   Keep it separate from single-job caches that allow unscoped writes.
3. Put the scoped agent token in `/etc/smolkite/hosted-ovh.token` and the
   [project map](projects.md) in `/etc/smolkite/smolkite.json`. Use `{}` for
   no mapped repositories. Install the worker unit as `smolkite.service`.

The service **allows public internet access** with `--public-network`.
SmolVM blocks private networks, metadata and host addresses, but jobs can
send anything they read to public endpoints. Only allow reviewed code and
trusted build initiators.

Without that flag, `--github` limits guests to `github.com` and
`dl-cdn.alpinelinux.org`. Persistent cache workers also allow
`agent-edge.buildkite.com` and `agent.buildkite.com` for registry calls.
In this mode mise runs offline and the worker rejects project maps with
[OCI images](projects.md#use-a-project-image).

## Leave room for the next job

The example limits one worker and all its VMs to four CPUs, 5 GiB of RAM
and no swap. Choose thresholds for your host before starting the service:

- `--min-memory-mib 4096 --reserve-cgroup-headroom` leaves 4 GiB for other
  services plus room for this worker to grow to `MemoryMax`. A cold start
  needs 9 GiB available. If the warm worker already holds 1.5 GiB, it can
  grow by another 3.5 GiB, so it needs 7.5 GiB available.
- `--min-free-gib 516` leaves a 500 GiB host reserve plus 16 GiB for
  preparation and job scratch space. It measures the filesystem under `TMPDIR`.
- `--max-store-gib 12` targets at most 12 GiB of allocated blocks in one
  worker's store, including the base, mirrors and project disks. It requires
  `--projects`. This is a retention target, not a filesystem quota.

Give each worker its own cgroup v2 with a finite `memory.max` before using
`--reserve-cgroup-headroom`. After setup, Smolkite subtracts `anon` and
`shmem` in that group's `memory.stat` from the slot budget. It caps the
deduction at `memory.current` and the limit, then rounds the remaining
budget up to whole MiB. Linux already counts reclaimable file cache in
`MemAvailable`. Without the flag, `--min-memory-mib` stays a fixed threshold.
Use `--min-memory-mib 9216` for the same cold budget without cgroup v2.

The CLI leaves each limit off by default. The worker checks capacity before
setup, before registration and every ten seconds while polling. Insufficient
space or RAM, unreadable counters or at least 10 MiB of swap traffic since
the last memory sample cause a graceful drain. The agent finishes any job it
already accepted. Smolkite stays up, parks idle project VMs and registers
again after three healthy samples. A job can still arrive between samples.
The cgroup limit remains essential.

## Recover space and interrupted work

For each image project, the worker keeps one clean disk and at most one
prepared branch. Both VMs run briefly while SmolVM creates the branch. The
worker stops the clean VM before running the installer. Nightly refreshes
reuse the clean disk. When the default branch switches images or the worker
evicts the project, it deletes the prepared branch before its source.

A job that selects a different approved image gets a temporary VM. The worker
stops the retained VMs and checks both disk thresholds after setting up the
temporary image. If it doesn't fit, the worker rejects the job and removes
the temporary image instead of evicting projects. The agent's post-bootstrap
hook requests cleanup even when the job fails. If cleanup fails, the worker
retries before it lets another job run.

Once the worker has the slot, it allows up to 13 minutes for job setup or
12 minutes for a nightly refresh, including Git, image setup and preparation.
Buildkite's own job timeout still applies. If the worker can't confirm that
it removed a failed installer, it rejects the job rather than run both VMs.

Between jobs, the worker evicts the least recently used project and its
mirror first until both disk thresholds hold or only the base remains.
If eviction removes the selected parent, Alpine jobs can use the base with
their verified checkout. Image jobs fail rather than switch distributions.
Branch builds can fall back to archive caching; PRs cannot.
Allow extra space for in-flight writes. Garage and the download cache have
separate limits.

On idle ticks the worker removes abandoned children and incomplete parents.
It rebuilds a missing project parent on demand. A missing base or unreadable
inventory drains the agent and fails the service. On restart systemd removes
only that slot's disposable `run` directory before creating a fresh store.
Never point that directory at a shared cache. A restart loses warm parents.

## Add a second slot

First measure free disk and `MemAvailable` with live workloads running.
Budget for **all** slots to start together. These probes do not reserve
capacity. For two 5 GiB slots and an 8 GiB host reserve, set both workers
to `--min-memory-mib 13312 --reserve-cgroup-headroom`. Each budgets 8 GiB
for the host, the full 5 GiB for its neighbour and its own remaining growth.
Both require 18 GiB to start cold. Include both slots' scratch space in the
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

## Run one scheduled job

Use a trusted, manual pipeline in a separate cluster. Start with this step:

```yaml
steps:
  - label: Check the guest
    agents:
      queue: default
    env:
      BUILDKITE_BOOTSTRAP_PHASES: command
    command: /usr/local/bin/buildkite-agent --version
    timeout_in_minutes: 2
```

Give the host a short-lived registration token in a private file outside the
checkout. Restrict it to the worker's egress IP and the default queue. Use the
scheduled job's UUID, not the build number:

```sh
bin/smolkite --job "$JOB_ID" --token-file /run/credentials/agent-token
```

For a public GitHub pipeline, add `--github` to that command, set
`BUILDKITE_BOOTSTRAP_PHASES: checkout,command` and use a command such as
`git rev-parse HEAD`. Git rewrites `git@github.com:owner/repo.git` to HTTPS.
No SSH keys or private repository credentials are needed. Submodules are
disabled. Without `--cache-port`, use vendored or standard-library dependencies
compatible with Alpine's Go version. Direct registry access and artifact uploads
are outside the allowlist.

The agent acquires that job and disconnects. The host needs Buildkite HTTPS
access. The caller owns the credential file and its removal. Limit CPU, memory
and runtime around the whole process tree. On a forced kill, inspect the
`smolkite-*` directory under `TMPDIR` for leftover state before removing it.
