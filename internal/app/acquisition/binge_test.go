package acquisition

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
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
	out, err := svc.AcquireBingeTarget(ctx, BingeTarget{ID: target.ID, PlanID: plan, MediaItemID: itemID, Season: 1, Episode: 1, MaxBytes: -1})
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
	req := BingeTarget{ID: target.ID, PlanID: plan, MediaItemID: itemID, Season: 1, Episode: 1, MaxBytes: -1}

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
	out, err := svc.AcquireBingeTarget(ctx, BingeTarget{ID: target.ID, PlanID: plan, MediaItemID: itemID, Season: 1, Episode: 1, MaxBytes: -1})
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

// packPayload writes a season pack folder holding the given episodes.
func packPayload(t *testing.T, release string, episodes ...int) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), release)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, e := range episodes {
		name := filepath.Join(dir, "Test.Show.S01E0"+string(rune('0'+e))+".1080p.WEB-DL.x264-PACK.mkv")
		if err := os.WriteFile(name, []byte("pack video"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// Review MUST 2: a plan's season pack imports only its live targets'
// episodes that are not on disk: it never replaces a file the library
// holds, never brings back an owner-offloaded episode the plan did not
// admit, and tags only what it imported for the plan.
func TestBingePackImportsOnlyItsTargets(t *testing.T) {
	for _, tc := range []struct{ name, e1 string }{{"owner file kept", "on disk"}, {"owner offload kept", "offloaded"}} {
		t.Run(tc.name, func(t *testing.T) {
			release := "Test.Show.S01.1080p.WEB-DL.x264-PACK"
			releases := []ports.Release{{Title: release, DownloadURL: "magnet:pack", Protocol: "torrent", Indexer: "idx", Seeders: 10, Size: 2 << 30}}
			client := &fakeClient{}
			svc, db, itemID := setup(t, releases, client)
			ctx := context.Background()
			item, _ := db.GetMediaItemFull(ctx, itemID)
			e1 := item.Seasons[0].Episodes[0]
			ownerPath := filepath.Join(item.Path, "Season 1", "owner-e1.mkv")
			switch tc.e1 {
			case "on disk":
				if err := os.MkdirAll(filepath.Dir(ownerPath), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(ownerPath, []byte("owner"), 0o644); err != nil {
					t.Fatal(err)
				}
				res, err := db.W.ExecContext(ctx, `INSERT INTO media_files(media_item_id,path,size,added_at) VALUES(?,?,5,0)`, itemID, ownerPath)
				if err != nil {
					t.Fatal(err)
				}
				fid, _ := res.LastInsertId()
				if _, err := db.W.ExecContext(ctx, `INSERT INTO media_file_episodes(media_file_id,episode_id) VALUES(?,?)`, fid, e1.ID); err != nil {
					t.Fatal(err)
				}
			case "offloaded":
				if _, err := db.W.ExecContext(ctx, `UPDATE episodes SET offloaded_at=1 WHERE id=?`, e1.ID); err != nil {
					t.Fatal(err)
				}
			}
			plan := bingeShow(t, db, itemID, 0)
			target := addTarget(t, db, plan, itemID, 2)
			out, err := svc.AcquireBingeTarget(ctx, BingeTarget{ID: target.ID, PlanID: plan, MediaItemID: itemID, Season: 1, Episode: 2,
				AllowPack: true, PackBudget: -1, MaxBytes: -1})
			if err != nil || out.DownloadID == 0 {
				t.Fatalf("pack grab: %+v %v", out, err)
			}
			client.statuses = []ports.DownloadStatus{{Handle: "h1", Name: release, State: ports.StateCompleted, Progress: 1, SavePath: packPayload(t, release, 1, 2)}}
			if err := svc.RefreshQueue(ctx); err != nil {
				t.Fatal(err)
			}
			rows, err := db.R.QueryContext(ctx, `SELECT f.path, fe.episode_id, f.binge_plan_id FROM media_files f JOIN media_file_episodes fe ON fe.media_file_id=f.id WHERE f.media_item_id=?`, itemID)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			byEp := map[int64][]string{}
			tagged := map[int64]bool{}
			for rows.Next() {
				var path string
				var ep int64
				var pid sql.NullInt64
				if err := rows.Scan(&path, &ep, &pid); err != nil {
					t.Fatal(err)
				}
				byEp[ep] = append(byEp[ep], path)
				tagged[ep] = pid.Valid
			}
			e2 := item.Seasons[0].Episodes[1]
			if len(byEp[e2.ID]) != 1 || !tagged[e2.ID] {
				t.Fatalf("E2 imported and tagged: %v %v", byEp, tagged)
			}
			switch tc.e1 {
			case "on disk":
				if len(byEp[e1.ID]) != 1 || byEp[e1.ID][0] != ownerPath || tagged[e1.ID] {
					t.Fatalf("the owner's E1 is untouched and untagged: %v %v", byEp, tagged)
				}
			case "offloaded":
				if len(byEp[e1.ID]) != 0 {
					t.Fatalf("the owner-offloaded E1 is not brought back: %v", byEp)
				}
			}
		})
	}
}

// Review 4: an automatic grab of a binge target refuses a release larger
// than the target's cap (or of unknown size); within it, it attaches.
func TestBingeOriginEnforcesTheTargetCap(t *testing.T) {
	small := ports.Release{Title: "Test.Show.S01E01.720p.WEB-DL.x264-S", DownloadURL: "magnet:s", Protocol: "torrent", Indexer: "idx", Size: 1 << 20}
	big := ports.Release{Title: "Test.Show.S01E01.2160p.WEB-DL.x264-B", DownloadURL: "magnet:b", Protocol: "torrent", Indexer: "idx", Size: 1 << 32}
	svc, db, itemID := setup(t, nil, &fakeClient{})
	ctx := context.Background()
	plan := bingeShow(t, db, itemID, 0)
	target := addTarget(t, db, plan, itemID, 1)
	if _, err := db.W.ExecContext(ctx, `UPDATE binge_targets SET max_bytes=? WHERE id=?`, int64(1<<30), target.ID); err != nil {
		t.Fatal(err)
	}
	w := EpisodeWantableFor(t, svc, itemID, 1)
	if _, err := svc.bingeOrigin(ctx, w, false, big.Size); !errors.Is(err, ErrNotBingeAdmitted) {
		t.Fatalf("over the cap: %v", err)
	}
	if _, err := svc.bingeOrigin(ctx, w, false, 0); !errors.Is(err, ErrNotBingeAdmitted) {
		t.Fatalf("unknown size under a cap: %v", err)
	}
	if b, err := svc.bingeOrigin(ctx, w, false, small.Size); err != nil || b.TargetID != target.ID {
		t.Fatalf("within the cap: %+v %v", b, err)
	}
}

// Review 7: a dormant plan admits nothing, so its show wants nothing a
// grab's origin would refuse.
func TestADormantPlansShowWantsNothing(t *testing.T) {
	svc, db, itemID := setup(t, nil, &fakeClient{})
	plan := bingeShow(t, db, itemID, 0)
	addTarget(t, db, plan, itemID, 1)
	if got := wantedEpisodesOf(t, svc, itemID); !got[1] {
		t.Fatalf("active: %v", got)
	}
	if _, err := db.W.ExecContext(context.Background(), `UPDATE binge_plans SET state='dormant' WHERE id=?`, plan); err != nil {
		t.Fatal(err)
	}
	if got := wantedEpisodesOf(t, svc, itemID); len(got) != 0 {
		t.Fatalf("dormant: %v", got)
	}
}

// Ending a plan leaves a grab running when the show still wants its
// episode on its own (a show that kept its mode).
func TestEndingKeepsAGrabTheShowStillWants(t *testing.T) {
	releases := []ports.Release{{Title: "Test.Show.S01E01.1080p.WEB-DL.x264-GRP", DownloadURL: "magnet:e1", Protocol: "torrent", Indexer: "idx", Seeders: 10, Size: 1 << 30}}
	client := &fakeClient{}
	svc, db, itemID := setup(t, releases, client)
	ctx := context.Background()
	plan := bingeShow(t, db, itemID, 0)
	target := addTarget(t, db, plan, itemID, 1)
	out, err := svc.AcquireBingeTarget(ctx, BingeTarget{ID: target.ID, PlanID: plan, MediaItemID: itemID, Season: 1, Episode: 1, MaxBytes: -1})
	if err != nil || out.DownloadID == 0 {
		t.Fatalf("grab: %+v %v", out, err)
	}
	// The show is back on its own monitoring, and the plan ends.
	if _, err := db.W.ExecContext(ctx, `UPDATE media_items SET monitor='all' WHERE id=?`, itemID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W.ExecContext(ctx, `UPDATE binge_plans SET state='ended' WHERE id=?`, plan); err != nil {
		t.Fatal(err)
	}
	if err := svc.CancelBingeDownloads(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if dl, _ := db.GetDownload(ctx, out.DownloadID); dl.State == "failed" || dl.State == "removed" {
		t.Fatalf("the grab the show still wants keeps going: %s", dl.State)
	}
	if len(client.removed) != 0 {
		t.Fatalf("nothing removed at the client: %v", client.removed)
	}
}

// A plan's pack is for one episode: a pack that keeps bringing that episode
// cut short is left alone, though the rest of its season is not short.
func TestABingePackShortOfItsEpisodeIsLeftAlone(t *testing.T) {
	pack := ports.Release{Title: "Test.Show.S01.1080p.WEB-DL.x264-PACK", DownloadURL: "magnet:pack", GUID: "p", Protocol: "torrent", Indexer: "idx", Seeders: 10, Size: 4 << 30}
	client := &fakeClient{}
	svc, db, itemID := setup(t, []ports.Release{pack}, client)
	ctx := context.Background()
	plan := bingeShow(t, db, itemID, 0)
	target := addTarget(t, db, plan, itemID, 1)
	for _, download := range []string{"1", "2"} {
		if err := db.RecordShortDelivery(ctx, sqlite.ShortDelivery{MediaItemID: itemID, ReleaseKey: normalizeRelease(pack.Title),
			PostKey: shortPost(pack), Season: 1, Episode: 1}, download); err != nil {
			t.Fatal(err)
		}
	}
	out, err := svc.AcquireBingeTarget(ctx, BingeTarget{ID: target.ID, PlanID: plan, MediaItemID: itemID, Season: 1, Episode: 1,
		MaxBytes: -1, AllowPack: true, PackBudget: 8 << 30})
	if err != nil || out.DownloadID != 0 || len(client.added) != 0 {
		t.Fatalf("grabbed a pack known short of its episode: %+v %v %v", out, client.added, err)
	}
}

func TestImportOnlyCutShort(t *testing.T) {
	cut := "x.mkv: " + mediainfo.TruncatedReasonPrefix + ": the container says 6.6 GB"
	for why, want := range map[string]bool{
		importFailedPrefix + nothingImportable + cut:                                  true,
		importFailedPrefix + nothingImportable + cut + "; y.mkv: unknown episode":     false,
		importFailedPrefix + nothingImportable + "y.mkv: unknown episode":             false,
		importFailedPrefix + libraryBlocksDestination + nothingImportable + "x: held": false,
		cut: false,
	} {
		if got := ImportOnlyCutShort(why); got != want {
			t.Errorf("%q = %v, want %v", why, got, want)
		}
	}
}
