package diskio

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// PeerEvery is how often peers are read.
const PeerEvery = 30 * time.Second

// PeerSource is one peer application to read.
type PeerSource struct {
	Name  string
	Fetch func(ctx context.Context) ([]byte, error)
}

// PollPeers reads every peer list returns until ctx ends. Each read is
// independent and bounded by the source; a failure is recorded as the peer's
// reason and its last report ages out after PeerTTL.
func (r *Registry) PollPeers(ctx context.Context, list func(ctx context.Context) []PeerSource, every time.Duration) {
	poll := func() {
		sources := list(ctx)
		names := make([]string, 0, len(sources))
		for _, src := range sources {
			names = append(names, src.Name)
			raw, err := src.Fetch(ctx)
			if err != nil {
				r.SetPeer(src.Name, nil, err)
				continue
			}
			var rep Report
			if err := json.Unmarshal(raw, &rep); err != nil {
				r.SetPeer(src.Name, nil, fmt.Errorf("unreadable disk report: %w", err))
				continue
			}
			for i := range rep.Claims {
				if rep.Claims[i].App == "" {
					rep.Claims[i].App = rep.App
				}
			}
			r.SetPeer(src.Name, &rep, nil)
		}
		r.RetainPeers(names)
	}
	poll()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			poll()
		}
	}
}
