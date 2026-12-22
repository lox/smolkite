package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestHostCapacity(t *testing.T) {
	proc := t.TempDir()
	write := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(proc, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	w := worker{home: proc, minMemoryMiB: 4096}
	write("vmstat", "pswpin 3333\npswpout 0\n")
	write("meminfo", "MemAvailable: 4194303 kB\n")
	if err := w.capacity(proc); err == nil {
		t.Fatal("accepted below floor")
	}
	write("meminfo", "MemFree: 128 kB\nMemAvailable: 4194304 kB\n")
	if err := w.capacity(proc); err != nil {
		t.Fatal(err)
	}
	write("vmstat", fmt.Sprintf("pswpin 3333\npswpout %d\n", (10<<20)/os.Getpagesize()))
	if err := w.capacity(proc); err == nil {
		t.Fatal("ignored 10 MiB of recent swap traffic")
	}
	if err := w.capacity(proc); err != nil {
		t.Fatalf("historical swap prevented recovery: %v", err)
	}
	w.minFreeGiB = 1 << 40
	if err := w.capacity(proc); err == nil {
		t.Fatal("ignored disk floor")
	}
	w.minFreeGiB = 0
	write("meminfo", "MemTotal: 99999999 kB\n")
	if err := w.capacity(proc); err == nil {
		t.Fatal("used total instead of available memory")
	}
}

func TestAgentDrainAndResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		var w worker
		var ready atomic.Bool
		capacity := func() error {
			if !ready.Load() {
				return errors.New("memory pressure")
			}
			return nil
		}
		var starts, drains atomic.Int32
		jobDone := make(chan struct{})
		launch := func(ctx context.Context) error {
			starts.Add(1)
			<-ctx.Done()
			drains.Add(1)
			<-jobDone
			return ctx.Err()
		}
		done := make(chan error, 1)
		go func() { done <- w.supervise(ctx, capacity, launch) }()
		advance := func(d time.Duration) { time.Sleep(d); synctest.Wait() }
		advance(time.Minute)
		if starts.Load() != 0 {
			t.Fatal("registered during pressure")
		}
		ready.Store(true)
		advance(30 * time.Second)
		if starts.Load() != 1 {
			t.Fatal("no agent after recovery")
		}
		ready.Store(false)
		advance(10 * time.Second)
		if drains.Load() != 1 {
			t.Fatal("poller did not drain")
		}
		ready.Store(true)
		advance(time.Minute)
		if starts.Load() != 1 {
			t.Fatal("another poller registered while the job was draining")
		}
		close(jobDone)
		synctest.Wait()
		advance(20 * time.Second)
		if starts.Load() != 1 {
			t.Fatal("resumed without a stable recovery window")
		}
		advance(10 * time.Second)
		if starts.Load() != 2 {
			t.Fatal("poller never resumed")
		}
		stop()
		if err := <-done; !errors.Is(err, context.Canceled) || drains.Load() != 2 {
			t.Fatalf("shutdown: %v, drains: %d", err, drains.Load())
		}
	})
}
