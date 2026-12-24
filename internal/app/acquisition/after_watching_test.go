package acquisition

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/app/diskio"
	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// awBase is when every file of an awShow was added; watches are dated after
// it unless a test says otherwise.
var awBase = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// awNow is the fixed evaluation time.
var awNow = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

const awFileSize = int64(1 << 30)

// awShow builds a series in memory: episode SxxEyy has id xx*100+yy and,
// unless shared, its own 1 GB file with the same id.
type awShow struct{ item domain.MediaItem }

func newAWShow() *awShow {
	return &awShow{item: domain.MediaItem{ID: 1, Kind: domain.KindSeries, Title: "Show"}}
}

func awID(season, episode int) int64 { return int64(season*100 + episode) }

// season adds n episodes to season number, each with its own file.
func (s *awShow) season(number, n int) *awShow {
	sn := domain.Season{Number: number}
	for e := 1; e <= n; e++ {
		id := awID(number, e)
		sn.Episodes = append(sn.Episodes, domain.Episode{ID: id, SeasonNumber: number, EpisodeNumber: e, HasFile: true})
		s.item.Files = append(s.item.Files, domain.MediaFile{ID: id, Size: awFileSize, EpisodeIDs: []int64{id}, AddedAt: awBase})
	}
	s.item.Seasons = append(s.item.Seasons, sn)
	return s
}

// share replaces the files of the given episodes with one multi-episode file.
func (s *awShow) share(fileID int64, eps ...int64) *awShow {
	s.item.Files = slices.DeleteFunc(s.item.Files, func(f domain.MediaFile) bool {
		return slices.Contains(eps, f.ID)
	})
	s.item.Files = append(s.item.Files, domain.MediaFile{ID: fileID, Size: awFileSize, EpisodeIDs: eps, AddedAt: awBase})
	return s
}

func (s *awShow) fileAdded(fileID int64, at time.Time) *awShow {
	for i := range s.item.Files {
		if s.item.Files[i].ID == fileID {
			s.item.Files[i].AddedAt = at
		}
	}
	return s
}

func watch(user string, season, episode int, at time.Time) sqlite.PlurxWatch {
	return sqlite.PlurxWatch{MediaItemID: 1, Username: user, Season: int64(season), Episode: int64(episode), WatchedAt: at}
}

// watchAll is user watching every episode in [from, to] of a season, a day
// after the files arrived.
func watchAll(user string, season, from, to int) []sqlite.PlurxWatch {
	var out []sqlite.PlurxWatch
	for e := from; e <= to; e++ {
		out = append(out, watch(user, season, e, awBase.Add(24*time.Hour)))
	}
	return out
}

func emptyPlan() AfterWatchingPlan {
	return AfterWatchingPlan{Targets: []AfterWatchingTarget{}, Watchers: []string{}, WaitingOn: []string{}, KnownUsers: []string{}}
}

func rule(mode string, keep int, watchers string, chosen ...string) sqlite.AfterWatchingRule {
	return sqlite.AfterWatchingRule{ItemID: 1, Mode: mode, Keep: keep, Watchers: watchers, ChosenUsers: chosen}
}

func targetLabels(p AfterWatchingPlan) []string {
	out := []string{}
	for _, t := range p.Targets {
		out = append(out, t.Label)
	}
	return out
}

