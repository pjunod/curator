package binge

import (
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/infra/sqlite/sqlitetest"
)

const issuer = "4f0a0000-0000-4000-8000-000000000001"

type clockSvc struct {
	*Service
	at time.Time
}

func newService(t *testing.T) (*clockSvc, *sqlite.DB) {
	t.Helper()
	db, err := sqlite.Open(sqlitetest.Dir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W.ExecContext(t.Context(), `INSERT INTO cinema_connection(id,base_url,issuer,client_id,client_secret,redirect) VALUES(1,'http://cinema',?,'c','secret','http://curator/cb')`, issuer); err != nil {
		t.Fatal(err)
	}
	c := &clockSvc{Service: New(db, nil, nil), at: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	c.now = func() time.Time { return c.at }
	return c, db
}

// show creates an ended three-episode show with E1 and E2 on disk.
func show(t *testing.T, db *sqlite.DB, ended bool) int64 {
	t.Helper()
	status := "Returning Series"
	if ended {
		status = "Ended"
	}
	id, err := db.CreateMediaItem(t.Context(), domain.MediaItem{
		Kind: domain.KindSeries, Title: "Show", Status: status, Ended: ended, IDs: domain.ExternalIDs{TMDB: 7},
		Seasons: []domain.Season{{Number: 1, Episodes: []domain.Episode{
			{SeasonNumber: 1, EpisodeNumber: 1, AirDate: "2025-01-01"},
			{SeasonNumber: 1, EpisodeNumber: 2, AirDate: "2025-01-08"},
			{SeasonNumber: 1, EpisodeNumber: 3, AirDate: "2025-01-15"},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	item, _ := db.GetMediaItemFull(t.Context(), id)
	for _, e := range item.Seasons[0].Episodes {
		if e.EpisodeNumber > 2 {
			continue
		}
		res, err := db.W.ExecContext(t.Context(), `INSERT INTO media_files(media_item_id,path,size,added_at) VALUES(?,?,?,0)`,
			id, "/tv/show/"+e.Title+string(rune('0'+e.EpisodeNumber)), int64(1)<<30)
		if err != nil {
			t.Fatal(err)
		}
		fid, _ := res.LastInsertId()
		if _, err := db.W.ExecContext(t.Context(), `INSERT INTO media_file_episodes(media_file_id,episode_id) VALUES(?,?)`, fid, e.ID); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func (c *clockSvc) approved(t *testing.T, item int64) domain.BingePlan {
	t.Helper()
	plan, err := c.Start(t.Context(), StartRequest{Person: Person{Issuer: issuer, UserID: "sam", Name: "sam"}, ItemID: item, TmdbID: 7})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Approve(t.Context(), plan.ID, ApproveInput{}, "Paul"); err != nil {
		t.Fatal(err)
	}
	return plan
}

func (c *clockSvc) reconcile(t *testing.T, id int64) (domain.BingePlan, domain.BingeMember) {
	t.Helper()
	if err := c.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	plan, err := c.db.GetBingePlan(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	members, _ := c.db.BingeMembers(t.Context(), id)
	return plan, members[0]
}

// §4: the pause clock runs only while the member's next episode is ready,
// a paused plan is dormant, the owner is prompted at 30 days and the plan
// ends at 90; its files stay.
func TestPauseDormancyAndTheNinetyDayEnd(t *testing.T) {
	c, db := newService(t)
	plan := c.approved(t, show(t, db, false))
	day := 24 * time.Hour

	c.at = c.at.Add(20 * day)
	p, m := c.reconcile(t, plan.ID)
	if p.State != StateActive || m.State != "active" {
		t.Fatalf("20 days: %s %s", p.State, m.State)
	}
	if v, _ := c.Get(t.Context(), plan.ID); v.Members[0].PausesAt == nil {
		t.Fatal("a running clock has a pause date")
	}
	c.at = c.at.Add(day + time.Minute)
	p, m = c.reconcile(t, plan.ID)
	// The same pass sees no active member left: dormant.
	if m.State != "paused" || p.State != StateDormant || p.DormantSince.IsZero() {
		t.Fatalf("21 days on the clock pauses the member: %s / plan %s", m.State, p.State)
	}
	c.at = c.at.Add(31 * day)
	if p, _ = c.reconcile(t, plan.ID); !p.DormantPrompt || p.State != StateDormant {
		t.Fatalf("30 days dormant prompts: %+v", p)
	}
	c.at = c.at.Add(60 * day)
	if p, _ = c.reconcile(t, plan.ID); p.State != StateEnded || p.EndReason != EndDormant {
		t.Fatalf("90 days dormant ends: %s %s", p.State, p.EndReason)
	}
}

// A slow download never pauses anyone: with nothing ready the clock stops.
func TestNothingReadyNeverPauses(t *testing.T) {
	c, db := newService(t)
	item := show(t, db, false)
	if _, err := db.W.ExecContext(t.Context(), `DELETE FROM media_file_episodes`); err != nil {
		t.Fatal(err)
	}
	plan := c.approved(t, item)
	c.at = c.at.Add(60 * 24 * time.Hour)
	if _, m := c.reconcile(t, plan.ID); m.State != "active" {
		t.Fatalf("paused with nothing ready: %s", m.State)
	}
}

// §7: complete when the show has ended and everyone has watched the last
// episode; ended once offloads settle.
func TestCompleteThenEnded(t *testing.T) {
	c, db := newService(t)
	item := show(t, db, true)
	plan := c.approved(t, item)
	for e := 1; e <= 3; e++ {
		if _, err := db.ApplyPlurxWatchEvent(t.Context(), sqlite.PlurxWatchEvent{
			Kind: sqlite.WatchWatched, MediaItemID: item, Issuer: issuer, UserID: "sam", Season: 1, Episode: int64(e),
			At: c.at, Seq: int64(e), Source: "playback",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if p, _ := c.reconcile(t, plan.ID); p.State != StateComplete {
		t.Fatalf("complete: %s", p.State)
	}
	if p, _ := c.reconcile(t, plan.ID); p.State != StateEnded || p.EndReason != EndComplete {
		t.Fatalf("ended after complete: %s %s", p.State, p.EndReason)
	}
}

// A plan whose last member leaves ends.
func TestLastMemberLeavingEndsThePlan(t *testing.T) {
	c, db := newService(t)
	plan := c.approved(t, show(t, db, false))
	p, err := c.Leave(t.Context(), Person{Issuer: issuer, UserID: "sam"}, plan.ID)
	if err != nil || p.State != StateEnded || p.EndReason != EndNoMembers {
		t.Fatalf("%v %s %s", err, p.State, p.EndReason)
	}
}

func TestEstimateFallsBackToTheProfile(t *testing.T) {
	c, _ := newService(t)
	plan := domain.BingePlan{Lookahead: 3, KeepAfter: 1}
	got := c.Estimate(t.Context(), plan)
	if got <= 0 || got%gib != 0 {
		t.Fatalf("estimate = %d, want whole GiB", got)
	}
}
