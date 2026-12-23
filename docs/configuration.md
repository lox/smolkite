# Repository configuration

For a [public GitHub checkout](../README.md#run-a-buildkite-pipeline), set
`BUILDKITE_BOOTSTRAP_PHASES` to `checkout,command` with a resolved commit.
Use `command` alone for jobs without checkout.

[Persistent cache workers](workers.md#run-a-persistent-cache-worker) install
the guest hooks that read `.buildkite/smolkite.yml` and
[`.buildkite/cache.yml`](caching.md#cache-buildkite-archives). Both files are
optional for a normal public checkout. [Local validation](development.md#validate-a-project)
uses the same hooks without reading or writing shared caches.

## Select tools and run setup

Add `.buildkite/smolkite.yml` to put tools on the command's `PATH` and
run setup in the guest:

```yaml
mise: [go, node]
setup: |
  go version
  npm ci --ignore-scripts
```

`mise` takes tool names from the project's mise config or explicit versions
like `go@1.26.8`. The Alpine parent preinstalls Go 1.26.8, Node 22.20.0 (musl)
and mise 2026.12.3. Other versions need public network access and Alpine
support. `setup` runs once per job with `/bin/sh -ec` before the command.
Files persist for the command; shell exports do not. Unknown keys and setup
errors fail the job. Neither field configures the host.

## Check out a snapshot

For private GitHub repositories or jobs that only need one commit,
[configure the host project map](projects.md) and set `checkout: snapshot`.
To use an [approved OCI image](projects.md#use-a-project-image), set `image`
to its name in the map. Omit `image` for Alpine.
Add a [prepare recipe](projects.md#prepare-tools-and-dependencies-once)
to reuse tools and dependencies from the default branch. `setup` still runs
for every job, even when the prepared VM is reused.