func TestPlanAfterWatchingEpisodes(t *testing.T) {
	cases := []struct {
		name    string
		show    *awShow
		rule    sqlite.AfterWatchingRule
		watches []sqlite.PlurxWatch
		want    []string
	}{
		{
			name: "keeps the last N watched in air order and offloads older watched ones",
			show: newAWShow().season(1, 6),
			rule: rule("episodes", 2, "anyone"),
			// Watched out of order: air order decides, not watch order.
			watches: []sqlite.PlurxWatch{
				watch("alice", 1, 4, awBase.Add(time.Hour)),
				watch("alice", 1, 1, awBase.Add(2*time.Hour)),
				watch("alice", 1, 3, awBase.Add(3*time.Hour)),
				watch("alice", 1, 2, awBase.Add(4*time.Hour)),
			},
			want: []string{"S01E01", "S01E02"},
		},
		{
			name:    "an unwatched episode is never targeted, even an older one",
			show:    newAWShow().season(1, 6),
			rule:    rule("episodes", 1, "anyone"),
			watches: watchAll("alice", 1, 3, 6),
			want:    []string{"S01E03", "S01E04", "S01E05"},
		},
		{
			name:    "season 0 is never counted or targeted",
			show:    newAWShow().season(0, 3).season(1, 2),
			rule:    rule("episodes", 0, "anyone"),
			watches: append(watchAll("alice", 0, 1, 3), watchAll("alice", 1, 1, 1)...),
			want:    []string{"S01E01"},
		},
		{
			name:    "keep 0 takes every watched episode",
			show:    newAWShow().season(1, 2).season(2, 2),
			rule:    rule("episodes", 0, "anyone"),
			watches: append(watchAll("alice", 1, 1, 2), watchAll("alice", 2, 1, 2)...),
			want:    []string{"S01E01", "S01E02", "S02E01", "S02E02"},
		},
		{
			name:    "a multi-episode file goes as one target when all its episodes qualify",
			show:    newAWShow().season(1, 4).share(900, awID(1, 1), awID(1, 2)),
			rule:    rule("episodes", 2, "anyone"),
			watches: watchAll("alice", 1, 1, 4),
			want:    []string{"S01E01–E02"},
		},
		{
			name:    "a multi-episode file stays when one of its episodes is kept",
			show:    newAWShow().season(1, 4).share(900, awID(1, 1), awID(1, 2)),
			rule:    rule("episodes", 3, "anyone"),
			watches: watchAll("alice", 1, 1, 4),
			want:    []string{},
		},
		{
			name: "a multi-episode file stays when one of its episodes is unwatched",
			show: newAWShow().season(1, 4).share(900, awID(1, 2), awID(1, 3)),
			rule: rule("episodes", 0, "anyone"),
			watches: []sqlite.PlurxWatch{
				watch("alice", 1, 1, awBase.Add(time.Hour)),
				watch("alice", 1, 2, awBase.Add(time.Hour)),
				watch("alice", 1, 4, awBase.Add(time.Hour)),
			},
			want: []string{"S01E01", "S01E04"},
		},
		{
			name: "a watch older than the episode's file does not count; a rewatch does",
			show: newAWShow().season(1, 3).fileAdded(awID(1, 1), awBase.Add(10*24*time.Hour)).
				fileAdded(awID(1, 2), awBase.Add(10*24*time.Hour)),
			rule: rule("episodes", 0, "anyone"),
			watches: []sqlite.PlurxWatch{
				watch("alice", 1, 1, awBase.Add(5*24*time.Hour)),  // before the re-acquired file
				watch("alice", 1, 2, awBase.Add(5*24*time.Hour)),  // before the re-acquired file
				watch("alice", 1, 2, awBase.Add(11*24*time.Hour)), // a rewatch after it: the later watch is the one kept
				watch("alice", 1, 3, awBase.Add(5*24*time.Hour)),
			},
			// The second alice watch of E02 replaces the first (one per user),
			// so E02 counts; E01 has only the stale one.
			want: []string{"S01E02", "S01E03"},
		},
		{
			name: "an offloaded episode is not targeted again",
			show: func() *awShow {
				s := newAWShow().season(1, 3)
				s.item.Seasons[0].Episodes[0].OffloadedAt = 1
				return s
			}(),
			rule:    rule("episodes", 0, "anyone"),
			watches: watchAll("alice", 1, 1, 3),
			want:    []string{"S01E02", "S01E03"},
		}, {
			// Keep the last 2 counts episodes still here: with E04 and E05
			// offloaded already, E02 and E03 stay and only E01 goes.
			name: "an already offloaded episode is not one of the N kept",
			show: func() *awShow {
				s := newAWShow().season(1, 5)
				s.item.Seasons[0].Episodes[3].OffloadedAt = 1
				s.item.Seasons[0].Episodes[4].OffloadedAt = 1
				return s
			}(),
			rule:    rule("episodes", 2, "anyone"),
			watches: watchAll("alice", 1, 1, 5),
			want:    []string{"S01E01"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := planAfterWatching(tc.show.item, tc.rule, tc.watches, nil, nil, awNow, emptyPlan())
			if got := targetLabels(p); !slices.Equal(got, tc.want) {
				t.Fatalf("targets = %q, want %q", got, tc.want)
			}
			for _, tg := range p.Targets {
				if tg.Scope != "episode" || tg.EpisodeID == 0 || tg.Season != 0 {
					t.Fatalf("episode mode targets episodes: %+v", tg)
				}
			}
		})
	}
}

func TestPlanAfterWatchingMultiEpisodeTargetCarriesBothEpisodes(t *testing.T) {
	show := newAWShow().season(1, 4).share(900, awID(1, 1), awID(1, 2))
	p := planAfterWatching(show.item, rule("episodes", 2, "anyone"), watchAll("alice", 1, 1, 4), nil, nil, awNow, emptyPlan())
	if len(p.Targets) != 1 {
		t.Fatalf("want one target: %+v", p.Targets)
	}
	tg := p.Targets[0]
	if tg.EpisodeID != awID(1, 1) || !slices.Equal(tg.Episodes, []string{"S01E01", "S01E02"}) ||
		!slices.Equal(tg.fileIDs, []int64{900}) || tg.Bytes != awFileSize {
		t.Fatalf("the shared file is one target named by its first episode: %+v", tg)
	}
	if p.Episodes != 2 || p.Bytes != awFileSize || p.Range != "S01E01–E02" ||
		p.Summary != "Right now this removes 2 episodes, 1 GB" {
		t.Fatalf("plan totals count the shared file once: %+v", p)
	}
}

func TestPlanAfterWatchingWaitDays(t *testing.T) {
	show := newAWShow().season(1, 3)
	r := rule("episodes", 0, "anyone")
	r.WaitDays = 7
	watches := []sqlite.PlurxWatch{
		watch("alice", 1, 1, awNow.Add(-8*24*time.Hour)),
		watch("alice", 1, 2, awNow.Add(-7*24*time.Hour)), // exactly ripe
		watch("alice", 1, 3, awNow.Add(-3*24*time.Hour)),
	}
	p := planAfterWatching(show.item, r, watches, nil, nil, awNow, emptyPlan())
	if got := targetLabels(p); !slices.Equal(got, []string{"S01E01", "S01E02"}) {
		t.Fatalf("a watch younger than the wait is not targeted: %q", got)
	}
}

