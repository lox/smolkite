// Command smolkite runs command-only Buildkite jobs in disposable SmolVM branches.
package main

import (
	"context"
	"encoding/json"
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

func main() {
	smoke := flag.Bool("smoke", false, "run two offline jobs against a loopback API")
	job := flag.String("job", "", "acquire only this Buildkite job ID on the default queue")
	token := flag.String("token-file", "", "absolute path to a Buildkite registration token")
	flag.Parse()
	offline := *smoke && *job == "" && *token == ""
	live := !*smoke && *job != "" && filepath.IsAbs(*token)
	if flag.NArg() != 0 || !(offline || live) {
		flag.Usage()
		os.Exit(2)
	}
	exe, err := os.Executable()
	if err == nil {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		err = run(ctx, filepath.Dir(exe), *job, *token)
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

func run(ctx context.Context, dir, job, token string) (result error) {
	// A fresh HOME keeps both the executor and the parent in a private VM store.
	home, err := os.MkdirTemp("", "smolkite-")
	if err != nil {
		return err
	}
	runtime := filepath.Join(dir, "runtime")
	agent := filepath.Join(dir, "buildkite-agent")
	command := func(ctx context.Context, path string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, path, args...)
		cmd.Dir = home
		cmd.Env = []string{"HOME=" + home, "PATH=" + runtime + ":/usr/bin:/bin", "TMPDIR=" + home}
		cmd.Stderr = os.Stderr
		cmd.WaitDelay = 3 * time.Second
		return cmd
	}
	machine := func(ctx context.Context, args ...string) *exec.Cmd {
		return command(ctx, filepath.Join(runtime, "smolvm"), append([]string{"machine"}, args...)...)
	}
	check := func(ctx context.Context, want int) error {
		data, err := machine(ctx, "ls", "--json").Output()
		if err != nil {
			return err
		}
		var machines []struct{ Name string }
		if err := json.Unmarshal(data, &machines); err != nil {
			return err
		}
		if machines == nil || len(machines) != want || want == 1 && machines[0].Name != "base" {
			return fmt.Errorf("unexpected machines: %v", machines)
		}
		return nil
	}
	if err := machine(ctx, "create", "--name", "base", "--cpus", "1", "--mem", "512", "--storage", "1", "--overlay", "1").Run(); err != nil {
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
	for _, args := range [][]string{
		{"update", "--name", "base", "--no-net"},
		{"start", "--name", "base", "--branchable"},
		{"cp", "--mode", "755", agent, "base:/usr/local/bin/buildkite-agent"},
	} {
		if err := machine(ctx, args...).Run(); err != nil {
			return fmt.Errorf("machine %s: %w", args[0], err)
		}
	}
	launch := func(id string, extra ...string) error {
		args := []string{
			"start", "--acquire-job", id, "--reflect-exit-status", "--tags", "queue=default",
			"--build-path", "/tmp/builds", "--shell", "/bin/sh -ec", "--sockets-path", filepath.Join(home, "s"),
			"--experiment", "smolvm-executor", "--executor", "smolvm", "--executor-smolvm-parent", "base",
		}
		cmd := command(ctx, agent, append(args, extra...)...)
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
		cmd.WaitDelay = 15 * time.Second
		cmd.Stdout = os.Stdout
		return cmd.Run()
	}
	if job != "" {
		if err := launch(job, "--token", "file://"+token); err != nil {
			return err
		}
		return check(ctx, 1)
	}
	for _, status := range []int{0, 42} {
		if err := smokeJob(launch, status); err != nil {
			return err
		}
		if err := check(ctx, 1); err != nil {
			return err
		}
	}
	return nil
}
