package main

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"sync"
	"time"
)

// The loopback API exercises the real agent CLI without a Buildkite account.
func smokeJob(launch func(string, ...string) error, want int, github, cached bool) error {
	id := rand.Text()
	command := fmt.Sprintf(`set -eu
test ! -e /tmp/smolkite-marker
test -s "$BUILDKITE_ENV_FILE"
test -s "$BUILDKITE_ENV_JSON_FILE"
touch /tmp/smolkite-marker
echo smoke-$(uname -m)-%d
exit %d`, want, want)
	env := map[string]string{
		"BUILDKITE_COMMAND":           command,
		"BUILDKITE_JOB_ID":            id,
		"BUILDKITE_BOOTSTRAP_PHASES":  "command",
		"BUILDKITE_REPO":              ".",
		"BUILDKITE_BRANCH":            "main",
		"BUILDKITE_COMMIT":            "HEAD",
		"BUILDKITE_PIPELINE_PROVIDER": "custom",
		"BUILDKITE_AGENT_NAME":        "smoke",
		"BUILDKITE_ORGANIZATION_SLUG": "demo",
		"BUILDKITE_PIPELINE_SLUG":     "smoke",
	}
	if github {
		env["BUILDKITE_BOOTSTRAP_PHASES"] = "checkout,command"
		env["BUILDKITE_REPO"] = "git@github.com:golang/example.git"
		env["BUILDKITE_BRANCH"] = "master"
		env["BUILDKITE_COMMIT"] = "7f05d217867b2af52b0a28c6d1c91df97e1b5b39"
		// The pinned commit needs no metadata upload to the host-only smoke API.
		env["BUILDKITE_COMMIT_RESOLVED"] = "true"
		prepare := "export GOPROXY=off"
		if cached {
			prepare = `test -n "$GOCACHEPROG"
export GOFLAGS='-race -trimpath'
go mod download github.com/google/uuid@v1.6.0
npm pack --ignore-scripts --silent is-number@7.0.0 --pack-destination /tmp
test -s /tmp/is-number-7.0.0.tgz`
		}
		env["BUILDKITE_COMMAND"] = `set -eu
test "$(git rev-parse HEAD)" = "$BUILDKITE_COMMIT"
cd hello
export GOMAXPROCS=1 GOTOOLCHAIN=local
` + prepare + `
go test -count=1 ./...
go build -o /tmp/hello .
test "$(/tmp/hello Smolkite)" = 'Hello, Smolkite!'
nslookup github.com
if nslookup example.com; then
  echo 'unexpected DNS access to example.com' >&2
  exit 1
fi
` + command
	}
	start := time.Now()
	if err := loopbackJob(launch, env, want, fmt.Sprintf("smoke-x86_64-%d", want)); err != nil {
		return err
	}
	fmt.Printf("smoke: CLI exit %d, API exit %d, elapsed %s\n", want, want, time.Since(start).Round(time.Millisecond))
	return nil
}

func loopbackJob(launch func(string, ...string) error, env map[string]string, want int, marker string) error {
	id := env["BUILDKITE_JOB_ID"]
	var mu sync.Mutex
	var logs bytes.Buffer
	var finish struct {
		Status string `json:"exit_status"`
	}
	path := "/jobs/" + id
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var body io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			reader, err := gzip.NewReader(body)
			if err != nil {
				http.Error(w, "invalid gzip", 400)
				return
			}
			defer reader.Close()
			body = reader
		}
		response := map[string]any{}
		switch r.URL.Path {
		case "/register":
			response = map[string]any{"id": id, "name": "smoke", "access_token": "synthetic-session", "ping_interval": 1, "heartbeat_interval": 30, "job_status_interval": 2}
		case path + "/acquire":
			response = map[string]any{"id": id, "token": "synthetic-job", "state": "accepted", "env": env, "chunks_max_size_bytes": 65536, "chunks_interval_seconds": 1, "log_max_size_bytes": 1000000}
		case path + "/start":
			response = map[string]any{"id": id, "state": "running"}
		case path + "/chunks":
			if _, err := io.Copy(&logs, body); err != nil {
				http.Error(w, "invalid logs", 400)
				return
			}
		case path + "/finish":
			if err := json.NewDecoder(body).Decode(&finish); err != nil {
				http.Error(w, "invalid finish", 400)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(response)
	}))
	err := launch(id, "--endpoint", server.URL+"/", "--token", "synthetic-registration", "--ping-mode", "poll-only")
	server.Close()
	code := 0
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return err
		}
		code = exit.ExitCode()
	}
	if code != want || finish.Status != strconv.Itoa(want) || !bytes.Contains(logs.Bytes(), []byte(marker)) {
		return fmt.Errorf("expected exit %d and guest marker, got CLI %d, API %q, logs:\n%s", want, code, finish.Status, logs.String())
	}
	return nil
}