func TestPlanAfterWatchingWatchers(t *testing.T) {
	at := awBase.Add(24 * time.Hour)
	shared := []sqlite.PlurxWatch{
		watch("alice", 1, 1, at), watch("bob", 1, 1, at.Add(time.Hour)),
		watch("alice", 1, 2, at),
		watch("", 1, 3, at), watch("alice", 1, 3, at), watch("bob", 1, 3, at),
	}
	cases := []struct {
		name          string
		rule          sqlite.AfterWatchingRule
		watches       []sqlite.PlurxWatch
		want          []string
		wantWatchers  []string
		wantWaitingOn []string
	}{
		{
			name: "anyone: one watch is enough", rule: rule("episodes", 0, "anyone"), watches: shared,
			want: []string{"S01E01", "S01E02", "S01E03"}, wantWatchers: []string{}, wantWaitingOn: []string{},
		},
		{
			name: "everyone: every named user seen on the show, anonymous ignored", rule: rule("episodes", 0, "everyone"), watches: shared,
			want: []string{"S01E01", "S01E03"}, wantWatchers: []string{"alice", "bob"}, wantWaitingOn: []string{"bob"},
		},
		{
			name: "everyone: the anonymous user counts when it is the only one", rule: rule("episodes", 0, "everyone"),
			watches: []sqlite.PlurxWatch{watch("", 1, 1, at), watch("", 1, 2, at)},
			want:    []string{"S01E01", "S01E02"}, wantWatchers: []string{""}, wantWaitingOn: []string{},
		},
		{
			name: "chosen: only the chosen people count", rule: rule("episodes", 0, "chosen", "bob"), watches: shared,
			want: []string{"S01E01", "S01E03"}, wantWatchers: []string{"bob"}, wantWaitingOn: []string{"bob"},
		},
		{
			name: "chosen: a chosen person who never watched holds everything", rule: rule("episodes", 0, "chosen", "carol", "alice"), watches: shared,
			want: []string{}, wantWatchers: []string{"alice", "carol"}, wantWaitingOn: []string{"carol"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := planAfterWatching(newAWShow().season(1, 4).item, tc.rule, tc.watches, nil, nil, awNow, emptyPlan())
			if got := targetLabels(p); !slices.Equal(got, tc.want) {
				t.Fatalf("targets = %q, want %q", got, tc.want)
			}
			if !slices.Equal(p.Watchers, tc.wantWatchers) {
				t.Fatalf("watchers = %q, want %q", p.Watchers, tc.wantWatchers)
			}
			if !slices.Equal(p.WaitingOn, tc.wantWaitingOn) {
				t.Fatalf("waitingOn = %q, want %q", p.WaitingOn, tc.wantWaitingOn)
			}
		})
	}
}

func TestPlanAfterWatchingSeasons(t *testing.T) {
	cases := []struct {
		name        string
		show        *awShow
		rule        sqlite.AfterWatchingRule
		watches     []sqlite.PlurxWatch
		wantSeasons []int
		wantRange   string
		wantSummary string
	}{
		{
			name: "keeps the last N finished seasons and the one in progress",
			show: newAWShow().season(0, 2).season(1, 2).season(2, 2).season(3, 2).season(4, 2),
			rule: rule("seasons", 1, "anyone"),
			watches: slices.Concat(watchAll("alice", 0, 1, 2), watchAll("alice", 1, 1, 2), watchAll("alice", 2, 1, 2),
				watchAll("alice", 3, 1, 2), watchAll("alice", 4, 1, 1)),
			wantSeasons: []int{1, 2}, wantRange: "S1–S2", wantSummary: "Right now this removes 2 seasons, 4 GB",
		},
		{
			name: "an unfinished season is neither counted nor targeted",
			show: newAWShow().season(1, 2).season(2, 2).season(3, 2).season(4, 2),
			rule: rule("seasons", 1, "anyone"),
			watches: slices.Concat(watchAll("alice", 1, 1, 2), watchAll("alice", 2, 1, 1),
				watchAll("alice", 3, 1, 2), watchAll("alice", 4, 1, 2)),
			wantSeasons: []int{1, 3}, wantRange: "S1, S3", wantSummary: "Right now this removes 2 seasons, 4 GB",
		},
		{
			name:        "nothing finished beyond the kept seasons",
			show:        newAWShow().season(1, 2).season(2, 2),
			rule:        rule("seasons", 2, "anyone"),
			watches:     slices.Concat(watchAll("alice", 1, 1, 2), watchAll("alice", 2, 1, 2)),
			wantSeasons: nil, wantRange: "", wantSummary: "Right now this removes nothing",
		},
		{
			name:        "one season",
			show:        newAWShow().season(1, 3).season(2, 1),
			rule:        rule("seasons", 1, "anyone"),
			watches:     slices.Concat(watchAll("alice", 1, 1, 3), watchAll("alice", 2, 1, 1)),
			wantSeasons: []int{1}, wantRange: "S1", wantSummary: "Right now this removes 1 season, 3 GB",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := planAfterWatching(tc.show.item, tc.rule, tc.watches, nil, nil, awNow, emptyPlan())
			if !slices.Equal(p.Seasons, tc.wantSeasons) || p.Range != tc.wantRange || p.Summary != tc.wantSummary {
				t.Fatalf("seasons=%v range=%q summary=%q; want %v %q %q", p.Seasons, p.Range, p.Summary, tc.wantSeasons, tc.wantRange, tc.wantSummary)
			}
			if len(p.Targets) != len(tc.wantSeasons) {
				t.Fatalf("targets = %+v", p.Targets)
			}
			for i, tg := range p.Targets {
				if tg.Scope != "season" || tg.Season != tc.wantSeasons[i] || tg.EpisodeID != 0 || tg.Label != seasonLabel(tg.Season) {
					t.Fatalf("season mode targets whole seasons: %+v", tg)
				}
			}
		})
	}
}

