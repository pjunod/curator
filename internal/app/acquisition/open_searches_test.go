package acquisition

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Every deferral reason a season search can store maps to a code, so the
// panel never shows a raw string or a bare "waiting".
func TestEveryDeferralReasonHasACode(t *testing.T) {
	re := regexp.MustCompile(`BudgetDeferred\{(?:At: [^,]+, Reason: |[^,]+, )"([^"]+)"`)
	for _, path := range []string{"season_discovery.go", "../../infra/sqlite/indexer_budget.go"} {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		found := re.FindAllStringSubmatch(string(src), -1)
		if len(found) == 0 {
			t.Fatalf("%s: no deferral reasons found; the pattern is stale", path)
		}
		for _, m := range found {
			reason := m[1]
			if strings.HasPrefix(reason, "indexer ") {
				reason = "indexer search request allowance exhausted"
			}
			if code, _ := reasonFor(reason + "; retry at 2026-12-08T01:38:03Z"); code == "" || code == "other" {
				t.Errorf("%s: deferral reason %q has no code in searchReasons", path, m[1])
			}
		}
	}
}

// An open season search shows on the item page while it waits: the episode
// says it is waiting for the indexer and when it next tries, the season line
// and the headline say so, instead of "not searched".
func TestItemStatusShowsAnOpenSeasonSearch(t *testing.T) {
	ctx := context.Background()
	svc, db, itemID := setup(t, nil, &fakeClient{})
	if err := svc.enqueueSeason(ctx, itemID, 0, 1, "item_search", true); err != nil {
		t.Fatal(err)
	}
	indexers, err := db.ListIndexers(ctx)
	if err != nil || len(indexers) == 0 {
		t.Fatalf("indexers = %v, %v", indexers, err)
	}
	var id int64
	var raw string
	if err := db.R.QueryRowContext(ctx, `SELECT id, payload FROM jobs WHERE kind=?`, SeasonSearchJobKind).Scan(&id, &raw); err != nil {
		t.Fatal(err)
	}
	var p seasonCheckpoint
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	p.Manual, p.Started = true, time.Now().Add(-time.Minute)
	p.Scopes = []discoveryScope{{IndexerID: indexers[0].ID}}
	next := time.Now().Add(20 * time.Minute)
	b, _ := json.Marshal(p)
	if _, err := db.W.ExecContext(ctx, `UPDATE jobs SET payload=?, run_after=?, last_error=? WHERE id=?`,
		string(b), next.UnixMilli(), "provider retry delay; retry at "+next.UTC().Format(time.RFC3339), id); err != nil {
		t.Fatal(err)
	}

	st, err := svc.ItemStatus(ctx, itemID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Episodes) == 0 {
		t.Fatal("no episodes")
	}
	ep := st.Episodes[0]
	s := ep.Stages[0]
	if s.State != StatusWaiting || s.NextAt != next.UnixMilli() || !strings.Contains(s.Detail, "waiting for "+indexers[0].Name) || !strings.HasPrefix(s.Detail, "you asked") {
		t.Fatalf("searched = %+v, want waiting for the indexer with its next try", s)
	}
	if ep.Summary != "search waiting for "+indexers[0].Name {
		t.Fatalf("episode summary = %q", ep.Summary)
	}
	if st.Seasons[0].Search == nil || !strings.HasSuffix(st.Seasons[0].Summary, "search waiting for "+indexers[0].Name) {
		t.Fatalf("season = %+v", st.Seasons[0])
	}

	open, err := svc.OpenSearches(ctx, 0)
	if err != nil || len(open) != 1 || open[0].State != SearchWaiting || open[0].Reason != "provider_backoff" || open[0].AskedBy != "you" {
		t.Fatalf("open searches = %+v, %v", open, err)
	}
}

// Place in line counts only comparisons of the same class ahead in lease
// order: a manual search waits only behind manual ones.
func TestOpenSearchPositionPerClass(t *testing.T) {
	ctx := context.Background()
	svc, db, itemID := setup(t, nil, &fakeClient{})
	for season := 1; season <= 3; season++ {
		raw, _ := json.Marshal(seasonCheckpoint{Version: 1, ItemID: itemID + int64(season)*1000, Season: season})
		if _, err := db.W.ExecContext(ctx, `INSERT INTO jobs(kind,payload,state,priority,run_after,dedupe_key,created_at,updated_at) VALUES(?,?,'queued',50,1,?,1,1)`,
			SeasonSearchJobKind, string(raw), "other-"+string(rune('a'+season))); err != nil {
			t.Fatal(err)
		}
	}
	raw, _ := json.Marshal(seasonCheckpoint{Version: 1, ItemID: itemID, Season: 1, Manual: true})
	if _, err := db.W.ExecContext(ctx, `INSERT INTO jobs(kind,payload,state,priority,run_after,dedupe_key,created_at,updated_at) VALUES(?,?,'queued',60,1,'mine',1,1)`,
		SeasonSearchJobKind, string(raw)); err != nil {
		t.Fatal(err)
	}
	mine, err := svc.OpenSearches(ctx, itemID)
	if err != nil || len(mine) != 1 || mine[0].State != SearchQueued || mine[0].Position != 1 {
		t.Fatalf("item's open searches = %+v, %v; want first in line among manual ones", mine, err)
	}
	all, err := svc.OpenSearches(ctx, 0)
	if err != nil || len(all) != 4 {
		t.Fatalf("all = %+v, %v", all, err)
	}
	for _, o := range all {
		if o.MediaItemID == itemID && o.Position != 1 {
			t.Fatalf("manual search position in the full list = %d, want 1", o.Position)
		}
	}
}
