package torznab

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/quality"
	"github.com/pjunod/monarr/internal/ports"
)

const feed = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed">
<channel>
<item>
  <title>Test.Show.S01E01.1080p.WEB-DL.x264-GRP</title>
  <guid>http://idx/details/1</guid>
  <link>http://idx/dl/1.torrent</link>
  <pubDate>Fri, 17 Jul 2026 10:00:00 +0000</pubDate>
  <enclosure url="http://idx/dl/1.torrent" length="1073741824" type="application/x-bittorrent"/>
  <torznab:attr name="seeders" value="42"/>
  <torznab:attr name="peers" value="7"/>
  <torznab:attr name="tvdbid" value="453187"/>
  <torznab:attr name="imdbid" value="tt33096993"/>
</item>
<item>
  <title>Test.Show.S01.1080p.BluRay.x264-PACK</title>
  <guid>http://idx/details/2</guid>
  <comments>http://idx/details/2#comments</comments>
  <link>http://idx/dl/2.torrent</link>
  <size>5368709120</size>
  <pubDate>Thu, 16 Jul 2026 10:00:00 +0000</pubDate>
</item>
<item>
  <title>Test.Show.S01E02.1080p.WEB-DL.x264-GRP</title>
  <guid isPermaLink="false">opaque-id-3</guid>
  <link>http://idx/dl/3.torrent</link>
  <size>1073741824</size>
  <pubDate>Thu, 16 Jul 2026 11:00:00 +0000</pubDate>
