# Smolkite

Run a Buildkite job in a disposable Linux amd64 microVM. Smolkite boots a
1 vCPU, 512 MiB [SmolVM](https://github.com/smol-machines/smolvm) parent and
copies the same agent binary used by the host into it. The
[experimental Buildkite executor](https://github.com/buildkite/agent/pull/4843)
branches the parent for each job and streams output back to the host agent.

By default, guests run command-only jobs offline. Pass `--github` for public
GitHub checkout over HTTPS. Neither mode mounts host directories. Use only
trusted jobs: an allowed host can receive data from the job.

## Try it without a Buildkite account

Use a Linux amd64 machine with access to `/dev/kvm`, Bash, Git, curl, GNU tar,
sha256sum and Go 1.27.3. Run as an unprivileged user on a disposable worker.

```sh
bash scripts/build
bash scripts/runtime
bin/smolkite --smoke
```

The build pins the agent commit. The runtime script checks the SHA-256 of the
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
disabled. Use vendored or standard-library dependencies compatible with
Alpine's Go version. Module proxies, toolchain downloads and artifact uploads
are outside the allowlist.

The agent acquires that job and disconnects. The host needs Buildkite HTTPS
access. The caller owns the credential file and its removal. Limit CPU, memory
and runtime around the whole process tree. On a forced kill, inspect the
`smolkite-*` directory under `TMPDIR` for leftover state before removing it.

## Buildkite CI

On hosted Linux amd64, run `buildkite-agent pipeline upload .buildkite/pipeline.yml`.
It checks formatting, runs `go vet ./...` and `go test -race ./...`, validates
the KVM pipeline and packages both binaries as `bin/smolkite-linux-amd64.tar.gz`.
Extract the archive into `bin/` instead of running `scripts/build` if using CI artifacts.

Run `buildkite-agent pipeline upload .buildkite/kvm.yml` separately from a
reviewed revision on a dedicated worker tagged `kvm=true` with KVM access.
Keep that pipeline manual and outside the hosted cluster. Never give a public
pull request access to the KVM worker or a registration token.
