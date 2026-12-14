package notify

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/pjunod/monarr/internal/infra/bus"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/infra/sqlite/sqlitetest"
	"github.com/pjunod/monarr/internal/ports"
)

// probing is a Cinema whose features are read fresh on each probe.
type probing struct {
	recorder
	features []string
	err      error
	probes   int
}

func (p *probing) ProbeFeatures(context.Context) ([]string, error) {
	p.probes++
	return p.features, p.err
}

// LacksFeature answers only from a read made now; a failed read leaves the
// answer unknown, and the stored features are never trusted for it.
func TestLacksFeatureReadsCinemaNow(t *testing.T) {
	db, err := sqlite.Open(sqlitetest.Dir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	b := bus.New(nil)
	t.Cleanup(b.Close)
	id, err := db.AddNotifier(ctx, ports.NotifierConfig{Type: "plurx", Name: "cinema", OnImport: true, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	// Stored: it advertises offload. The fresh read says it no longer does.
	if err := db.SetNotifierFeatures(ctx, id, []string{ports.FeatureOffload}); err != nil {
		t.Fatal(err)
	}
	cinema := &probing{features: []string{ports.FeatureRemovedPaths}}
	d := New(db, b, nil, func(ports.NotifierConfig) ports.Notifier { return cinema })

	lacking, known := d.LacksFeature(ctx, ports.FeatureOffload)
	if !known || !slices.Equal(lacking, []string{"cinema"}) || cinema.probes != 1 {
		t.Fatalf("fresh read: %v %v (%d probes)", lacking, known, cinema.probes)
	}
	if cfg, _ := db.GetNotifier(ctx, id); cfg.HasFeature(ports.FeatureOffload) {
		t.Fatal("the fresh read is stored")
	}
	// Asked again, it reads again: no cached answer decides.
	cinema.features = []string{ports.FeatureOffload}
	if lacking, known := d.LacksFeature(ctx, ports.FeatureOffload); !known || len(lacking) != 0 || cinema.probes != 2 {
		t.Fatalf("read again: %v %v (%d probes)", lacking, known, cinema.probes)
	}
	cinema.err = errors.New("unreachable")
	if _, known := d.LacksFeature(ctx, ports.FeatureOffload); known {
		t.Fatal("a failed read is unknown")
	}
}
