package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJobLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name, fail, calls string
		github            bool
	}{
		{"offline", "", "create update start cp agent ls delete ls", false},
		{"start", "start", "create update start delete ls", false},
		{"agent", "agent", "create update start cp agent delete ls", false},
		{"leak", "leak", "create update start cp agent ls delete ls", false},
		{"github", "", "create start exec exec cp agent ls delete ls", true},
		{"worker", "", "create start exec exec cp agent ls delete ls", true},
		{"public", "", "create start exec exec cp agent ls delete ls", true},
		{"packages", "exec", "create start exec delete ls", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			log := filepath.Join(dir, "calls")
			token := filepath.Join(dir, "token")
			if err := os.WriteFile(token, []byte("synthetic"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("BUILDKITE_AGENT_TOKEN", "not-for-subprocesses")
			script := `#!/bin/sh
set -eu
test -z "${BUILDKITE_AGENT_TOKEN-}"
op=$2
if [ "$1" = start ]; then op=agent; fi
echo "$op" >> 'LOG'
if [ "$op" = 'FAIL' ]; then exit 23; fi
case "$op" in
update) test "$5" = --no-net ;;
agent)
  case " $* " in *' --token file://TOKEN '*) ;; *) exit 4;; esac
  if [ 'MODE' = worker ] || [ 'MODE' = public ]; then
    case " $* " in *--acquire-job*|*--reflect-exit-status*|*default*) exit 6;; esac
    case " $* " in *' --queue ovh '*) ;; *) exit 7;; esac
  else
    case " $* " in *' --acquire-job demo --reflect-exit-status '*) ;; *) exit 8;; esac
  fi
  if [ -n 'POLICY' ]; then
    case " $* " in *' --no-pty --no-git-submodules --no-ssh-keyscan '*) ;; *) exit 5;; esac
  fi ;;
create)
  test "$*" = 'machine create --name base --cpus 1 --mem 512 --storage 1 --overlay 1POLICY'
  touch "$HOME/parent" ;;
exec)
  if [ -f "$HOME/packages" ]; then
    test "$*" = 'machine exec --name base -- git config --system url.https://github.com/.insteadOf git@github.com:'
  else
    test "$*" = 'machine exec --name base -- apk add --no-cache git go'
    touch "$HOME/packages"
  fi ;;
delete) rm "$HOME/parent" ;;
ls) if [ ! -f "$HOME/parent" ]; then echo '[]'; elif [ 'FAIL' = leak ]; then echo '[{"name":"base"},{"name":"child"}]'; else echo '[{"name":"base"}]'; fi ;;
esac
`
			policy := ""
			if tc.name == "public" {
				policy = " --block-private"
			} else if tc.github {
				policy = " --block-private --allow-host-pattern github.com --allow-host-pattern dl-cdn.alpinelinux.org"
			}
			script = strings.NewReplacer("LOG", log, "FAIL", tc.fail, "MODE", tc.name, "POLICY", policy, "file://TOKEN", "file://"+token).Replace(script)
			if err := os.Mkdir(filepath.Join(dir, "runtime"), 0700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"runtime/smolvm", "buildkite-agent"} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
			}
			job, queue := "demo", ""
			if tc.name == "worker" || tc.name == "public" {
				job, queue = "", "ovh"
			}
			err := run(t.Context(), dir, options{job: job, queue: queue, token: token, github: tc.github, public: tc.name == "public"})
			if (err != nil) != (tc.fail != "") {
				t.Fatalf("unexpected error: %v", err)
			}
			data, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(strings.Fields(string(data)), " "); got != tc.calls {
				t.Fatalf("got %q, want %q", got, tc.calls)
			}
		})
	}
}
