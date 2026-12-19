package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJobLifecycle(t *testing.T) {
	for _, tc := range []struct{ fail, calls string }{
		{"", "create update start cp agent ls delete ls"},
		{"start", "create update start delete ls"},
		{"agent", "create update start cp agent delete ls"},
		{"leak", "create update start cp agent ls delete ls"},
	} {
		t.Run("fail_"+tc.fail, func(t *testing.T) {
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
agent) case " $* " in *' --acquire-job demo '*' --token file://TOKEN '*) ;; *) exit 4;; esac ;;
create) touch "$HOME/parent" ;;
delete) rm "$HOME/parent" ;;
ls) if [ ! -f "$HOME/parent" ]; then echo '[]'; elif [ 'FAIL' = leak ]; then echo '[{"name":"base"},{"name":"child"}]'; else echo '[{"name":"base"}]'; fi ;;
esac
`
			script = strings.NewReplacer("LOG", log, "FAIL", tc.fail, "file://TOKEN", "file://"+token).Replace(script)
			if err := os.Mkdir(filepath.Join(dir, "runtime"), 0700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"runtime/smolvm", "buildkite-agent"} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
			}
			err := run(t.Context(), dir, "demo", token)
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
