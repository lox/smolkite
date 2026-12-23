# Smolkite

Smolkite runs each Buildkite job in a fresh Linux microVM on your own hardware. A worker can install your tools and download dependencies once, then use [SmolVM](https://github.com/smol-machines/smolvm) to give each job its own copy of that machine.

The Buildkite agent streams logs back to Buildkite and deletes the copy when the job ends, even on failure. If a test crashes while its web server is listening on port 3000, the next job still gets port 3000.

Keep your usual build command. Start with Alpine or [use an approved OCI image](docs/projects.md#use-a-project-image) if your project needs another distribution, a particular compiler or a browser.

Smolkite uses an [experimental Buildkite agent executor](https://github.com/buildkite/agent/pull/4843). **Run trusted jobs only.** A job can send any secret it can read to any host it can reach.

## Build and test locally

Use a disposable Linux amd64 host with Go 1.27.3, Bash, Git, curl, GNU tar and `sha256sum`. Run as an unprivileged user with access to `/dev/kvm`.

```sh
git clone https://github.com/lox/smolkite.git
cd smolkite
bash scripts/build
bash scripts/runtime
bin/smolkite --smoke
```

The build and runtime downloads need internet access. The smoke test runs two jobs against a local Buildkite API stand-in, without a Buildkite account.

```text
smoke: CLI exit 0, API exit 0, elapsed ...
smoke: CLI exit 42, API exit 42, elapsed ...
```

The first job leaves a file in `/tmp`. The second checks that it didn't inherit the file, then exits `42` deliberately to test failure reporting. The smoke test itself should exit `0`.

Before moving a pipeline, [try your project's preparation recipe](docs/development.md#validate-a-project) with `--validate`. It runs your command cold, prepares a VM, checks that a second job reuses it and changes one input to make sure the next job starts clean.

## Run a Buildkite pipeline

Create a self-hosted queue named `smolkite` for trusted jobs. Restrict its agent registration token to that queue and the worker's egress IPs. Save the token in a private file outside the checkout. Start the worker with the file's absolute path:

```sh
bin/smolkite --queue smolkite --github --token-file /run/credentials/agent-token
```

In Buildkite, add this step to a manual pipeline for a trusted public GitHub repository. Start a build with a full commit SHA.

```yaml
steps:
  - label: Show the checked-out commit
    agents:
      queue: smolkite
    env:
      BUILDKITE_BOOTSTRAP_PHASES: checkout,command
      BUILDKITE_COMMIT_RESOLVED: 'true'
    command: git rev-parse HEAD
```

The job log should show the SHA you selected. Replace `git rev-parse HEAD` with your build command. For example, a Go project with vendored dependencies can run `go test ./...`. With `--github` alone, the guest can reach GitHub and Alpine's package mirror, but not the Go module proxy.

The worker processes one job at a time. Send `SIGTERM` to Smolkite to finish the current job and shut down.

## Configure tools and caches

The worker above needs no Smolkite configuration in your repository. On a [worker with caching enabled](docs/workers.md#run-a-persistent-cache-worker), add `.buildkite/smolkite.yml` to select tools from your project's mise configuration and run setup before each job's command:

```yaml
mise: [go, node]
setup: |
  go version
  npm ci --ignore-scripts
```

Setup runs inside the job's VM. The build command sees the installed files, but shell exports from setup don't carry over.

Use [`.buildkite/cache.yml`](docs/caching.md#cache-buildkite-archives) to reuse compiled packages across branch builds. A clean VM restores archives before setup and saves them after a successful command. [Prepared VMs](docs/projects.md#prepare-tools-and-dependencies-once) skip the transfer. Never cache credentials.

## Documentation

- [Running workers](docs/workers.md): Run a single job, deploy a service or monitor a queue.
- [Repository configuration](docs/configuration.md): Choose tools and run setup scripts.
- [Project checkouts](docs/projects.md): Build private repositories and prepare dependencies once.
- [Caching](docs/caching.md): Share downloads and compiled packages safely.
- [Development](docs/development.md): Build, test and package Smolkite.
