package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestQueueHealth(t *testing.T) {
	const busy = `{"agents":{"queues":{"ovh":{"total":1,"idle":0,"busy":1}}},"jobs":{"queues":{"ovh":{"scheduled":2}}}}`
	const quiet = `{"agents":{"queues":{"ovh":{"total":2}}},"jobs":{"queues":{"ovh":{"scheduled":0,"waiting":4},"another":{"scheduled":9}}}}`
	const offline = `{"agents":{"queues":{"another":{"total":5}}},"jobs":{"queues":{}}}`
	metrics := make(chan string, 1)
	posted := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v3/metrics" {
			if r.Method != "GET" || r.Header.Get("Authorization") != "Token test-metrics" {
				t.Error("wrong Buildkite request")
			}
			fmt.Fprint(w, <-metrics)
			return
		}
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer test-heartbeat" {
			t.Error("wrong Gatus request")
		}
		posted <- r.URL.RequestURI()
	}))
	defer server.Close()
	m := monitor{queue: "ovh", metricsURL: server.URL + "/v3/metrics", gatus: server.URL, metricsToken: "test-metrics", heartbeatToken: "test-heartbeat"}
	start := time.Now()
	check := func(minute int, data string, agents, queue bool) {
		t.Helper()
		metrics <- data
		if err := m.sample(t.Context(), start.Add(time.Duration(minute)*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if len(posted) != 2 {
			t.Fatalf("got %d reports, want two", len(posted))
		}
		for _, want := range []string{
			fmt.Sprintf("/api/v1/endpoints/smolkite_ovh-agents/external?success=%t", agents),
			fmt.Sprintf("/api/v1/endpoints/smolkite_ovh-queue/external?success=%t", queue),
		} {
			if got := <-posted; got != want {
				t.Fatalf("minute %d: got %q, want %q", minute, got, want)
			}
		}
	}
	check(0, offline, false, true)
	for minute := 1; minute <= 5; minute++ {
		check(minute, busy, true, true)
	}
	check(6, busy, true, false)
	check(7, quiet, true, true)
	check(8, busy, true, true)
	check(15, busy, true, true) // Do not infer seven minutes of backlog from two samples.
	check(16, `{"agents":{"queues":{"ovh":{"total":0}}},"jobs":{"queues":{}}}`, false, true)
	for _, invalid := range []string{
		`{}`, `invalid`,
		`{"agents":{"queues":{"ovh":{"idle":1}}},"jobs":{"queues":{}}}`,
		`{"agents":{"queues":{}},"jobs":{"queues":{"ovh":{"waiting":9}}}}`,
	} {
		metrics <- invalid
		if err := m.sample(t.Context(), start); err == nil || len(posted) != 0 {
			t.Fatal("reported health without valid metrics")
		}
	}
}

func TestFailedReports(t *testing.T) {
	posted := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/denied":
			http.Error(w, "private response", http.StatusForbidden)
		case "/redirect":
			http.Redirect(w, r, "/metrics", http.StatusFound)
		case "/metrics":
			fmt.Fprint(w, `{"agents":{"queues":{}},"jobs":{"queues":{}}}`)
		default:
			posted <- r.URL.Path
			if strings.Contains(r.URL.Path, "-agents/") {
				http.Error(w, "private response", http.StatusUnauthorized)
			}
		}
	}))
	defer server.Close()
	m := monitor{queue: "ovh", gatus: server.URL, metricsToken: "test-metrics", heartbeatToken: "test-heartbeat"}
	for _, path := range []string{"/denied", "/redirect", "/metrics"} {
		m.metricsURL = server.URL + path
		err := m.sample(t.Context(), time.Now())
		if err == nil || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "test-") {
			t.Fatal("missing failure or exposed credentials or response body")
		}
		if path != "/metrics" && len(posted) != 0 {
			t.Fatal("followed a redirect or reported on a failed metrics read")
		}
	}
	if len(posted) != 2 {
		t.Fatal("first failed badge suppressed the second report")
	}
}
