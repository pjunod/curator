package library

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/quality"
)

func TestScanContinuesWhenOneCopyFolderIsUnavailable(t *testing.T) {
	for _, failure := range []string{"missing copy root", "unreadable primary folder", "incomplete copy walk"} {
		t.Run(failure, func(t *testing.T) {
			svc, _, _ := newService(t)
			svc.WithQueue(&fakeQueue{})
			ctx := context.Background()
			addRoot := func(path string) domain.RootFolder {
				t.Helper()
				if err := os.Mkdir(path, 0o755); err != nil {
					t.Fatal(err)
				}
				root, err := svc.AddRootFolder(ctx, path, domain.RootKindOf(domain.KindSeries))
				if err != nil {
					t.Fatal(err)
				}
				return root
			}
			base := t.TempDir()
			copyRoot := addRoot(filepath.Join(base, "00-copy"))
			primaryRoot := addRoot(filepath.Join(base, "01-primary"))
			item, err := svc.Add(ctx, AddRequest{Kind: domain.KindSeries, TMDBID: 100, RootFolderID: primaryRoot.ID, Monitored: true})
			if err != nil {
				t.Fatal(err)
			}
			item, err = svc.AddCopy(ctx, item.ID, CopyRequest{RootFolderID: copyRoot.ID, QualityProfileID: 2, Monitored: true})
			if err != nil {
				t.Fatal(err)
			}
			alternate := item.Copies[0]
			workingDir, blockedDir := item.Path, alternate.Path
			workingID, blockedID := int64(0), alternate.ID
			if failure == "unreadable primary folder" {
				workingDir, blockedDir = blockedDir, workingDir
				workingID, blockedID = blockedID, workingID
			}
			writeFile := func(dir, name string) string {
				t.Helper()
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(dir, name)
				if err := os.WriteFile(path, []byte("sample media"), 0o644); err != nil {
					t.Fatal(err)
				}
				return path
			}
			requireFiles := func(want map[string]int64) {
				t.Helper()
				got, err := svc.Get(ctx, item.ID)
				if err != nil {
					t.Fatal(err)
				}
				files := make(map[string]int64, len(got.Files))
				for _, file := range got.Files {
					files[file.Path] = file.CopyID
				}
				if !maps.Equal(files, want) {
					t.Fatalf("catalogue files = %v, want %v", files, want)
				}
			}
			staleWorking := writeFile(workingDir, "Test.Show.S01E01.mkv")
			staleBlocked := writeFile(blockedDir, "Test.Show.S01E01.mkv")
			if report, err := svc.Scan(ctx); err != nil || report.FilesLinked != 2 {
				t.Fatalf("baseline scan = %+v, %v", report, err)
			}
			requireFiles(map[string]int64{staleWorking: workingID, staleBlocked: blockedID})

			for _, path := range []string{staleWorking, staleBlocked} {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			newWorking := writeFile(workingDir, "A.Test.Show.S01E02.mkv")
			newBlocked := writeFile(blockedDir, "A.Test.Show.S01E02.mkv")
			var restore func() error
			switch failure {
			case "missing copy root":
				moved := filepath.Join(base, "offline")
				if err := os.Rename(copyRoot.Path, moved); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Rename(moved, copyRoot.Path) })
				restore = func() error { return os.Rename(moved, copyRoot.Path) }
			case "unreadable primary folder":
				if err := os.Chmod(blockedDir, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(blockedDir, 0o755) })
				if _, err := os.ReadDir(blockedDir); !errors.Is(err, os.ErrPermission) {
					t.Skipf("fixture cannot deny directory access: %v", err)
				}
				restore = func() error { return os.Chmod(blockedDir, 0o755) }
			case "incomplete copy walk":
				// The walk observes the new file before this later entry fails.
				symlink := filepath.Join(blockedDir, "Z-link")
				if err := os.Symlink(newWorking, symlink); err != nil {
					t.Fatal(err)
				}
				restore = func() error { return os.Remove(symlink) }
			}

			report, err := svc.Scan(ctx)
			if err != nil || report.ItemsScanned != 1 || report.FilesLinked != 1 || report.FilesRemoved != 1 {
				t.Fatalf("partial scan = %+v, %v", report, err)
			}
			requireFiles(map[string]int64{newWorking: workingID, staleBlocked: blockedID})
			if err := restore(); err != nil {
				t.Fatal(err)
			}

			report, err = svc.Scan(ctx)
			if err != nil || report.ItemsScanned != 1 || report.FilesLinked != 1 || report.FilesRemoved != 1 {
				t.Fatalf("recovery scan = %+v, %v", report, err)
			}
			requireFiles(map[string]int64{newWorking: workingID, newBlocked: blockedID})
		})
	}
}

func TestBookScanKeepsFilesWithinTheEditionFolder(t *testing.T) {
	svc, db, _ := newService(t)
	svc.WithBooks(fakeBooks{})
	ctx := context.Background()
	primary, err := svc.AddRootFolder(ctx, t.TempDir(), domain.RootKindOf(domain.KindBook))
	if err != nil {
		t.Fatal(err)
	}
	offline, err := svc.AddRootFolder(ctx, t.TempDir(), domain.RootKindOf(domain.KindBook))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Add(ctx, AddRequest{
		Kind: domain.KindBook, OLID: "OL17091839W", BookType: quality.BookTypeEbook, RootFolderID: primary.ID,
	}); err != nil {
		t.Fatal(err)
	}
	item, err := svc.Add(ctx, AddRequest{
		Kind: domain.KindBook, OLID: "OL17091839W", BookType: quality.BookTypeAudiobook, RootFolderID: offline.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(item.Copies) != 1 || item.Copies[0].RootFolderID != offline.ID || item.Copies[0].Path == item.Path {
		t.Fatalf("expected an audiobook edition in a separate folder, got %+v", item.Copies)
	}
	if err := os.Remove(offline.Path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(item.Path, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(item.Path, "Project Hail Mary.m4b")
	if err := os.WriteFile(path, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	if report, err := svc.Scan(ctx); err != nil || report.FilesLinked != 1 {
		t.Fatalf("scan with unavailable audiobook root = %+v, %v", report, err)
	}
	files, err := db.ListFilesForItem(ctx, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Path != path || files[0].CopyID != 0 {
		t.Fatalf("file in primary folder must stay in its scope, got %+v", files)
	}
}
