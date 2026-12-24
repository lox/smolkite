package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// A worker has one serial agent. Its control socket is never mounted in a VM.
type worker struct {
	home, bin              string
	validating             bool
	projects               map[string]*mirror
	machine                func(context.Context, ...string) *exec.Cmd
	mu                     sync.Mutex
	temporary, owner       string
	storeBytes, minFreeGiB uint64
	minMemoryMiB           uint64
	reserveCgroup          bool
	lastSwap               *uint64
	paused                 atomic.Bool
}

func (w *worker) serve() (*http.Server, error) {
	l, err := net.Listen("unix", filepath.Join(w.home, "control.sock"))
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /prepare/{job}", func(res http.ResponseWriter, r *http.Request) {
		var env map[string]string
		if json.NewDecoder(r.Body).Decode(&env) != nil || env["BUILDKITE_JOB_ID"] != r.PathValue("job") {
			http.Error(res, "invalid job", http.StatusBadRequest)
			return
		}
		if err := w.prepare(r.Context(), env); err != nil {
			log.Printf("preparing %s: %v", r.PathValue("job"), err)
			http.Error(res, "job rejected", http.StatusForbidden)
		}
	})
	mux.HandleFunc("POST /finish/{job}", func(res http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.owner != r.PathValue("job") {
			return
		}
		if err := w.dropTemporary(r.Context()); err != nil {
			log.Printf("cleaning up %s: %v", w.owner, err)
			http.Error(res, "cleanup failed", http.StatusInternalServerError)
		}
	})
	srv := &http.Server{Handler: mux, ReadTimeout: 5 * time.Second}
	go func() {
		if err := srv.Serve(l); err != http.ErrServerClosed {
			log.Printf("serving worker socket: %v", err)
		}
	}()
	return srv, nil
}

func (w *worker) prepare(ctx context.Context, env map[string]string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	// A nightly refresh may have held the lock. Budget for Git, one image
	// pull, one recipe and a clean restart from the time we own the slot.
	ctx, cancel := context.WithTimeout(ctx, imageTimeout+prepareTimeout+3*time.Minute)
	defer cancel()
	// The previous job's post-bootstrap hook may have failed or timed out.
	if err := w.clearJob(ctx); err != nil {
		return err
	}
	parent, image := "base", ""
	m := w.projects[env["BUILDKITE_PIPELINE_ID"]]
	if m != nil && (m.TokenFile != "" || env["BUILDKITE_TAG"] == "") {
		start := time.Now()
		m.used = start
		snap, err := m.snapshot(ctx, env, filepath.Join(w.home, "checkout.pack"))
		if err != nil {
			if w.validating || m.TokenFile != "" || env["BUILDKITE_PULL_REQUEST"] == "false" || errors.Is(err, errImage) {
				return err
			}
			// Public PRs could already run with an ordinary guest checkout.
			log.Printf("%s: using ordinary PR checkout: %v", m.Repository, err)
		} else if snap.base != "" {
			image = snap.image
			sha := env["BUILDKITE_COMMIT"]
			log.Printf("snapshot %s %.12s in %s", m.Repository, sha, time.Since(start).Round(time.Millisecond))
			config, err := m.config(ctx, snap.base)
			if image != "" && (err != nil || image != config.Image) {
				return w.prepareTemporary(ctx, m, image, env["BUILDKITE_JOB_ID"])
			}
			if err == nil {
				parent, err = w.selectParent(ctx, m, snap.base, sha, config, time.Now())
			}
			if errors.Is(err, errNoFallback) {
				return err
			}
			if err != nil {
				log.Printf("%s: skipping preparation: %v", m.Repository, err)
				parent = "base"
			}
			if parent == "base" && image != "" {
				parent, err = w.cleanImage(ctx, m, image)
				if err != nil {
					return err
				}
			}
		}
	}
	if err := w.parkOthers(ctx, parent); err != nil {
		return err
	}
	if err := w.trim(ctx); err != nil {
		return err
	}
	if m != nil && m.parent == nil && m.clean == nil {
		if image != "" {
			return errors.New("requested image exceeds worker disk budget")
		}
		parent = "base" // An oversized preparation was itself the last victim.
	}
	return os.WriteFile(filepath.Join(w.home, "parent"), []byte(parent+"\n"), 0600)
}

// Only the default branch owns the retained image and its prepared branch.
// A different image must fit alongside them without triggering eviction.
func (w *worker) prepareTemporary(ctx context.Context, m *mirror, image, job string) error {
	name, err := w.newImage(ctx, m, image)
	if err != nil {
		return err
	}
	w.temporary, w.owner = name, job
	over, err := w.overBudget()
	if err == nil && over {
		err = errors.New("temporary image exceeds worker disk budget")
	}
	if err == nil {
		err = os.WriteFile(filepath.Join(w.home, "parent"), []byte(name+"\n"), 0600)
	}
	if err != nil {
		return errors.Join(err, w.clearJob(ctx))
	}
	return nil
}

func (w *worker) clearJob(ctx context.Context) error {
	for _, file := range []string{"parent", "checkout.pack"} {
		if err := os.Remove(filepath.Join(w.home, file)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return w.dropTemporary(ctx)
}

func (w *worker) dropTemporary(ctx context.Context) error {
	if w.temporary == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	// The agent normally deletes the child first. Include it if that failed.
	if err := w.deleteParent(ctx, w.temporary, "--cascade"); err != nil {
		return err
	}
	w.temporary, w.owner = "", ""
	return nil
}
