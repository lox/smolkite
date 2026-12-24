package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStoreBudget(t *testing.T) {
	home := t.TempDir()
	now := time.Now()
	w := worker{home: home, projects: map[string]*mirror{}}
	for i, name := range []string{"older", "recent"} {
		dir := filepath.Join(home, name)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "pack"), make([]byte, 64<<10), 0600); err != nil {
			t.Fatal(err)
		}
		w.projects[name] = &mirror{dir: dir, used: now.Add(time.Duration(i) * time.Minute),
			parent: &generation{name: "parent-" + name, stopped: true, refresh: now.Add(time.Hour)}}
	}
	// The guest's virtual capacity is not the space it occupies on the host.
	sparse := filepath.Join(home, "sparse")
	if err := os.WriteFile(sparse, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(sparse, 8<<30); err != nil {
		t.Fatal(err)
	}
	var deleted []string
	w.machine = func(ctx context.Context, args ...string) *exec.Cmd {
		if args[0] != "delete" {
			t.Fatalf("unexpected machine command: %v", args)
		}
		deleted = append(deleted, args[2])
		return exec.CommandContext(ctx, "true")
	}
	w.storeBytes = 112 << 10
	if err := os.WriteFile(filepath.Join(home, "parent"), []byte("parent-older\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := w.maintain(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 0 {
		t.Fatal("evicted while a job owned the slot")
	}
	if err := os.Remove(filepath.Join(home, "parent")); err != nil {
		t.Fatal(err)
	}
	if err := w.trim(t.Context()); err != nil {
		t.Fatal(err)
	}
	if strings.Join(deleted, ",") != "parent-older" || w.projects["older"].parent != nil || w.projects["recent"].parent == nil {
		t.Fatalf("evicted %v, wanted only the oldest parent", deleted)
	}
	if _, err := os.Stat(filepath.Join(home, "older")); !os.IsNotExist(err) {
		t.Fatalf("mirror survived: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "recent", "pack")); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverAbandonedMachines(t *testing.T) {
	w := worker{home: t.TempDir(), projects: map[string]*mirror{
		"a": {parent: &generation{name: "parent-a"}, clean: &generation{name: "parent-cold-a"}},
		"b": {parent: &generation{name: "parent-b"}, clean: &generation{name: "parent-cold-b"}},
	}}
	var deleted []string
	w.machine = func(ctx context.Context, args ...string) *exec.Cmd {
		switch args[0] {
		case "ls":
			return exec.CommandContext(ctx, "echo", `[{"name":"base","state":"running"},{"name":"parent-b","state":"stopped"},
				{"name":"parent-cold-a","state":"stopped"},{"name":"bk-crashed"},{"name":"parent-unfinished"}]`)
		case "delete":
			deleted = append(deleted, args[2])
			return exec.CommandContext(ctx, "true")
		default:
			t.Fatalf("unexpected command %v", args)
			return nil
		}
	}
	if err := w.reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	if strings.Join(deleted, ",") != "bk-crashed,parent-unfinished" || w.projects["a"].parent != nil || w.projects["b"].parent == nil || !w.projects["b"].parent.stopped {
		t.Fatalf("wrong inventory after deleting %v", deleted)
	}
	if w.projects["b"].clean != nil || w.projects["a"].clean == nil || !w.projects["a"].clean.stopped {
		t.Fatal("missing or stopped clean images were not reconciled")
	}
	w.machine = func(ctx context.Context, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "echo", `[{"name":"base","state":"stopped"}]`)
	}
	if err := w.maintain(t.Context(), time.Now()); err == nil {
		t.Fatal("unusable base did not trigger recovery")
	}
}

func TestRemoveImages(t *testing.T) {
	var deleted []string
	w := worker{machine: func(ctx context.Context, args ...string) *exec.Cmd {
		if args[0] == "ls" {
			return exec.CommandContext(ctx, "echo", `[
				{"name":"parent-clean","parent_machine":null},
				{"name":"parent-warm","parent_machine":"parent-clean"},
				{"name":"bk-crashed","parent_machine":"parent-warm"},
				{"name":"parent-incomplete","parent_machine":null}]`)
		}
		deleted = append(deleted, strings.Join(args, " "))
		return exec.CommandContext(ctx, "true")
	}}
	if err := w.removeImages(t.Context()); err != nil {
		t.Fatal(err)
	}
	if strings.Join(deleted, ",") != "delete --name parent-clean --force --cascade,delete --name parent-incomplete --force --cascade" {
		t.Fatalf("expected one cascade per image root, got %v", deleted)
	}
}
