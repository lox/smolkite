package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

type machineInfo struct {
	Name, State string
	Parent      string `json:"parent_machine"`
}

func (w *worker) machines(ctx context.Context) ([]machineInfo, error) {
	data, err := w.machine(ctx, "ls", "--json").Output()
	if err != nil {
		return nil, err
	}
	var machines []machineInfo
	if err := json.Unmarshal(data, &machines); err != nil {
		return nil, err
	}
	if machines == nil {
		return nil, errors.New("missing machine inventory")
	}
	return machines, nil
}

func (w *worker) deleteParent(ctx context.Context, name string, flags ...string) error {
	args := append([]string{"delete", "--name", name, "--force"}, flags...)
	if err := w.machine(ctx, args...).Run(); err != nil {
		// SmolVM also fails delete when a refused branch never existed.
		// Don't start a fallback if the installer could still be running.
		machines, listErr := w.machines(ctx)
		if listErr != nil || slices.ContainsFunc(machines, func(vm machineInfo) bool { return vm.Name == name }) {
			return fmt.Errorf("%w: discard %s: %w", errNoFallback, name, errors.Join(err, listErr))
		}
	}
	return nil
}

// Only run between jobs, in this worker's private HOME. An interrupted CLI
// can leave a child or an unfinished preparation behind after cleanup.
func (w *worker) reconcile(ctx context.Context) error {
	machines, err := w.machines(ctx)
	if err != nil {
		return err
	}
	live := make(map[string]*generation)
	for _, m := range w.projects {
		for _, p := range []*generation{m.parent, m.clean} {
			if p != nil {
				live[p.name] = p
			}
		}
	}
	var base bool
	for _, vm := range machines {
		switch {
		case vm.Name == "base":
			base = vm.State == "running"
		case live[vm.Name] != nil:
			live[vm.Name].stopped = vm.State != "running"
			delete(live, vm.Name)
		case strings.HasPrefix(vm.Name, "bk-") || strings.HasPrefix(vm.Name, "parent-"):
			log.Printf("removing abandoned VM %s", vm.Name)
			if err := w.machine(ctx, "delete", "--name", vm.Name, "--force").Run(); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unknown VM %q in private store", vm.Name)
		}
	}
	if !base {
		return errors.New("base VM is not running")
	}
	for _, m := range w.projects {
		if m.parent != nil && live[m.parent.name] != nil {
			m.parent = nil
		}
		if m.clean != nil && live[m.clean.name] != nil {
			m.clean = nil
		}
	}
	return nil
}

// Each image root owns its prepared branches. Cascade once per root, even
// if the inventory lists a child after the parent that will remove it.
func (w *worker) removeImages(ctx context.Context) error {
	machines, err := w.machines(ctx)
	if err != nil {
		return err
	}
	for _, vm := range machines {
		if vm.Parent == "" && strings.HasPrefix(vm.Name, "parent-") {
			err = errors.Join(err, w.machine(ctx, "delete", "--name", vm.Name, "--force", "--cascade").Run())
		}
	}
	return err
}

func freeGiB(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize) >> 30, nil
}

// Sparse VM images can be many GiB larger than their allocated blocks.
func (w *worker) overBudget() (bool, error) {
	if w.minFreeGiB != 0 {
		free, err := freeGiB(w.home)
		if err != nil || free < w.minFreeGiB {
			return true, err
		}
	}
	if w.storeBytes == 0 {
		return false, nil
	}
	var allocated uint64
	err := filepath.WalkDir(w.home, func(_ string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		allocated += uint64(info.Sys().(*syscall.Stat_t).Blocks) * 512
		if allocated > w.storeBytes {
			return fs.SkipAll
		}
		return nil
	})
	return allocated > w.storeBytes, err
}

// No child may be using a parent while it is being evicted. The base VM,
// pending job pack, external download cache and Garage are never victims.
func (w *worker) trim(ctx context.Context) error {
	projects := slices.SortedFunc(maps.Values(w.projects), func(a, b *mirror) int { return a.used.Compare(b.used) })
	for _, m := range projects {
		if m.used.IsZero() {
			continue
		}
		if over, err := w.overBudget(); err != nil || !over {
			return err
		}
		log.Printf("evicting %s to recover disk space", m.Repository)
		for _, p := range []*generation{m.parent, m.clean} {
			if p != nil {
				if err := w.discard(ctx, m, p); err != nil {
					return err
				}
			}
		}
		if err := os.RemoveAll(m.dir); err != nil {
			return err
		}
		m.used = time.Time{}
	}
	return nil
}
