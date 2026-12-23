package main

import "path/filepath"

func (w *worker) cacheArgs() []string {
	if w.validating {
		return nil
	}
	return []string{
		"--mount-socket", filepath.Join(w.home, "cache.sock") + ":/run/content-cache.sock",
		"--env", "GOPROXY=http://127.0.0.1:8080/goproxy",
		"--env", "NPM_CONFIG_REGISTRY=http://127.0.0.1:8080/npm/",
	}
}

func (w *worker) relay(name string) [][]string {
	if w.validating {
		return nil
	}
	return [][]string{
		{"exec", "--name", name, "--detach", "--", "socat", "TCP4-LISTEN:8080,bind=127.0.0.1,reuseaddr,fork", "UNIX-CONNECT:/run/content-cache.sock"},
		{"exec", "--name", name, "--", "sh", "-ec", `for i in 1 2 3 4 5; do
  wget -T 2 -qO /dev/null http://127.0.0.1:8080/health && exit 0
  sleep 0.2
done
echo 'content-cache unavailable' >&2; exit 1`},
	}
}

// The executor passes the host's absolute BUILDKITE_HOOKS_PATH to bootstrap.
// Populate that path in the guest with guest hooks only.
func (w *worker) guestScripts(name string) [][]string {
	scripts := filepath.Join(w.bin, "..", "scripts")
	hooks := filepath.Join(scripts, "hooks")
	return [][]string{
		{"exec", "--name", name, "--", "mkdir", "-p", hooks},
		{"cp", "--mode", "755", filepath.Join(scripts, "guest-hooks/pre-checkout"), name + ":" + hooks + "/pre-checkout"},
		{"cp", "--mode", "755", filepath.Join(scripts, "guest-hooks/pre-command"), name + ":" + hooks + "/pre-command"},
		{"cp", "--mode", "755", filepath.Join(scripts, "guest-hooks/post-command"), name + ":" + hooks + "/post-command"},
		{"cp", "--mode", "755", filepath.Join(scripts, "guest-setup"), name + ":/usr/local/bin/smolkite-setup"},
		{"cp", "--mode", "755", filepath.Join(scripts, "guest-prepare"), name + ":/usr/local/bin/smolkite-prepare"},
		{"cp", "--mode", "755", filepath.Join(scripts, "garage-cache"), name + ":/usr/local/bin/garage-cache"},
	}
}

// Use an independent disk for each clean or prepared image. In particular a
// refresh doesn't need to start a second project VM alongside its installer.
func (w *worker) imageSteps(name, alias, ref string) [][]string {
	// OCI layers and writes live on storage, not the Alpine overlay.
	create := []string{"create", "--name", name, "--image", ref, "--user", "0", "--workdir", "/", "--env", "HOME=/root",
		"--block-private", "--cpus", "4", "--mem", "2048", "--storage", "8", "--overlay", "4"}
	create = append(create, w.cacheArgs()...)
	// Don't launch the image's own entrypoint or service on start or restart.
	create = append(create, "--", "/bin/sh", "-c", "exec tail -f /dev/null")
	steps := [][]string{
		create,
		{"start", "--name", name, "--branchable"},
		{"exec", "--name", name, "--", "/bin/sh", "-ec", `for tool in bash git socat wget; do command -v "$tool" >/dev/null || { echo "missing $tool in image" >&2; exit 1; }; done
/usr/bin/python3 -I -c 'import yaml'
mkdir -p /usr/local/bin /opt/smolkite
rm -f /opt/smolkite/prepared
printf '%s\n' "$1" > /opt/smolkite/image`, "sh", alias},
		{"cp", "--mode", "755", filepath.Join(w.bin, "content-cache"), name + ":/usr/local/bin/content-cache"},
		{"cp", "--mode", "755", filepath.Join(w.bin, "buildkite-agent"), name + ":/usr/local/bin/buildkite-agent"},
	}
	steps = append(steps, w.guestScripts(name)...)
	return append(steps, w.relay(name)...)
}