</item>
</channel>
</rss>`

const caps = `<?xml version="1.0"?><caps><server title="test"/><searching><search available="yes" supportedParams="q"/><tv-search available="yes" supportedParams="q,tvdbid,imdbid,season,ep"/><movie-search available="yes" supportedParams="q,imdbid,tmdbid"/></searching></caps>`

func newServer(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("apikey") == "" {
			w.Write([]byte(`<error code="100" description="Invalid API Key"/>`))
			return
		}
		queries = append(queries, r.URL.RawQuery)
		if r.URL.Query().Get("t") == "caps" {
			w.Write([]byte(caps))
			return
		}
		w.Write([]byte(feed))
	}))
	t.Cleanup(srv.Close)
	return srv, &queries
}

func TestSearchParsesFeed(t *testing.T) {
	srv, queries := newServer(t)
	c := New(ports.IndexerConfig{ID: 1, Name: "idx", URL: srv.URL, APIKey: "k",
		Protocol: "torrent", Categories: []int{5030, 5040}})

	rs, err := c.Search(context.Background(), domain.SearchQuery{Q: "Test Show S01E01", Season: 1, Episode: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 3 {
		t.Fatalf("releases = %d", len(rs))
	}
	r := rs[0]
	if r.Title != "Test.Show.S01E01.1080p.WEB-DL.x264-GRP" || r.Seeders != 42 ||
		r.Size != 1073741824 || r.DownloadURL != "http://idx/dl/1.torrent" ||
		r.Protocol != "torrent" || r.Indexer != "idx" {
		t.Errorf("release = %+v", r)
	}
	if r.IDs.TVDB != 453187 || r.IDs.IMDB != "tt33096993" {
		t.Errorf("release identities = %+v", r.IDs)
	}
	if rs[1].Size != 5368709120 {
		t.Errorf("size from <size> element: %+v", rs[1])
	}
	// Info links: URL guid works, <comments> wins over guid, and an opaque
	// (isPermaLink="false") guid must not leak into the UI as a dead link.
	if rs[0].InfoURL != "http://idx/details/1" {
		t.Errorf("guid info url = %q", rs[0].InfoURL)
	}
	if rs[1].InfoURL != "http://idx/details/2#comments" {
		t.Errorf("comments should win: %q", rs[1].InfoURL)
	}
	if rs[2].InfoURL != "" {
		t.Errorf("opaque guid should give no info url, got %q", rs[2].InfoURL)
	}
	// tvsearch with season/ep + categories requested.
	q := (*queries)[0]
	for _, want := range []string{"t=tvsearch", "season=1", "ep=1", "cat=5030%2C5040"} {
		if !contains(q, want) {
			t.Errorf("query %q missing %q", q, want)
		}
	}
}

func TestMovieSearchUsesPlainSearch(t *testing.T) {
	srv, queries := newServer(t)
	c := New(ports.IndexerConfig{Name: "idx", URL: srv.URL, APIKey: "k", Protocol: "torrent"})
	if _, err := c.Search(context.Background(), domain.SearchQuery{Q: "The Matrix 1999"}); err != nil {
		t.Fatal(err)
	}
	if !contains((*queries)[0], "t=search") {
		t.Errorf("movie query should use t=search: %q", (*queries)[0])
	}
}

func TestCapabilityModesAndIDWireForms(t *testing.T) {
	srv, queries := newServer(t)
	c := New(ports.IndexerConfig{ID: 91, Name: "idx", URL: srv.URL, APIKey: "k", Protocol: "torrent"})
	got, err := c.Capabilities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !got.Generic.Available || !got.TV.Parameters["tvdbid"] || !got.Movie.Parameters["imdbid"] {
		t.Fatalf("capabilities = %+v", got)
	}
	season, episode := 0, 1
	_ = season
	if _, err := c.Search(context.Background(), domain.SearchQuery{Mode: "tv", Kind: domain.KindSeries, ID: &domain.ExternalRef{Provider: "imdb", Value: "tt16867040"}, Season: 0, Episode: episode, SeasonSet: true, EpisodeSet: true}); err != nil {
		t.Fatal(err)
	}
	if got := (*queries)[len(*queries)-1]; !contains(got, "t=tvsearch") || !contains(got, "imdbid=tt16867040") || !contains(got, "season=0") || !contains(got, "ep=1") || contains(got, "q=") {
		t.Errorf("TV ID query = %q", got)
	}
	if _, err := c.Search(context.Background(), domain.SearchQuery{Mode: "movie", Kind: domain.KindMovie, ID: &domain.ExternalRef{Provider: "imdb", Value: "tt0137523"}}); err != nil {
		t.Fatal(err)
	}
	if got := (*queries)[len(*queries)-1]; !contains(got, "t=movie") || !contains(got, "imdbid=0137523") {
		t.Errorf("movie IMDb query = %q", got)
	}
}

func TestBookSearchUsesTheSelectedFormatFamilyCategory(t *testing.T) {
	srv, queries := newServer(t)
	c := New(ports.IndexerConfig{Name: "idx", URL: srv.URL, APIKey: "k", Protocol: "torrent"})

	for _, tc := range []struct {
		bookType quality.BookType
		want     string
	}{
		{quality.BookTypeEbook, "cat=7000%2C7020"},
		{quality.BookTypeAudiobook, "cat=3030"},
	} {
		if _, err := c.Search(context.Background(), domain.SearchQuery{
			Q: "Andy Weir Project Hail Mary", Kind: domain.KindBook, BookType: tc.bookType,
		}); err != nil {
			t.Fatal(err)
		}
		if got := (*queries)[len(*queries)-1]; !contains(got, tc.want) {
			t.Errorf("%s query %q missing %q", tc.bookType, got, tc.want)
		}
	}
}

func TestCapsAndErrors(t *testing.T) {
	srv, _ := newServer(t)
	good := New(ports.IndexerConfig{Name: "idx", URL: srv.URL, APIKey: "k", Protocol: "torrent"})
	if err := good.Test(context.Background()); err != nil {
		t.Errorf("caps test: %v", err)
	}
	bad := New(ports.IndexerConfig{Name: "idx", URL: srv.URL, APIKey: "", Protocol: "torrent"})
	if _, err := bad.Search(context.Background(), domain.SearchQuery{Q: "x"}); err == nil {
		t.Error("newznab error XML should surface as an error")
	}
}

// TestReachabilityFailsWhenNothingAnswers: the reachability test is the one
// caller that must not be forgiving. An address with nothing listening is a
// failed test, not a degraded success.
func TestReachabilityFailsWhenNothingAnswers(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	c := New(ports.IndexerConfig{ID: 9101, Name: "gone", URL: url, APIKey: "secret-key", Protocol: "torrent"})
	err := c.Test(context.Background())
	var remote *ports.RemoteError
	if !errors.As(err, &remote) || remote.Category != ports.RemoteTransport {
		t.Fatalf("Test on a closed port = %v, want a transport failure", err)
	}
	// The cause is kept so the failure can be diagnosed, but never the
	// request URL, which carries the API key.
	var dial *net.OpError
	if !errors.As(err, &dial) {
		t.Errorf("transport cause dropped: %v", err)
	}
	if strings.Contains(err.Error(), "secret-key") {
		t.Errorf("error leaks the API key: %v", err)
	}
}

// A URL that does not parse fails both tests with a message that names the
// URL as configured, never the request URL that carries the API key.
func TestMalformedURLFailsWithoutTheKey(t *testing.T) {
	c := New(ports.IndexerConfig{ID: 9102, Name: "typo", URL: "http://prowlarr:9696x/1", APIKey: "secret-key", Protocol: "torrent"})
	for name, err := range map[string]error{
		"reachability": c.Test(context.Background()),
		"search":       func() error { _, e := c.Search(context.Background(), domain.SearchQuery{Q: "x"}); return e }(),
	} {
		if err == nil {
			t.Fatalf("%s test passed on a URL that does not parse", name)
		}
		if strings.Contains(err.Error(), "secret-key") {
			t.Errorf("%s error leaks the API key: %v", name, err)
		}
		if !strings.Contains(err.Error(), "9696x") {
			t.Errorf("%s error does not say which URL is wrong: %v", name, err)
		}
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}

func TestPaginationCountsUnusableWireItems(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("t") == "caps" {
			_, _ = w.Write([]byte(caps))
			return
		}
		_, _ = w.Write([]byte(`<rss xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/"><channel><newznab:response offset="0" total="3"/><item><title>usable</title><link>http://example.invalid/dl</link></item><item><title>missing link</title></item></channel></rss>`))
	}))
	defer srv.Close()
	c := New(ports.IndexerConfig{URL: srv.URL, Protocol: "torrent"})
	page, err := c.SearchPage(context.Background(), domain.SearchQuery{Q: "show"}, 0)
	if err != nil || len(page.Releases) != 1 || page.NextOffset != 2 || page.Complete {
		t.Fatalf("%+v %v", page, err)
	}
}

func TestAutomaticCapabilitiesExposeTransientFailureInsteadOfAdvisoryFallback(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++; w.WriteHeader(http.StatusServiceUnavailable) }))
	defer srv.Close()
	c := New(ports.IndexerConfig{URL: srv.URL, Protocol: "torrent"})
	advisory, err := c.Capabilities(context.Background())
	if err != nil || !advisory.Degraded {
		t.Fatalf("interactive fallback changed: %+v %v", advisory, err)
	}
	if _, err = c.AcquisitionCapabilities(context.Background()); err == nil {
		t.Fatal("automatic discovery hid actual capability failure")
	}
	if calls != 2 {
		t.Fatalf("failure attempts lack actual requests: %d", calls)
	}
}
