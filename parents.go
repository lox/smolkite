package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type generation struct {
	name    string
	key     [32]byte
	refresh time.Time
	stopped bool
}

// Git's tree entries bind path, executable mode and content. Always include
// the recipe itself, even if the inputs list didn't change.
func (m *mirror) inputs(ctx context.Context, sha string, paths []string) ([32]byte, error) {
	var zero [32]byte
	if len(paths) == 0 || len(paths) > 64 {
		return zero, errors.New("prepare.inputs needs 1 to 64 paths")
	}
	args := []string{"--literal-pathspecs", "ls-tree", "-z", sha, "--", ".buildkite/smolkite.yml"}
	for _, path := range paths {
		if !fs.ValidPath(path) || path == "." {
			return zero, errors.New("invalid input path")
		}
		args = append(args, path)
	}
	data, err := m.git(ctx, args...).Output()
	if err != nil || bytes.Count(data, []byte{0}) != 1+len(paths) {
		return zero, errors.New("missing or repeated preparation input")
	}
	for entry := range bytes.SplitSeq(bytes.TrimSuffix(data, []byte{0}), []byte{0}) {
		if !bytes.HasPrefix(entry, []byte("100")) {
			return zero, errors.New("preparation inputs must be regular files")
		}
	}
	return sha256.Sum256(data), nil
}

func (w *worker) selectParent(ctx context.Context, m *mirror, base, job string, now time.Time) (string, error) {
	config, err := m.config(ctx, base)
	if err != nil || config.Checkout != "snapshot" || config.Prepare == nil {
		return "base", err
	}
	key, err := m.inputs(ctx, base, config.Prepare.Inputs)
	if err != nil {
		return "base", err
	}
	if job != "" && job != base {
		other, err := m.inputs(ctx, job, config.Prepare.Inputs)
		if err != nil || other != key {
			return "base", err
		}
	}
	if p := m.parent; p != nil && (p.key != key || !now.Before(p.refresh)) {
		if err := w.discard(ctx, m); err != nil {
			return "base", err
		}
	}
	if m.parent == nil {
		if err := w.parkOthers(ctx, "base"); err != nil {
			return "base", err
		}
		if err := w.buildParent(ctx, m, base, key, now); err != nil {
			return "base", err
		}
	}
	p := m.parent
	if job == "" {
		return p.name, nil // Leave nightly builds on disk until the next job.
	}
	if p.stopped {
		if err := w.parkOthers(ctx, p.name); err != nil {
			return "base", err
		}
		start := [][]string{{"start", "--name", p.name, "--branchable"}}
		for _, args := range append(start, relay(p.name)...) {
			if err := w.machine(ctx, args...).Run(); err != nil {
				return "base", errors.Join(err, w.discard(ctx, m))
			}
		}
		p.stopped = false
	}
	return p.name, nil
}

func (w *worker) buildParent(ctx context.Context, m *mirror, base string, key [32]byte, now time.Time) error {
	// Never train on a job branch, its environment or a previous generation.
	pack := filepath.Join(w.home, "prepare.pack")
	if err := m.pack(ctx, base, pack); err != nil {
		return err
	}
	defer os.Remove(pack)
	name := "parent-" + strings.ToLower(rand.Text())
	prep, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	for _, args := range [][]string{
		{"branch", "--from", "base", "--name", name, "--branchable"},
		{"cp", pack, name + ":/tmp/prepare.pack"},
		{"exec", "--name", name, "--", "/usr/local/bin/smolkite-prepare", base},
		// Seal only the disk. Don't branch from the compiler's RAM or daemons.
		{"stop", "--name", name},
	} {
		if err := w.machine(prep, args...).Run(); err != nil {
			cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
			defer stop()
			return errors.Join(fmt.Errorf("prepare %s: %w", args[0], err), w.machine(cleanup, "delete", "--name", name, "--force").Run())
		}
	}
	night := now.UTC().Truncate(24 * time.Hour).Add(3 * time.Hour)
	if !night.After(now) {
		night = night.Add(24 * time.Hour)
	}
	m.parent = &generation{name: name, key: key, refresh: night, stopped: true}
	log.Printf("prepared %s from %.12s as %s", m.Repository, base, name)
	return nil
}

func (w *worker) discard(ctx context.Context, m *mirror) error {
	if err := w.machine(ctx, "delete", "--name", m.parent.name, "--force").Run(); err != nil {
		return fmt.Errorf("discard %s: %w", m.parent.name, err)
	}
	m.parent = nil
	return nil
}

func (w *worker) parkOthers(ctx context.Context, keep string) error {
	for _, m := range w.projects {
		p := m.parent
		if p == nil || p.name == keep || p.stopped {
			continue
		}
		// SmolVM 1.42 can't checkpoint a published socket. A stopped
		// machine retains the disk and socket mapping, not its processes.
		if err := w.machine(ctx, "stop", "--name", p.name).Run(); err != nil {
			log.Printf("stop %s: %v; discarding", p.name, err)
			if err := w.discard(ctx, m); err != nil {
				return err
			}
		} else {
			p.stopped = true
		}
	}
	return nil
}

func (w *worker) maintain(ctx context.Context, now time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	// The host post-bootstrap hook removes this only after child cleanup.
	if _, err := os.Stat(filepath.Join(w.home, "parent")); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := w.reconcile(ctx); err != nil {
		return err
	}
	if err := w.trim(ctx); err != nil {
		return err
	}
	if w.paused.Load() {
		return w.parkOthers(ctx, "base")
	}
	for _, m := range w.projects {
		p := m.parent
		if p == nil {
			continue
		}
		if !now.Before(p.refresh) {
			base, err := m.fetch(ctx, m.Branch, "")
			if err == nil {
				_, err = w.selectParent(ctx, m, base, "", now)
			}
			if err != nil {
				log.Printf("refresh %s: %v", m.Repository, err)
			}
			if m.parent == p {
				// An expired generation must not survive a removed recipe.
				if err := w.discard(ctx, m); err != nil {
					log.Print(err)
				}
			}
			if err := w.parkOthers(ctx, "base"); err != nil {
				log.Print(err)
			}
			return w.trim(ctx) // At most one rebuild per idle tick.
		}
		if !p.stopped && now.Sub(m.used) >= 10*time.Minute {
			if err := w.parkOthers(ctx, "base"); err != nil {
				log.Print(err)
			}
		}
	}
	return nil
}
