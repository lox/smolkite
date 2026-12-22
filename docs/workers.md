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
