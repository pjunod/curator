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
	for _, d := range []*mediainfo.DoViInfo{
		nil, {Profile: 10}, {Profile: 10, BLCompatID: 4}, {Profile: 8, BLCompatID: 1},
		{Profile: 10, RPUBase: "compatible"}, {Profile: 10, RPUBase: "none"},
	} {
		info := mediainfo.Info{Video: &mediainfo.VideoInfo{Codec: "av1", Width: 64, Height: 64, HDR: []string{"dv"}, DoVi: d}}
		b, err := json.Marshal(info)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec("INSERT INTO media_files VALUES (?, 'manual','dv')", string(b)); err != nil {
			t.Fatal(err)
		}
	}
	// Guard rows must stay untouched even when their JSON mentions DV.
	if _, err = db.Exec(`INSERT INTO media_files VALUES
 ('{"video":{"codec":"hevc","width":64,"height":64,"hdr":["dv"],"dovi":{"profile":8,"blCompatId":1}}}', 'probe','dv-p8'),
 ('{"video":{"codec":"av1","width":64,"height":64,"hdr":["dv"]}}','failed',''),
 ('{"video":{"codec":"av1","width":0,"height":64,"hdr":["dv"]}}','probe',''),
 ('{"video":{"codec":"av1","width":64,"height":64,"hdr":["hdr10"]}}','probe','hdr10'),
 ('invalid','probe','')`); err != nil {
		t.Fatal(err)
	}
	raw, err := migrationsFS.ReadFile("migrations/0109_av1_dv.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(string(raw)); err != nil {
		t.Fatal(err)
	}
	var untouched int
	if err := db.QueryRow("SELECT count(*) FROM media_files WHERE quality_provenance!='manual' AND hdr_tier IN ('dv-p8','hdr10','')").Scan(&untouched); err != nil || untouched != 5 {
		t.Fatalf("guard rows: %d, err %v", untouched, err)
	}
	rows, err := db.Query("SELECT media_info,hdr_tier FROM media_files WHERE quality_provenance='manual'")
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
