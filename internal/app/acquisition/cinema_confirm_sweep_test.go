package acquisition

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/ports"
)

// A file nobody ever asked Cinema about gets its scan request from the
// sweep, once it is past the import grace, and only once a Cinema exists.
func TestSweepAsksCinemaAboutFilesWithNoRequest(t *testing.T) {
	ctx := context.Background()
	svc, db, movieID := autoSetup(t, nil, &fakeClient{})
	item, _ := db.GetMediaItemFull(ctx, movieID)
	path := filepath.Join(item.Path, "Test Movie (2024).mkv")
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpsertFile(ctx, movieID, 0, path, 1); err != nil {
		t.Fatal(err)
	}

	// Just written: left to the import that wrote it.
	if n, err := svc.ConfirmUnrequestedInCinema(ctx); err != nil || n != 0 {
		t.Fatalf("fresh file: asked %d, %v; want none inside the grace", n, err)
	}
	old := time.Now().Add(-2 * cinemaConfirmGrace).UnixMilli()
	if _, err := db.W.ExecContext(ctx, `UPDATE media_files SET added_at=? WHERE path=?`, old, path); err != nil {
		t.Fatal(err)
	}

	// No Cinema configured: nothing to ask, and not an error.
	if n, err := svc.ConfirmUnrequestedInCinema(ctx); err != nil || n != 0 {
		t.Fatalf("no cinema: asked %d, %v", n, err)
	}
	if _, err := db.AddNotifier(ctx, ports.NotifierConfig{Type: "plurx", Name: "cinema", Enabled: true, OnImport: true, Settings: map[string]string{"url": "http://cinema"}}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetMeta(ctx, cinemaConfirmCursor, "0"); err != nil {
		t.Fatal(err)
	}
	if n, err := svc.ConfirmUnrequestedInCinema(ctx); err != nil || n != 1 {
		t.Fatalf("asked %d, %v; want the item", n, err)
	}
	dels, err := db.ListItemDeliveries(ctx, movieID, 10)
	if err != nil || len(dels) != 1 || len(dels[0].ExpectedFiles) != 1 || dels[0].ExpectedFiles[0].Path != path {
		t.Fatalf("deliveries = %+v, %v; want one request naming the file", dels, err)
	}
	st, _ := svc.ItemStatus(ctx, movieID, -1)
	if s := stageOf(t, st, StageCinemaNotified); s.State != StatusActive {
		t.Fatalf("cinema notified = %+v, want sending without a click", s)
	}

	// Asked once: later sweeps leave it alone, wrapping the walk instead.
	for i := 0; i < 2; i++ {
		if n, err := svc.ConfirmUnrequestedInCinema(ctx); err != nil || n != 0 {
			t.Fatalf("sweep %d after asking: %d, %v; want none", i, n, err)
		}
	}
	if again, _ := db.ListItemDeliveries(ctx, movieID, 10); len(again) != 1 || again[0].Attempt != dels[0].Attempt {
		t.Fatalf("deliveries after more sweeps = %+v, want the one request untouched", again)
	}
}

// A folder larger than one request can name leaves files that are never on
// any request. The sweep asks once and stops: re-asking would reset Cinema's
// read-back to "waiting" every pass, forever.
func TestSweepAsksOnceWhenSomeFilesCanNeverBeNamed(t *testing.T) {
	ctx := context.Background()
	svc, db, movieID := autoSetup(t, nil, &fakeClient{})
	item, _ := db.GetMediaItemFull(ctx, movieID)
	old := time.Now().Add(-2 * cinemaConfirmGrace).UnixMilli()
	for i := 0; i <= ports.MaxExpectedFiles; i++ {
		path := filepath.Join(item.Path, fmt.Sprintf("part-%03d.mkv", i))
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := db.UpsertFile(ctx, movieID, 0, path, 1); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.W.ExecContext(ctx, `UPDATE media_files SET added_at=?`, old); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddNotifier(ctx, ports.NotifierConfig{Type: "plurx", Name: "cinema", Enabled: true, OnImport: true, Settings: map[string]string{"url": "http://cinema"}}); err != nil {
		t.Fatal(err)
	}
	if n, err := svc.ConfirmUnrequestedInCinema(ctx); err != nil || n != 1 {
		t.Fatalf("first sweep asked %d, %v; want the item once", n, err)
	}
	first, _ := db.ListItemDeliveries(ctx, movieID, 10)
	if len(first) != 1 {
		t.Fatalf("deliveries = %+v", first)
	}
	for i := 0; i < 3; i++ {
		if n, err := svc.ConfirmUnrequestedInCinema(ctx); err != nil || n != 0 {
			t.Fatalf("sweep %d asked %d, %v; want none", i, n, err)
		}
	}
	if again, _ := db.ListItemDeliveries(ctx, movieID, 10); len(again) != 1 || again[0].Attempt != first[0].Attempt {
		t.Fatalf("request re-asked: %+v", again)
	}
}