func TestPlanAfterWatchingSeasonWaitsForItsLastWatch(t *testing.T) {
	show := newAWShow().season(1, 2).season(2, 1)
	r := rule("seasons", 0, "anyone")
	r.WaitDays = 7
	watches := []sqlite.PlurxWatch{
		watch("alice", 1, 1, awNow.Add(-30*24*time.Hour)),
		watch("alice", 1, 2, awNow.Add(-2*24*time.Hour)), // season 1 finished two days ago
		watch("alice", 2, 1, awNow.Add(-10*24*time.Hour)),
	}
	p := planAfterWatching(show.item, r, watches, nil, nil, awNow, emptyPlan())
	if !slices.Equal(p.Seasons, []int{2}) {
		t.Fatalf("a season finished within the wait stays: %v", p.Seasons)
	}
}

func TestAfterWatchingRangeAndSummaryStrings(t *testing.T) {
	for _, tc := range []struct {
		labels []string
		want   string
	}{
		{nil, ""},
		{[]string{"S01E01"}, "S01E01"},
		{[]string{"S01E01", "S01E148"}, "S01E01–E148"},
		{[]string{"S01E01", "S01E02", "S02E05"}, "S01E01–S02E05"},
	} {
		if got := episodeRange(tc.labels); got != tc.want {
			t.Errorf("episodeRange(%q) = %q, want %q", tc.labels, got, tc.want)
		}
	}
	for _, tc := range []struct {
		seasons []int
		want    string
	}{
		{nil, ""},
		{[]int{2}, "S2"},
		{[]int{1, 2, 3}, "S1–S3"},
		{[]int{1, 3, 4}, "S1, S3, S4"},
	} {
		if got := seasonRange(tc.seasons); got != tc.want {
			t.Errorf("seasonRange(%v) = %q, want %q", tc.seasons, got, tc.want)
		}
	}
	one := AfterWatchingPlan{Targets: []AfterWatchingTarget{{}}, Episodes: 1, Bytes: 38 << 30}
	if got := afterWatchingSummary(one, "episodes"); got != "Right now this removes 1 episode, 38 GB" {
		t.Errorf("summary = %q", got)
	}
	many := AfterWatchingPlan{Targets: []AfterWatchingTarget{{}}, Episodes: 14, Bytes: 3 << 29}
	if got := afterWatchingSummary(many, "episodes"); got != "Right now this removes 14 episodes, 1.5 GB" {
		t.Errorf("summary = %q", got)
	}
}

func TestValidateAfterWatchingRule(t *testing.T) {
	valid := func() sqlite.AfterWatchingRule { return rule("episodes", 3, "anyone") }
	cases := []struct {
		name   string
		mutate func(*sqlite.AfterWatchingRule)
		want   string // "" = accepted
	}{
		{"valid", func(*sqlite.AfterWatchingRule) {}, ""},
		{"seasons", func(r *sqlite.AfterWatchingRule) { r.Mode = "seasons" }, ""},
		{"bad mode", func(r *sqlite.AfterWatchingRule) { r.Mode = "movies" }, "mode"},
		{"empty mode", func(r *sqlite.AfterWatchingRule) { r.Mode = "" }, "mode"},
		{"bad watchers", func(r *sqlite.AfterWatchingRule) { r.Watchers = "nobody" }, "watchers"},
		{"chosen without people", func(r *sqlite.AfterWatchingRule) { r.Watchers = "chosen"; r.ChosenUsers = nil }, "choose at least one"},
		{"chosen with people", func(r *sqlite.AfterWatchingRule) { r.Watchers = "chosen"; r.ChosenUsers = []string{"bob"} }, ""},
		{"negative keep", func(r *sqlite.AfterWatchingRule) { r.Keep = -1 }, "keep"},
		{"keep too large", func(r *sqlite.AfterWatchingRule) { r.Keep = 10001 }, "keep"},
		{"keep at the limit", func(r *sqlite.AfterWatchingRule) { r.Keep = 10000 }, ""},
		{"negative wait", func(r *sqlite.AfterWatchingRule) { r.WaitDays = -1 }, "wait"},
		{"wait too long", func(r *sqlite.AfterWatchingRule) { r.WaitDays = 3651 }, "wait"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := valid()
			tc.mutate(&r)
			err := ValidateAfterWatchingRule(&r)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("rejected: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrInvalidAfterWatching) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want ErrInvalidAfterWatching mentioning %q", err, tc.want)
			}
		})
	}
	// anyone/everyone drop a stale chosen list.
	r := valid()
	r.Watchers, r.ChosenUsers = "everyone", []string{"bob"}
	if err := ValidateAfterWatchingRule(&r); err != nil || r.ChosenUsers == nil || len(r.ChosenUsers) != 0 {
		t.Fatalf("everyone clears chosen users: %v %v", err, r.ChosenUsers)
	}
}

