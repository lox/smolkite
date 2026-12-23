package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidationOptions(t *testing.T) {
	opt := options{validate: ".", command: ".buildkite/check"}
	if !opt.valid(false) || opt.valid(true) {
		t.Fatal("validation must be a separate mode from smoke")
	}
	for _, change := range []func(*options){
		func(o *options) { o.validate = "" },
		func(o *options) { o.command = " " },
		func(o *options) { o.token = "/token" },
		func(o *options) { o.queue, o.token = "live", "/token" },
		func(o *options) { o.job, o.token = "job", "/token" },
		func(o *options) { o.cachePort, o.github = 1234, true },
		func(o *options) { o.projects = "/projects" },
		func(o *options) { o.minMemoryMiB = 1 },
	} {
		bad := opt
		change(&bad)
		if bad.valid(false) {
			t.Errorf("accepted mixed validation options: %+v", bad)
		}
	}
	if (options{queue: "live", token: "/token", allowImage: "web=" + nodeImage}).valid(false) {
		t.Fatal("live jobs must only use the operator's project map")
	}
}

func TestValidationSource(t *testing.T) {
	repo, _ := fixture(t)
	opt := options{validate: repo, command: "run tests"}
	if _, err := newValidation(t.Context(), t.TempDir(), opt); err == nil {
		t.Fatal("accepted a project without a prepare recipe")
	}
	// A local branch can conflict with the synthetic PR's refs/heads/topic.
	git(t, repo, "switch", "-qc", "topic/onboard")
	const input = "lock file"
	commit(t, repo, input, "original")
	git(t, repo, "update-index", "--chmod=+x", input)
	head := commit(t, repo, ".buildkite/smolkite.yml", "image: web\n"+strings.Replace(recipe, "lock", input, 1))
	for _, approval := range []string{"", "other=" + nodeImage, "web=docker.io/library/node:latest"} {
		opt.allowImage = approval
		if _, err := newValidation(t.Context(), t.TempDir(), opt); err == nil {
			t.Fatalf("accepted image with approval %q", approval)
		}
	}
	opt.allowImage = "web=" + nodeImage
	opt.public = true
	// Local validation reads committed files only. Do not touch the index,
	// refs or working copy to manufacture a different dependency graph.
	if err := os.WriteFile(filepath.Join(repo, input), []byte("uncommitted"), 0600); err != nil {
		t.Fatal(err)
	}
	refs := git(t, repo, "show-ref")
	v, err := newValidation(t.Context(), t.TempDir(), opt)
	if err != nil {
		t.Fatal(err)
	}
	if v.head != head || git(t, v.m.dir, "show", v.head+":"+input) != "original" {
		t.Fatal("used the working tree instead of the selected commit")
	}
	if v.matching == head || git(t, v.m.dir, "diff", "--name-only", head, v.matching) != "" {
		t.Fatal("warm validation needs a different commit with identical inputs")
	}
	if got := git(t, v.m.dir, "diff", "--name-only", v.head, v.changed); got != input {
		t.Fatalf("changed %q instead of %q", got, input)
	}
	if got := git(t, v.m.dir, "diff", "--summary", v.head, v.changed); got != "" {
		t.Fatalf("invalidation must preserve file mode: %s", got)
	}
	if git(t, v.m.dir, "show", v.changed+":"+input) == "original" {
		t.Fatal("invalidation must change the input contents")
	}
	if git(t, repo, "show-ref") != refs || git(t, repo, "diff", "--cached") != "" || !strings.Contains(git(t, repo, "diff"), "+uncommitted") {
		t.Fatal("modified the source clone")
	}
}
