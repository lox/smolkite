package main

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "GIT_CONFIG_NOSYSTEM=1"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s: %v", args, out, err)
	}
	return strings.TrimSpace(string(out))
}

func commit(t *testing.T, dir, file, body string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", file)
	git(t, dir, "-c", "user.name=Fixture", "-c", "user.email=test@example.org", "commit", "-qm", "fixture")
	return git(t, dir, "rev-parse", "HEAD")
}

func fixture(t *testing.T) (string, map[string]string) {
	t.Helper()
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	if err := os.Mkdir(filepath.Join(repo, ".buildkite"), 0700); err != nil {
		t.Fatal(err)
	}
	commit(t, repo, ".buildkite/smolkite.yml", "checkout: snapshot\n")
	commit(t, repo, "source", "old content")
	sha := commit(t, repo, "source", "ready")
	return repo, map[string]string{
		"BUILDKITE_PIPELINE_ID": pipeline, "BUILDKITE_REPO": "git@github.com:example/repo.git",
		"BUILDKITE_COMMIT": sha, "BUILDKITE_BRANCH": "main", "BUILDKITE_PIPELINE_DEFAULT_BRANCH": "main",
		"BUILDKITE_PULL_REQUEST": "false", "BUILDKITE_JOB_ID": "job1",
	}
}

func TestSnapshot(t *testing.T) {
	repo, env := fixture(t)
	previous := git(t, repo, "rev-parse", "HEAD^")
	oldBlob := git(t, repo, "rev-parse", "HEAD^:source")
	git(t, repo, "switch", "-qc", "dev/topic")
	other := commit(t, repo, "source", "other branch")
	git(t, repo, "switch", "-q", "main")
	newer := commit(t, repo, "source", "next build")
	m := mirror{dir: filepath.Join(t.TempDir(), "mirror"), remote: repo, project: project{Repository: "example/repo", Branch: "main"}}
	pack := filepath.Join(t.TempDir(), "checkout.pack")
	if _, err := m.snapshot(t.Context(), env, pack); err != nil {
		t.Fatal(err)
	}
	guest := t.TempDir()
	git(t, guest, "init", "-q")
	cmd := exec.Command("git", "index-pack", "--stdin")
	cmd.Dir = guest
	f, err := os.Open(pack)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cmd.Stdin = f
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("unpack: %s: %v", out, err)
	}
	if got := git(t, guest, "show", env["BUILDKITE_COMMIT"]+":source"); got != "ready" {
		t.Fatalf("wrong tree: %q", got)
	}
	objects := git(t, guest, "cat-file", "--batch-all-objects", "--batch-check=%(objectname)")
	for _, id := range []string{previous, oldBlob, newer, other} {
		if strings.Contains(objects, id) {
			t.Fatalf("unexpected history or branch object %s", id)
		}
	}
	dev := maps.Clone(env)
	dev["BUILDKITE_BRANCH"], dev["BUILDKITE_COMMIT"] = "dev/topic", other
	if _, err := m.snapshot(t.Context(), dev, filepath.Join(t.TempDir(), "ok")); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{
		"BUILDKITE_COMMIT": other, "BUILDKITE_REPO": "https://github.com/example/not-this-one.git",
		"BUILDKITE_PIPELINE_DEFAULT_BRANCH": "dev/topic", "BUILDKITE_BRANCH": "main:refs/heads/other",
		"BUILDKITE_PULL_REQUEST": "32", "BUILDKITE_TAG": "v1",
	} {
		job := maps.Clone(env)
		job[key] = value
		target := filepath.Join(t.TempDir(), "denied")
		if _, err := m.snapshot(t.Context(), job, target); err == nil {
			t.Errorf("accepted %s = %q", key, value)
		}
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Errorf("produced a pack for %s", key)
		}
	}
	git(t, repo, "branch", "-D", "dev/topic")
	if _, err := m.snapshot(t.Context(), dev, filepath.Join(t.TempDir(), "stale")); err == nil {
		t.Fatal("accepted a deleted branch from the local mirror")
	}
}

func TestPrivateFetch(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "token")
	if err := os.WriteFile(token, []byte("synthetic-read-only\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var sent bool
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("followed a redirect with the Git credential")
	}))
	defer redirect.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		sent = ok && user == "x-access-token" && pass == "synthetic-read-only"
		http.Redirect(w, r, redirect.URL+r.RequestURI, 302)
	}))
	m := mirror{dir: filepath.Join(dir, "git"), remote: srv.URL, project: project{Repository: "example/repo", Branch: "main", TokenFile: token}}
	_, err := m.fetch(t.Context(), "main", "")
	srv.Close()
	if err == nil || !sent || strings.Contains(err.Error(), "synthetic") {
		t.Fatalf("expected authenticated fetch to reject redirect: %v, authenticated=%t", err, sent)
	}
	config := git(t, m.dir, "config", "--local", "--list")
	if strings.Contains(config, "http") || strings.Contains(config, "synthetic") {
		t.Fatal("saved fetch URL or credentials in mirror")
	}
}

func TestPrepareHook(t *testing.T) {
	repo, env := fixture(t)
	home := t.TempDir()
	w := worker{home: home, projects: map[string]*mirror{pipeline: {dir: filepath.Join(home, "mirror"), remote: repo, project: project{Repository: "example/repo", Branch: "main"}}}}
	server, err := w.serve()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	run := func(hook string, want bool) {
		t.Helper()
		file := filepath.Join(home, "env.json")
		data, err := json.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("scripts/hooks/" + hook)
		cmd.Env = []string{"HOME=" + home, "SMOLKITE_WORKER=1", "BUILDKITE_JOB_ID=job1", "BUILDKITE_ENV_JSON_FILE=" + file}
		if out, err := cmd.CombinedOutput(); (err == nil) != want {
			t.Fatalf("%s: %v %s", hook, err, out)
		}
	}
	run("pre-bootstrap", true)
	pack, err := os.ReadFile(filepath.Join(home, "checkout.pack"))
	if err != nil || !bytes.HasPrefix(pack, []byte("PACK")) {
		t.Fatalf("checkout not staged: %v", err)
	}
	run("post-bootstrap", true)
	env["BUILDKITE_COMMIT"] = "HEAD"
	run("pre-bootstrap", false)
	if scope, _ := cacheScope(home, "job1"); scope != "" {
		t.Fatal("denied job received a grant")
	}
	env["BUILDKITE_PIPELINE_ID"] = "aaaaaaaa-2222-3333-4444-555555555555"
	run("pre-bootstrap", true)
	if _, err := os.Stat(filepath.Join(home, "checkout.pack")); !os.IsNotExist(err) {
		t.Fatal("a different pipeline inherited the snapshot")
	}
	run("post-bootstrap", true)
	server.Close()
	run("pre-bootstrap", false)
}

func TestProjectMapping(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "projects.json")
	valid := `{"` + pipeline + `":{"repository":"example/repo","branch":"main","token_file":"/etc/credential"}}`
	for _, data := range []string{valid, strings.Replace(valid, "example/repo", "a@host/path", 1), strings.Replace(valid, pipeline, "../escape", 1), strings.Replace(valid, "/etc/", "", 1), valid + `{}`} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		projects, err := readProjects(path, root)
		if data == valid {
			if err != nil || projects[pipeline].remote != "https://github.com/example/repo.git" {
				t.Fatalf("wrong remote: %v, %v", projects, err)
			}
		} else if err == nil {
			t.Errorf("accepted invalid project: %s", data)
		}
	}
}
