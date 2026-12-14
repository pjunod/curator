package acquisition

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

// bingeShow switches the setup show to the binge monitor mode with an open,
// active plan, and returns the plan's id.
func bingeShow(t *testing.T, db *sqlite.DB, itemID int64, budget int64) int64 {
	t.Helper()
	ctx := context.Background()
	if _, err := db.W.ExecContext(ctx, `UPDATE media_items SET monitor='binge', monitored=1 WHERE id=?`, itemID); err != nil {
		t.Fatal(err)
	}
	plan, _, err := db.CreateBingePlan(ctx, domain.BingePlan{MediaItemID: itemID, TmdbID: 100, State: "active",
		Issuer: "iss", RequesterUserID: "sam", RequesterName: "sam", BudgetBytes: budget, Lookahead: 3, KeepAfter: 1, PauseDays: 21, SkipDays: 7},
		domain.BingeMember{Issuer: "iss", UserID: "sam", Name: "sam", FromSeason: 1, FromEpisode: 1, State: "active", JoinedBy: "requester"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return plan.ID
}

func addTarget(t *testing.T, db *sqlite.DB, planID, itemID int64, episode int) sqlite.BingeTarget {
	t.Helper()
	if _, err := db.AddBingeTarget(context.Background(), sqlite.BingeTarget{PlanID: planID, MediaItemID: itemID, Season: 1, Episode: episode}); err != nil {
		t.Fatal(err)
	}
	ts, err := db.BingeTargets(context.Background(), planID)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range ts {
		if x.Episode == episode {
			return x
		}
	}
	t.Fatal("target not stored")
	return sqlite.BingeTarget{}
}

func wantedEpisodesOf(t *testing.T, svc *Service, itemID int64) map[int]bool {
	t.Helper()
	svc.InvalidateWanted()
	ws, err := svc.Wanted(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[int]bool{}
	for _, w := range ws {
		if e, ok := w.(domain.EpisodeWantable); ok && e.Item == itemID {
			out[e.Episode] = true
		}
		if s, ok := w.(domain.SeasonWantable); ok && s.MediaItemID() == itemID {
			t.Fatalf("a binge-mode show never wants a season: %+v", s)
		}
	}
	return out
}

// ADR 0033 §8: a binge-mode show wants exactly the episodes its plan is
// acquiring, whatever its checkboxes say; nothing without a plan, nothing
// once a target is ready, and nothing after the plan ends.
func TestBingeModeWantsExactlyWhatThePlanAdmits(t *testing.T) {
	svc, db, itemID := setup(t, nil, &fakeClient{})
	ctx := context.Background()
	if _, err := db.W.ExecContext(ctx, `UPDATE media_items SET monitor='binge' WHERE id=?`, itemID); err != nil {
		t.Fatal(err)
	}
	if got := wantedEpisodesOf(t, svc, itemID); len(got) != 0 {
		t.Fatalf("binge mode without a plan wants nothing: %v", got)
	}
	plan := bingeShow(t, db, itemID, 0)
	// E2's checkbox is cleared: the plan's admission decides, not it.
	if _, err := db.W.ExecContext(ctx, `UPDATE episodes SET monitored=0 WHERE media_item_id=? AND episode_number=2`, itemID); err != nil {
		t.Fatal(err)
	}
	target := addTarget(t, db, plan, itemID, 2)
	if got := wantedEpisodesOf(t, svc, itemID); !got[2] || got[1] {
		t.Fatalf("only the admitted E2: %v", got)
	}
	target.State = sqlite.BingeTargetReady
	if ok, err := db.UpdateBingeTarget(ctx, target); err != nil || !ok {
		t.Fatal(err)
	}
	if got := wantedEpisodesOf(t, svc, itemID); len(got) != 0 {
		t.Fatalf("a ready target wants no upgrade: %v", got)
	}
	// The compat API reports admitted episodes monitored, ready included.
	admitted, err := db.BingeAdmittedEpisodes(ctx, itemID)
	if err != nil || len(admitted) != 1 {
		t.Fatalf("admitted: %v %v", admitted, err)
	}
	if _, err := db.EndBingeAcquisition(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W.ExecContext(ctx, `UPDATE binge_plans SET state='ended' WHERE id=?`, plan); err != nil {
		t.Fatal(err)
	}
	if admitted, _ := db.BingeAdmittedEpisodes(ctx, itemID); len(admitted) != 0 {
		t.Fatalf("an ended plan admits nothing: %v", admitted)
	}
}

// §8: an automatic grab of a binge-mode show the plan has not admitted is
// refused; the target worker's grab records its origin and moves the target.
func TestBingeTargetGrabCarriesItsOrigin(t *testing.T) {
	releases := []ports.Release{
		{Title: "Test.Show.S01E01.1080p.WEB-DL.x264-GRP", DownloadURL: "magnet:e1", Protocol: "torrent", Indexer: "idx", Seeders: 10, Size: 1 << 30},
		{Title: "Test.Show.S01.1080p.WEB-DL.x264-PACK", DownloadURL: "magnet:pack", Protocol: "torrent", Indexer: "idx", Seeders: 10, Size: 4 << 30},
	}
	client := &fakeClient{}
	svc, db, itemID := setup(t, releases, client)
	ctx := context.Background()
	plan := bingeShow(t, db, itemID, 0)

	if _, err := svc.autoGrab(ctx, EpisodeWantableFor(t, svc, itemID, 1), releases[0], domain.MatchEvidence{}); !errors.Is(err, ErrNotBingeAdmitted) {
		t.Fatalf("an unadmitted episode is refused: %v", err)
	}

	target := addTarget(t, db, plan, itemID, 1)
	out, err := svc.AcquireBingeTarget(ctx, BingeTarget{ID: target.ID, PlanID: plan, MediaItemID: itemID, Season: 1, Episode: 1})
	if err != nil || out.DownloadID == 0 {
		t.Fatalf("grabbed: %+v %v", out, err)
	}
	if client.added[0] != "magnet:e1" {
		t.Fatalf("the exact episode, never the pack first: %v", client.added)
	}
	dl, err := db.GetDownload(ctx, out.DownloadID)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := db.IsBingeDownload(ctx, dl.ID, dl.GenerationKey); err != nil || !ok {
		t.Fatalf("origin recorded: %v %v", ok, err)
	}
	ts, _ := db.BingeTargets(ctx, plan)
	if ts[0].State != sqlite.BingeTargetDownloading || ts[0].DownloadID != out.DownloadID {
		t.Fatalf("target follows its grab: %+v", ts[0])
	}
}

// §8: a season pack is tried only when allowed, and only one that fits the
// remaining budget is grabbed.
func TestBingePackRule(t *testing.T) {
	releases := []ports.Release{
		{Title: "Test.Show.S01.1080p.WEB-DL.x264-PACK", DownloadURL: "magnet:pack", Protocol: "torrent", Indexer: "idx", Seeders: 10, Size: 4 << 30},
	}
	client := &fakeClient{}
	svc, db, itemID := setup(t, releases, client)
	ctx := context.Background()
	plan := bingeShow(t, db, itemID, 0)
	target := addTarget(t, db, plan, itemID, 1)
	req := BingeTarget{ID: target.ID, PlanID: plan, MediaItemID: itemID, Season: 1, Episode: 1}

	out, err := svc.AcquireBingeTarget(ctx, req)
	if err != nil || out.DownloadID != 0 || !out.FullPass || out.EpisodeFound {
		t.Fatalf("exact pass finds nothing and never takes the pack: %+v %v", out, err)
	}
	req.AllowPack, req.PackBudget = true, 2<<30
	if out, err = svc.AcquireBingeTarget(ctx, req); err != nil || out.DownloadID != 0 || !out.PackOverBudget {
		t.Fatalf("the pack does not fit: %+v %v", out, err)
	}
	req.PackBudget = 8 << 30
	if out, err = svc.AcquireBingeTarget(ctx, req); err != nil || out.DownloadID == 0 {
		t.Fatalf("the pack fits: %+v %v", out, err)
	}
	if len(client.added) != 1 || client.added[0] != "magnet:pack" {
		t.Fatalf("pack grabbed once: %v", client.added)
	}
}

// §8: a plan grab that imports carries the plan id onto its file; a
// manual grab (an owner's Re-acquire or upgrade) imports without it.
func TestBingeImportSetsThePlanID(t *testing.T) {
	release := "Test.Show.S01E01.1080p.WEB-DL.x264-GRP"
	releases := []ports.Release{{Title: release, DownloadURL: "magnet:e1", Protocol: "torrent", Indexer: "idx", Seeders: 10, Size: 1 << 30}}
	client := &fakeClient{}
	svc, db, itemID := setup(t, releases, client)
	ctx := context.Background()
	plan := bingeShow(t, db, itemID, 0)
	target := addTarget(t, db, plan, itemID, 1)
	out, err := svc.AcquireBingeTarget(ctx, BingeTarget{ID: target.ID, PlanID: plan, MediaItemID: itemID, Season: 1, Episode: 1})
	if err != nil || out.DownloadID == 0 {
		t.Fatalf("grab: %+v %v", out, err)
	}
	payload := filepath.Join(t.TempDir(), release)
	if err := os.MkdirAll(payload, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(payload, release+".mkv"), []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	client.statuses = []ports.DownloadStatus{{Handle: "h1", Name: release, State: ports.StateCompleted, Progress: 1, SavePath: payload}}
	if err := svc.RefreshQueue(ctx); err != nil {
		t.Fatal(err)
	}
	if dl, _ := db.GetDownload(ctx, out.DownloadID); dl.State != "imported" {
		t.Fatalf("imported: %s %s", dl.State, dl.Error)
	}
	var pid sql.NullInt64
	if err := db.R.QueryRowContext(ctx, `SELECT binge_plan_id FROM media_files WHERE media_item_id=?`, itemID).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if pid.Int64 != plan {
		t.Fatalf("the plan's file: %v", pid)
	}
	if n, _ := db.BingePlanFileBytes(ctx, plan); n <= 0 {
		t.Fatalf("plan usage counts the file: %d", n)
	}

	// A person's grab (an owner's search or Re-acquire: no plan origin)
	// imports an ordinary library file, even for a binge-mode show.
	better := "Test.Show.S01E02.1080p.WEB-DL.x264-GRP"
	up, err := svc.Grab(ctx, GrabRequest{MediaItemID: itemID, Season: 1, Episode: 2, Title: better, DownloadURL: "magnet:up",
		Indexer: "idx", Protocol: "torrent", Size: 2 << 30})
	if err != nil {
		t.Fatal(err)
	}
	payload2 := filepath.Join(t.TempDir(), better)
	if err := os.MkdirAll(payload2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(payload2, better+".mkv"), []byte("better video"), 0o644); err != nil {
		t.Fatal(err)
	}
	client.statuses = []ports.DownloadStatus{{Handle: "h1", Name: better, State: ports.StateCompleted, Progress: 1, SavePath: payload2}}
	if err := svc.RefreshQueue(ctx); err != nil {
		t.Fatal(err)
	}
	if dl, _ := db.GetDownload(ctx, up); dl.State != "imported" {
		t.Fatalf("upgrade imported: %s %s", dl.State, dl.Error)
	}
	var withPlan, without int
	if err := db.R.QueryRowContext(ctx, `SELECT COUNT(binge_plan_id), COUNT(*)-COUNT(binge_plan_id) FROM media_files WHERE media_item_id=?`, itemID).
		Scan(&withPlan, &without); err != nil {
		t.Fatal(err)
	}
	if withPlan != 1 || without != 1 {
		t.Fatalf("only the plan's own grab carries the plan id: %d with, %d without", withPlan, without)
	}
}

// EpisodeWantableFor is the setup show's episode as the wanted pass sees it.
func EpisodeWantableFor(t *testing.T, svc *Service, itemID int64, episode int) domain.Wantable {
	t.Helper()
	item, err := svc.db.GetMediaItemFull(context.Background(), itemID)
	if err != nil {
		t.Fatal(err)
	}
	w, err := svc.target(context.Background(), item, 1, episode)
	if err != nil {
		t.Fatal(err)
	}
	return w
}
