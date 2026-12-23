# Check out one commit without sharing Git credentials

Add `checkout: snapshot` to `.buildkite/smolkite.yml` on jobs that only need
the selected commit. Git sees a shallow checkout. Use the normal checkout
for jobs that compare branches, need tags or use submodules or Git LFS.

On a [persistent cache worker](workers.md#run-a-persistent-cache-worker), add
`--projects /etc/smolkite/projects.json`. The file maps Buildkite pipeline
UUIDs to GitHub repositories. Only the operator can change it. For example:

```json
{
  "11111111-2222-3333-4444-555555555555": {
    "repository": "example/widgets",
    "branch": "main",
    "token_file": "/run/credentials/smolkite.service/widgets"
  }
}
```

Use a GitHub token with read-only contents access to that repository.
Give the worker the token file via systemd `LoadCredential`. Omit `token_file`
for public repositories. Install Git and curl on the host. Use a trusted
queue: a user who can run a job on a mapped pipeline can read its source.

The host fetches the default branch and the job branch into a bare mirror.
It rejects mismatched repositories, missing branches, abbreviated commits
and commits outside the fetched branch. Use `checkout,command` bootstrap
phases with a resolved SHA. A failed fetch never authorizes an old ref.
Private projects require the snapshot setting and reject PRs and tags.
Public tags, older public commits without the setting and unmapped projects
use the normal guest checkout, without access to the host mirror.

The pinned executor asks to branch from `smolkite`. A host wrapper selects
the real parent and copies a self-contained pack into the new guest. The
pre-checkout hook makes it a local Git remote for the agent's normal checkout.
The GitHub credential, bare mirror and host control socket stay on the host.
Run `bash scripts/test-checkout` after `bash scripts/build` to exercise both
branch and PR checkouts with only the file transport available.

## Reuse a prepared VM for trusted pull requests

Keep fork builds disabled on the trusted queue. For a public project without
`token_file`, Smolkite can also serve a GitHub PR targeting the configured
default branch. Both the pipeline and the PR source must name the mapped
repository. The agent skips branch verification for PRs, so the host fetches
the source branch and `refs/pull/<number>/head` together with the default
branch. Both heads must match the job's full commit ID. A PR ref alone
isn't enough: GitHub publishes one for forks too.

If either head moved, verification fails or the build requests a test merge
or custom refspec, the PR keeps its ordinary guest checkout on the generic
VM. It gets no pack or prepared files. A verified PR gets its own checkout
and can use a copy of the default branch VM when the inputs below match.
PRs never read or write Buildkite cache archives, even on the generic VM.

## Prepare tools and dependencies once

When many jobs spend time restoring the same files, prepare a VM from the
trusted default branch. A job gets a fresh copy of that VM and a checkout
of its own commit. Jobs never update the parent. For example:

```yaml
checkout: snapshot
mise: [go, node]
prepare:
  inputs: [mise.toml, go.mod, go.sum, package.json, package-lock.json]
  commands:
    - go mod download
    - GOCACHE=/tmp/objects go build -trimpath -race ./...
    - npm ci --ignore-scripts --no-audit --no-fund
```

Set `GOCACHE=/tmp/objects` and `GOFLAGS=-trimpath -count=1` on the job too.
The first flag makes compiled packages reusable across checkout paths. The
second makes Go run the tests every time. `npm ci` warms the download cache;
run it again in the job to install `node_modules` in that checkout.

The host compares the recipe and up to 64 named input files against the
default branch. Use repository-relative paths to regular files. Include
every file that selects tools or dependencies. If the inputs match, the
first job pays for preparation. Smolkite installs the selected tools and
runs each command in a separate `/bin/sh -ec` in a temporary checkout of
the default branch tip. It provides no job environment or Git credentials.
Only files outside the checkout survive. Never put secrets in this VM:
all eligible branches of the same pipeline can read its contents.

Source changes reuse the parent. A changed recipe or input on the default
branch replaces it on the next matching job. At 03:00 UTC the worker starts
refreshing existing parents from scratch, one per idle minute. It keeps at
most one project running and stops it after ten idle minutes. SmolVM 1.42
cannot pause a VM with a published socket, so the worker keeps the disk,
restarts the VM and checks the cache relay before using it again. A worker
restart starts cold.

Prepared jobs skip both archive restore and save. A different input on a
topic branch, a missing input, or a failed preparation uses the generic VM
and the usual `.buildkite/cache.yml` hooks for branch builds. `setup` still
runs in every job. Preparation has a five-minute deadline. A failed Git
verification rejects a mapped branch build. Malformed guest configuration
still fails setup.

## Run Smolkite's own tests in a VM

Map the Smolkite pipeline on a public-network `ovh` worker with curl in
the guest. Set `SMOLKITE_CI=1` on a default-branch build. The [recipe](../.buildkite/smolkite.yml)
warms the Go compiler cache. The [job](../.buildkite/pipeline.yml) checks
for a single-commit checkout, runs vet and the race suite, then tests the
guest's agent with local branch and PR checkouts. Pull requests, merge queues and
tags stay on Hosted. Hosted always builds the binaries, so you can still
ship a fix if the worker is offline.
