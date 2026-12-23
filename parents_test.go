package main

import (
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const recipe = `checkout: snapshot
prepare:
  inputs: [lock]
  commands: ["echo prepare"]
`

func TestProjectParents(t *testing.T) {
	repo, env := fixture(t)
	commit(t, repo, "lock", "version 1")
	main := commit(t, repo, ".buildkite/smolkite.yml", recipe)
	git(t, repo, "switch", "-qc", "topic")
	feature := commit(t, repo, "source", "on a branch")
	home := t.TempDir()
	m := &mirror{dir: filepath.Join(home, "git"), remote: repo, project: project{Repository: "example/repo", Branch: "main"}}
	w := worker{home: home, projects: map[string]*mirror{pipeline: m}}
	var preparations []string
	var stopped, started, relays, health, deleted int
	fail := ""
	w.machine = func(ctx context.Context, args ...string) *exec.Cmd {
		switch args[0] {
		case "ls":
			return exec.CommandContext(ctx, "echo", `[{"name":"base","state":"running"},{"name":"`+m.parent.name+`","state":"running"}]`)
		case "branch":
			if args[2] != "base" || args[len(args)-1] != "--branchable" {
				t.Fatal("preparation did not start from a clean base")
			}
		case "exec":
			switch {
			case args[4] == "/usr/local/bin/smolkite-prepare":
				preparations = append(preparations, args[len(args)-1])
			case args[3] == "--detach" && args[5] == "socat":
				relays++
			case strings.Contains(args[len(args)-1], "/health"):
				health++
			}
		case "stop":
			stopped++
		case "start":
			if args[len(args)-1] != "--branchable" {
				t.Fatal("restarted parent is not branchable")
			}
			started++
		case "delete":
			deleted++
		}
		if args[0] == fail {
			return exec.CommandContext(ctx, "false")
		}
		return exec.CommandContext(ctx, "true")
	}
	plan := filepath.Join(home, "parent")
	selectParent := func(branch, sha string) string {
		t.Helper()
		env["BUILDKITE_BRANCH"], env["BUILDKITE_COMMIT"] = branch, sha
		if err := w.prepare(t.Context(), env); err != nil {
			t.Fatal(err)
		}
		out, err := os.ReadFile(plan)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	first := selectParent("topic", feature)
	if first == "base" || len(preparations) != 1 || preparations[0] != main {
		t.Fatalf("branch prepared from the wrong revision: %s %v", first, preparations)
	}
	if stopped != 1 || started != 1 || health != 1 || relays != 1 {
		t.Fatal("preparation memory and processes reached the first job")
	}
	if selectParent("main", main) != first || len(preparations) != 1 {
		t.Fatal("identical inputs missed the warm parent")
	}
	later := time.Now().Add(time.Hour)
	m.parent.refresh = later.Add(time.Hour)
	if err := w.maintain(t.Context(), later); err != nil {
		t.Fatal(err)
	}
	if stopped != 1 {
		t.Fatal("stopped during an active job")
	}
	if err := os.Remove(plan); err != nil {
		t.Fatal(err)
	}
	if err := w.maintain(t.Context(), later); err != nil {
		t.Fatal(err)
	}
	if stopped != 2 || selectParent("main", main) != first || started != 2 || relays != 2 || health != 2 {
		t.Fatal("idle parent was not stopped and reused with a working relay")
	}
	changed := commit(t, repo, "lock", "feature dependency")
	if selectParent("topic", changed) != "base" || len(preparations) != 1 {
		t.Fatal("branch dependency change polluted the main environment")
	}
	commit(t, repo, "lock", "version 1")
	changed = commit(t, repo, ".buildkite/smolkite.yml", strings.Replace(recipe, "echo prepare", "exit 1", 1))
	if selectParent("topic", changed) != "base" || len(preparations) != 1 {
		t.Fatal("branch recipe ran in a parent")
	}
	git(t, repo, "switch", "-q", "main")
	second := commit(t, repo, "lock", "version 2")
	if got := selectParent("main", second); got == "base" || got == first || deleted != 1 || preparations[1] != second {
		t.Fatalf("main did not replace its generation: %s %v", got, preparations)
	}
	if err := os.Remove(plan); err != nil {
		t.Fatal(err)
	}
	if err := w.maintain(t.Context(), later.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if len(preparations) != 3 || preparations[2] != second || deleted != 2 || !m.parent.stopped || started != 3 {
		t.Fatalf("nightly refresh missing: %v", preparations)
	}
	fail = "exec"
	third := commit(t, repo, "lock", "version 3")
	if selectParent("main", third) != "base" || deleted != 4 {
		t.Fatal("failed preparation should clean up and use the generic parent")
	}
	if _, err := os.Stat(filepath.Join(home, "checkout.pack")); err != nil {
		t.Fatal("lost the job's pack on fallback")
	}
	fail = ""
	w.storeBytes = 1
	if selectParent("main", third) != "base" || m.parent != nil || deleted != 5 {
		t.Fatal("assigned an evicted parent to a job")
	}
	if _, err := os.Stat(filepath.Join(home, "checkout.pack")); err != nil {
		t.Fatal("eviction removed the verified checkout")
	}
}

func TestPullRequestParents(t *testing.T) {
	repo, env := fixture(t)
	commit(t, repo, "lock", "version 1")
	main := commit(t, repo, ".buildkite/smolkite.yml", recipe)
	git(t, repo, "switch", "-qc", "dev/topic")
	head := commit(t, repo, "source", "pull request")
	const ref = "refs/pull/42/head"
	git(t, repo, "update-ref", ref, head)
	git(t, repo, "update-ref", "refs/pull/0/head", head)
	env["BUILDKITE_BRANCH"], env["BUILDKITE_COMMIT"] = "dev/topic", head
	env["BUILDKITE_PIPELINE_PROVIDER"] = "github"
	env["BUILDKITE_PULL_REQUEST"] = "42"
	env["BUILDKITE_PULL_REQUEST_BASE_BRANCH"] = "main"
	env["BUILDKITE_PULL_REQUEST_REPO"] = "https://github.com/example/repo.git"

	home := t.TempDir()
	m := &mirror{dir: filepath.Join(home, "git"), remote: repo, project: project{Repository: "example/repo", Branch: "main"}}
	w := worker{home: home, projects: map[string]*mirror{pipeline: m}}
	var prepared []string
	w.machine = func(ctx context.Context, args ...string) *exec.Cmd {
		if args[0] == "exec" && args[4] == "/usr/local/bin/smolkite-prepare" {
			prepared = append(prepared, args[5])
		}
		return exec.CommandContext(ctx, "true")
	}
	check := func(t *testing.T, job map[string]string, snapshot, warm bool) {
		t.Helper()
		if err := w.prepare(t.Context(), job); err != nil {
			t.Fatal(err)
		}
		want := "base"
		if warm {
			if m.parent == nil {
				t.Fatal("missing prepared parent")
			}
			want = m.parent.name
		}
		plan, err := os.ReadFile(filepath.Join(home, "parent"))
		if err != nil || string(plan) != want+"\n" {
			t.Fatalf("parent %q, want %q: %v", plan, want, err)
		}
		_, err = os.Stat(filepath.Join(home, "checkout.pack"))
		if (snapshot && err != nil) || (!snapshot && !os.IsNotExist(err)) {
			t.Fatalf("want snapshot=%t: %v", snapshot, err)
		}
	}
	check(t, env, true, true)
	for key, value := range map[string]string{
		"BUILDKITE_PULL_REQUEST_REPO":                "https://github.com/fork/repo.git",
		"BUILDKITE_REPO":                             "git@github.com:other/repo.git",
		"BUILDKITE_PIPELINE_PROVIDER":                "other",
		"BUILDKITE_PULL_REQUEST_BASE_BRANCH":         "release",
		"BUILDKITE_PULL_REQUEST":                     "0",
		"BUILDKITE_PULL_REQUEST_USING_MERGE_REFSPEC": "true",
		"BUILDKITE_REFSPEC":                          ref,
		"BUILDKITE_TAG":                              "v1",
		"BUILDKITE_BRANCH":                           "main",
		"BUILDKITE_COMMIT":                           main,
	} {
		t.Run(key, func(t *testing.T) {
			job := maps.Clone(env)
			job[key] = value
			check(t, job, false, false)
		})
	}
	env["BUILDKITE_PULL_REQUEST_REPO"] = "git://github.com/example/repo.git"
	check(t, env, true, true)
	// Exercise both sides of a moving PR, including a stale local ref.
	git(t, repo, "update-ref", "-d", ref)
	check(t, env, false, false)
	git(t, repo, "update-ref", ref, main)
	check(t, env, false, false)
	git(t, repo, "update-ref", ref, head)
	changed := commit(t, repo, "lock", "version 2")
	check(t, env, false, false)
	git(t, repo, "update-ref", ref, changed)
	env["BUILDKITE_COMMIT"] = changed
	check(t, env, true, false)
	commit(t, repo, "lock", "version 1")
	env["BUILDKITE_COMMIT"] = commit(t, repo, ".buildkite/smolkite.yml", strings.Replace(recipe, "echo prepare", "exit 1", 1))
	git(t, repo, "update-ref", ref, env["BUILDKITE_COMMIT"])
	check(t, env, true, false)
	if len(prepared) != 1 || prepared[0] != main {
		t.Fatalf("only the configured default branch should train a parent, got %v", prepared)
	}
	m.TokenFile = filepath.Join(home, "token")
	if err := os.WriteFile(m.TokenFile, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := w.prepare(t.Context(), env); err == nil {
		t.Fatal("accepted a PR on a private mapping")
	}
}

func TestPreparationPaths(t *testing.T) {
	repo, env := fixture(t)
	m := &mirror{dir: repo}
	if _, err := m.inputs(t.Context(), env["BUILDKITE_COMMIT"], []string{"source"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("source", filepath.Join(repo, "link")); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "link")
	sha := commit(t, repo, "source", "changed")
	for _, invalid := range [][]string{nil, {""}, {"missing"}, {"../source"}, {"/source"}, {"*"}, {".buildkite"}, {":(glob)**"}, {"link"}, {"source", "source"}} {
		if _, err := m.inputs(t.Context(), sha, invalid); err == nil {
			t.Errorf("accepted %q as an input", invalid)
		}
	}
}