func TestAfterWatchingRequestIDFollowsTheFiles(t *testing.T) {
	a := AfterWatchingTarget{Scope: "episode", EpisodeID: 101, fileIDs: []int64{7, 9}}
	same := AfterWatchingTarget{Scope: "episode", EpisodeID: 101, fileIDs: []int64{7, 9}, Label: "different label"}
	reacquired := AfterWatchingTarget{Scope: "episode", EpisodeID: 101, fileIDs: []int64{7, 12}}
	season := AfterWatchingTarget{Scope: "season", Season: 2, fileIDs: []int64{7, 9}}

	id := afterWatchingRequestID(5, a)
	if !strings.HasPrefix(id, "after-watching:5:e101:") {
		t.Fatalf("id = %q", id)
	}
	if afterWatchingRequestID(5, same) != id {
		t.Fatal("the same files must give the same request id")
	}
	if afterWatchingRequestID(5, reacquired) == id {
		t.Fatal("new files must give a new request id")
	}
	if got := afterWatchingRequestID(5, season); !strings.HasPrefix(got, "after-watching:5:s2:") {
		t.Fatalf("season id = %q", got)
	}
	if afterWatchingRequestID(6, a) == id {
		t.Fatal("another title must give another request id")
	}
}

func TestPlanAfterWatchingRejectsAMovie(t *testing.T) {
	svc, db, seriesID := setup(t, nil, &fakeClient{})
	ctx := context.Background()
	movieID, err := db.CreateMediaItem(ctx, domain.MediaItem{Kind: domain.KindMovie, Title: "Dune", SortTitle: "dune", Year: 2021,
		IDs: domain.ExternalIDs{TMDB: 438631}, Path: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	r := rule("episodes", 1, "anyone")
	r.ItemID = movieID
	if _, err := svc.PlanAfterWatching(ctx, r, awNow); !errors.Is(err, ErrInvalidAfterWatching) {
		t.Fatalf("a movie must be refused, got %v", err)
	}
	// The show plans, and an invalid rule is refused before the lookup.
	r.ItemID = seriesID
	p, err := svc.PlanAfterWatching(ctx, r, awNow)
	if err != nil || p.Summary != "Right now this removes nothing" || p.KnownUsers == nil {
		t.Fatalf("plan = %+v, err = %v", p, err)
	}
	r.Mode = "bogus"
	if _, err := svc.PlanAfterWatching(ctx, r, awNow); !errors.Is(err, ErrInvalidAfterWatching) {
		t.Fatalf("invalid mode: %v", err)
	}
}

// A season offloaded whole is not one of the N finished seasons kept: with
// keep 1 and S3 gone already, S2 stays and only S1 goes.
func TestPlanAfterWatchingSeasonsKeepWhatIsStillHere(t *testing.T) {
	show := newAWShow().season(1, 2).season(2, 2).season(3, 2)
	for i := range show.item.Seasons[2].Episodes {
		show.item.Seasons[2].Episodes[i].OffloadedAt = 1
	}
	var watches []sqlite.PlurxWatch
	for n := 1; n <= 3; n++ {
		watches = append(watches, watchAll("alice", n, 1, 2)...)
	}
	p := planAfterWatching(show.item, rule("seasons", 1, "anyone"), watches, nil, nil, awNow, emptyPlan())
	if !slices.Equal(p.Seasons, []int{1}) {
		t.Fatalf("seasons = %v, want [1]", p.Seasons)
	}
}

// A run left "waiting" or "needs review" is over once the rule has nothing
// left to start, so it leaves the lists instead of waiting forever.
func TestRunAfterWatchingSettlesAnOpenRunWithNothingLeft(t *testing.T) {
	svc, db, _ := setup(t, nil, &fakeClient{})
	ctx := context.Background()
	root, err := db.AddRootFolder(ctx, t.TempDir(), domain.KindMixed)
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.CreateMediaItem(ctx, domain.MediaItem{Kind: domain.KindSeries, Title: "Show", Path: root.Path + "/Show", RootFolderID: root.ID, QualityProfileID: 1,
		Seasons: []domain.Season{{Number: 1, Episodes: []domain.Episode{{SeasonNumber: 1, EpisodeNumber: 1, Title: "Pilot"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	r := sqlite.AfterWatchingRule{ItemID: id, Mode: "episodes", Keep: 1, Watchers: "anyone", AcknowledgedAt: time.Now().UnixMilli()}
	if err := db.PutAfterWatchingRule(ctx, r); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveAfterWatchingRun(ctx, sqlite.AfterWatchingRun{ItemID: id, State: "waiting", Mode: "episodes", Targets: 2, Detail: "Waiting on Media"}); err != nil {
		t.Fatal(err)
	}
	if err := svc.runAfterWatchingRule(ctx, r); err != nil {
		t.Fatal(err)
	}
	if _, err := db.OpenAfterWatchingRun(ctx, id); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("the waiting run is settled: %v", err)
	}
	// With nothing open, nothing is recorded either.
	if err := svc.runAfterWatchingRule(ctx, r); err != nil {
		t.Fatal(err)
	}
	if runs, err := db.ListAfterWatchingRuns(ctx, id, 0); err != nil || len(runs) != 0 {
		t.Fatalf("no new run for an empty plan: %v %+v", err, runs)
	}
}

// The hourly job: a watched episode past the kept one waits while its device
// imports, then runs as an ordinary offload tied to its run, and a later pass
// leaves a target that already has an offload alone.
func TestRunAfterWatchingWaitsThenOffloads(t *testing.T) {
	f := newOffloadFixture(t)
	ctx := context.Background()
	show := mustItem(t, f.db, f.show)
	ep1, ep2 := show.Seasons[0].Episodes[0].ID, show.Seasons[0].Episodes[1].ID
	f.file(t, show.ID, filepath.Join(show.Path, "Season 1", "e1.mkv"), "one", "", ep1)
	f.file(t, show.ID, filepath.Join(show.Path, "Season 1", "e2.mkv"), "two", "", ep2)
	// The files arrived an hour ago; both episodes were watched since.
	if _, err := f.db.W.ExecContext(ctx, `UPDATE media_files SET added_at=? WHERE media_item_id=?`, time.Now().Add(-time.Hour).UnixMilli(), show.ID); err != nil {
		t.Fatal(err)
	}
	for e := int64(1); e <= 2; e++ {
		if err := f.db.RecordPlurxWatched(ctx, sqlite.PlurxWatch{MediaItemID: show.ID, Username: "paul", Season: 1, Episode: e, WatchedAt: time.Now().Add(-time.Duration(30-e) * time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	r := sqlite.AfterWatchingRule{ItemID: show.ID, Mode: "episodes", Keep: 1, Watchers: "anyone", AcknowledgedAt: time.Now().UnixMilli()}
	if err := f.db.PutAfterWatchingRule(ctx, r); err != nil {
		t.Fatal(err)
	}
	reg := diskio.NewRegistry()
	f.svc.SetDiskIO(reg, nil)
	devices := f.svc.offloadDevices(ctx, []string{show.Path})
	if len(devices) == 0 {
		t.Fatal("the show's store has a device")
	}
	if p, err := f.svc.PlanAfterWatching(ctx, r, time.Now()); err != nil || len(p.Targets) != 1 {
		t.Fatalf("plan: %+v %v", p, err)
	}
	if dest, err := f.db.ImportDestination(ctx, show.ID, 0); err != nil || len(f.svc.offloadDevices(ctx, []string{dest})) == 0 {
		t.Fatalf("destination %q has no device: %v", dest, err)
	}
	release := reg.Hold(diskio.Claim{DeviceID: devices[0], Class: diskio.ClassImport, Kind: "import"})
	if err := f.svc.RunAfterWatching(ctx); err != nil {
		t.Fatal(err)
	}
	run, err := f.db.OpenAfterWatchingRun(ctx, show.ID)
	if err != nil || run.State != "waiting" || !strings.Contains(run.Detail, "importing") || run.Targets != 1 {
		t.Fatalf("waiting run: %+v %v", run, err)
	}
	release()

	if err := f.svc.RunAfterWatching(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.OpenAfterWatchingRun(ctx, show.ID); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("the waiting run became the started one: %v", err)
	}
	ops, err := f.db.OffloadsForRun(ctx, run.ID)
	if err != nil || len(ops) != 1 || ops[0].Scope != "episode" {
		t.Fatalf("offloads for the run: %+v %v", ops, err)
	}
	f.wait(t, ops[0].ID)

	// The target has its offload: another pass starts nothing new.
	if err := f.svc.RunAfterWatching(ctx); err != nil {
		t.Fatal(err)
	}
	if ops, _ := f.db.OffloadsForRun(ctx, run.ID); len(ops) != 1 {
		t.Fatalf("a second pass added offloads: %+v", ops)
	}
	if runs, _ := f.db.ListAfterWatchingRuns(ctx, show.ID, 0); len(runs) != 1 {
		t.Fatalf("runs = %+v", runs)
	}
}

func idWatch(user, userID string, season, episode int, at time.Time) sqlite.PlurxWatch {
	w := watch(user, season, episode, at)
	w.Issuer, w.UserID = "iss", userID
	return w
}

// ADR 0033 phase 1: everyone is keyed by Cinema identity. A legacy
// username-only row belongs to the identified person who now has that name,
// so upgrading Cinema does not leave a phantom watcher; a renamed person is
// still one person.
func TestAfterWatchingEveryoneIsKeyedByIdentity(t *testing.T) {
	day := awBase.Add(24 * time.Hour)
	// Newest first, as ListPlurxWatched returns them.
	watches := []sqlite.PlurxWatch{
		idWatch("sam", "u-sam", 1, 3, day.Add(3*time.Hour)),
		idWatch("paul", "u-paul", 1, 3, day.Add(2*time.Hour)),
		// Sam was "samuel" when E2 was watched: a rename is the same person.
		idWatch("samuel", "u-sam", 1, 2, day.Add(time.Hour)),
		idWatch("paul", "u-paul", 1, 2, day.Add(time.Hour)),
		// Before the upgrade: username-only rows.
		watch("paul", 1, 1, day),
		watch("sam", 1, 1, day),
	}
	plan := planAfterWatching(newAWShow().season(1, 4).item, rule("episodes", 0, "everyone"), watches, nil, nil, awNow, emptyPlan())
	if got := strings.Join(plan.Watchers, ","); got != "paul,sam" {
		t.Fatalf("watchers = %q, want paul,sam (no phantom legacy people)", got)
	}
	if got := strings.Join(targetLabels(plan), ","); !strings.Contains(got, "E01") || !strings.Contains(got, "E03") {
		t.Fatalf("targets = %q, want E1-E3 offloadable", got)
	}
	if len(plan.WaitingOn) != 0 {
		t.Fatalf("waiting on %v", plan.WaitingOn)
	}
}

// A watch from before the upgrade is stored by username alone. Marking it
// unwatched arrives under the person's identity and takes it back all the
// same, unless they watched it again by name later; they still count as
// watching the show, so nothing goes in their place.
func TestAfterWatchingUnwatchedTakesBackALegacyWatch(t *testing.T) {
	day := awBase.Add(24 * time.Hour)
	at := day.Add(time.Hour)
	undone := func(ep int) []sqlite.PlurxWatch { return []sqlite.PlurxWatch{idWatch("sam", "u-sam", 1, ep, at)} }
	both := []sqlite.PlurxWatch{
		idWatch("paul", "u-paul", 1, 1, day), idWatch("paul", "u-paul", 1, 2, day),
		watch("sam", 1, 1, day), watch("sam", 1, 2, day),
	}
	names := []sqlite.PlurxWatch{idWatch("sam", "u-sam", 0, 0, at), idWatch("paul", "u-paul", 0, 0, at)}
	for _, tc := range []struct {
		name      string
		watches   []sqlite.PlurxWatch
		unwatched []sqlite.PlurxWatch
		want      string
	}{
		{"both watched E1 and E2", both, nil, "S01E01,S01E02"},
		{"sam took E2 back", both, undone(2), "S01E01"},
		{"sam's only watch taken back still counts sam", both[:3], undone(1), ""},
		{"watched again by name since", append(slices.Clone(both), watch("sam", 1, 2, at.Add(time.Hour))), undone(2), "S01E01,S01E02"},
		{"someone else's mark changes nothing", both, []sqlite.PlurxWatch{idWatch("ann", "u-ann", 1, 2, at)}, "S01E01,S01E02"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := planAfterWatching(newAWShow().season(1, 4).item, rule("episodes", 0, "everyone"), tc.watches, tc.unwatched, names, awNow, emptyPlan())
			if got := strings.Join(targetLabels(plan), ","); got != tc.want {
				t.Fatalf("targets = %q, want %q", got, tc.want)
			}
		})
	}
}

// Legacy rows from before the upgrade, then a rename after it: the legacy
// "sam" is still Sam, because Sam's identity carried that name on some row.
func TestAfterWatchingLegacyRowsFollowARenamedIdentity(t *testing.T) {
	day := awBase.Add(24 * time.Hour)
	w := func(name, uid string, ep int, at time.Time) sqlite.PlurxWatch {
		x := idWatch(name, uid, 1, ep, at)
		x.UpdatedAt = at
		return x
	}
	watches := []sqlite.PlurxWatch{
		w("samuel", "u-sam", 3, day.Add(3*time.Hour)),
		w("paul", "u-paul", 3, day.Add(3*time.Hour)),
		w("sam", "u-sam", 2, day.Add(2*time.Hour)),
		w("paul", "u-paul", 2, day.Add(2*time.Hour)),
		watch("sam", 1, 1, day),
		watch("paul", 1, 1, day),
		watch("", 1, 1, day),
	}
	plan := planAfterWatching(newAWShow().season(1, 4).item, rule("episodes", 0, "everyone"), watches, nil, nil, awNow, emptyPlan())
	if got := strings.Join(plan.Watchers, ","); got != "paul,samuel" {
		t.Fatalf("watchers = %q, want paul,samuel", got)
	}
	if len(plan.WaitingOn) != 0 {
		t.Fatalf("waiting on %v", plan.WaitingOn)
	}
}

// A legacy username-only row merges into the one identity that has used the
// name on any show, even before that person's first identified watch of
// this one; a name two identities used stays a person of its own.
func TestAfterWatchingLegacyRowsMergeAcrossShows(t *testing.T) {
	day := awBase.Add(24 * time.Hour)
	watches := []sqlite.PlurxWatch{
		idWatch("paul", "u-paul", 1, 2, day.Add(time.Hour)),
		watch("sam", 1, 1, day),
		watch("paul", 1, 1, day),
	}
	// Sam's identity is known from another show only, where Sam has since
	// been renamed "samuel": the legacy "sam" here is that person.
	iss := idWatch("sam", "u-sam", 1, 1, day).Issuer
	elsewhere := []sqlite.PlurxWatch{
		{Issuer: iss, UserID: "u-sam", Username: "sam", UpdatedAt: day},
		{Issuer: iss, UserID: "u-sam", Username: "samuel", UpdatedAt: day.Add(time.Hour)},
	}
	plan := planAfterWatching(newAWShow().season(1, 4).item, rule("episodes", 0, "everyone"), watches, nil, elsewhere, awNow, emptyPlan())
	if got := strings.Join(plan.Watchers, ","); got != "paul,samuel" {
		t.Fatalf("watchers = %q, want paul,samuel (the legacy row merged)", got)
	}
	// Two identities have carried "sam": the legacy row is not merged.
	twice := append(slices.Clone(elsewhere), sqlite.PlurxWatch{Issuer: iss, UserID: "u-other", Username: "sam", UpdatedAt: day})
	plan = planAfterWatching(newAWShow().season(1, 4).item, rule("episodes", 0, "everyone"), watches, nil, twice, awNow, emptyPlan())
	if got := strings.Join(plan.Watchers, ","); got != "paul,sam" {
		t.Fatalf("watchers = %q: the ambiguous legacy sam stays its own person", got)
	}
}

// ADR 0033 §5: while a binge plan is open the rule skips the files it
// acquired (they carry its id); the plan decides those. Ending the plan
// clears the id and the rule applies again.
func TestPlanAfterWatchingSkipsBingePlanFiles(t *testing.T) {
	tagged := func(show *awShow, fileIDs ...int64) *awShow {
		for i := range show.item.Files {
			if slices.Contains(fileIDs, show.item.Files[i].ID) {
				show.item.Files[i].BingePlanID = 7
			}
		}
		return show
	}
	// Episodes: E2 is the plan's, so it is neither targeted nor one of the
	// N kept; E4 is the one kept.
	p := planAfterWatching(tagged(newAWShow().season(1, 4), awID(1, 2)).item, rule("episodes", 1, "anyone"),
		watchAll("alice", 1, 1, 4), nil, nil, awNow, emptyPlan())
	if got := targetLabels(p); !slices.Equal(got, []string{"S01E01", "S01E03"}) {
		t.Fatalf("targets = %v, want S01E01 and S01E03", got)
	}
	// A multi-episode file carrying the id holds both its episodes.
	p = planAfterWatching(tagged(newAWShow().season(1, 4).share(900, awID(1, 1), awID(1, 2)), 900).item,
		rule("episodes", 0, "anyone"), watchAll("alice", 1, 1, 4), nil, nil, awNow, emptyPlan())
	if got := targetLabels(p); !slices.Equal(got, []string{"S01E03", "S01E04"}) {
		t.Fatalf("targets = %v, want S01E03 and S01E04", got)
	}
	// Seasons: a season Offload deletes every file of the season, so a
	// season holding a plan file is skipped whole.
	show := tagged(newAWShow().season(1, 2).season(2, 2).season(3, 2), awID(1, 2))
	var watches []sqlite.PlurxWatch
	for n := 1; n <= 3; n++ {
		watches = append(watches, watchAll("alice", n, 1, 2)...)
	}
	p = planAfterWatching(show.item, rule("seasons", 0, "anyone"), watches, nil, nil, awNow, emptyPlan())
	if !slices.Equal(p.Seasons, []int{2, 3}) {
		t.Fatalf("seasons = %v, want [2 3]", p.Seasons)
	}
	// Once the plan ends its files are ordinary library files again.
	p = planAfterWatching(newAWShow().season(1, 2).season(2, 2).season(3, 2).item, rule("seasons", 0, "anyone"), watches, nil, nil, awNow, emptyPlan())
	if !slices.Equal(p.Seasons, []int{1, 2, 3}) {
		t.Fatalf("seasons = %v, want [1 2 3]", p.Seasons)
	}
}

// The rule's Offload deletes only the files it chose, never one a binge plan
// acquired after it looked (ADR 0033 §5).
func TestAfterWatchingOwnsOffload(t *testing.T) {
	target := AfterWatchingTarget{fileIDs: []int64{1, 2}}
	plan := func(planned int64, files ...int64) *offloadPlan {
		p := &offloadPlan{}
		for _, id := range files {
			f := domain.MediaFile{ID: id}
			if id == planned {
				f.BingePlanID = 9
			}
			p.item.Files = append(p.item.Files, f)
			p.files = append(p.files, sqlite.OffloadFile{Kind: "media", FileID: id})
		}
		p.files = append(p.files, sqlite.OffloadFile{Kind: "sidecar"})
		return p
	}
	if !afterWatchingOwnsOffload(plan(0, 1, 2), target) {
		t.Fatal("the chosen files")
	}
	if afterWatchingOwnsOffload(plan(0, 1, 3), target) {
		t.Fatal("a file the rule did not choose")
	}
	if afterWatchingOwnsOffload(plan(2, 1, 2), target) {
		t.Fatal("a file carrying a plan's id")
	}
}
