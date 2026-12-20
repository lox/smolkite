package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestCacheSocket(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != r.Context().Value(http.LocalAddrContextKey).(net.Addr).String() || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("forwarded guest authority or credentials")
		}
		io.WriteString(w, r.RequestURI)
	}))
	defer upstream.Close()
	socket := filepath.Join(t.TempDir(), "cache.sock")
	srv, err := serveCache(socket, upstream.Listener.Addr().(*net.TCPAddr).Port)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	client := http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", socket)
	}}}
	defer client.CloseIdleConnections()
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
