package acquisition

import (
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Open searches: what a season comparison is doing right now.
//
// A season search is a job that may run, wait for an indexer, or queue
// behind another comparison for minutes or hours. Its search record is only
// written when it decides, so until then the item page said "not searched"
// and nothing else in the app showed it. This is a read-only projection of
// the open jobs (ADR 0024 addendum): their payload checkpoint and the
// deferral reason the queue stores on the row.

// Open search states.
const (
	SearchComparing = "comparing" // running now
	SearchWaiting   = "waiting"   // started, or held for a reason other than its turn
	SearchQueued    = "queued"    // waiting its turn behind another comparison
)

// OpenSearch is one open season comparison.
type OpenSearch struct {
	JobID       int64  `json:"jobId"`
	MediaItemID int64  `json:"mediaItemId"`
	Title       string `json:"title"`
	CopyID      int64  `json:"copyId"`
	Season      int    `json:"season"`
	// AskedBy: you, automatic, backlog, retry.
	AskedBy string `json:"askedBy"`
	State   string `json:"state"`
	// Position is the place in line of a queued comparison, from 1.
	Position int `json:"position,omitempty"`
	// Reason is a stable code (see searchReasons); Detail its words.
	Reason  string `json:"reason"`
	Detail  string `json:"detail"`
	Indexer string `json:"indexer,omitempty"`
	// Answered of Indexers have answered the season query; Releases seen so far.
	Answered int   `json:"answered"`
	Indexers int   `json:"indexers"`
	Releases int   `json:"releases"`
	NextAt   int64 `json:"nextAt,omitempty"` // unix ms; 0 = no wait
	Since    int64 `json:"since,omitempty"`  // unix ms the comparison started
}

// searchReason maps the deferral reasons runSeasonSearch and the indexer
// budget store on the job row to a stable code and the panel's words. {indexer}
// is the indexer being waited for. Matching is by prefix; the test
// TestEveryDeferralReasonHasACode keeps this in step with the code.
type searchReason struct{ prefix, code, text string }

var searchReasons = []searchReason{
	{"provider retry delay", "provider_backoff", "waiting for {indexer} (it asked us to slow down)"},
	{"provider RetryAt", "provider_backoff", "waiting for {indexer} (it asked us to slow down)"},
	{"provider search deferred", "provider_backoff", "waiting for {indexer} (it asked us to slow down)"},
	{"indexer search request allowance exhausted", "allowance_spent", "{indexer}'s request allowance is used up"},
	{"indexer interactive request allowance exhausted", "allowance_spent", "{indexer}'s request allowance is used up"},
	{"waiting for admitted season comparison", "behind_comparison", "queued behind another season search"},
	{"waiting for manual request capacity", "capacity", "waiting for enough request allowance to search the whole season"},
	{"waiting for capacity", "capacity", "waiting for enough request allowance to search the whole season"},
	{waitingForDownloads, "download_queue", "waiting for the download queue to shorten before looking for better copies"},
	{"waiting for remaining active plan work", "active_downloads", "waiting for this season's current downloads to finish"},
	{"retrying capability scope", "indexer_retry", "retrying {indexer} after an error"},
	{"retrying incomplete provider scope", "indexer_retry", "retrying {indexer} after an error"},
	{"library changed during discovery", "library_changed", "the library changed; searching again"},
	{"refreshing interrupted discovery evidence", "restarting", "the search ran out of time; starting again"},
	{"a failed grab asked for a fresh comparison", "regrab", "a grab failed; searching again"},
	{"promoted to a manual comparison", "promoted", "starting now"},
	{"new discovery epoch after genuine incomplete comparison", "next_epoch", "some indexers couldn't be searched; searching again later"},
}

func reasonFor(lastError string) (code, text string) {
	reason, _, _ := strings.Cut(lastError, "; retry at ")
	for _, r := range searchReasons {
		if strings.HasPrefix(reason, r.prefix) {
			return r.code, r.text
		}
	}
	if reason == "" {
		return "", ""
	}
	return "other", "waiting"
}

// OpenSearches lists open season comparisons, for one item or (itemID 0)
// all of them, comparing first, then started ones waiting, then the queue.
func (s *Service) OpenSearches(ctx context.Context, itemID int64) ([]OpenSearch, error) {
	limit := 500 // Activity's list
	if itemID != 0 {
		limit = 10000 // one item's own jobs: never cut
	}
	jobs, err := s.db.OpenSeasonJobs(ctx, SeasonSearchJobKind, itemID, limit)
	if err != nil {
		return nil, err
	}
	names := map[int64]string{}
	enabled := 0
	if cfgs, err := s.db.ListIndexers(ctx); err == nil {
		for _, c := range cfgs {
			names[c.ID] = c.Name
			if c.Enabled {
				enabled++
			}
		}
	}
	out := make([]OpenSearch, 0, len(jobs))
	// Place in line, per class: a manual comparison waits only behind
	// manual ones. The whole list is in lease order; one item's is not.
	queued := map[bool]int{}
	for _, j := range jobs {
		var p seasonCheckpoint
		if json.Unmarshal([]byte(j.Payload), &p) != nil || p.ItemID == 0 {
			continue
		}
		o := OpenSearch{JobID: j.ID, MediaItemID: p.ItemID, Title: j.Title, CopyID: p.CopyID, Season: p.Season,
			AskedBy: askedBy(p), Releases: len(p.Releases), Indexers: enabled}
		if !p.Started.IsZero() {
			o.Since = p.Started.UnixMilli()
		}
		seen, answered := map[int64]bool{}, map[int64]bool{}
		waitingOn := int64(0)
		for _, sc := range p.Scopes {
			seen[sc.IndexerID] = true
			if sc.EpisodeID == 0 && sc.Complete && !sc.Degraded {
				answered[sc.IndexerID] = true
			}
			if waitingOn == 0 && !sc.Complete && !sc.Degraded {
				waitingOn = sc.IndexerID
			}
		}
		if len(seen) > 0 {
			o.Indexers = len(seen)
		}
		o.Answered = len(answered)
		o.Indexer = names[waitingOn]
		o.Reason, o.Detail = reasonFor(j.LastError)
		indexer := o.Indexer
		if indexer == "" {
			indexer = "an indexer"
		}
		o.Detail = strings.ReplaceAll(o.Detail, "{indexer}", indexer)
		if j.RunAfter > time.Now().UnixMilli() {
			o.NextAt = j.RunAfter
		}
		switch {
		case j.State == "leased":
			o.State, o.Reason, o.Detail, o.NextAt = SearchComparing, "", "comparing releases", 0
		case p.Started.IsZero() && (o.Reason == "" || o.Reason == "behind_comparison"):
			if itemID == 0 {
				queued[p.Manual]++
				o.Position = queued[p.Manual]
			} else {
				ahead, err := s.db.QueuedSeasonJobsAhead(ctx, SeasonSearchJobKind, p.Manual, j.Priority, j.RunAfter, j.ID)
				if err != nil {
					return nil, err
				}
				o.Position = ahead + 1
			}
			o.State = SearchQueued
			o.Reason, o.Detail = "behind_comparison", "queued behind another season search"
		default:
			o.State = SearchWaiting
		}
		out = append(out, o)
	}
	rank := map[string]int{SearchComparing: 0, SearchWaiting: 1, SearchQueued: 2}
	sort.SliceStable(out, func(a, b int) bool { return rank[out[a].State] < rank[out[b].State] })
	return out, nil
}

func askedBy(p seasonCheckpoint) string {
	switch {
	case p.Manual:
		return "you"
	case p.Trigger == "backlog":
		return "backlog"
	case p.Trigger == "failed_search" || p.Trigger == seasonTriggerFailedAcquisition:
		return "retry"
	}
	return "automatic"
}

// openSearchFor is the item's open comparison for a copy and season, if any.
func openSearchFor(open []OpenSearch, copyID int64, season int) *OpenSearch {
	for i := range open {
		if open[i].CopyID == copyID && open[i].Season == season {
			return &open[i]
		}
	}
	return nil
}

// stageDetail is the Searched stage's words for an open comparison.
func (o OpenSearch) stageDetail() string {
	who := map[string]string{"you": "you asked", "backlog": "backlog", "retry": "retry", "automatic": "automatic"}[o.AskedBy]
	d := who + " · " + o.Detail
	if o.Position > 0 {
		d += " (#" + strconv.Itoa(o.Position) + " in line)"
	}
	if o.Since != 0 && o.Indexers > 0 {
		d += " · " + strconv.Itoa(o.Answered) + " of " + plural(o.Indexers, "indexer") + " answered"
		if o.Releases > 0 {
			d += ", " + plural(o.Releases, "release") + " so far"
		}
	}
	return d
}

// summaryNote is the short form for a season line or an episode summary.
func (o OpenSearch) summaryNote() string {
	switch {
	case o.State == SearchComparing:
		return "comparing releases"
	case o.State == SearchQueued:
		return "search queued"
	case o.Reason == "provider_backoff" || o.Reason == "allowance_spent" || o.Reason == "indexer_retry":
		return "search waiting for " + o.Indexer
	}
	return "search waiting"
}
