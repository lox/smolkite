package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"
)

func TestHostCapacity(t *testing.T) {
	host := fstest.MapFS{}
	write := func(name, value string) {
		host["proc/"+name] = &fstest.MapFile{Data: []byte(value)}
	}
	w := worker{home: t.TempDir(), minMemoryMiB: 4096}
	check := func() error { return w.capacity(host, true) }
	write("vmstat", "pswpin 3333\npswpout 0\n")
	write("meminfo", "MemAvailable: 4194303 kB\n")
	if err := check(); err == nil {
		t.Fatal("accepted below floor")
	}
	write("meminfo", "MemFree: 128 kB\nMemAvailable: 4194304 kB\n")
	if err := check(); err != nil {
		t.Fatal(err)
	}
	write("vmstat", fmt.Sprintf("pswpin 3333\npswpout %d\n", (10<<20)/os.Getpagesize()))
	if err := check(); err == nil {
		t.Fatal("ignored 10 MiB of recent swap traffic")
	}
	if err := check(); err != nil {
		t.Fatalf("historical swap prevented recovery: %v", err)
	}
	w.minFreeGiB = 1 << 40
	if err := check(); err == nil {
		t.Fatal("ignored disk floor")
	}
	w.minFreeGiB = 0
	write("meminfo", "MemTotal: 99999999 kB\n")
	if err := check(); err == nil {
		t.Fatal("used total instead of available memory")
	}
}

func TestCgroupHeadroom(t *testing.T) {
	// The idle OVH worker had 1474.2 MiB of anon + shmem, but memory.current
	// included an additional 250.8 MiB of kernel and ordinary file pages.
	const dir = "sys/fs/cgroup/system.slice/smolkite@2.service/"
	host := fstest.MapFS{
		"proc/self/cgroup":     {Data: []byte("0::/system.slice/smolkite@2.service\n")},
		"proc/vmstat":          {Data: []byte("pswpin 1\npswpout 0\n")},
		dir + "memory.max":     {Data: []byte("5368709120\n")},
		dir + "memory.current": {Data: []byte("1808834560\n")},
		dir + "memory.stat":    {Data: []byte("anon 46157824\nfile 1738964992\nshmem 1499648000\nkernel 23711744\n")},
	}
	w := worker{minMemoryMiB: 4096, reserveCgroup: true}
	check := func(warm bool, availableKiB int, want bool) {
		t.Helper()
		host["proc/meminfo"] = &fstest.MapFile{Data: fmt.Appendf(nil, "MemAvailable: %d kB\n", availableKiB)}
		if err := w.capacity(host, warm); (err == nil) != want {
			t.Errorf("warm=%t available=%d KiB: want admitted=%t, got %v", warm, availableKiB, want, err)
		}
	}
	check(false, 9216*1024, true)
	check(false, 9216*1024-1, false)
	check(true, 7959432, true)
	check(true, 7801856, false) // Counting all of memory.current would admit this job.
	check(true, 7742*1024, true)
	check(true, 7742*1024-1, false)

	// A second slot's full budget stays in the host reserve.
	w.minMemoryMiB = 13312
	check(false, 18432*1024-1, false)
	check(true, 16958*1024, true)
	check(true, 16958*1024-1, false)
	w.minMemoryMiB = 4096

	// Stats can lag a release. Credit at most the current charge and never
	// eat into the host reserve, even if the limit has been lowered.
	host[dir+"memory.current"].Data = []byte("1073741824\n")
	check(true, 8192*1024-1, false)
	check(true, 8192*1024, true)
	host[dir+"memory.max"].Data = []byte("536870912\n")
	check(true, 4096*1024, true)
	check(true, 4096*1024-1, false)

	host["proc/vmstat"].Data = fmt.Appendf(nil, "pswpin 1\npswpout %d\n", (10<<20)/os.Getpagesize())
	check(true, 9216*1024, false)
	check(true, 9216*1024, true)

	for _, limit := range []string{"max\n", "0\n"} {
		host[dir+"memory.max"].Data = []byte(limit)
		check(false, 9216*1024, false)
	}
	host[dir+"memory.max"].Data = []byte("5368709120\n")
	host[dir+"memory.current"].Data = []byte("invalid\n")
	check(true, 9216*1024, false)
	host[dir+"memory.current"].Data = []byte("1808834560\n")
	host[dir+"memory.stat"].Data = []byte("anon 1\nfile 2\n")
	check(true, 9216*1024, false)
	delete(host, "proc/self/cgroup")
	check(false, 9216*1024, false)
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
