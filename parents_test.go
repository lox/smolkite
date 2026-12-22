package main

import (
	"context"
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
