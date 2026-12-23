// Command smolkite runs Buildkite jobs in disposable SmolVM branches.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

type options struct {
	job, queue, token, projects           string
	github, public, reserveCgroup         bool
	cachePort                             int
	minMemoryMiB, minFreeGiB, maxStoreGiB uint64
}

func main() {
	var opt options
	smoke := flag.Bool("smoke", false, "run test jobs against a loopback API")
	flag.BoolVar(&opt.github, "github", false, "install Git and Go and allow guest access to github.com and dl-cdn.alpinelinux.org")
	flag.BoolVar(&opt.public, "public-network", false, "allow public internet on a trusted queue, still blocking private and host addresses")
	flag.IntVar(&opt.cachePort, "cache-port", 0, "host loopback port of a dedicated content-cache server (requires --github)")
	flag.StringVar(&opt.job, "job", "", "acquire only this Buildkite job ID on the default queue")
	flag.StringVar(&opt.queue, "queue", "", "run one persistent worker on this queue")
	flag.StringVar(&opt.token, "token-file", "", "absolute path to a Buildkite registration token")
	flag.StringVar(&opt.projects, "projects", "", "host JSON file mapping pipeline IDs to GitHub repositories (requires --queue and --cache-port)")
	flag.Uint64Var(&opt.minMemoryMiB, "min-memory-mib", 0, "drain below this much available host memory or on swap activity (requires --queue)")
	flag.BoolVar(&opt.reserveCgroup, "reserve-cgroup-headroom", false, "also leave room for this worker to grow to its cgroup v2 memory.max (requires --min-memory-mib)")
	flag.Uint64Var(&opt.minFreeGiB, "min-free-gib", 0, "drain below this much free space on the worker filesystem (requires --queue)")
	flag.Uint64Var(&opt.maxStoreGiB, "max-store-gib", 0, "evict project parents and mirrors above this soft disk budget (requires --projects)")
	flag.Parse()
	local := *smoke && opt.job == "" && opt.queue == "" && opt.token == ""
	single := opt.job != "" && opt.queue == ""
	persistent := opt.queue != "" && opt.job == ""
	live := !*smoke && (single || persistent) && filepath.IsAbs(opt.token)
	if flag.NArg() != 0 || !(local || live) || opt.cachePort < 0 || opt.cachePort > 65535 || (opt.cachePort != 0 && !opt.github) ||
		(!persistent && (opt.minMemoryMiB != 0 || opt.minFreeGiB != 0)) || (opt.reserveCgroup && opt.minMemoryMiB == 0) ||
		(opt.maxStoreGiB != 0 && (opt.projects == "" || opt.maxStoreGiB >= 1<<34)) ||
		(opt.public && (!persistent || !opt.github)) || (opt.projects != "" && (!persistent || opt.cachePort == 0)) {
		flag.Usage()
		os.Exit(2)
	}
	exe, err := os.Executable()
	if err == nil {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		err = run(ctx, filepath.Dir(exe), opt)
		stop()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "smolkite:", err)
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() > 0 {
			os.Exit(exit.ExitCode())
		}
		os.Exit(1)
	}
}

