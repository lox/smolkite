package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGarageRelay(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CREDENTIALS_DIRECTORY", home)
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("garage.json", `{"AccessKeyID":"host-key","SecretAccessKey":"host-secret"}`)
	digest := strings.Repeat("a", 64)
	obj := "/smolkite-cache/" + digest
	var paths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Authorization"), "Credential=host-key/") || !strings.HasSuffix(r.URL.Path, "/"+digest) || r.Header.Get("Cookie") != "" {
			t.Error("incorrect signed request")
		}
		paths = append(paths, r.URL.Path)
		if r.Method == "GET" && r.URL.Path != paths[0] {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, r.URL.Query().Get("partNumber"))
	}))
	defer upstream.Close()
	mux := http.NewServeMux()
	if err := registerGarage(mux, home, upstream.Listener.Addr().String()); err != nil {
		t.Fatal(err)
	}
	request := func(method, job, object string, want int) {
		t.Helper()
		req := httptest.NewRequest(method, "/jobs/"+job+object+"?partNumber=2&uploadId=xyz", nil)
		req.Header.Set("Cookie", "secret")
		req.Header.Set("Authorization", "guest")
		req.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != want || want == 200 && res.Body.String() != "2" {
			t.Fatalf("%s %s: got %d, want %d", job, object, res.Code, want)
		}
	}
	request("PUT", "current", obj, 404)
	grantJob(t, home, "current", pipeline, "trunk", "false", "")
	copyReq := httptest.NewRequest("PUT", "/jobs/current"+obj, nil)
	copyReq.Header.Set("X-Amz-Copy-Source", "smolkite-cache/other/"+digest)
	res := httptest.NewRecorder()
	mux.ServeHTTP(res, copyReq)
	if res.Code != 404 || len(paths) != 0 {
		t.Fatal("signed a guest-selected copy source")
	}
	request("PUT", "stale", obj, 404)
	request("PUT", "current", "/other/abc", 404)
	request("PUT", "current", "/smolkite-cache/not-a-digest", 404)
	request("PUT", "current", obj, 200)
	grantJob(t, home, "feature", pipeline, "feature/new", "false", "")
	request("PUT", "feature", obj, 200)
	request("GET", "feature", obj, 200)
	grantJob(t, home, "pr", pipeline, "feature/new", "42", "")
	request("GET", "pr", obj, 404)
	request("PUT", "pr", obj, 404)
	grantJob(t, home, "other", "aaaaaaaa-2222-3333-4444-555555555555", "trunk", "false", "")
	request("GET", "other", obj, 404)
	if len(paths) != 5 || paths[0] == paths[1] || paths[1] != paths[2] || paths[0] != paths[3] || paths[4] == paths[0] {
		t.Fatalf("unexpected branch or pipeline isolation: %v", paths)
	}
	cmd := exec.Command("scripts/hooks/post-bootstrap")
	cmd.Env = []string{"HOME=" + home, "BUILDKITE_JOB_ID=current"}
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	request("PUT", "current", obj, 404)
	request("PUT", "feature", obj, 200)
}

const pipeline = "11111111-2222-3333-4444-555555555555"

func grantJob(t *testing.T, home, id, project, branch, pr, tag string) {
	t.Helper()
	file := filepath.Join(home, id+".json")
	data := `{"BUILDKITE_PIPELINE_ID":"` + project + `","BUILDKITE_BRANCH":"` + branch + `","BUILDKITE_PIPELINE_DEFAULT_BRANCH":"trunk","BUILDKITE_PULL_REQUEST":"` + pr + `","BUILDKITE_TAG":"` + tag + `"}`
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("scripts/hooks/pre-bootstrap")
	cmd.Env = []string{"HOME=" + home, "BUILDKITE_ENV_JSON_FILE=" + file, "BUILDKITE_JOB_ID=" + id}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("hook: %s: %v", out, err)
	}
}

func TestWorkerBuildCache(t *testing.T) {
	home := t.TempDir()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, r.RequestURI)
	}))
	defer upstream.Close()
	server, err := serveCache(filepath.Join(home, "cache.sock"), upstream.Listener.Addr().(*net.TCPAddr).Port, false)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	for _, tc := range []struct {
		pipeline, branch, pr, tag string
		allowed                   bool
	}{
		{pipeline, "trunk", "false", "", true},
		{"other", "trunk", "false", "", false},
		{pipeline, "dev", "false", "", true},
		{pipeline, "trunk", "1", "", false},
		{pipeline, "trunk", "false", "v1", false},
		{pipeline, "", "false", "", false},
	} {
		grantJob(t, home, "current", tc.pipeline, tc.branch, tc.pr, tc.tag)
		for _, job := range []string{"stale", "current"} {
			for _, method := range []string{"GET", "PUT"} {
				req := httptest.NewRequest(method, "/jobs/"+job+"/buildcache/abcd?output_id=1234", nil)
				res := httptest.NewRecorder()
				server.Handler.ServeHTTP(res, req)
				if job == "current" && tc.allowed {
					if !strings.HasPrefix(res.Body.String(), "/buildcache/11111111222233334444555555555555") || !strings.HasSuffix(res.Body.String(), "abcd?output_id=1234") {
						t.Fatalf("unexpected upstream request: %s", res.Body.String())
					}
				} else if res.Code != 404 {
					t.Fatalf("unexpected %s access for %s %+v", method, job, tc)
				}
			}
		}
	}
}

func TestCacheSocket(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != r.Context().Value(http.LocalAddrContextKey).(net.Addr).String() || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("forwarded guest authority or credentials")
		}
		io.WriteString(w, r.RequestURI)
	}))
	defer upstream.Close()
	socket := filepath.Join(t.TempDir(), "cache.sock")
	port := upstream.Listener.Addr().(*net.TCPAddr).Port
	srv, err := serveCache(socket, port, true)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	client := http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", socket)
	}}}
	defer client.CloseIdleConnections()
	t.Run("shared queue", func(t *testing.T) {
		shared := filepath.Join(t.TempDir(), "cache.sock")
		server, err := serveCache(shared, port, false)
		if err != nil {
			t.Fatal(err)
		}
		defer server.Close()
		for _, method := range []string{"GET", "PUT"} {
			req := httptest.NewRequest(method, "/buildcache/abc", nil)
			res := httptest.NewRecorder()
			server.Handler.ServeHTTP(res, req)
			if res.Code != http.StatusNotFound {
				t.Fatalf("shared %s build cache: got %d, want 404", method, res.Code)
			}
		}
	})
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/health", 200},
		{"GET", "/goproxy/sumdb/sum.golang.org/supported", 200},
		{"GET", "/npm/@scope%2fpackage", 200},
		{"PUT", "/buildcache/abc?output_id=def", 200},
		{"GET", "/buildcache/abc", 200},
		{"PUT", "/npm/pkg", 405},
		{"GET", "/metrics", 404},
		{"GET", "/git/repo", 404},
		{"GET", "/npm/%2e%2e/metrics", 404},
	} {
		req, err := http.NewRequest(tc.method, "http://another-project.invalid"+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer synthetic")
		req.Header.Set("Cookie", "demo=1")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != tc.status || tc.status == 200 && string(body) != tc.path {
			t.Errorf("%s %s: got %s %q, error %v", tc.method, tc.path, res.Status, body, err)
		}
	}
}
