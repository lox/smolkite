# Check out one commit without sharing Git credentials

Add `checkout: snapshot` to `.buildkite/smolkite.yml` on jobs that only need
the selected commit. Git sees a shallow checkout. Use the normal checkout
for jobs that compare branches, need tags or use submodules or Git LFS.

On a [persistent cache worker](../README.md#run-a-persistent-worker), add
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
Public PRs, tags, older commits without the setting and unmapped projects
use the normal guest checkout, without access to the host mirror.

The pinned executor asks to branch from `smolkite`. A host wrapper selects
the real parent and copies a self-contained pack into the new guest. The
pre-checkout hook makes it a local Git remote for the agent's normal checkout.
The GitHub credential, bare mirror and host control socket stay on the host.
Run `bash scripts/test-checkout` after `bash scripts/build` to check the
agent's fail-closed verification with only the file transport available.
