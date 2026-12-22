package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func counter(data []byte, name string) (uint64, error) {
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == name {
			return strconv.ParseUint(fields[1], 10, 64)
		}
	}
	return 0, fmt.Errorf("missing host counter %s", name)
}

// Called serially by the supervisor. Linux counts swap in pages since boot.
func (w *worker) capacity(proc string) error {
	if w.minFreeGiB != 0 {
		free, err := freeGiB(w.home)
		if err != nil {
			return err
		}
		if free < w.minFreeGiB {
			return fmt.Errorf("%d GiB free, need %d GiB", free, w.minFreeGiB)
		}
	}
	if w.minMemoryMiB == 0 {
		return nil
	}
	mem, err := os.ReadFile(filepath.Join(proc, "meminfo"))
	if err != nil {
		return err
	}
	available, err := counter(mem, "MemAvailable:")
	if err != nil {
		return err
	}
	vm, err := os.ReadFile(filepath.Join(proc, "vmstat"))
	if err != nil {
		return err
	}
	in, inErr := counter(vm, "pswpin")
	out, outErr := counter(vm, "pswpout")
	if err := errors.Join(inErr, outErr); err != nil {
		return err
	}
	swap := (in + out) * uint64(os.Getpagesize())
	prev := w.lastSwap
	w.lastSwap = &swap
	if available/1024 < w.minMemoryMiB {
		return fmt.Errorf("%d MiB available, need %d MiB", available/1024, w.minMemoryMiB)
	}
	if prev != nil && swap >= *prev+(10<<20) {
		return fmt.Errorf("%d MiB of swap traffic since last sample", (swap-*prev)>>20)
	}
	return nil
}

const samplePeriod = 10 * time.Second

func (w *worker) waitForCapacity(ctx context.Context, check func() error) error {
	if !w.paused.Load() {
		if err := check(); err == nil {
			return ctx.Err()
		} else {
			log.Printf("waiting for capacity: %v", err)
			w.paused.Store(true)
		}
	}
	for good := 0; good < 3; {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(samplePeriod):
			if check() != nil {
				good = 0
			} else {
				good++
			}
		}
	}
	log.Print("capacity recovered")
	w.paused.Store(false)
	return ctx.Err()
}

// Cancel just the registration. The agent treats one SIGTERM as a graceful
// drain; do not re-register or remove the VM until the agent exits.
func (w *worker) supervise(ctx context.Context, check func() error, launch func(context.Context) error) error {
register:
	for {
		if err := w.waitForCapacity(ctx, check); err != nil {
			return err
		}
		session, drain := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- launch(session) }()
		for {
			select {
			case err := <-done:
				drain()
				return err
			case <-time.After(samplePeriod):
				if err := check(); err != nil {
					log.Printf("draining agent: %v", err)
					w.paused.Store(true)
					drain()
					if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
						return err
					}
					continue register
				}
			}
		}
	}
}
