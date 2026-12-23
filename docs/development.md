# Development

Follow [Build and test locally](../README.md#build-and-test-locally) on a
disposable Linux amd64 host with KVM. Run all host commands from the repository root.

The build pins the agent and content-cache commits. The runtime script checks the SHA-256 of the
SmolVM 1.42.0 release before extracting it into `bin/runtime`. Both steps need
internet access. The default smoke test only needs loopback.

## Test isolation and checkout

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

Run `bash scripts/test-checkout` after building to test snapshot checkout
verification with local Git fixtures, without booting a VM.

## Validate a project

Commit `checkout: snapshot` and a [prepare recipe](projects.md#prepare-tools-and-dependencies-once)
in the project's `.buildkite/smolkite.yml`. Use a trusted local checkout and
a test command that's safe to run four times. Smolkite runs the real agent
against a local API, without a Buildkite token, live queue or shared caches.
It runs the command you pass, without pipeline plugins or step environment.

For Alpine, bundle the tools first. By default the guest can reach GitHub
and the Alpine package mirror. Add `--public-network` if it needs other sites.

```sh
bash scripts/guest-tools
bin/smolkite --validate ../widgets --command '.buildkite/check'
```

For a [project image](projects.md#use-a-project-image), set `CI_IMAGE` to
the full digest-pinned registry reference. Approve the recipe's alias for
this run only. This skips the Alpine bundle and requires public networking.

```sh
bin/smolkite --validate ../web --public-network --allow-image "ci=$CI_IMAGE" \
  --command 'bun install --frozen-lockfile && bun run check'
```

Every job checks out the same committed `HEAD` as a simulated pull request.
Smolkite changes only the comparison branch in a temporary Git repository:

| Phase | What a pass means |
| --- | --- |
| `cold` | The command works with no prepared files. |
| `prepare` | The recipe builds a parent and the job uses a fresh copy. |
| `warm` | Another commit with identical inputs reuses that parent. |
| `invalidation` | Changing the first declared input forces a clean job without editing your lockfile. |

Look for four `validate: … passed` lines and exit status 0. The times include
agent startup, checkout, the command and cleanup of each child. They exclude
initial Alpine setup and live Buildkite scheduling. Smolkite stops on the
first failure. An unexpected checkout, missing preparation, leftover child
or failed cleanup also makes validation fail.

## Test caches and guest hooks

Run `bash scripts/smoke-cache` after building the binaries and installing the
runtime. It starts a disposable [content-cache](https://github.com/buildkite/content-cache)
on host loopback port 18133, runs two GitHub jobs with the Go race detector,
and checks the server's metrics for build, module ZIP and npm tarball hits.

To check the hooks in a disposable guest, copy `scripts/test-guest` into it
and run `sh test-guest "$BUILDKITE_HOOKS_PATH"`. It uses the real agent
bootstrap with local fixtures and no registry credentials.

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
