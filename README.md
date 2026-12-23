# Smolkite

Smolkite runs each Buildkite job in a fresh Linux microVM on your own hardware.
The trick is to boot Linux once and give each job its own copy of the running machine.

Say your tests start a web server on port 3000 and crash before shutting it
down. The next job can use port 3000 straight away. With [caching enabled](#configure-a-repository),
it can also reuse the Go packages the last successful build compiled.

A persistent worker keeps a [SmolVM](https://github.com/smol-machines/smolvm)
ready with build tools installed. When the Buildkite agent picks up a job,
it runs your command in a private copy of that VM and streams the logs back
to Buildkite. It deletes the copy when the job finishes, even on failure.

Smolkite uses an [experimental Buildkite agent executor](https://github.com/buildkite/agent/pull/4843)
and requires a Linux amd64 host with KVM. **Run trusted jobs only.** A fresh
VM keeps jobs from inheriting each other's working directories, but code in
a job can still read its secrets and send them to any host it can reach.

[Try it locally](#try-it-without-a-buildkite-account) or
[connect a worker to a Buildkite queue](#run-a-persistent-worker).

## Try it without a Buildkite account

Use a Linux amd64 machine with access to `/dev/kvm`, Bash, Git, curl, GNU tar,
sha256sum and Go 1.27.3. Run as an unprivileged user on a disposable worker.

The guest runs offline by default. You can also try a public GitHub checkout
with `--github` or [test the Go and npm caches](#reuse-go-and-npm-caches-for-single-jobs).

```sh
bash scripts/build
bash scripts/runtime
bin/smolkite --smoke
```

The build pins the agent and content-cache commits. The runtime script checks the SHA-256 of the
SmolVM 1.42.0 release before extracting it into `bin/runtime`. Both steps need
internet access. The default smoke test only needs loopback.

Two agent processes run in sequence against a local stand-in for the Buildkite
API. Each acquires one job from that API. Both must see the environment files,
start without a previous job's marker and report the expected output. The second
job deliberately exits 42. Smolkite succeeds only if the CLI and API agree on
both results, only the parent remains after each job, and cleanup succeeds.
Elapsed times include agent startup and shutdown, not parent preparation.

Run `bin/smolkite --smoke --github` to exercise checkout and a Go build.
Smolkite asks SmolVM to block private addresses and allow only `github.com`
and `dl-cdn.alpinelinux.org`. It installs Alpine's Git and Go in the parent
before branching. Both jobs check out a pinned revision of `golang/example`,
verify HEAD, test and build `hello`, check its output and require DNS to
resolve `github.com` but not `example.com`.

## Reuse Go and npm caches for single jobs

Run `bash scripts/smoke-cache` after building the binaries and installing the
runtime. It starts a disposable [content-cache](https://github.com/buildkite/content-cache)
on host loopback port 18133, runs two GitHub jobs with the Go race detector,
and checks the server's metrics for build, module ZIP and npm tarball hits.

For real jobs, run the packaged server separately on a dedicated worker.
Choose **a different port and storage directory for each project and trust
level**. Only the operator should choose the port for a job. For example:

```sh
bin/content-cache serve --listen 127.0.0.1:18131 --public-base-url http://127.0.0.1:8080 \
  --storage /var/cache/smolkite/quince-main
```

Keep `--public-base-url` pointed at the guest relay on port 8080. Otherwise npm
receives tarball URLs with the host port, which it cannot reach inside the VM.

In another terminal, use the scheduled job credentials described below:

```sh
bin/smolkite --github --cache-port 18131 --job "$JOB_ID" --token-file /run/credentials/agent-token
```

The guest gets `GOPROXY`, `GOCACHEPROG` and `NPM_CONFIG_REGISTRY` pointing
at a guest-local relay. Smolkite forwards only health, Go module and checksum,
npm and Go build-cache requests through a private Unix socket. No host cache
directory is mounted. The server keeps its data after the VM exits. A failed
relay health check stops setup before the agent acquires a job.

The build cache accepts writes. Every job on the same port can read and replace
compiled objects. Never use a trusted main cache for pull requests. The server
also trusts local host processes. Use a dedicated server without upstream
credentials and only public dependencies. Keep `go.sum` and npm lockfiles in Git.

Single-job cache mode uses 2 vCPUs and 2 GiB RAM instead of 1 vCPU and 512 MiB. Each
single-job invocation installs Alpine's Go, Node, npm, C build tools, Bash, coreutils and
socat. This does not install project-specific toolchains or restore Buildkite
cache archives. Use `go test -count=1 -race ./...` to rerun tests while reusing
compiled packages.

## Run a persistent worker

Use a registration token scoped to one self-hosted queue and the worker's
egress addresses. Only route trusted jobs to that queue.

```sh
bin/smolkite --queue ovh --github --token-file /run/credentials/agent-token
```

One agent polls the queue and runs one job at a time. It keeps the parent
warm and branches a fresh guest for each job. Send SIGTERM to Smolkite
alone to drain the active job before cleanup. Allow the supervisor enough
time for the longest job plus cleanup. See `scripts/smolkite.service` for a
systemd example. Before enabling it, configure the install path, queue,
[project map](docs/projects.md) and [host limits](docs/workers.md).
You can [monitor the queue in Gatus](docs/workers.md#monitor-a-queue)
even when the worker is offline.

Use `BUILDKITE_BOOTSTRAP_PHASES: checkout,command` for public GitHub jobs
with resolved commits. Persistent cache workers also allow the guest to reach
`agent-edge.buildkite.com` and `agent.buildkite.com` for registry calls.
Use `command` alone for jobs without checkout.

The systemd example opts into `--public-network` for trusted builds. This
replaces the hostname list with SmolVM's `--block-private`: guests can
reach public endpoints, but not private networks, metadata or host addresses.
Use only reviewed code and trusted build initiators. Anything the guest can
read can leave via the internet. Without the flag, mise runs offline.

For the systemd example, keep `scripts/` alongside `bin/` in the release,
run `bash scripts/guest-tools`, configure Garage below and install the worker,
downloads and Garage units. The worker starts a shared public Go and
npm download cache on host loopback port 18134. Keep it separate from
single-job servers that permit unscoped writes.

### Configure a repository

On a persistent cache worker, both repository files are optional. A normal
Buildkite command works without either. For private GitHub repositories or
jobs that only need one commit, [enable local checkout](docs/projects.md).
You can also [prepare tools and dependencies once](docs/projects.md#prepare-tools-and-dependencies-once)
on the default branch so fresh VMs start with warm caches and skip the
archive transfer. To put tools on the command's PATH and run setup in the
guest, add `.buildkite/smolkite.yml`:

```yaml
mise: [go, node]
setup: |
  go version
  npm ci --ignore-scripts
```

`mise` takes tool names from the project's mise config or explicit versions
like `go@1.26.8`. The parent preinstalls Go 1.26.8, Node 22.20.0 (musl)
and mise 2026.12.3. Other versions need public network access and Alpine
support. `setup` runs once per job with `/bin/sh -ec` before the command.
Files persist for the command; shell exports do not. Unknown keys and setup
errors fail the job. Neither field configures the host.

To check the hooks in a disposable guest, copy `scripts/test-guest` into it
and run `sh test-guest "$BUILDKITE_HOOKS_PATH"`. It uses the real agent
bootstrap with local fixtures and no registry credentials.

For archives, use Buildkite's `.buildkite/cache.yml` or `.buildkite/cache.yaml`.
For example, with `GOCACHE=/tmp/objects` and a checked-in `mise.toml`:

```yaml
caches:
  - name: go
    cache_key:
      - go-linux-amd64-v1
      - { checksum: mise.toml, fallback_limit: true }
      - { env: BUILDKITE_COMMIT }
    target_paths: [/tmp/objects]
  - name: mise
    cache_key: [mise-linux-amd64-v1, { checksum: mise.toml }]
    target_paths: [/tmp/mise-cache]
```

On the generic VM, guest hooks restore before tool installation and save
after a successful command. Do not also invoke `garage-cache` in the pipeline. Cache only
job-private paths, never credentials. The optional mise download cache saves
bandwidth, but mise can still contact upstream to revalidate a download.
`/opt/mise` contains the preinstalled tools and must not be replaced.

### Store Buildkite archives in Garage

The OVH worker uses four vCPUs, 2 GiB guest RAM and an 8 GiB overlay. The
example worker and its guests share a 5 GiB systemd limit. Garage runs separately.
Install Garage v2.6.0 at `/opt/smolkite/garage`. Use a root-only
`/etc/smolkite/garage.toml` with a fresh RPC secret, single-node replication,
SQLite and `meta` and `data` under `/var/lib/smolkite-garage`. Bind S3 to
`127.0.0.1:19392` in region `garage` and RPC to `127.0.0.1:19393`.
Start Garage, assign and apply the node layout, then create `smolkite-cache`.
Limit it to 8 GiB and 10,000 objects, expire objects after three days and
abort incomplete uploads after one day. Give a dedicated key read/write
access only to this bucket. Put its `AccessKeyID` and `SecretAccessKey` in
`/etc/smolkite/garage.json` as a root-only JSON object.

Use an agent-managed registry named `ovh-garage` with pipeline and branch
scopes. Match its fallback to the pipeline's default branch. The host signs
requests under the pipeline UUID and a hash of the branch from the agent's
job JSON. Reads may fall back to that pipeline's default branch; writes stay
on the current branch. PRs and tags get no archive or compiled-object grant.
Only [local checkouts](docs/projects.md) check commit ancestry on the host.
Other workers trust Buildkite's branch label for cache access. Restrict
manual builds to trusted operators. Each executor needs its own Smolkite
process, private socket and HOME. Never share a socket across workers.

When upgrading the original Quince worker, provision the shared bucket and
its key first. Add the Go cache entry above to Quince and use the updated
`.buildkite/quince-ovh.yml` inline step. Expect a cold first build. Leave
the old bucket and key intact for rollback. The quota now covers all projects.

To use content-cache for compiled packages **instead** of Garage, omit
the Go archive entry and set the following before invoking Go:

```sh
export GOCACHEPROG="/usr/local/bin/content-cache cacheprog --server http://127.0.0.1:8080/jobs/$BUILDKITE_JOB_ID"
```

Escape `$` as `$$` when uploading the command via `pipeline upload`. Keep
`-count=1` to rerun tests even when the compiler finds a cached package.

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

## Buildkite CI

On hosted Linux amd64, run `buildkite-agent pipeline upload .buildkite/pipeline.yml`.
It checks formatting, runs `go vet ./...` and `go test -race ./...`, validates
the KVM pipeline and packages the worker, monitor, agent and content-cache
as `bin/smolkite-linux-amd64.tar.gz`.
Extract the archive into `bin/` instead of running `scripts/build` if using CI artifacts.

Run `buildkite-agent pipeline upload .buildkite/kvm.yml` separately from a
reviewed revision on a dedicated worker tagged `kvm=true` with KVM access.
Keep that pipeline manual and outside the hosted cluster. Never give a public
pull request access to the KVM worker or a registration token.
