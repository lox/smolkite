package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

const validationPipeline = "00000000-0000-4000-8000-000000000001"

type validation struct {
	m                              *mirror
	head, matching, changed, input string
}

// Fetch just HEAD into an empty repository, without importing branch names
// that could collide with our simulated PR. The worker then fetches from
// itself, even when the caller only has a shallow local checkout.
func newValidation(ctx context.Context, home string, opt options) (*validation, error) {
	m := &mirror{dir: home, remote: ".", project: project{Repository: "smolkite/validation", Branch: "main"}}
	if opt.allowImage != "" {
		name, ref, _ := strings.Cut(opt.allowImage, "=")
		m.Images = map[string]string{name: ref}
		if err := m.checkImages(); err != nil {
			return nil, err
		}
	}
	src, err := filepath.Abs(opt.validate)
	if err != nil {
		return nil, err
	}
	if err := m.git(ctx, "init", "--bare", "-q", "validation.git").Run(); err != nil {
		return nil, fmt.Errorf("init validation repository: %w", err)
	}
	m.dir = filepath.Join(home, "validation.git")
	git := func(args ...string) (string, error) {
		out, err := m.git(ctx, args...).Output()
		if err != nil {
			return "", fmt.Errorf("validation git %s: %w", args[0], err)
		}
		return strings.TrimSpace(string(out)), nil
	}
	if _, err := git("fetch", "--depth=1", "--no-tags", "--no-recurse-submodules", "--", src, "HEAD"); err != nil {
		return nil, fmt.Errorf("read committed HEAD from %s: %w", src, err)
	}
	head, err := git("rev-parse", "--verify", "FETCH_HEAD^{commit}")
	if err != nil {
		return nil, err
	}
	config, err := m.config(ctx, head)
	if err != nil {
		return nil, err
	}
	if config.Checkout != "snapshot" || config.Prepare == nil {
		return nil, errors.New("validation needs checkout: snapshot and prepare in the committed .buildkite/smolkite.yml")
	}
	if opt.allowImage != "" && config.Image == "" {
		return nil, errors.New("--allow-image does not match the repository's image")
	}
	if _, err := m.inputs(ctx, head, config.Prepare.Inputs); err != nil {
		return nil, err
	}
	for _, ref := range []string{"refs/heads/topic", "refs/pull/1/head"} {
		if _, err := git("update-ref", ref, head); err != nil {
			return nil, err
		}
	}
	// Alter the comparison branch, never the checkout under test. The job
	// can still use a frozen lockfile and run the exact same command.
	commit := func(tree, message string) (string, error) {
		return git("-c", "user.name=Smolkite", "-c", "user.email=validation@example.org", "commit-tree", tree, "-p", head, "-m", message)
	}
	matching, err := commit(head+"^{tree}", "Keep validation inputs unchanged")
	if err != nil {
		return nil, err
	}
	input := config.Prepare.Inputs[0]
	mode, err := git("--literal-pathspecs", "ls-tree", "--format=%(objectmode)", head, "--", input)
	if err != nil {
		return nil, err
	}
	if _, err := git("read-tree", head); err != nil {
		return nil, err
	}
	blob := m.git(ctx, "hash-object", "-w", "--stdin")
	blob.Stdin = strings.NewReader(rand.Text())
	id, err := blob.Output()
	if err != nil {
		return nil, fmt.Errorf("create changed input: %w", err)
	}
	if _, err := git("update-index", "--cacheinfo", mode, strings.TrimSpace(string(id)), input); err != nil {
		return nil, err
	}
	tree, err := git("write-tree")
	if err != nil {
		return nil, err
	}
	changed, err := commit(tree, "Change one validation input")
	if err != nil {
		return nil, err
	}
	return &validation{m: m, head: head, matching: matching, changed: changed, input: input}, nil
}

func (v *validation) run(ctx context.Context, w *worker, launch func(string, ...string) error, command string) error {
	fmt.Printf("validate: commit %s, varying %q on the comparison branch\n", v.head, v.input)
	var prepared *generation
	for _, step := range []struct{ name, base string }{
		{"cold", v.changed}, {"prepare", v.head}, {"warm", v.matching}, {"invalidation", v.changed},
	} {
		if err := v.m.git(ctx, "update-ref", "refs/heads/"+v.m.Branch, step.base).Run(); err != nil {
			return fmt.Errorf("set validation baseline: %w", err)
		}
		wantPrepared := step.base != v.changed
		marker := "! -e"
		if wantPrepared {
			marker = "-f"
		}
		id := rand.Text()
		env := map[string]string{
			"BUILDKITE_JOB_ID": id, "BUILDKITE_AGENT_NAME": "smoke", "BUILDKITE_ORGANIZATION_SLUG": "demo",
			"BUILDKITE_PIPELINE_ID": validationPipeline, "BUILDKITE_PIPELINE_SLUG": "validation",
			"BUILDKITE_PIPELINE_PROVIDER": "github", "BUILDKITE_PIPELINE_DEFAULT_BRANCH": v.m.Branch,
			"BUILDKITE_REPO": "https://github.com/" + v.m.Repository + ".git", "BUILDKITE_BRANCH": "topic",
			"BUILDKITE_PULL_REQUEST_REPO": "https://github.com/" + v.m.Repository + ".git",
			"BUILDKITE_PULL_REQUEST":      "1", "BUILDKITE_PULL_REQUEST_BASE_BRANCH": v.m.Branch,
			"BUILDKITE_COMMIT": v.head, "BUILDKITE_COMMIT_RESOLVED": "true", "BUILDKITE_BOOTSTRAP_PHASES": "checkout,command",
			"BUILDKITE_COMMAND": `test "$(git rev-parse HEAD)" = "$BUILDKITE_COMMIT"
test "$(git rev-list --count HEAD)" = 1
test ! -e /tmp/smolkite-validation-child
touch /tmp/smolkite-validation-child
test ` + marker + ` /opt/smolkite/prepared || { echo 'Unexpected preparation state' >&2; exit 1; }
echo "verified-$BUILDKITE_JOB_ID"
` + command,
		}
		start := time.Now()
		if err := loopbackJob(launch, env, 0, "verified-"+id); err != nil {
			return fmt.Errorf("validate %s: %w", step.name, err)
		}
		elapsed := time.Since(start).Round(time.Millisecond)
		w.mu.Lock()
		parent := v.m.parent
		w.mu.Unlock()
		if wantPrepared {
			if parent == nil || prepared != nil && parent != prepared {
				return errors.New("validation did not reuse the prepared parent")
			}
			prepared = parent
		}
		machines, err := w.machines(ctx)
		if err != nil {
			return err
		}
		for _, vm := range machines {
			if strings.HasPrefix(vm.Name, "bk-") {
				return fmt.Errorf("validation job left a child running: %s", vm.Name)
			}
		}
		fmt.Printf("validate: %s passed in %s\n", step.name, elapsed)
	}
	return nil
}
