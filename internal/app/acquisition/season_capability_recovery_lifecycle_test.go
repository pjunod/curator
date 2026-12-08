package acquisition

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

type changingCapabilityIndexer struct {
	caps     ports.IndexerCapabilities
	releases []ports.Release
	calls    int
	searches int
}

func (i *changingCapabilityIndexer) Capabilities(context.Context) (ports.IndexerCapabilities, error) {
	i.calls++
	return i.caps, nil
}

func (i *changingCapabilityIndexer) Search(context.Context, domain.SearchQuery) ([]ports.Release, error) {
	i.searches++
	return i.releases, nil
}

func (i *changingCapabilityIndexer) FetchRSS(context.Context) ([]ports.Release, error) {
	return nil, nil
}

func (i *changingCapabilityIndexer) Test(context.Context) error { return nil }

func TestSeasonDiscoveryRecoversPersistedUnsupportedCapabilityScopeAfterRestart(t *testing.T) {
	ctx := context.Background()
	client := &fakeClient{}
	svc, db, item := setup(t, nil, client)
	indexer := &changingCapabilityIndexer{caps: ports.IndexerCapabilities{
		Generic: ports.IndexerSearchCapability{Known: true, Available: true, Parameters: map[string]bool{"cat": true}},
		TV:      ports.IndexerSearchCapability{Known: true, Available: false},
	}}
	svc.newIndexer = func(ports.IndexerConfig) ports.Indexer { return indexer }
	if err := svc.enqueueSeason(ctx, item, 0, 1, "manual_additional_copy", true); err != nil {
		t.Fatal(err)
	}
	job, err := db.ClaimJob(ctx, "capability-recovery", nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	err = svc.handleSeasonSearch(ctx, job)
	var deferred *sqlite.BudgetDeferred
	if !errors.As(err, &deferred) || deferred.Reason != "retrying capability scope" {
		t.Fatalf("unsupported capability snapshot error=%T %v", err, err)
	}
	if indexer.calls != 1 || indexer.searches != 0 {
		t.Fatalf("unsupported capability response did not prevent wire searches: capabilities=%d searches=%d", indexer.calls, indexer.searches)
	}
	if len(client.added) != 0 {
		t.Fatalf("unsupported scope dispatched releases: %v", client.added)
	}

	// The failure checkpoint is the durable handoff between provider capability
	// snapshots. Move its retry time forward instead of sleeping through it.
	job, err = db.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	var checkpoint seasonCheckpoint
	if err = json.Unmarshal([]byte(job.Payload), &checkpoint); err != nil {
		t.Fatal(err)
	}
	if checkpoint.Started.IsZero() || len(checkpoint.Scopes) != 1 || checkpoint.Scopes[0].Failures != 1 || checkpoint.Scopes[0].Complete {
		t.Fatalf("unsupported provider response did not preserve a retryable scope: %+v", checkpoint)
	}
	checkpoint.Scopes[0].RetryAt = time.Time{}
	raw, err := json.Marshal(checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.W.ExecContext(ctx, `UPDATE jobs SET payload=? WHERE id=?`, string(raw), job.ID); err != nil {
		t.Fatal(err)
	}
	indexers, err := db.ListIndexers(ctx)
	if err != nil || len(indexers) != 1 {
		t.Fatalf("indexer fixture: %+v %v", indexers, err)
	}
	if err = db.SetIndexerRetryAt(ctx, indexers[0].ID, time.Time{}); err != nil {
		t.Fatal(err)
	}

	// A fresh Service instance represents worker recovery after restart. The
	// provider now advertises the exact TV query modes and returns valid singles.
	indexer.caps = ports.IndexerCapabilities{TV: ports.IndexerSearchCapability{
		Known: true, Available: true,
		Parameters: map[string]bool{"q": true, "tmdbid": true, "season": true, "ep": true},
	}}
	indexer.releases = []ports.Release{
		{Title: "Test.Show.S01E01.1080p.WEB-DL-ONE", DownloadURL: "one", Indexer: "idx", Protocol: "torrent", Size: 1000},
		{Title: "Test.Show.S01E02.1080p.WEB-DL-TWO", DownloadURL: "two", Indexer: "idx", Protocol: "torrent", Size: 1000},
	}
	restarted := New(db, nil, nil,
		func(ports.IndexerConfig) ports.Indexer { return indexer },
		func(ports.ClientConfig) ports.DownloadClient { return client },
	)
	job.Payload = string(raw)
	if err = restarted.handleSeasonSearch(ctx, job); err != nil {
		t.Fatalf("same persisted scope failed to recover: %v", err)
	}
	if len(client.added) != 2 {
		t.Fatalf("recovered comparison did not dispatch both exact singles: %v", client.added)
	}
	rows, err := db.ListRecentDownloads(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatalf("persisted recovery rows=%+v err=%v", rows, err)
	}
	wantIDs := map[int64]bool{}
	for _, episode := range []int{1, 2} {
		id, lookupErr := db.GetEpisodeID(ctx, item, 1, episode)
		if lookupErr != nil {
			t.Fatal(lookupErr)
		}
		wantIDs[id] = true
	}
	for _, row := range rows {
		if row.ReleaseTitle == "" || len(row.ReservedEpisodes) != 1 || len(row.WantableIDs) != 1 || !wantIDs[row.ReservedEpisodes[0]] {
			t.Fatalf("recovery admitted a non-exact candidate: %+v", row)
		}
		delete(wantIDs, row.ReservedEpisodes[0])
	}
	if len(wantIDs) != 0 {
		t.Fatalf("recovery failed to reserve the complete exact scope: %v", wantIDs)
	}
	job, err = db.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal([]byte(job.Payload), &checkpoint); err != nil {
		t.Fatal(err)
	}
	if checkpoint.CooldownUntil.IsZero() || len(checkpoint.Scopes) == 0 {
		t.Fatalf("recovered complete evidence was not checkpointed: %+v", checkpoint)
	}
}

// One indexer backing off no longer holds a season comparison: once another
// has answered, the decision is made on what came back, the waiting indexer
// is excluded, the admission slot is let go, and the follow-up wakes when the
// excluded indexer can be asked again.
func TestSeasonComparisonDecidesWithoutABackedOffIndexer(t *testing.T) {
	ctx := context.Background()
	client := &fakeClient{}
	svc, db, retryAt := twoIndexerSeason(t, client, time.Hour)

	job, err := db.ClaimJob(ctx, "provider-readiness", nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	err = svc.handleSeasonSearch(ctx, job)
	var deferred *sqlite.BudgetDeferred
	if !errors.As(err, &deferred) || deferred.Reason != "new discovery epoch after genuine incomplete comparison" {
		t.Fatalf("season result = %v, want a decision and a follow-up epoch", err)
	}
	if d := deferred.At.Sub(retryAt); d < -time.Minute || d > time.Minute {
		t.Fatalf("follow-up at %v, want when the backed-off indexer returns (%v)", deferred.At, retryAt)
	}
	if len(client.added) != 1 {
		t.Fatalf("grabs = %v, want the ready indexer's release grabbed now", client.added)
	}
	job, err = db.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	var checkpoint seasonCheckpoint
	if err := json.Unmarshal([]byte(job.Payload), &checkpoint); err != nil {
		t.Fatal(err)
	}
	if !checkpoint.Started.IsZero() {
		t.Fatalf("comparison still started after deciding: %+v", checkpoint)
	}
}

// What still waits: nobody has answered yet, or a wait within the grace. A
// spent request allowance is excluded like a back-off.
func TestSeasonComparisonStillWaitsWhenItCannotDecide(t *testing.T) {
	now := time.Now()
	answered := discoveryScope{IndexerID: 1, Complete: true}
	cutShort := discoveryScope{IndexerID: 1, Complete: true, Reasons: []string{"advertised pages exceed bounded query"}}
	backoff := &sqlite.BudgetDeferred{At: now.Add(time.Hour), Reason: "provider retry delay"}
	cases := []struct {
		name   string
		scopes []discoveryScope
		wait   scopeWait
		want   bool
	}{
		{"another answered, long back-off", []discoveryScope{answered, {IndexerID: 2}}, scopeWait{at: backoff.At, err: backoff}, true},
		{"nobody answered", []discoveryScope{{IndexerID: 1, Degraded: true, Complete: true}, {IndexerID: 2}}, scopeWait{at: backoff.At, err: backoff}, false},
		{"only a cut-short answer", []discoveryScope{cutShort, {IndexerID: 2}}, scopeWait{at: backoff.At, err: backoff}, false},
		{"only the waiting indexer answered", []discoveryScope{answered, {IndexerID: 1, EpisodeID: 7}}, scopeWait{at: backoff.At, err: backoff}, false},
		{"back-off within the grace", []discoveryScope{answered, {IndexerID: 2}}, scopeWait{at: now.Add(time.Minute), err: backoff}, false},
		{"own allowance spent", []discoveryScope{answered, {IndexerID: 2}}, scopeWait{at: backoff.At, err: &sqlite.BudgetDeferred{At: backoff.At, Reason: "indexer search request allowance exhausted"}}, true},
	}
	for _, c := range cases {
		p := seasonCheckpoint{Scopes: c.scopes}
		got := excludeStalledScopes(&p, map[int]scopeWait{1: c.wait}, now)
		if got != c.want {
			t.Fatalf("%s: decided = %v, want %v", c.name, got, c.want)
		}
		if got && (!p.Scopes[1].Degraded || !p.Scopes[1].ExcludedUntil.Equal(backoff.At)) {
			t.Fatalf("%s: stalled scope = %+v, want excluded with its wake time", c.name, p.Scopes[1])
		}
		if !got && !p.Scopes[len(p.Scopes)-1].ExcludedUntil.IsZero() {
			t.Fatalf("%s: scope excluded without deciding: %+v", c.name, p.Scopes)
		}
	}
}

func twoIndexerSeason(t *testing.T, client *fakeClient, backoff time.Duration) (*Service, *sqlite.DB, time.Time) {
	t.Helper()
	ctx := context.Background()
	svc, db, itemID := setup(t, nil, client)
	providers, err := db.ListIndexers(ctx)
	if err != nil || len(providers) != 1 {
		t.Fatalf("initial indexer fixture=%+v err=%v", providers, err)
	}
	blocked := providers[0].ID
	ready, err := db.AddIndexer(ctx, ports.IndexerConfig{
		Name: "ready", URL: "http://ready", Protocol: "torrent", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	retryAt := time.Now().Add(backoff).Truncate(time.Millisecond)
	if err := db.SetIndexerRetryAt(ctx, blocked, retryAt); err != nil {
		t.Fatal(err)
	}
	svc.newIndexer = func(cfg ports.IndexerConfig) ports.Indexer {
		if cfg.ID != ready {
			return fakeIndexer{}
		}
		return fakeIndexer{releases: []ports.Release{{
			Title: "Test.Show.S01E01.1080p.WEB-DL-READY", DownloadURL: "ready-one",
			Indexer: cfg.Name, IndexerID: cfg.ID, Protocol: "torrent", Size: 1000,
		}}}
	}
	if err := svc.enqueueSeason(ctx, itemID, 0, 1, "test", true); err != nil {
		t.Fatal(err)
	}
	return svc, db, retryAt
}

// The follow-up wakes early only for an indexer left out while backing off;
// one degraded by ordinary failures (with a stale RetryAt) keeps the day.
func TestNextEpochWakeOnlyForBackoffExclusions(t *testing.T) {
	now := time.Now()
	failed := discoveryScope{IndexerID: 2, Degraded: true, Complete: true, RetryAt: now.Add(time.Minute)}
	if got := nextEpochWake([]discoveryScope{failed}, now); !got.Equal(now.Add(24 * time.Hour)) {
		t.Fatalf("failure-degraded wake = %v, want a day", got.Sub(now))
	}
	soon := discoveryScope{IndexerID: 2, Degraded: true, Complete: true, ExcludedUntil: now.Add(10 * time.Minute)}
	if got := nextEpochWake([]discoveryScope{soon}, now); !got.Equal(now.Add(time.Hour)) {
		t.Fatalf("near back-off wake = %v, want the one-hour floor", got.Sub(now))
	}
	later := discoveryScope{IndexerID: 2, Degraded: true, Complete: true, ExcludedUntil: now.Add(3 * time.Hour)}
	if got := nextEpochWake([]discoveryScope{failed, later}, now); !got.Equal(later.ExcludedUntil) {
		t.Fatalf("back-off wake = %v, want when it returns", got.Sub(now))
	}
}
