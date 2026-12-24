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

const (
	imageTimeout   = 5 * time.Minute
	prepareTimeout = 5 * time.Minute
)

var errNoFallback = errors.New("no safe preparation fallback")

type generation struct {
	name    string
	image   string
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

func (w *worker) selectParent(ctx context.Context, m *mirror, base, job string, config projectConfig, now time.Time) (string, error) {
	if config.Checkout != "snapshot" || config.Prepare == nil {
		return "base", nil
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
		if err := w.discard(ctx, m, p); err != nil {
			return "base", err
		}
	}
	if m.parent == nil {
		p, err := w.buildParent(ctx, m, config.Image, base)
		if err != nil {
			return "base", err
		}
		p.key = key
		p.refresh = now.UTC().Truncate(24 * time.Hour).Add(3 * time.Hour)
		if !p.refresh.After(now) {
			p.refresh = p.refresh.Add(24 * time.Hour)
		}
		m.parent = p
		log.Printf("prepared %s from %.12s as %s", m.Repository, base, p.name)
	}
	if job == "" {
		return m.parent.name, nil // Leave nightly builds on disk until the next job.
	}
	return w.activate(ctx, m, m.parent)
}

// A changed lockfile must not inherit the prepared files or switch distros.
// Keep at most one clean image alongside this project's prepared disk.
func (w *worker) cleanImage(ctx context.Context, m *mirror, image string) (string, error) {
	if p := m.clean; p != nil && p.image != image {
		if err := w.discard(ctx, m, p); err != nil {
			return "", err
		}
	}
	if m.clean == nil {
		name, err := w.newImage(ctx, m, image)
		if err != nil {
			return "", err
		}
		m.clean = &generation{name: name, image: image}
	}
	return w.activate(ctx, m, m.clean)
}

func (w *worker) newImage(ctx context.Context, m *mirror, image string) (string, error) {
	if err := w.parkOthers(ctx, "base"); err != nil {
		return "", err
	}
	name := "parent-" + strings.ToLower(rand.Text())
	setup, cancel := context.WithTimeout(ctx, imageTimeout)
	defer cancel()
	for _, args := range w.imageSteps(name, image, m.Images[image]) {
		if err := w.machine(setup, args...).Run(); err != nil {
			return "", w.failedParent(ctx, name, args[0], err)
		}
	}
	return name, nil
}

func (w *worker) activate(ctx context.Context, m *mirror, p *generation) (string, error) {
	if p.stopped {
		if err := w.parkOthers(ctx, p.name); err != nil {
			return "base", err
		}
		start := [][]string{{"start", "--name", p.name, "--branchable"}}
		if p.image != "" && strings.HasPrefix(w.bin, "/tmp/") {
			// An OCI restart clears /tmp, including hooks for checkouts there.
			start = append(start, w.guestScripts(p.name)...)
		}
		for _, args := range append(start, w.relay(p.name)...) {
			if err := w.machine(ctx, args...).Run(); err != nil {
				return "base", errors.Join(err, w.discard(ctx, m, p))
			}
		}
		p.stopped = false
	}
	return p.name, nil
}

func (w *worker) buildParent(ctx context.Context, m *mirror, image, base string) (*generation, error) {
	// Never train on a job branch, its environment or a previous generation.
	pack := filepath.Join(w.home, "prepare.pack")
	if err := m.pack(ctx, base, pack); err != nil {
		return nil, err
	}
	defer os.Remove(pack)
	source := "base"
	if image != "" {
		var err error
		source, err = w.cleanImage(ctx, m, image)
		if err != nil {
			return nil, fmt.Errorf("%w: clean image: %w", errNoFallback, err)
		}
	} else if err := w.parkOthers(ctx, "base"); err != nil {
		return nil, err
	}

	name := "parent-" + strings.ToLower(rand.Text())
	if err := w.machine(ctx, "branch", "--from", source, "--name", name, "--branchable").Run(); err != nil {
		return nil, w.failedParent(ctx, name, "branch", err)
	}
	if image != "" {
		// A live branch has its own writable disk. Park the clean source
		// before the installer needs RAM, and keep it for cold jobs.
		if err := w.machine(ctx, "stop", "--name", source).Run(); err != nil {
			err = w.failedParent(ctx, name, "stop source", err)
			return nil, errors.Join(errNoFallback, err, w.discard(ctx, m, m.clean))
		}
		m.clean.stopped = true
	}
	if err := w.machine(ctx, "cp", pack, name+":/tmp/prepare.pack").Run(); err != nil {
		return nil, w.failedParent(ctx, name, "cp", err)
	}
	prep, cancel := context.WithTimeout(ctx, prepareTimeout)
	defer cancel()
	if err := w.machine(prep, "exec", "--name", name, "--", "/usr/local/bin/smolkite-prepare", base).Run(); err != nil {
		return nil, w.failedParent(ctx, name, "exec", err)
	}
	// Seal only the disk. Don't branch from the compiler's RAM or daemons.
	if err := w.machine(ctx, "stop", "--name", name).Run(); err != nil {
		return nil, w.failedParent(ctx, name, "stop", err)
	}
	return &generation{name: name, image: image, stopped: true}, nil
}

func (w *worker) failedParent(ctx context.Context, name, step string, err error) error {
	// This VM never became a retained parent. Remember it if deletion fails.
	w.temporary = name
	return errors.Join(fmt.Errorf("prepare %s: %w", step, err), w.dropTemporary(ctx))
}

func (w *worker) discard(ctx context.Context, m *mirror, p *generation) error {
	// A prepared image still depends on its clean source, even when stopped.
	if p == m.clean && m.parent != nil && m.parent.image == p.image {
		if err := w.discard(ctx, m, m.parent); err != nil {
			return err
		}
	}
	if err := w.deleteParent(ctx, p.name); err != nil {
		return err
	}
	if p == m.clean {
		m.clean = nil
	} else {
		m.parent = nil
	}
	return nil
}

func (w *worker) parkOthers(ctx context.Context, keep string) error {
	for _, m := range w.projects {
		for _, p := range []*generation{m.parent, m.clean} {
			if p == nil || p.name == keep || p.stopped {
				continue
			}
			// SmolVM 1.42 can't checkpoint a published socket. A stopped
			// machine retains the disk and socket mapping, not its processes.
			if err := w.machine(ctx, "stop", "--name", p.name).Run(); err != nil {
				log.Printf("stop %s: %v; discarding", p.name, err)
				selected := m.parent != nil && m.parent.name == keep
				if err := w.discard(ctx, m, p); err != nil {
					return err
				}
				if selected && m.parent == nil {
					// Discarding the source also removed the selected branch.
					return errors.Join(errNoFallback, err)
				}
			} else {
				p.stopped = true
			}
		}
	}
	return nil
}

func (w *worker) maintain(ctx context.Context, now time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, imageTimeout+prepareTimeout+2*time.Minute)
	defer cancel()
	// The host post-bootstrap hook removes this only after child cleanup.
	if _, err := os.Stat(filepath.Join(w.home, "parent")); !errors.Is(err, fs.ErrNotExist) {
		if err != nil || w.owner == "" {
			return err
		}
		// A dangling grant proves the agent finished without the hook. An
		// absent grant doesn't: pre-bootstrap creates it after preparation.
		grant := filepath.Join(w.home, "grant-"+w.owner)
		target, err := os.Readlink(grant)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := os.Stat(target); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := os.Remove(grant); err != nil {
			return err
		}
	}
	if err := w.clearJob(ctx); err != nil {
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
		if p != nil && !now.Before(p.refresh) {
			base, err := m.fetch(ctx, m.Branch, "")
			var config projectConfig
			if err == nil {
				config, err = m.config(ctx, base)
			}
			if err == nil {
				_, err = w.selectParent(ctx, m, base, "", config, now)
			}
			if err != nil {
				log.Printf("refresh %s: %v", m.Repository, err)
			}
			if m.parent == p {
				// An expired generation must not survive a removed recipe.
				if err := w.discard(ctx, m, p); err != nil {
					log.Print(err)
				}
			}
			if err := w.parkOthers(ctx, "base"); err != nil {
				log.Print(err)
			}
			return w.trim(ctx) // At most one rebuild per idle tick.
		}
		running := p != nil && !p.stopped || m.clean != nil && !m.clean.stopped
		if running && now.Sub(m.used) >= 10*time.Minute {
			if err := w.parkOthers(ctx, "base"); err != nil {
				log.Print(err)
			}
		}
	}
	return nil
}
