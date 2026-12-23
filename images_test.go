package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const nodeImage = "docker.io/library/node@sha256:b44e0a7ec392495ac86efbc9de372f1924e45c4921257ff8692af039930cd2bb"

func imageMap(t *testing.T, home, name, ref string) string {
	t.Helper()
	path := filepath.Join(home, "projects.json")
	data := `{"` + pipeline + `":{"repository":"example/repo","branch":"main","images":{"` + name + `":"` + ref + `"}}}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestImagePins(t *testing.T) {
	home := t.TempDir()
	for _, tc := range []struct{ alias, ref string }{
		{"web", "docker.io/library/node:24"}, {"web", nodeImage[:len(nodeImage)-1]},
		{"web", strings.Replace(nodeImage, "docker.io/library", "some-team", 1)},
		{"web", "/etc/keys"}, {"web", "-"}, {"web", "./" + nodeImage},
		{"web", "https://" + nodeImage}, {"web", "user:pass@" + nodeImage},
		{"web", "docker.io/../" + nodeImage}, {"web", "--mount-socket=" + nodeImage},
		{"", nodeImage}, {"../web", nodeImage}, {"--user", nodeImage},
	} {
		if _, err := readProjects(imageMap(t, home, tc.alias, tc.ref), home); err == nil {
			t.Errorf("accepted alias %q and reference %q", tc.alias, tc.ref)
		}
	}
}

func TestImageApprovalScope(t *testing.T) {
	repo, env := fixture(t)
	home := t.TempDir()
	path := imageMap(t, home, "web", nodeImage)
	err := run(t.Context(), home, options{github: true, queue: "trusted", token: "/token", projects: path, cachePort: 18134})
	if err == nil || !strings.Contains(err.Error(), "--public-network") {
		t.Fatalf("expected explicit network approval before starting the worker: %v", err)
	}
	projects, err := readProjects(path, filepath.Join(home, "mirrors"))
	if err != nil {
		t.Fatal(err)
	}
	m := projects[pipeline]
	m.remote = repo
	const other = "aaaaaaaa-2222-3333-4444-555555555555"
	projects[other] = &mirror{dir: filepath.Join(home, "other"), remote: repo, project: project{Repository: m.Repository, Branch: m.Branch}}
	w := worker{home: home, projects: projects, machine: func(context.Context, ...string) *exec.Cmd {
		t.Fatal("a job without approval reached the runtime")
		return nil
	}}
	git(t, repo, "switch", "-qc", "feature")
	env["BUILDKITE_BRANCH"] = "feature"
	env["BUILDKITE_COMMIT"] = commit(t, repo, ".buildkite/smolkite.yml", "checkout: snapshot\nimage: web\n")
	env["BUILDKITE_PIPELINE_ID"] = other
	if err := w.prepare(t.Context(), env); !errors.Is(err, errImage) {
		t.Fatalf("a different pipeline reused the approval: %v", err)
	}
	git(t, repo, "update-ref", "refs/pull/1/head", env["BUILDKITE_COMMIT"])
	env["BUILDKITE_PIPELINE_ID"] = pipeline
	env["BUILDKITE_PIPELINE_PROVIDER"], env["BUILDKITE_PULL_REQUEST"] = "github", "1"
	env["BUILDKITE_PULL_REQUEST_BASE_BRANCH"] = "main"
	env["BUILDKITE_PULL_REQUEST_REPO"] = "https://github.com/fork/repo.git"
	if err := w.prepare(t.Context(), env); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(home, "parent")); err != nil || string(data) != "base\n" {
		t.Fatalf("unverified PR got %q: %v", data, err)
	}
}

func TestProjectImage(t *testing.T) {
	repo, env := fixture(t)
	home := t.TempDir()
	projects, err := readProjects(imageMap(t, home, "web", nodeImage), filepath.Join(home, "mirrors"))
	if err != nil {
		t.Fatal(err)
	}
	m := projects[pipeline]
	m.remote = repo
	w := worker{home: home, projects: projects}
	var created, trained, deleted []string
	var calls []string
	fail := ""
	w.machine = func(ctx context.Context, args ...string) *exec.Cmd {
		call := strings.Join(args, " ")
		calls = append(calls, call)
		if args[0] == "ls" {
			return exec.CommandContext(ctx, "echo", `[{"name":"base","state":"running"},
				{"name":"`+m.parent.name+`","state":"stopped"},{"name":"`+m.clean.name+`","state":"running"}]`)
		}
		if args[0] == "create" {
			created = append(created, args[2])
			for _, want := range []string{"--image " + nodeImage, "--block-private", "--cpus 4", "--mem 2048", "--mount-socket " + home + "/cache.sock:/run/content-cache.sock", "--user 0", "--workdir /", " -- "} {
				if !strings.Contains(call, want) {
					t.Fatalf("missing %q in %s", want, call)
				}
			}
		}
		if args[0] == "delete" {
			deleted = append(deleted, args[2])
		}
		if strings.Contains(call, " -- /usr/local/bin/smolkite-prepare ") {
			trained = append(trained, args[len(args)-1])
			if fail == "prepare" {
				return exec.CommandContext(ctx, "false")
			}
		}
		if args[0] == fail {
			return exec.CommandContext(ctx, "false")
		}
		return exec.CommandContext(ctx, "true")
	}
	plan := filepath.Join(home, "parent")
	job := func(sha string, success bool) string {
		t.Helper()
		env["BUILDKITE_COMMIT"] = sha
		err := w.prepare(t.Context(), env)
		if success != (err == nil) {
			t.Fatalf("expected success=%t, got %v", success, err)
		}
		data, err := os.ReadFile(plan)
		if !success {
			if !os.IsNotExist(err) {
				t.Fatalf("published a plan for a rejected job: %q", data)
			}
			return ""
		}
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(data))
	}
	config := ".buildkite/smolkite.yml"
	for _, body := range []string{"image: web\n", "checkout: snapshot\nimage: other\n", "checkout: snapshot\nimage: " + nodeImage + "\n"} {
		job(commit(t, repo, config, body), false)
	}
	if len(calls) != 0 {
		t.Fatalf("unapproved image reached the runtime: %v", calls)
	}
	commit(t, repo, "lock", "one")
	main := commit(t, repo, config, "image: web\n"+recipe)
	warm := job(main, true)
	if warm == "base" || job(main, true) != warm || len(trained) != 1 || trained[0] != main || len(created) != 1 {
		t.Fatalf("failed to reuse image preparation: %v", calls)
	}
	git(t, repo, "switch", "-qc", "topic")
	env["BUILDKITE_BRANCH"] = "topic"
	changed := commit(t, repo, "lock", "two")
	cold := job(changed, true)
	if cold == "base" || cold == warm || job(changed, true) != cold || len(trained) != 1 || len(created) != 2 {
		t.Fatalf("changed input needs a clean copy of the same image: %v", calls)
	}
	if job(main, true) != warm || len(trained) != 1 {
		t.Fatal("a branch with different inputs replaced the prepared environment")
	}
	if plain := job(commit(t, repo, config, "checkout: snapshot\n"), true); plain != "base" {
		t.Fatalf("image leaked to a commit without an image: %s", plain)
	}
	if job(commit(t, repo, config, "checkout: snapshot\nimage: web\n"), true) != cold {
		t.Fatal("image without a recipe must use the clean image")
	}
	log := strings.Join(calls, "\n")
	for _, want := range []string{"guest-hooks/pre-checkout", "/usr/local/bin/buildkite-agent", "/usr/local/bin/smolkite-setup", "stop --name " + warm, "stop --name " + cold, "socat", "/health"} {
		if !strings.Contains(log, want) {
			t.Errorf("missing %s", want)
		}
	}
	if strings.Contains(log, "apk add") || strings.Contains(log, "guest-tools.tar.gz") {
		t.Fatal("installed Alpine packages or musl toolchains on an OCI image")
	}
	if err := os.Remove(plan); err != nil {
		t.Fatal(err)
	}
	m.parent.refresh = m.used.Add(time.Hour)
	if err := w.maintain(t.Context(), m.used.Add(11*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if !m.clean.stopped || job(changed, true) != cold {
		t.Fatal("idle clean image was not parked and reused")
	}
	if err := os.Remove(plan); err != nil {
		t.Fatal(err)
	}
	if err := w.maintain(t.Context(), m.used.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if len(trained) != 2 || trained[1] != main || !m.parent.stopped || !m.clean.stopped || len(deleted) != 1 || deleted[0] != warm {
		t.Fatal("nightly refresh did not replace just the prepared image from main")
	}
	w.storeBytes = 1
	job(changed, false)
	if len(deleted) != 3 {
		t.Fatalf("expected both image disks evicted, deleted %v", deleted)
	}
	w.storeBytes = 0
	fail = "start"
	job(changed, false)
	if len(deleted) != 4 {
		t.Fatalf("failed image start left a machine: %v", calls)
	}
	fail = "prepare"
	created, deleted = nil, nil
	if got := job(main, true); len(created) != 2 || len(deleted) != 1 || deleted[0] != created[0] || got != created[1] {
		t.Fatalf("failed preparation must fall back to a clean copy of the approved image, got %s (created %v, deleted %v)", got, created, deleted)
	}
}
