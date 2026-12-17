package acquisition

import (
	"context"
	"testing"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/ports"
)

type pagedStub struct {
	ports.Indexer
	got domain.SearchQuery
}

func (p *pagedStub) SearchPage(_ context.Context, q domain.SearchQuery, offset int) (ports.IndexerPage, error) {
	p.got = q
	return ports.IndexerPage{Releases: []ports.Release{{Title: "a"}}, Total: 2400, MetadataKnown: true, Offset: offset}, nil
}

type flatStub struct{ ports.Indexer }

func (flatStub) Search(context.Context, domain.SearchQuery) ([]ports.Release, error) {
	return []ports.Release{{Title: "a"}, {Title: "b"}}, nil
}

// The search test asks for one page, and keeps the page metadata when the
// indexer pages, so it can say how many releases matched.
func TestSearchTestPageKeepsPageMetadata(t *testing.T) {
	paged := &pagedStub{}
	page, err := SearchTestPage(context.Background(), paged, "dune")
	if err != nil || !page.MetadataKnown || page.Total != 2400 || len(page.Releases) != 1 {
		t.Fatalf("paged = %+v, %v", page, err)
	}
	if paged.got.Q != "dune" || paged.got.Mode != "generic" {
		t.Errorf("query = %+v, want a generic search for the terms", paged.got)
	}
	page, err = SearchTestPage(context.Background(), flatStub{}, "")
	if err != nil || page.MetadataKnown || len(page.Releases) != 2 {
		t.Fatalf("unpaged = %+v, %v", page, err)
	}
}
