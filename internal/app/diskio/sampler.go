package diskio

import (
	"context"
	"io"
	"os"
	"time"
)

// SampleEvery is how often /proc/self/mountstats is read.
const SampleEvery = 10 * time.Second

// MountstatsPath is where Linux reports per-mount NFS counters. Elsewhere it
// does not exist, every mount stays unknown, and nothing waits on it.
const MountstatsPath = "/proc/self/mountstats"

// RunSampler feeds the monitor from open until ctx ends. A failed read is
// skipped, never fatal: latency is an observation, not a dependency.
func (m *Monitor) RunSampler(ctx context.Context, open func() (io.ReadCloser, error), every time.Duration) {
	if open == nil {
		open = func() (io.ReadCloser, error) { return os.Open(MountstatsPath) }
	}
	sample := func() {
		f, err := open()
		if err != nil {
			return
		}
		samples, err := ParseMountstats(f)
		_ = f.Close()
		if err == nil {
			m.Observe(samples, time.Now())
		}
	}
	sample()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			sample()
		}
	}
}
