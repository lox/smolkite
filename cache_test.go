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
	obj := "/smolkite-quince/" + strings.Repeat("a", 64)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Authorization"), "Credential=host-key/") || r.URL.Path != obj || r.Header.Get("Cookie") != "" {
			t.Error("incorrect signed request")
		}
		io.WriteString(w, r.URL.Query().Get("partNumber"))
	}))
	defer upstream.Close()
	mux := http.NewServeMux()
	if err := registerGarage(mux, home, upstream.Listener.Addr().String()); err != nil {
		t.Fatal(err)
	}
	request := func(job, object string, want int) {
		t.Helper()
		req := httptest.NewRequest("PUT", "/jobs/"+job+object+"?partNumber=2&uploadId=xyz", nil)
		req.Header.Set("Cookie", "secret")
		req.Header.Set("Authorization", "guest")
		req.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != want || want == 200 && res.Body.String() != "2" {
			t.Fatalf("%s %s: got %d, want %d", job, object, res.Code, want)
		}
	}
	request("current", obj, 404)
	write("cache-grant", "current 01a2958a966540bfab29a6225fbb2090")
	request("stale", obj, 404)
	request("current", "/other/abc", 404)
	request("current", "/smolkite-quince/not-a-digest", 404)
	request("current", obj, 200)
	write("cache-grant", "next 01a2958a966540bfab29a6225fbb2090")
	request("current", obj, 404)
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
	file := filepath.Join(home, "job.json")
	const pipeline = "01a2958a-9665-40bf-ab29-a6225fbb2090"
	for _, tc := range []struct{ pipeline, branch, pr string }{
		{pipeline, "main", "false"},
		{"other", "main", "false"},
		{pipeline, "dev", "false"},
		{pipeline, "main", "1"},
	} {
		data := `{"BUILDKITE_PIPELINE_ID":"` + tc.pipeline + `","BUILDKITE_BRANCH":"` + tc.branch + `","BUILDKITE_PULL_REQUEST":"` + tc.pr + `","BUILDKITE_REPO":"git@github.com:lox/quince.git","BUILDKITE_TAG":"","BUILDKITE_JOB_ID":"current"}`
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("scripts/hooks/pre-bootstrap")
		cmd.Env = []string{"HOME=" + home, "BUILDKITE_ENV_JSON_FILE=" + file, "BUILDKITE_JOB_ID=current"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("hook: %s: %v", out, err)
		}
		for _, job := range []string{"stale", "current"} {
			for _, method := range []string{"GET", "PUT"} {
				req := httptest.NewRequest(method, "/jobs/"+job+"/buildcache/abcd?output_id=1234", nil)
				res := httptest.NewRecorder()
				server.Handler.ServeHTTP(res, req)
				if job == "current" && tc.pipeline == pipeline && tc.branch == "main" && tc.pr == "false" {
					if res.Body.String() != "/buildcache/01a2958a966540bfab29a6225fbb2090abcd?output_id=1234" {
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
