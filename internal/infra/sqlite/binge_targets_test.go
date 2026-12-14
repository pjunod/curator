package sqlite

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/domain"
)

// ADR 0033 §8: Re-match keeps a file's plan id while the file stays with its
// show as a primary file; a file moved to another title leaves the plan.
func TestRematchKeepsThePlanIDOnlyWithinTheShow(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	show := func(tmdb int64) int64 {
		id, err := db.CreateMediaItem(ctx, domain.MediaItem{Kind: domain.KindSeries, Title: "S", IDs: domain.ExternalIDs{TMDB: tmdb},
			Seasons: []domain.Season{{Number: 1, Episodes: []domain.Episode{{SeasonNumber: 1, EpisodeNumber: 1}}}}})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a, b := show(1), show(2)
	plan, _, err := db.CreateBingePlan(ctx, domain.BingePlan{MediaItemID: a, TmdbID: 1, State: "active", Issuer: "i",
		RequesterUserID: "u", Lookahead: 3, KeepAfter: 1, PauseDays: 21, SkipDays: 7},
		domain.BingeMember{Issuer: "i", UserID: "u", FromSeason: 1, FromEpisode: 1, State: "active", JoinedBy: "requester"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	file := func(path string) int64 {
		res, err := db.W.ExecContext(ctx, `INSERT INTO media_files(media_item_id,path,size,added_at,binge_plan_id) VALUES(?,?,1,0,?)`, a, path, plan.ID)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	stay, leave := file("/tv/a/e1.mkv"), file("/tv/a/e1b.mkv")
	rematch := func(op string, fileID int64, oldPath, newPath string, target int64) {
		now := time.Now().UnixMilli()
		if _, err := db.W.ExecContext(ctx, `INSERT INTO rematch_operations(operation_id,request_id,fingerprint,state,source_item_id,target_item_id,created_at,updated_at) VALUES(?,?,?,'moving',?,?,?,?)`,
			op, op, op, a, target, now, now); err != nil {
			t.Fatal(err)
		}
		if err := db.CommitRematch(ctx, RematchCommit{OperationID: op, SourceItemID: a, TargetItemID: target,
			Files: []RematchFileCommit{{FileID: fileID, OldPath: oldPath, NewPath: newPath, TargetItemID: target}}}); err != nil {
			t.Fatal(err)
		}
	}
	planOf := func(id int64) sql.NullInt64 {
		var v sql.NullInt64
		if err := db.R.QueryRowContext(ctx, `SELECT binge_plan_id FROM media_files WHERE id=?`, id).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	rematch("op1", stay, "/tv/a/e1.mkv", "/tv/a/S01E01.mkv", a)
	if got := planOf(stay); got.Int64 != plan.ID {
		t.Fatalf("a rematch within the show keeps the plan id: %v", got)
	}
	rematch("op2", leave, "/tv/a/e1b.mkv", "/tv/b/S01E01.mkv", b)
	if got := planOf(leave); got.Valid {
		t.Fatalf("a file moved to another title leaves the plan: %v", got)
	}
}

// §8: an import of a plan grab sets the file's plan id; the same grab
// committed as a replacement (an upgrade) or after the plan ended does not.
func TestCommitPlacementSetsThePlanIDOnlyForPlanImports(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name        string
		replacement string
		ended       bool
		replacing   bool
		want        bool
	}{{"plan import", "", false, false, true}, {"upgrade", "op-1", false, false, false}, {"after the end", "", true, false, false},
		{"in place of a file", "", false, true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			db := openTestDB(t)
			item, err := db.CreateMediaItem(ctx, domain.MediaItem{Kind: domain.KindSeries, Title: "S", IDs: domain.ExternalIDs{TMDB: 1}, Path: t.TempDir(),
				Seasons: []domain.Season{{Number: 1, Episodes: []domain.Episode{{SeasonNumber: 1, EpisodeNumber: 1}}}}})
			if err != nil {
				t.Fatal(err)
			}
			plan, _, err := db.CreateBingePlan(ctx, domain.BingePlan{MediaItemID: item, TmdbID: 1, State: "active", Issuer: "i",
				RequesterUserID: "u", Lookahead: 3, KeepAfter: 1, PauseDays: 21, SkipDays: 7},
				domain.BingeMember{Issuer: "i", UserID: "u", FromSeason: 1, FromEpisode: 1, State: "active", JoinedBy: "requester"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.AddBingeTarget(ctx, BingeTarget{PlanID: plan.ID, MediaItemID: item, Season: 1, Episode: 1}); err != nil {
				t.Fatal(err)
			}
			ts, _ := db.BingeTargets(ctx, plan.ID)
			dl, err := db.InsertBingeDownload(ctx, Download{MediaItemID: item, Season: 1, ReleaseTitle: "S.S01E01", State: "downloaded",
				Protocol: "torrent", Transfer: "x", WantableIDs: []string{"episode:1:1:1"}}, plan.ID, ts[0].ID, 1, 1, BingePriorityWindow)
			if err != nil {
				t.Fatal(err)
			}
			if tc.ended {
				if _, err := db.W.ExecContext(ctx, `UPDATE binge_plans SET state='ended' WHERE id=?`, plan.ID); err != nil {
					t.Fatal(err)
				}
			}
			if tc.replacement != "" {
				// The owner's upgrade of the episode: a replacement operation.
				if _, err := db.W.ExecContext(ctx, `INSERT INTO replacement_operations(operation_id,request_id,fingerprint,state,intent,scope,media_item_id,source_generation,blacklist_source_release,reason_code,reason,created_at,updated_at)
					VALUES(?,?,'fp','replacing','replace_quality','download',?,'',0,'upgrade','upgrade',1,1)`, tc.replacement, tc.replacement, item); err != nil {
					t.Fatal(err)
				}
				// Its source file, already removed.
				if _, err := db.W.ExecContext(ctx, `INSERT INTO replacement_operation_files(operation_id,media_file_id,file_generation,source_generation,path,removal_state,episode_ids)
					VALUES(?,999,'g','','/tv/old.mkv','removed',(SELECT json_array(id) FROM episodes WHERE media_item_id=?))`, tc.replacement, item); err != nil {
					t.Fatal(err)
				}
			}
			full, err := db.GetMediaItemFull(ctx, item)
			if err != nil {
				t.Fatal(err)
			}
			epID := full.Seasons[0].Episodes[0].ID
			if tc.replacing {
				res, err := db.W.ExecContext(ctx, `INSERT INTO media_files(media_item_id,path,size,added_at) VALUES(?,'/tv/owner.mkv',1,0)`, item)
				if err != nil {
					t.Fatal(err)
				}
				fid, _ := res.LastInsertId()
				if _, err := db.W.ExecContext(ctx, `INSERT INTO media_file_episodes(media_file_id,episode_id) VALUES(?,?)`, fid, epID); err != nil {
					t.Fatal(err)
				}
			}
			p := Placement{ID: "p-" + tc.name, DownloadID: dl.ID, SourceGeneration: dl.GenerationKey, SourceTransfer: dl.Transfer,
				Target: t.TempDir() + "/S01E01.mkv", ItemID: item, Size: 42, State: "prepared", ReplacementOperationID: tc.replacement,
				EpisodeIDs: []int64{epID}}
			if err := db.PreparePlacement(ctx, p); err != nil {
				t.Fatal(err)
			}
			if _, err := db.CommitPlacement(ctx, p); err != nil {
				t.Fatal(err)
			}
			var pid sql.NullInt64
			if err := db.R.QueryRowContext(ctx, `SELECT binge_plan_id FROM media_files WHERE path=?`, p.Target).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			if pid.Valid != tc.want || (tc.want && pid.Int64 != plan.ID) {
				t.Fatalf("plan id %v, want set=%v", pid, tc.want)
			}
			// A replay of the committed placement keeps what the commit wrote.
			if _, err := db.CommitPlacement(ctx, p); err != nil {
				t.Fatal(err)
			}
			var again sql.NullInt64
			if err := db.R.QueryRowContext(ctx, `SELECT binge_plan_id FROM media_files WHERE path=?`, p.Target).Scan(&again); err != nil {
				t.Fatal(err)
			}
			if again != pid {
				t.Fatalf("replay changed the tag: %v -> %v", pid, again)
			}
		})
	}
}

// A plan grab's import scope keeps the episodes its own download already
// placed (a resumed import), and drops one another file covers. Ending a
// plan cancels its held grabs too.
func TestBingeImportAllowlistAndCancellable(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	item, err := db.CreateMediaItem(ctx, domain.MediaItem{Kind: domain.KindSeries, Title: "S", IDs: domain.ExternalIDs{TMDB: 1},
		Seasons: []domain.Season{{Number: 1, Episodes: []domain.Episode{{SeasonNumber: 1, EpisodeNumber: 1}, {SeasonNumber: 1, EpisodeNumber: 2}, {SeasonNumber: 1, EpisodeNumber: 3}}}}})
	if err != nil {
		t.Fatal(err)
	}
	plan, _, err := db.CreateBingePlan(ctx, domain.BingePlan{MediaItemID: item, TmdbID: 1, State: "active", Issuer: "i",
		RequesterUserID: "u", Lookahead: 3, KeepAfter: 1, PauseDays: 21, SkipDays: 7},
		domain.BingeMember{Issuer: "i", UserID: "u", FromSeason: 1, FromEpisode: 1, State: "active", JoinedBy: "requester"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for e := 1; e <= 3; e++ {
		if _, err := db.AddBingeTarget(ctx, BingeTarget{PlanID: plan.ID, MediaItemID: item, Season: 1, Episode: e}); err != nil {
			t.Fatal(err)
		}
	}
	ts, _ := db.BingeTargets(ctx, plan.ID)
	dl, err := db.InsertBingeDownload(ctx, Download{MediaItemID: item, Season: 1, ReleaseTitle: "S.S01", State: "downloading",
		Protocol: "torrent", Transfer: "x", WantableIDs: []string{"season:1:1"}}, plan.ID, ts[0].ID, 1, 0, BingePriorityWindow)
	if err != nil {
		t.Fatal(err)
	}
	full, _ := db.GetMediaItemFull(ctx, item)
	ep := func(n int) int64 { return full.Seasons[0].Episodes[n-1].ID }
	file := func(path, generation string, episode int) {
		res, err := db.W.ExecContext(ctx, `INSERT INTO media_files(media_item_id,path,size,added_at,source_generation) VALUES(?,?,1,0,?)`, item, path, generation)
		if err != nil {
			t.Fatal(err)
		}
		fid, _ := res.LastInsertId()
		if _, err := db.W.ExecContext(ctx, `INSERT INTO media_file_episodes(media_file_id,episode_id) VALUES(?,?)`, fid, ep(episode)); err != nil {
			t.Fatal(err)
		}
	}
	file("/tv/e1.mkv", dl.GenerationKey, 1) // placed by this download before a restart
	file("/tv/e2.mkv", "someone-else", 2)   // the owner's
	allowed, binge, err := db.BingeImportAllowlist(ctx, dl.ID, dl.GenerationKey)
	if err != nil || !binge {
		t.Fatal(binge, err)
	}
	got := map[int64]bool{}
	for _, id := range allowed {
		got[id] = true
	}
	if !got[ep(1)] || got[ep(2)] || !got[ep(3)] {
		t.Fatalf("allowlist %v: E1 (its own) and E3, never the owner's E2", allowed)
	}
	if _, err := db.W.ExecContext(ctx, `UPDATE downloads SET state='held' WHERE id=?`, dl.ID); err != nil {
		t.Fatal(err)
	}
	cancel, err := db.BingePlanCancellable(ctx, plan.ID)
	if err != nil || len(cancel) != 1 || cancel[0].ID != dl.ID {
		t.Fatalf("a held grab is cancelled at the end: %v %v", cancel, err)
	}
}
