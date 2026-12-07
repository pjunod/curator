package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
)

// Migration 0094 (ADR 0010 §6): a series adopted before monitoring policy was
// stored moves to new_seasons from its add date, and its later seasons with
// no files are checked. Nothing is unchecked; other series are untouched.
func TestMigration0094RaisesSeasonsThatBeganAfterAdoption(t *testing.T) {
	ctx := context.Background()
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	goose.SetBaseFS(migrationsFS)
	goose.SetLogger(goose.NopLogger())
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpToContext(ctx, db.W, "migrations", 93); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.W.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	added := time.Date(2026, 7, 24, 23, 42, 0, 0, time.UTC).UnixMilli()
	item := func(id int64, since string, offloaded int64) {
		exec(`INSERT INTO media_items(id,kind,title,sort_title,added_at,updated_at,monitor_since,offloaded_at) VALUES(?,'series','S','s',?,?,?,?)`,
			id, added, added, since, offloaded)
	}
	adopted := func(id int64, since string) {
		item(id, since, 0)
		exec(`UPDATE media_items SET monitor='none', origin='adopted' WHERE id=?`, id)
	}
	season := func(item int64, n, mon int, offloaded int64) {
		exec(`INSERT INTO seasons(media_item_id,number,monitored,offloaded_at) VALUES(?,?,?,?)`, item, n, mon, offloaded)
	}
	var nextEpisode int64
	episode := func(item int64, s, e int, air string, mon int, file bool) {
		nextEpisode++
		exec(`INSERT INTO episodes(id,media_item_id,season_number,episode_number,air_date,monitored) VALUES(?,?,?,?,?,?)`,
			nextEpisode, item, s, e, air, mon)
		if file {
			exec(`INSERT INTO media_files(id,media_item_id,path,added_at) VALUES(?,?,?,1)`, nextEpisode, item, "/f/"+string(rune('a'+nextEpisode)))
			exec(`INSERT INTO media_file_episodes(media_file_id,episode_id) VALUES(?,?)`, nextEpisode, nextEpisode)
		}
	}

	// 1: the reported shape. Specials and S1 aired before adoption (S1 on
	// disk); S2 aired before adoption with nothing on disk; S3 was known but
	// empty at adoption and has since aired; S4 began after adoption but a
	// file already arrived; S5 is offloaded; S6 is an empty placeholder that
	// arrived checked under 'all'.
	item(1, "", 0)
	season(1, 0, 0, 0)
	episode(1, 0, 1, "2022-04-29", 0, false)
	season(1, 1, 0, 0)
	episode(1, 1, 1, "2022-01-24", 0, true)
	season(1, 2, 0, 0)
	episode(1, 2, 1, "2023-10-29", 0, false)
	season(1, 3, 0, 0)
	episode(1, 3, 1, "2026-11-01", 0, false)
	episode(1, 3, 2, "", 0, false)
	season(1, 4, 0, 0)
	episode(1, 4, 1, "2026-08-01", 0, true)
	episode(1, 4, 2, "2026-08-08", 0, false)
	season(1, 5, 0, 1)
	episode(1, 5, 1, "2026-09-01", 0, false)
	season(1, 6, 1, 0)

	// 2: a pre-adoption episode is checked, so its flags are a person's
	// selection, not adoption's.
	item(2, "", 0)
	season(2, 1, 0, 0)
	episode(2, 1, 1, "2022-01-01", 1, false)
	season(2, 2, 0, 0)
	episode(2, 2, 1, "2026-11-01", 0, false)

	// 3: the whole show is offloaded (ADR 0028).
	item(3, "", 1)
	season(3, 1, 0, 0)
	episode(3, 1, 1, "2022-01-01", 0, false)
	season(3, 2, 0, 0)
	episode(3, 2, 1, "2026-11-01", 0, false)

	// 4: added after 0036, so its policy was recorded when it was chosen.
	item(4, "2026-07-24", 0)
	season(4, 1, 0, 0)
	episode(4, 1, 1, "2022-01-01", 0, false)
	season(4, 2, 0, 0)
	episode(4, 2, 1, "2026-11-01", 0, false)

	// 5: adopted between 0036 and this release, stored as 'none'.
	adopted(5, "2026-07-24")
	season(5, 1, 0, 0)
	episode(5, 1, 1, "2022-01-01", 0, true)
	season(5, 2, 0, 0)
	episode(5, 2, 1, "2026-11-01", 0, false)

	// 6: adopted, but a person later chose Manual selection in Edit.
	adopted(6, "2026-09-01")
	season(6, 1, 0, 0)
	episode(6, 1, 1, "2022-01-01", 0, true)
	season(6, 2, 0, 0)
	episode(6, 2, 1, "2026-11-01", 0, false)

	if err := goose.UpToContext(ctx, db.W, "migrations", 94); err != nil {
		t.Fatal(err)
	}

	policy := func(id int64) (mode, since string, boundary int) {
		t.Helper()
		if err := db.W.QueryRowContext(ctx, `SELECT monitor,monitor_since,monitor_season FROM media_items WHERE id=?`, id).Scan(&mode, &since, &boundary); err != nil {
			t.Fatal(err)
		}
		return
	}
	seasonMon := func(id int64, n int) bool {
		t.Helper()
		var mon int
		if err := db.W.QueryRowContext(ctx, `SELECT monitored FROM seasons WHERE media_item_id=? AND number=?`, id, n).Scan(&mon); err != nil {
			t.Fatal(err)
		}
		return mon == 1
	}
	episodeMons := func(id int64, n int) (out []bool) {
		t.Helper()
		rows, err := db.W.QueryContext(ctx, `SELECT monitored FROM episodes WHERE media_item_id=? AND season_number=? ORDER BY episode_number`, id, n)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var mon int
			if err := rows.Scan(&mon); err != nil {
				t.Fatal(err)
			}
			out = append(out, mon == 1)
		}
		return out
	}

	if mode, since, boundary := policy(1); mode != "new_seasons" || since != "2026-07-24" || boundary != 3 {
		t.Fatalf("adopted series policy = %q %q %d", mode, since, boundary)
	}
	for n, want := range map[int]bool{0: false, 1: false, 2: false, 3: true, 4: false, 5: false, 6: true} {
		if got := seasonMon(1, n); got != want {
			t.Errorf("series 1 season %d monitored = %v, want %v", n, got, want)
		}
	}
	if got := episodeMons(1, 3); len(got) != 2 || !got[0] || !got[1] {
		t.Errorf("season begun after adoption: episodes %v, want all checked", got)
	}
	if got := episodeMons(1, 2); len(got) != 1 || got[0] {
		t.Errorf("season aired before adoption must stay unchecked: %v", got)
	}
	if got := episodeMons(1, 4); len(got) != 2 || got[0] || got[1] {
		t.Errorf("season with a file is left to the person: %v", got)
	}
	if got := episodeMons(1, 5); len(got) != 1 || got[0] {
		t.Errorf("offloaded season must stay unchecked: %v", got)
	}

	for _, id := range []int64{2, 3} {
		if mode, since, boundary := policy(id); mode != "all" || since != "" || boundary != 0 {
			t.Errorf("series %d policy changed: %q %q %d", id, mode, since, boundary)
		}
		if seasonMon(id, 2) || episodeMons(id, 2)[0] {
			t.Errorf("series %d season 2 was raised", id)
		}
	}
	if mode, since, _ := policy(4); mode != "all" || since != "2026-07-24" || seasonMon(4, 2) {
		t.Errorf("series 4 changed: %q %q", mode, since)
	}
	if mode, since, boundary := policy(5); mode != "new_seasons" || since != "2026-07-24" || boundary != 2 || !seasonMon(5, 2) || !episodeMons(5, 2)[0] || seasonMon(5, 1) {
		t.Errorf("series adopted as 'none' = %q %q %d", mode, since, boundary)
	}
	if mode, _, _ := policy(6); mode != "none" || seasonMon(6, 2) {
		t.Errorf("a later Manual selection was overridden: %q", mode)
	}
	if !episodeMons(2, 1)[0] {
		t.Error("a checked episode was cleared")
	}
}
