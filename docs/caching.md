# Caching

On a [persistent cache worker](workers.md#run-a-persistent-cache-worker),
jobs share public Go and npm downloads. Use [Buildkite archives](#cache-buildkite-archives)
to reuse build outputs across jobs. Single jobs use a separate writable cache.

## Reuse Go and npm caches for single jobs

For real jobs, run the packaged server separately on a dedicated worker.
Choose **a different port and storage directory for each project and trust
level**. Only the operator should choose the port for a job. For example:

```sh
bin/content-cache serve --listen 127.0.0.1:18131 --public-base-url http://127.0.0.1:8080 \
  --storage /var/cache/smolkite/example-main
```

Keep `--public-base-url` pointed at the guest relay on port 8080. Otherwise npm
receives tarball URLs with the host port, which it cannot reach inside the VM.

In another terminal, use the [scheduled job credentials](workers.md#run-one-scheduled-job):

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

## Cache Buildkite archives

On a persistent cache worker, use `.buildkite/cache.yml` or `.buildkite/cache.yaml`.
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

On clean branch builds, guest hooks restore before tool installation and save
after a successful command. Do not also invoke `garage-cache` in the pipeline. Cache only
job-private paths, never credentials. The optional mise download cache saves
bandwidth, but mise can still contact upstream to revalidate a download.
On Alpine, `/opt/mise` contains the preinstalled tools and must not be replaced.

[Prepared VMs](projects.md#prepare-tools-and-dependencies-once) skip archive
restore and save. Keep the archive configuration for branch jobs that fall
back to a clean VM. Include the toolchain or image version in the cache key
if changing images would make the cached files incompatible.

## Store Buildkite archives in Garage

The example deployment uses four vCPUs and 2 GiB RAM per guest. Alpine uses
an 8 GiB overlay; image guests use 8 GiB of storage for layers and writes.
The worker and its guests share a 5 GiB systemd limit. Garage runs separately.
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
Only [local checkouts](projects.md) check commit ancestry on the host.
Other workers trust Buildkite's branch label for cache access. Restrict
manual builds to trusted operators. Each executor needs its own Smolkite
process, private socket and HOME. Never share a socket across workers.

## Cache compiled Go packages directly

To use content-cache for compiled packages **instead** of Garage, omit
the Go archive entry and set the following before invoking Go:

```sh
export GOCACHEPROG="/usr/local/bin/content-cache cacheprog --server http://127.0.0.1:8080/jobs/$BUILDKITE_JOB_ID"
```

Escape `$` as `$$` when uploading the command via `pipeline upload`. Keep
`-count=1` to rerun tests even when the compiler finds a cached package.
