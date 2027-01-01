package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/hdr"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
)

// Migration 110 must leave hdr_tier saying what Info.HDRTier says of every
// record, whichever prober measured it, or the library list and the decisions
// disagree about the same file.
func TestMigration0110(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(`CREATE TABLE media_files(media_info TEXT,hdr_tier TEXT);
		CREATE TABLE release_measurements(release_key TEXT,tier TEXT)`); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, codec := range []string{"hevc", "av1", "h264"} {
		for rev := 0; rev <= mediainfo.ProberRevision; rev++ {
			for _, list := range [][]string{nil, {"hdr10"}, {"hlg"}, {"hdr10plus"}, {"hdr10", "hdr10plus"}, {"dv"}, {"dv", "hdr10"}} {
				info := mediainfo.Info{ProberRevision: rev, Video: &mediainfo.VideoInfo{Codec: codec, Width: 64, Height: 64, HDR: list}}
				b, err := json.Marshal(info)
				if err != nil {
					t.Fatal(err)
				}
				// What the column held before: the tier read without regard to age.
				fresh := info
				fresh.ProberRevision = mediainfo.ProberRevision
				if _, err = db.Exec("INSERT INTO media_files VALUES (?,?)", string(b), string(fresh.HDRTier())); err != nil {
					t.Fatal(err)
				}
				n++
			}
		}
	}
	raw, err := migrationsFS.ReadFile("migrations/0110_stale_hdr.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, _, _ := strings.Cut(string(raw), "-- +goose Down")
	if _, err = db.Exec(up); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("SELECT media_info,hdr_tier FROM media_files")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var b []byte
		var tier string
		var info mediainfo.Info
		if err := rows.Scan(&b, &tier); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, &info); err != nil {
			t.Fatal(err)
		}
		if tier != string(info.HDRTier()) {
			t.Errorf("%s: column %q, HDRTier %q", b, tier, info.HDRTier())
		}
		n--
	}
	if err := rows.Err(); err != nil || n != 0 {
		t.Fatalf("%d rows unread, err %v", n, err)
	}
}

// A prober revision retires only the release measurements it could change.
// Hiding them all set every release name free to be believed, and fetched,
// again.
func TestAProberRevisionKeepsUnaffectedReleaseMeasurements(t *testing.T) {
	db := openMigratedCopy(t)
	ctx := context.Background()
	id, err := db.CreateMediaItem(ctx, domain.MediaItem{Kind: domain.KindMovie, Title: "T", SortTitle: "t"})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []struct {
		key, codec string
		prober     int
	}{
		{"hevc now", "hevc", mediainfo.ProberRevision}, {"hevc r3", "hevc", 3}, {"before the column", "", 3},
		{"h264 r1", "h264", 1}, {"stale av1", "av1", 3}, {"stale hevc", "hevc", 1}, {"stale unknown", "", 2},
	} {
		if err := db.RecordReleaseMeasurement(ctx, ReleaseMeasurement{MediaItemID: id, ReleaseKey: r.key, Season: WholeRelease,
			Episode: WholeRelease, Tier: hdr.TierSDR, Codec: r.codec}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.W.ExecContext(ctx, `UPDATE release_measurements SET prober=? WHERE release_key=?`, r.prober, r.key); err != nil {
			t.Fatal(err)
		}
	}
	got, err := db.ReleaseMeasurements(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	kept := map[string]bool{}
	for _, m := range got {
		kept[m.ReleaseKey] = true
	}
	if len(kept) != 4 || !kept["hevc now"] || !kept["hevc r3"] || !kept["before the column"] || !kept["h264 r1"] {
		t.Fatalf("kept %v", kept)
	}
}
