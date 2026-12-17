package acquisition

import (
	"context"
	"time"

	"github.com/pjunod/monarr/internal/app/diskio"
)

// SystemIO is Curator's GET /api/v1/system/io report (ADR 0032): the device
// map, Curator's live claims and the latency it observes per store.
func (s *Service) SystemIO(ctx context.Context) diskio.Report {
	stores := s.StoreMap(ctx)
	rep := diskio.Report{App: "curator", GeneratedAt: time.Now().UTC(), Devices: []diskio.Device{}, Claims: s.DiskIO().Claims()}
	for _, group := range deviceStores(stores) {
		d := diskio.Device{DeviceID: group[0].DeviceID, Label: group[0].Name, Kind: group[0].DeviceKind, State: diskio.StateUnknown, Stores: []diskio.Store{}}
		seenFS := map[string]bool{}
		var free, total int64
		capacityKnown := false
		for _, st := range group {
			ds := diskio.Store{Name: st.Name, Path: st.Path, State: st.State(), FreeBytes: st.FreeBytes, TotalBytes: st.TotalBytes, RootID: st.RootID}
			if st.NFS != nil {
				ds.LatencyMs, ds.ReadBps, ds.WriteBps = st.NFS.LatencyMs, st.NFS.ReadBps, st.NFS.WriteBps
				d.LatencyMs = max(d.LatencyMs, st.NFS.LatencyMs)
				d.ReadBps += st.NFS.ReadBps
				d.WriteBps += st.NFS.WriteBps
			}
			d.State = diskio.Worse(d.State, st.State())
			if d.Kind == "" {
				d.Kind = st.DeviceKind
			}
			// Shares of one filesystem report the same capacity; count it once.
			if st.FreeBytes != nil && st.TotalBytes != nil && (st.fsDev == "" || !seenFS[st.fsDev]) {
				seenFS[st.fsDev] = true
				free += *st.FreeBytes
				total += *st.TotalBytes
				capacityKnown = true
			}
			d.Stores = append(d.Stores, ds)
		}
		if len(group) > 1 {
			d.Label = group[0].DeviceID
		}
		if capacityKnown {
			d.FreeBytes, d.TotalBytes = &free, &total
		}
		rep.Devices = append(rep.Devices, d)
	}
	return rep
}

// PeerClaimView is a peer's claim and the Curator device it was placed on.
type PeerClaimView struct {
	diskio.Claim
	CuratorDeviceID string `json:"curator_device_id,omitempty"`
}

// PeerView is one peer for the Disks view.
type PeerView struct {
	Name      string          `json:"name"`
	State     string          `json:"state"`
	FetchedAt *time.Time      `json:"fetched_at,omitempty"`
	Error     string          `json:"error,omitempty"`
	Devices   []diskio.Device `json:"devices"`
	Claims    []PeerClaimView `json:"claims"`
}

// IOView is the report plus each configured peer (?include=peers).
type IOView struct {
	diskio.Report
	Peers []PeerView `json:"peers"`
}

// SystemIOWithPeers adds the peers' last reports, placed on Curator's
// devices. A peer older than diskio.PeerTTL is unknown, with its reason.
func (s *Service) SystemIOWithPeers(ctx context.Context) IOView {
	view := IOView{Report: s.SystemIO(ctx), Peers: []PeerView{}}
	known := map[string]bool{}
	for _, d := range view.Devices {
		known[d.DeviceID] = true
	}
	for _, p := range s.DiskIO().Peers() {
		pv := PeerView{Name: p.Name, State: p.State, Error: p.Error, Devices: []diskio.Device{}, Claims: []PeerClaimView{}}
		if !p.FetchedAt.IsZero() {
			at := p.FetchedAt
			pv.FetchedAt = &at
		}
		if p.Report != nil {
			pv.Devices = p.Report.Devices
			for _, c := range p.Report.Claims {
				placed := c.DeviceID
				if !known[placed] {
					placed = ""
					for _, d := range p.Report.Devices {
						if d.DeviceID != c.DeviceID {
							continue
						}
						for _, st := range d.Stores {
							if dev := s.deviceForPath(st.Path); dev != "" {
								placed = dev
								break
							}
						}
					}
				}
				pv.Claims = append(pv.Claims, PeerClaimView{Claim: c, CuratorDeviceID: placed})
			}
		}
		view.Peers = append(view.Peers, pv)
	}
	return view
}

// deviceForPath is the Curator device holding path, from the cached map only.
func (s *Service) deviceForPath(path string) string {
	s.stores.mu.Lock()
	stores := s.stores.stores
	s.stores.mu.Unlock()
	if st, ok := storeFor(stores, path); ok {
		return st.DeviceID
	}
	return ""
}

// HoldScanClaims records a library scan on every store's device and returns
// the release.
func (s *Service) HoldScanClaims() func() {
	reg := s.DiskIO()
	var releases []func()
	seen := map[string]bool{}
	for _, st := range s.StoreMap(context.Background()) {
		if seen[st.DeviceID] {
			continue
		}
		seen[st.DeviceID] = true
		releases = append(releases, reg.Hold(diskio.Claim{DeviceID: st.DeviceID, Class: diskio.ClassScan, Kind: "library_scan", Title: "Library scan"}))
	}
	return func() {
		for _, r := range releases {
			r()
		}
	}
}
