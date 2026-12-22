package acquisition

import (
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/matcher"
	"github.com/pjunod/monarr/internal/ports"
)

// A matching pass reads a release once, and never lends one release's
// identity to another whose evidence differs.
func TestReleaseMatcherResolvesEachReleaseOnce(t *testing.T) {
	index := matcher.NewIdentityIndex([]domain.MediaItem{
		{ID: 1, Kind: domain.KindSeries, Title: "Ghosts", Year: 2019, IDs: domain.ExternalIDs{TVDB: 11}},
		{ID: 2, Kind: domain.KindSeries, Title: "Ghosts", Year: 2021, IDs: domain.ExternalIDs{TVDB: 22}},
	}, time.Now())
	matches := newReleaseMatcher(index)
	want := domain.EpisodeWantable{Item: 2, Title: "Ghosts", Year: 2021, Season: 1, Episode: 1,
		Identity: domain.MediaIdentity{Title: "Ghosts", Year: 2021, IDs: domain.ExternalIDs{TVDB: 22}}}

	bare := ports.Release{Title: "Ghosts.S01E01.1080p.WEB-DL", Indexer: "a"}
	again := bare
	again.Indexer, again.GUID = "b", "another-post"
	if matches.resolve(bare) != matches.resolve(again) {
		t.Error("the same name and IDs must be resolved once per pass")
	}
	withID, conflicted := bare, bare
	withID.IDs.TVDB = 22
	conflicted.IDs.TVDB = 22
	conflicted.IDIssues = []domain.IdentityIssue{{Code: "conflicting_ids", Provider: "tvdb", Values: []string{"22", "11"}}}

	if got := matches.resolve(bare).match(want); got.Code != "ambiguous_identity" {
		t.Errorf("bare name: %+v, want ambiguous_identity", got)
	}
	if got := matches.resolve(withID).match(want); !got.Matched {
		t.Errorf("matching ID: %+v, want a match", got)
	}
	if got := matches.resolve(conflicted).match(want); got.Matched || got.Code != "id_conflict" {
		t.Errorf("conflicting IDs: %+v, want id_conflict", got)
	}
}
