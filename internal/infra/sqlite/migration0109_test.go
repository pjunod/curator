package sqlite

import (
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/pjunod/monarr/internal/domain/mediainfo"
)

func TestMigration0109(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("CREATE TABLE media_files(media_info TEXT,quality_provenance TEXT,hdr_tier TEXT)"); err != nil {
		t.Fatal(err)
	}
	for _, d := range []*mediainfo.DoViInfo{nil, {Profile: 10}, {Profile: 10, BLCompatID: 4}, {Profile: 8, BLCompatID: 1}, {Profile: 10, RPUBase: "compatible"}} {
		info := mediainfo.Info{Video: &mediainfo.VideoInfo{Codec: "av1", Width: 64, Height: 64, HDR: []string{"dv"}, DoVi: d}}
		b, err := json.Marshal(info)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec("INSERT INTO media_files VALUES (?, 'manual','dv')", string(b)); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := migrationsFS.ReadFile("migrations/0109_av1_dv.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(string(raw)); err != nil {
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
			t.Errorf("%s: got %s want %s", b, tier, info.HDRTier())
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}