func run(service context.Context, dir string, opt options) (result error) {
	ctx, fail := context.WithCancelCause(service)
	defer fail(nil)
	github, public, cachePort, queue := opt.github, opt.public, opt.cachePort, opt.queue
	// A fresh HOME keeps both the executor and the parent in a private VM store.
	home, err := os.MkdirTemp("", "smolkite-")
	if err != nil {
		return err
	}
	runtime := filepath.Join(dir, "runtime")
	agent := filepath.Join(dir, "buildkite-agent")
	scripts := filepath.Join(dir, "..", "scripts")
	hooks := filepath.Join(scripts, "hooks")
	parent, agentPath := "base", runtime
	w := worker{
		home: home, minFreeGiB: opt.minFreeGiB, storeBytes: opt.maxStoreGiB << 30,
		minMemoryMiB: opt.minMemoryMiB, reserveCgroup: opt.reserveCgroup,
	}
	if opt.projects != "" {
		w.projects, err = readProjects(opt.projects, filepath.Join(home, "mirrors"))
		if err != nil {
			return errors.Join(err, os.RemoveAll(home))
		}
		parent, agentPath = "smolkite", filepath.Join(scripts, "executor")
	}
	command := func(ctx context.Context, path string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, path, args...)
		cmd.Dir = home
		cmd.Env = []string{"HOME=" + home, "PATH=" + agentPath + ":/usr/bin:/bin", "TMPDIR=" + home}
		cmd.Stderr = os.Stderr
		cmd.WaitDelay = 3 * time.Second
		return cmd
	}
	machine := func(ctx context.Context, args ...string) *exec.Cmd {
		return command(ctx, filepath.Join(runtime, "smolvm"), append([]string{"machine"}, args...)...)
	}
	w.machine = machine
	host := os.DirFS("/")
	cold := func() error { return w.capacity(host, false) }
	if err := w.waitForCapacity(ctx, cold); err != nil {
		if queue != "" && errors.Is(err, context.Canceled) {
			return os.RemoveAll(home)
		}
		return errors.Join(err, os.RemoveAll(home))
	}
	check := func(ctx context.Context, want int) error {
		machines, err := w.machines(ctx)
		if err != nil {
			return err
		}
		if len(machines) != want || want == 1 && machines[0].Name != "base" {
			return fmt.Errorf("unexpected machines: %v", machines)
		}
		return nil
	}
	create := []string{"create", "--name", "base"}
	if cachePort != 0 {
		socket := filepath.Join(home, "cache.sock")
		server, err := serveCache(socket, cachePort, queue == "")
		if err != nil {
			return errors.Join(err, os.RemoveAll(home))
		}
		defer server.Close()
		cpus, overlay := "2", "4"
		if queue != "" {
			cpus, overlay = "4", "8"
			if !public {
				create = append(create, "--allow-host-pattern", "agent-edge.buildkite.com", "--allow-host-pattern", "agent.buildkite.com")
			}
		}
		create = append(create, "--cpus", cpus, "--mem", "2048", "--storage", "4", "--overlay", overlay,
			"--mount-socket", socket+":/run/content-cache.sock",
			"--env", "GOPROXY=http://127.0.0.1:8080/goproxy",
			"--env", "NPM_CONFIG_REGISTRY=http://127.0.0.1:8080/npm/")
		if queue == "" {
			create = append(create, "--env", "GOCACHEPROG=/usr/local/bin/content-cache cacheprog --server http://127.0.0.1:8080")
		} else {
			create = append(create, "--env", "MISE_DATA_DIR=/opt/mise", "--env", "MISE_CACHE_DIR=/tmp/mise-cache")
			if !public {
				create = append(create, "--env", "MISE_OFFLINE=1")
			}
		}
	} else {
		create = append(create, "--cpus", "1", "--mem", "512", "--storage", "1", "--overlay", "1")
	}
	if public {
		create = append(create, "--block-private")
	} else if github {
		create = append(create, "--block-private", "--allow-host-pattern", "github.com", "--allow-host-pattern", "dl-cdn.alpinelinux.org")
	}
	if err := machine(ctx, create...).Run(); err != nil {
		return errors.Join(fmt.Errorf("create parent: %w", err), os.RemoveAll(home))
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		err := machine(cleanup, "delete", "--name", "base", "--force", "--cascade").Run()
		if err == nil {
			err = check(cleanup, 0)
		}
		if err != nil {
			result = errors.Join(result, fmt.Errorf("cleanup failed; inspect %s: %w", home, err))
			return
		}
		result = errors.Join(result, os.RemoveAll(home))
	}()
	var setup [][]string
	if !github {
		setup = append(setup, []string{"update", "--name", "base", "--no-net"})
	}
	setup = append(setup, []string{"start", "--name", "base", "--branchable"})
	if github {
		install := []string{"exec", "--name", "base", "--", "apk", "add", "--no-cache", "git"}
		switch {
		case cachePort == 0:
			install = append(install, "go")
		case queue != "":
			install = append(install, "bash", "build-base", "coreutils", "curl", "socat", "py3-yaml")
		default:
			install = append(install, "go", "bash", "build-base", "coreutils", "nodejs", "npm", "socat")
		}
		setup = append(setup, install)
		setup = append(setup, []string{"exec", "--name", "base", "--", "git", "config", "--system", "url.https://github.com/.insteadOf", "git@github.com:"})
	}
	if cachePort != 0 {
		setup = append(setup, []string{"cp", "--mode", "755", filepath.Join(dir, "content-cache"), "base:/usr/local/bin/content-cache"})
		if queue != "" {
			// The executor passes the host's absolute BUILDKITE_HOOKS_PATH to
			// bootstrap. Populate that path in the guest with guest hooks only.
			setup = append(setup,
				[]string{"exec", "--name", "base", "--", "mkdir", "-p", hooks},
				[]string{"cp", "--mode", "755", filepath.Join(scripts, "guest-hooks/pre-checkout"), "base:" + hooks + "/pre-checkout"},
				[]string{"cp", "--mode", "755", filepath.Join(scripts, "guest-hooks/pre-command"), "base:" + hooks + "/pre-command"},
				[]string{"cp", "--mode", "755", filepath.Join(scripts, "guest-hooks/post-command"), "base:" + hooks + "/post-command"},
				[]string{"cp", "--mode", "755", filepath.Join(scripts, "guest-setup"), "base:/usr/local/bin/smolkite-setup"},
				[]string{"cp", "--mode", "755", filepath.Join(scripts, "guest-prepare"), "base:/usr/local/bin/smolkite-prepare"},
				[]string{"cp", "--mode", "755", filepath.Join(scripts, "garage-cache"), "base:/usr/local/bin/garage-cache"},
				[]string{"cp", filepath.Join(dir, "guest-tools.tar.gz"), "base:/tmp/guest-tools.tar.gz"},
				[]string{"exec", "--name", "base", "--", "sh", "-ec", "tar xzf /tmp/guest-tools.tar.gz -C / && rm /tmp/guest-tools.tar.gz && mise --version"})
		}
	}
	setup = append(setup, []string{"cp", "--mode", "755", agent, "base:/usr/local/bin/buildkite-agent"})
	if opt.projects != "" {
		// Release the memory dirtied unpacking tools before preparing a project.
		setup = append(setup, []string{"exec", "--name", "base", "--", "sync"},
			[]string{"stop", "--name", "base"}, []string{"start", "--name", "base", "--branchable"})
	}
	if cachePort != 0 {
		setup = append(setup, relay("base")...)
	}
	for _, args := range setup {
		if err := machine(ctx, args...).Run(); err != nil {
			return fmt.Errorf("machine %s: %w", args[0], err)
		}
	}
	if opt.projects != "" {
		srv, err := w.serve()
		if err != nil {
			return err
		}
		idle, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			ticker := time.NewTicker(time.Minute)
			defer ticker.Stop()
			for {
				select {
				case now := <-ticker.C:
					tick, cancel := context.WithTimeout(idle, 7*time.Minute)
					err := w.maintain(tick, now)
					cancel()
					if err != nil {
						fail(fmt.Errorf("worker maintenance: %w", err))
						return
					}
				case <-idle.Done():
					return
				}
			}
		}()
		defer func() {
			stop()
			srv.Close()
			<-done
		}()
	}
	launch := func(id string, extra ...string) error {
		args := []string{
			"start",
			"--build-path", "/tmp/builds", "--shell", "/bin/sh -ec", "--sockets-path", filepath.Join(home, "s"),
			"--experiment", "smolvm-executor", "--executor", "smolvm", "--executor-smolvm-parent", parent,
		}
		if queue != "" {
			args = append(args, "--queue", queue)
			if cachePort != 0 {
				args = append(args, "--hooks-path", hooks, "--experiment", "post-bootstrap-hook")
			}
		} else {
			args = append(args, "--acquire-job", id, "--reflect-exit-status", "--tags", "queue=default")
		}
		if github {
			args = append(args, "--no-pty", "--no-git-submodules", "--no-ssh-keyscan")
		}
		args = append(args, extra...)
		start := func(session context.Context) error {
			cmd := command(session, agent, args...)
			if opt.projects != "" {
				cmd.Env = append(cmd.Env, "SMOLKITE_WORKER=1")
			}
			cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
			cmd.WaitDelay = 15 * time.Second
			if queue != "" {
				cmd.WaitDelay = 0 // Let the active job finish before cleanup.
			}
			cmd.Stdout = os.Stdout
			return cmd.Run()
		}
		if opt.minMemoryMiB != 0 || opt.minFreeGiB != 0 {
			warm := func() error { return w.capacity(host, true) }
			return w.supervise(ctx, warm, start)
		}
		return start(ctx)
	}
	if opt.token != "" {
		if err := launch(opt.job, "--token", "file://"+opt.token); err != nil {
			if queue != "" && errors.Is(err, context.Canceled) {
				if service.Err() == nil {
					return context.Cause(ctx) // Failed maintenance, not a service stop.
				}
				return nil // The agent drained and exited successfully on SIGTERM.
			}
			return err
		}
		if opt.projects != "" {
			return nil // The deferred cascade also removes stopped project parents.
		}
		return check(ctx, 1)
	}
	for _, status := range []int{0, 42} {
		if err := smokeJob(launch, status, github, cachePort != 0); err != nil {
			return err
		}
		if err := check(ctx, 1); err != nil {
			return err
		}
	}
	return nil
}

func relay(name string) [][]string {
	return [][]string{
		{"exec", "--name", name, "--detach", "--", "socat", "TCP4-LISTEN:8080,bind=127.0.0.1,reuseaddr,fork", "UNIX-CONNECT:/run/content-cache.sock"},
		{"exec", "--name", name, "--", "sh", "-ec", `for i in 1 2 3 4 5; do
  wget -T 2 -qO /dev/null http://127.0.0.1:8080/health && exit 0
  sleep 0.2
done
echo 'content-cache unavailable' >&2; exit 1`},
	}
}
