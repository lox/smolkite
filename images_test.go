package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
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

func TestColdImage(t *testing.T) {
	repo, env := fixture(t)
	commit(t, repo, "lock", "one")
	env["BUILDKITE_COMMIT"] = commit(t, repo, ".buildkite/smolkite.yml", "image: web\n"+recipe)
	body, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name          string
		pull, prepare time.Duration
		refresh       bool
	}{
		{"slow pull and recipe", 270 * time.Second, 299 * time.Second, false},
		{"recipe timeout", 270 * time.Second, 301 * time.Second, false},
		{"pull timeout", 301 * time.Second, 0, false},
		{"nightly refresh", 270 * time.Second, 299 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &mirror{dir: t.TempDir(), remote: repo, project: project{
				Repository: "example/repo", Branch: "main", Images: map[string]string{"web": nodeImage},
			}}
			w := worker{home: t.TempDir(), projects: map[string]*mirror{pipeline: m}}
			srv, err := w.serve()
			if err != nil {
				t.Fatal(err)
			}
			defer srv.Close()
			synctest.Test(t, func(t *testing.T) {
				var pulls int
				var pending, clean, trained, deleted string
				w.machine = func(ctx context.Context, args ...string) *exec.Cmd {
					var delay time.Duration
					switch {
					case args[0] == "ls":
						return exec.CommandContext(ctx, "echo", `[{"name":"base","state":"running"},{"name":"parent-old","state":"stopped"}]`)
					case args[0] == "create":
						pending = args[2]
					case args[0] == "start" && args[2] == pending:
						pulls++
						clean, pending = pending, ""
						delay = tc.pull
					case args[0] == "cp" && strings.HasSuffix(args[2], ":/tmp/prepare.pack"):
						delay = 2 * time.Second
					case args[0] == "exec" && args[4] == "/usr/local/bin/smolkite-prepare":
						trained = args[2]
						deadline, _ := ctx.Deadline()
						if left := time.Until(deadline); left != 5*time.Minute {
							t.Errorf("recipe has %s left after a %s pull", left, tc.pull)
						}
						delay = tc.prepare
					case args[0] == "stop" && args[2] == trained:
						delay = 2 * time.Second
					case args[0] == "delete":
						deleted = args[2]
					}
					select {
					case <-ctx.Done():
					case <-time.After(delay):
					}
					return exec.CommandContext(ctx, "true")
				}
				if tc.refresh {
					m.parent = &generation{name: "parent-old", stopped: true}
					if err := w.maintain(t.Context(), time.Now()); err != nil {
						t.Fatal(err)
					}
					if pulls != 1 || deleted != "parent-old" || m.parent == nil || m.parent.name != trained || !m.parent.stopped {
						t.Fatalf("refresh: %d pulls, deleted %q, trained %q, parent %v", pulls, deleted, trained, m.parent)
					}
					return
				}
				req := httptest.NewRequest(http.MethodPost, "/prepare/job1", bytes.NewReader(body))
				res := httptest.NewRecorder()
				srv.Handler.ServeHTTP(res, req)
				plan, err := os.ReadFile(filepath.Join(w.home, "parent"))
				if pulls != 1 {
					t.Errorf("got %d pulls, want one", pulls)
				}
				if tc.pull > 5*time.Minute {
					if res.Code != http.StatusForbidden || !os.IsNotExist(err) || trained != "" || deleted != clean {
						t.Fatalf("failed pull: HTTP %d, plan %q, trained %q, deleted %q", res.Code, plan, trained, deleted)
					}
					return
				}
				want, discard := trained, ""
				if tc.prepare > 5*time.Minute {
					want, discard = clean, trained
				}
				if res.Code != http.StatusOK || trained == "" || trained == clean || string(plan) != want+"\n" || deleted != discard {
					t.Fatalf("HTTP %d, plan %q, trained %q, clean %q, deleted %q", res.Code, plan, trained, clean, deleted)
				}
			})
		})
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
			if fail == "branch" {
				return exec.CommandContext(ctx, "echo", `[{"name":"`+m.clean.name+`","state":"running"}]`)
			}
			if fail == "delete" {
				return exec.CommandContext(ctx, "echo", `[{"name":"`+deleted[len(deleted)-1]+`","state":"running"}]`)
			}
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
			if fail == "branch" {
				return exec.CommandContext(ctx, "false") // SmolVM reports a missing machine.
			}
		}
		if strings.Contains(call, " -- /usr/local/bin/smolkite-prepare ") {
			if m.clean == nil || !m.clean.stopped || args[2] == m.clean.name {
				t.Fatal("preparation must run in a branch with its clean source parked")
			}
			trained = append(trained, args[len(args)-1])
			if fail == "prepare" || fail == "delete" {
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
	if cold != created[0] || cold == warm || job(changed, true) != cold || len(trained) != 1 || len(created) != 1 {
		t.Fatalf("changed input needs a clean copy of the same image: %v", calls)
	}
	if !strings.Contains(strings.Join(calls, "\n"), "branch --from "+cold+" --name "+warm+" --branchable\nstop --name "+cold) {
		t.Fatal("did not branch from the clean image and park it before preparation")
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
	if len(created) != 1 || len(trained) != 2 || trained[1] != main || !m.parent.stopped || !m.clean.stopped || len(deleted) != 1 || deleted[0] != warm {
		t.Fatal("nightly refresh did not replace just the prepared image from main")
	}
	refreshed := m.parent.name
	w.storeBytes = 1
	job(changed, false)
	if len(deleted) != 3 || deleted[1] != refreshed || deleted[2] != cold {
		t.Fatalf("expected prepared disk evicted before its source, deleted %v", deleted)
	}
	w.storeBytes = 0
	fail = "start"
	job(changed, false)
	if len(deleted) != 4 {
		t.Fatalf("failed image start left a machine: %v", calls)
	}
	fail = "stop"
	created, deleted, trained = nil, nil, nil
	job(main, false)
	if len(created) != 1 || len(trained) != 0 || len(deleted) != 2 || deleted[0] == created[0] || deleted[1] != created[0] {
		t.Fatalf("failed source stop must discard the branch then the source: created %v, trained %v, deleted %v", created, trained, deleted)
	}
	fail = "prepare"
	created, deleted = nil, nil
	if got := job(main, true); len(created) != 1 || len(deleted) != 1 || deleted[0] == created[0] || got != created[0] {
		t.Fatalf("failed preparation must fall back to a clean copy of the approved image, got %s (created %v, deleted %v)", got, created, deleted)
	}
	fail = ""
	warm = job(main, true)
	if len(created) != 1 || warm == created[0] || warm == deleted[0] || warm == "base" {
		t.Fatal("retry must prepare a new branch from the original image")
	}
	m.Images["next"] = nodeImage
	git(t, repo, "switch", "-q", "main")
	env["BUILDKITE_BRANCH"] = "main"
	other := job(commit(t, repo, config, "checkout: snapshot\nimage: next\n"), true)
	if len(deleted) != 3 || deleted[1] != warm || deleted[2] != created[0] || len(created) != 2 || other != created[1] {
		t.Fatalf("main image switch must retire the dependent before its source: created %v, deleted %v", created, deleted)
	}
	main = commit(t, repo, config, "image: web\n"+recipe)
	warm = job(main, true)
	env["BUILDKITE_BRANCH"] = "topic"
	cold = job(changed, true)
	env["BUILDKITE_BRANCH"] = "main"
	fail = "stop"
	calls, deleted = nil, nil
	job(main, false)
	if strings.Join(deleted, ",") != warm+","+cold || strings.Contains(strings.Join(calls, "\n"), "start --name") {
		t.Fatalf("tried to activate a prepared image after losing its source: %v", calls)
	}
	fail = "branch"
	if got := job(main, true); got != m.clean.name {
		t.Fatal("a refused branch left no installer, so the clean image should still be usable")
	}
	fail = "delete"
	job(main, false)
	if m.clean == nil || !m.clean.stopped || m.parent != nil {
		t.Fatal("a failed installer could still be running, so the source must stay parked")
	}
}

func TestAlternateImage(t *testing.T) {
	repo, env := fixture(t)
	commit(t, repo, "lock", "one")
	main := commit(t, repo, ".buildkite/smolkite.yml", "image: web\n"+recipe)
	git(t, repo, "switch", "-qc", "topic")
	head := commit(t, repo, ".buildkite/smolkite.yml", "image: next\n"+recipe)
	git(t, repo, "update-ref", "refs/pull/42/head", head)
	env["BUILDKITE_PIPELINE_PROVIDER"] = "github"
	env["BUILDKITE_PULL_REQUEST_BASE_BRANCH"] = "main"
	env["BUILDKITE_PULL_REQUEST_REPO"] = env["BUILDKITE_REPO"]
	next := strings.Replace(nodeImage, "b44e", "e44b", 1)
	home := t.TempDir()
	m := &mirror{dir: filepath.Join(home, "mirror"), remote: repo, project: project{
		Repository: "example/repo", Branch: "main", Images: map[string]string{"web": nodeImage, "next": next},
	}}
	w := worker{home: home, projects: map[string]*mirror{pipeline: m}}
	var created, deleted, trained []string
	w.machine = func(ctx context.Context, args ...string) *exec.Cmd {
		switch args[0] {
		case "create":
			created = append(created, args[2]+" "+args[4])
		case "delete":
			deleted = append(deleted, args[2])
		case "exec":
			if args[4] == "/usr/local/bin/smolkite-prepare" {
				trained = append(trained, args[5])
			}
		}
		return exec.CommandContext(ctx, "true")
	}
	srv, err := w.serve()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	start := func(id, branch, sha, pr string) string {
		t.Helper()
		env["BUILDKITE_JOB_ID"], env["BUILDKITE_BRANCH"] = id, branch
		env["BUILDKITE_COMMIT"], env["BUILDKITE_PULL_REQUEST"] = sha, pr
		if err := w.prepare(t.Context(), env); err != nil {
			t.Fatal(err)
		}
		plan, err := os.ReadFile(filepath.Join(home, "parent"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(plan))
	}
	finish := func() {
		t.Helper()
		cmd := exec.Command("scripts/hooks/post-bootstrap")
		cmd.Env = []string{"HOME=" + home, "SMOLKITE_WORKER=1", "BUILDKITE_JOB_ID=" + env["BUILDKITE_JOB_ID"]}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("post-bootstrap: %v %s", err, out)
		}
	}
	checkDeleted := func(want string) {
		t.Helper()
		w.mu.Lock()
		defer w.mu.Unlock()
		if got := strings.Join(deleted, ","); got != want {
			t.Fatalf("deleted %q, want %q", got, want)
		}
	}
	warm := start("first", "main", main, "false")
	finish()
	other := start("pr", "topic", head, "42")
	if len(created) != 2 || created[1] != other+" "+next || other == warm {
		t.Fatalf("PR needs its own clean image: created %v, plan %s", created, other)
	}
	// Neither a late callback nor an idle tick owns this job's VM.
	srv.Handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/finish/first", nil))
	if err := w.maintain(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	checkDeleted("")
	finish()
	checkDeleted(other)
	if got := start("again", "main", main, "false"); got != warm || len(created) != 2 || len(trained) != 1 || trained[0] != main {
		t.Fatalf("main changed from %s to %s: created %v, prepared %v", warm, got, created, trained)
	}
	finish()

	// A topic image that won't fit must not evict either of main's disks.
	w.storeBytes = 1
	env["BUILDKITE_JOB_ID"], env["BUILDKITE_BRANCH"], env["BUILDKITE_COMMIT"] = "large", "topic", head
	if err := w.prepare(t.Context(), env); err == nil || !strings.Contains(err.Error(), "disk budget") {
		t.Fatalf("expected a disk budget rejection, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "parent")); !os.IsNotExist(err) {
		t.Fatal("published a plan for an oversized image")
	}
	if len(created) != 3 {
		t.Fatalf("expected a fresh temporary image, created %v", created)
	}
	checkDeleted(other + "," + strings.Fields(created[2])[0])
	w.storeBytes = 0
	if got := start("last", "main", main, "false"); got != warm {
		t.Fatalf("disk rejection replaced %s with %s", warm, got)
	}
}

func TestImageCleanup(t *testing.T) {
	repo, env := fixture(t)
	git(t, repo, "switch", "-qc", "topic")
	env["BUILDKITE_BRANCH"] = "topic"
	env["BUILDKITE_COMMIT"] = commit(t, repo, ".buildkite/smolkite.yml", "checkout: snapshot\nimage: web\n")
	for _, failure := range []string{"setup", "finish", "missing hook"} {
		t.Run(failure, func(t *testing.T) {
			home := t.TempDir()
			m := &mirror{dir: filepath.Join(home, "mirror"), remote: repo, project: project{
				Repository: "example/repo", Branch: "main", Images: map[string]string{"web": nodeImage},
			}}
			w := worker{home: home, projects: map[string]*mirror{pipeline: m}}
			var live string
			blocked := failure != "missing hook"
			w.machine = func(ctx context.Context, args ...string) *exec.Cmd {
				switch args[0] {
				case "create":
					live = args[2]
				case "start":
					if failure == "setup" {
						return exec.CommandContext(ctx, "false")
					}
				case "delete":
					if live == "" || args[2] != live || args[len(args)-1] != "--cascade" {
						t.Fatalf("unexpected cleanup %v for %s", args, live)
					}
					if blocked {
						return exec.CommandContext(ctx, "false")
					}
					live = ""
				case "ls":
					if live != "" {
						return exec.CommandContext(ctx, "echo", `[{"name":"`+live+`","state":"running"}]`)
					}
					return exec.CommandContext(ctx, "echo", `[{"name":"base","state":"running"}]`)
				}
				return exec.CommandContext(ctx, "true")
			}
			err := w.prepare(t.Context(), env)
			if (err != nil) != (failure == "setup") || live == "" {
				t.Fatalf("expected an outstanding image after %s, got %q: %v", failure, live, err)
			}
			switch failure {
			case "finish":
				srv, err := w.serve()
				if err != nil {
					t.Fatal(err)
				}
				defer srv.Close()
				res := httptest.NewRecorder()
				srv.Handler.ServeHTTP(res, httptest.NewRequest(http.MethodPost, "/finish/job1", nil))
				if res.Code != http.StatusInternalServerError {
					t.Fatalf("cleanup returned HTTP %d", res.Code)
				}
			case "missing hook":
				grantJob(t, home, "job1", pipeline, "topic", "false", "")
				if err := w.maintain(t.Context(), time.Now()); err != nil || live == "" {
					t.Fatalf("interrupted an active job: %v", err)
				}
				// The agent unlinks its env file even if the hook never ran.
				if err := os.Remove(filepath.Join(home, "job1.json")); err != nil {
					t.Fatal(err)
				}
				if err := w.maintain(t.Context(), time.Now()); err != nil || live != "" {
					t.Fatalf("idle worker kept %s after job cleanup: %v", live, err)
				}
				return
			}
			next := map[string]string{"BUILDKITE_JOB_ID": "job2"}
			if err := w.prepare(t.Context(), next); !errors.Is(err, errNoFallback) {
				t.Fatalf("admitted another job with %s still running: %v", live, err)
			}
			blocked = false
			if err := w.prepare(t.Context(), next); err != nil || live != "" {
				t.Fatalf("retry left %s: %v", live, err)
			}
		})
	}
}
