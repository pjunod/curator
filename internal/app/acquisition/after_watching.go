package acquisition

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// After watching (ADR 0032): a show's "Keep the last N watched episodes |
// seasons", run as ordinary offloads.
//
// What it never does:
//   - touch an episode nobody counted as watched, or season 0;
//   - count a watch older than the file it would delete: a watch is a fact
//     about the file that was there, so a Re-acquired or upgraded episode
//     has to be watched again before the rule takes it (and a rewatch of a
//     re-acquired one lets the rule take it again);
//   - split a multi-episode file: it goes only when every episode on it
//     qualifies;
//   - touch a file an open binge plan acquired (it carries the plan's id):
//     the plan decides those (ADR 0033 §5), and they come back under the
//     rule when the plan ends;
//   - run through a Cinema that would drop the title's watch history (no
//     offload feature): the run stops for review instead;
//   - compete with an import or a playback on the same device: the run waits.

// JobAfterWatching is the scheduler task name.
const JobAfterWatching = "library.after_watching"

// AfterWatchingInterval is how often every rule is evaluated.
const AfterWatchingInterval = time.Hour

// ErrInvalidAfterWatching is a rule outside its allowed values.
var ErrInvalidAfterWatching = errors.New("invalid after-watching rule")

// AfterWatchingTarget is one offload the rule would start.
type AfterWatchingTarget struct {
	Scope     string   `json:"scope"` // episode | season
	Season    int      `json:"season,omitempty"`
	EpisodeID int64    `json:"episodeId,omitempty"`
	Label     string   `json:"label"`
	Episodes  []string `json:"episodes"`
	Bytes     int64    `json:"bytes"`
	fileIDs   []int64
}

// AfterWatchingPlan is what the rule would do right now (the dry run).
type AfterWatchingPlan struct {
	Targets  []AfterWatchingTarget `json:"targets"`
	Episodes int                   `json:"episodes"`
	Seasons  []int                 `json:"seasons,omitempty"`
	Bytes    int64                 `json:"bytes"`
	Range    string                `json:"range"`
	// Watchers is whose watching counts for this rule; WaitingOn is who
	// would have to watch before more goes (everyone or chosen people).
	Watchers  []string `json:"watchers"`
	WaitingOn []string `json:"waitingOn"`
	// KnownUsers is every Cinema user Curator has seen watch anything, for
	// "Chosen people".
	KnownUsers []string `json:"knownUsers"`
	// Summary is the sentence the settings show, e.g. "Right now this
	// removes 14 episodes, 38 GB".
	Summary string `json:"summary"`
}

// ValidateAfterWatchingRule normalises and checks a rule.
func ValidateAfterWatchingRule(r *sqlite.AfterWatchingRule) error {
	switch r.Mode {
	case "episodes", "seasons":
	default:
		return fmt.Errorf("%w: mode is episodes or seasons", ErrInvalidAfterWatching)
	}
	switch r.Watchers {
	case "anyone", "everyone":
		r.ChosenUsers = []string{}
	case "chosen":
		if len(r.ChosenUsers) == 0 {
			return fmt.Errorf("%w: choose at least one person", ErrInvalidAfterWatching)
		}
	default:
		return fmt.Errorf("%w: watchers is anyone, everyone or chosen", ErrInvalidAfterWatching)
	}
	if r.Keep < 0 || r.Keep > 10000 {
		return fmt.Errorf("%w: keep is between 0 and 10000", ErrInvalidAfterWatching)
	}
	if r.WaitDays < 0 || r.WaitDays > 3650 {
		return fmt.Errorf("%w: wait is between 0 and 3650 days", ErrInvalidAfterWatching)
	}
	return nil
}

// PlanAfterWatching evaluates a rule for its show at now without side
// effects.
func (s *Service) PlanAfterWatching(ctx context.Context, rule sqlite.AfterWatchingRule, now time.Time) (AfterWatchingPlan, error) {
	plan := AfterWatchingPlan{Targets: []AfterWatchingTarget{}, Watchers: []string{}, WaitingOn: []string{}, KnownUsers: []string{}}
	if err := ValidateAfterWatchingRule(&rule); err != nil {
		return plan, err
	}
	item, err := s.db.GetMediaItemFull(ctx, rule.ItemID)
	if err != nil {
		return plan, err
	}
	if item.Kind != domain.KindSeries {
		return plan, fmt.Errorf("%w: after watching applies to shows", ErrInvalidAfterWatching)
	}
	watches, err := s.db.ListPlurxWatched(ctx, item.ID, 1_000_000)
	if err != nil {
		return plan, err
	}
	unwatched, err := s.db.ListPlurxUnwatched(ctx, item.ID)
	if err != nil {
		return plan, err
	}
	known, err := s.db.PlurxUsernames(ctx)
	if err != nil {
		return plan, err
	}
	identities, err := s.db.PlurxIdentityNames(ctx)
	if err != nil {
		return plan, err
	}
	plan.KnownUsers = known
	return planAfterWatching(item, rule, watches, unwatched, identities, now, plan), nil
}

type epKey struct{ season, episode int }

// planAfterWatching is the pure core of PlanAfterWatching.
//
// unwatched is what identified people marked unwatched since they last
// watched it (sqlite.ListPlurxUnwatched). identities is every name each
// Cinema identity has carried on any show (sqlite.PlurxIdentityNames).
func planAfterWatching(item domain.MediaItem, rule sqlite.AfterWatchingRule, watches, unwatched, identities []sqlite.PlurxWatch, now time.Time, plan AfterWatchingPlan) AfterWatchingPlan {
	// People are keyed by Cinema identity (ADR 0033 phase 1). A legacy,
	// username-only row is the identified person who now goes by that name,
	// when exactly one identity has ever used it on any show, so upgrading
	// Cinema does not leave a phantom watcher who never watches anything
	// again, even before that person's first identified watch of this show.
	// display is each person's current name; watches arrive newest first.
	display := map[string]string{}
	nameAt := map[string]time.Time{}
	names := map[string]map[string]bool{} // every name each identity has carried
	for _, w := range append(slices.Clone(watches), identities...) {
		if !w.Identified() {
			continue
		}
		key := "id:" + w.Issuer + "/" + w.UserID
		if names[key] == nil {
			names[key] = map[string]bool{}
		}
		if w.Username != "" {
			names[key][w.Username] = true
		}
		if _, seen := display[key]; !seen || w.UpdatedAt.After(nameAt[key]) {
			nameAt[key] = w.UpdatedAt
			display[key] = w.Username
			if w.Username == "" {
				display[key] = w.UserID
			}
		}
	}
	byName := map[string][]string{}
	for key, ns := range names {
		for n := range ns {
			byName[n] = append(byName[n], key)
		}
	}
	for n := range byName {
		sort.Strings(byName[n])
	}
	// nameKey is the person a username-only row belongs to: the one identity
	// that has ever used that name, or else a person of that name alone. The
	// anonymous "" is never merged into anyone.
	nameKey := func(name string) string {
		if keys := byName[name]; name != "" && len(keys) == 1 {
			return keys[0]
		}
		display["name:"+name] = name
		return "name:" + name
	}
	type personEp struct {
		key string
		ep  epKey
	}
	undone := map[personEp]time.Time{}
	for _, w := range unwatched {
		undone[personEp{"id:" + w.Issuer + "/" + w.UserID, epKey{int(w.Season), int(w.Episode)}}] = w.WatchedAt
	}
	byEp := map[epKey]map[string]time.Time{}
	showUsers := map[string]bool{}
	for _, w := range watches {
		if w.Season <= 0 {
			continue
		}
		key := ""
		if w.Identified() {
			key = "id:" + w.Issuer + "/" + w.UserID
		} else {
			key = nameKey(w.Username)
		}
		k := epKey{int(w.Season), int(w.Episode)}
		if at, ok := undone[personEp{key, k}]; ok && !w.Identified() && !w.WatchedAt.After(at) {
			// The same person marked it unwatched later, under their
			// identity. They still count as watching the show.
			showUsers[key] = true
			continue
		}
		if byEp[k] == nil {
			byEp[k] = map[string]time.Time{}
		}
		if t, ok := byEp[k][key]; !ok || w.WatchedAt.After(t) {
			byEp[k][key] = w.WatchedAt
		}
		showUsers[key] = true
	}
	var required []string
	switch rule.Watchers {
	case "everyone":
		for u := range showUsers {
			if u != "name:" || len(showUsers) == 1 {
				required = append(required, u)
			}
		}
	case "chosen":
		for _, name := range rule.ChosenUsers {
			if keys := byName[name]; len(keys) > 1 {
				required = append(required, keys...)
				continue
			}
			required = append(required, nameKey(name))
		}
	}
	displayNames := func(keys []string) []string {
		out := make([]string, 0, len(keys))
		for _, k := range keys {
			out = append(out, display[k])
		}
		sort.Strings(out)
		return out
	}
	sort.Strings(required)
	plan.Watchers = displayNames(required)

	// Files per episode, and each episode's newest file (a watch older than
	// it does not count).
	files := map[int64][]domain.MediaFile{}
	for _, f := range item.Files {
		for _, id := range f.EpisodeIDs {
			files[id] = append(files[id], f)
		}
	}
	newest := func(id int64) time.Time {
		var t time.Time
		for _, f := range files[id] {
			if f.AddedAt.After(t) {
				t = f.AddedAt
			}
		}
		return t
	}
	// watchedAt says whether the episode counts as watched, and since when
	// (the moment the rule's condition became true).
	waitingOn := map[string]bool{}
	watchedAt := func(e domain.Episode) (time.Time, bool) {
		by := byEp[epKey{e.SeasonNumber, e.EpisodeNumber}]
		floor := newest(e.ID)
		counts := func(t time.Time) bool { return !t.IsZero() && t.After(floor) }
		if rule.Watchers == "anyone" {
			var first time.Time
			for _, t := range by {
				if counts(t) && (first.IsZero() || t.Before(first)) {
					first = t
				}
			}
			return first, !first.IsZero()
		}
		var last time.Time
		missing := false
		for _, u := range required {
			t := by[u]
			if !counts(t) {
				missing = true
				continue
			}
			if t.After(last) {
				last = t
			}
		}
		if len(required) == 0 || missing {
			// Note who is still to watch an episode someone has watched.
			if len(by) > 0 {
				for _, u := range required {
					if !counts(by[u]) {
						waitingOn[u] = true
					}
				}
			}
			return time.Time{}, false
		}
		return last, true
	}
	wait := time.Duration(rule.WaitDays) * 24 * time.Hour
	ripe := func(t time.Time) bool { return !now.Before(t.Add(wait)) }

	var regular []domain.Episode
	seasonEps := map[int][]domain.Episode{}
	for _, sn := range item.Seasons {
		if sn.Number <= 0 {
			continue
		}
		for _, e := range sn.Episodes {
			regular = append(regular, e)
			seasonEps[sn.Number] = append(seasonEps[sn.Number], e)
		}
	}
	sort.Slice(regular, func(i, j int) bool {
		a, b := regular[i], regular[j]
		if a.SeasonNumber != b.SeasonNumber {
			return a.SeasonNumber < b.SeasonNumber
		}
		return a.EpisodeNumber < b.EpisodeNumber
	})
	// A file carrying a binge plan's id belongs to that open plan, which
	// decides its offload (ADR 0033 §5): the rule skips it as if it were not
	// here. When the plan ends the id is cleared and the rule applies again.
	planHeld := func(e domain.Episode) bool {
		for _, f := range files[e.ID] {
			if f.BingePlanID != 0 {
				return true
			}
		}
		return false
	}
	onDisk := func(e domain.Episode) bool { return !e.Offloaded() && len(files[e.ID]) > 0 && !planHeld(e) }

	if rule.Mode == "episodes" {
		var watched []domain.Episode
		at := map[int64]time.Time{}
		// "Keep the last N" counts what is still here: an episode already
		// offloaded is not one of the N kept.
		for _, e := range regular {
			if !onDisk(e) {
				continue
			}
			if t, ok := watchedAt(e); ok {
				watched = append(watched, e)
				at[e.ID] = t
			}
		}
		keepFrom := max(0, len(watched)-rule.Keep)
		cand := map[int64]domain.Episode{}
		for _, e := range watched[:keepFrom] {
			if onDisk(e) && ripe(at[e.ID]) {
				cand[e.ID] = e
			}
		}
		// A multi-episode file goes only when every episode on it qualifies.
		for changed := true; changed; {
			changed = false
			for _, f := range item.Files {
				in, out := false, false
				for _, id := range f.EpisodeIDs {
					if _, ok := cand[id]; ok {
						in = true
					} else {
						out = true
					}
				}
				if in && out {
					for _, id := range f.EpisodeIDs {
						if _, ok := cand[id]; ok {
							delete(cand, id)
							changed = true
						}
					}
				}
			}
		}
		// One target per group of episodes sharing files, named by its first.
		done := map[int64]bool{}
		for _, e := range regular {
			if _, ok := cand[e.ID]; !ok || done[e.ID] {
				continue
			}
			group := []domain.Episode{e}
			done[e.ID] = true
			for grew := true; grew; {
				grew = false
				for _, g := range group {
					for _, f := range files[g.ID] {
						for _, id := range f.EpisodeIDs {
							if c, ok := cand[id]; ok && !done[id] {
								done[id] = true
								group = append(group, c)
								grew = true
							}
						}
					}
				}
			}
			plan.Targets = append(plan.Targets, target("episode", 0, e.ID, group, files))
		}
	} else {
		type finished struct {
			number int
			at     time.Time
		}
		var done []finished
		var numbers []int
		for n := range seasonEps {
			numbers = append(numbers, n)
		}
		sort.Ints(numbers)
		for _, n := range numbers {
			// A season Offload deletes every file of the season, so a season
			// holding a plan's file is neither counted nor targeted.
			if slices.ContainsFunc(seasonEps[n], planHeld) {
				continue
			}
			var last time.Time
			all, here := true, false
			for _, e := range seasonEps[n] {
				here = here || onDisk(e)
				t, ok := watchedAt(e)
				if !ok {
					all = false
					continue
				}
				if t.After(last) {
					last = t
				}
			}
			// A season already offloaded whole is not one of the N kept.
			if all && here {
				done = append(done, finished{n, last})
			}
		}
		keepFrom := max(0, len(done)-rule.Keep)
		for _, f := range done[:keepFrom] {
			if !ripe(f.at) {
				continue
			}
			var eps []domain.Episode
			for _, e := range seasonEps[f.number] {
				if onDisk(e) {
					eps = append(eps, e)
				}
			}
			if len(eps) == 0 {
				continue
			}
			plan.Targets = append(plan.Targets, target("season", f.number, 0, eps, files))
			plan.Seasons = append(plan.Seasons, f.number)
		}
	}
	waiting := make([]string, 0, len(waitingOn))
	for u := range waitingOn {
		waiting = append(waiting, u)
	}
	plan.WaitingOn = append(plan.WaitingOn, displayNames(waiting)...)
	var labels []string
	counted := map[int64]bool{}
	for _, t := range plan.Targets {
		plan.Episodes += len(t.Episodes)
		labels = append(labels, t.Episodes...)
		for _, id := range t.fileIDs {
			if !counted[id] {
				counted[id] = true
				for _, f := range item.Files {
					if f.ID == id {
						plan.Bytes += f.Size
					}
				}
			}
		}
	}
	if rule.Mode == "seasons" {
		plan.Range = seasonRange(plan.Seasons)
	} else {
		plan.Range = episodeRange(labels)
	}
	plan.Summary = afterWatchingSummary(plan, rule.Mode)
	return plan
}

func target(scope string, season int, episodeID int64, eps []domain.Episode, files map[int64][]domain.MediaFile) AfterWatchingTarget {
	sort.Slice(eps, func(i, j int) bool {
		if eps[i].SeasonNumber != eps[j].SeasonNumber {
			return eps[i].SeasonNumber < eps[j].SeasonNumber
		}
		return eps[i].EpisodeNumber < eps[j].EpisodeNumber
	})
	t := AfterWatchingTarget{Scope: scope, Season: season, EpisodeID: episodeID, Episodes: []string{}}
	seen := map[int64]bool{}
	for _, e := range eps {
		t.Episodes = append(t.Episodes, episodeLabel(e))
		for _, f := range files[e.ID] {
			if !seen[f.ID] {
				seen[f.ID] = true
				t.fileIDs = append(t.fileIDs, f.ID)
				t.Bytes += f.Size
			}
		}
	}
	slices.Sort(t.fileIDs)
	if scope == "season" {
		t.Label = seasonLabel(season)
	} else {
		t.Label = episodeRange(t.Episodes)
	}
	return t
}

// episodeRange compresses labels in air order: "S01E01–E148",
// "S01E01–S02E05", or one label.
func episodeRange(labels []string) string {
	if len(labels) == 0 {
		return ""
	}
	first, last := labels[0], labels[len(labels)-1]
	if first == last {
		return first
	}
	if len(first) >= 3 && len(last) >= 3 && first[:3] == last[:3] {
		return first + "–" + last[3:]
	}
	return first + "–" + last
}

// seasonRange is "S1–S3" for consecutive seasons, else "S1, S3".
func seasonRange(seasons []int) string {
	if len(seasons) == 0 {
		return ""
	}
	consecutive := true
	for i := 1; i < len(seasons); i++ {
		if seasons[i] != seasons[i-1]+1 {
			consecutive = false
		}
	}
	if len(seasons) == 1 {
		return fmt.Sprintf("S%d", seasons[0])
	}
	if consecutive {
		return fmt.Sprintf("S%d–S%d", seasons[0], seasons[len(seasons)-1])
	}
	parts := make([]string, len(seasons))
	for i, n := range seasons {
		parts[i] = fmt.Sprintf("S%d", n)
	}
	return strings.Join(parts, ", ")
}

func afterWatchingSummary(p AfterWatchingPlan, mode string) string {
	if len(p.Targets) == 0 {
		return "Right now this removes nothing"
	}
	what := plural(p.Episodes, "episode")
	if mode == "seasons" {
		what = plural(len(p.Seasons), "season")
	}
	return fmt.Sprintf("Right now this removes %s, %s", what, storageBytes(p.Bytes))
}

// afterWatchingRequestID names one target's offload. It carries the file
// ids, so a retry of the same files is idempotent while a Re-acquired copy
// (new files) is a new request.
func afterWatchingRequestID(itemID int64, t AfterWatchingTarget) string {
	h := sha256.New()
	for _, id := range t.fileIDs {
		fmt.Fprintf(h, "%d,", id)
	}
	key := fmt.Sprintf("e%d", t.EpisodeID)
	if t.Scope == "season" {
		key = fmt.Sprintf("s%d", t.Season)
	}
	return fmt.Sprintf("after-watching:%d:%s:%s", itemID, key, hex.EncodeToString(h.Sum(nil))[:16])
}

// RunAfterWatching evaluates every rule once (the scheduler task).
func (s *Service) RunAfterWatching(ctx context.Context) error {
	rules, err := s.db.ListAfterWatchingRules(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, rule := range rules {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := s.runAfterWatchingRule(ctx, rule); err != nil {
			errs = append(errs, fmt.Errorf("item %d: %w", rule.ItemID, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Service) runAfterWatchingRule(ctx context.Context, rule sqlite.AfterWatchingRule) error {
	if rule.AcknowledgedAt == 0 {
		return nil
	}
	plan, err := s.PlanAfterWatching(ctx, rule, time.Now())
	if err != nil {
		return err
	}
	// A target whose request already has an offload is done with: it is
	// running, finished, or a person stopped it (which the rule respects;
	// new files make a new request id and the rule takes them again).
	targets := plan.Targets[:0:0]
	for _, t := range plan.Targets {
		_, e := s.db.OffloadOperationByRequest(ctx, afterWatchingRequestID(rule.ItemID, t))
		if errors.Is(e, sqlite.ErrNotFound) {
			targets = append(targets, t)
		} else if e != nil {
			return e
		}
	}
	plan.Targets = targets
	run, err := s.db.OpenAfterWatchingRun(ctx, rule.ItemID)
	open := err == nil
	if errors.Is(err, sqlite.ErrNotFound) {
		run, err = sqlite.AfterWatchingRun{ItemID: rule.ItemID, Mode: rule.Mode, WaitDays: rule.WaitDays}, nil
	}
	if err != nil {
		return err
	}
	// Nothing left to start: a run still saying "waiting" or "needs review"
	// is over, so it leaves the lists.
	settle := func() error {
		if open {
			return s.db.DismissAfterWatchingRun(ctx, run.ID)
		}
		return nil
	}
	if len(plan.Targets) == 0 {
		return settle()
	}
	park := func(state, detail string) error {
		run.State, run.Detail, run.Targets = state, detail, len(plan.Targets)
		_, err := s.db.SaveAfterWatchingRun(ctx, run)
		return err
	}
	// Wait for higher-class work on the show's device(s).
	if path, e := s.db.ImportDestination(ctx, rule.ItemID, 0); e == nil && path != "" {
		if why := s.offloadYield(s.offloadDevices(ctx, []string{path})); why != "" {
			return park("waiting", why)
		}
	}
	type prepared struct {
		req     OffloadRequest
		preview OffloadPreview
	}
	var ready []prepared
	for _, t := range plan.Targets {
		req := OffloadRequest{ItemID: rule.ItemID, Scope: t.Scope, Season: t.Season, EpisodeID: t.EpisodeID}
		op, e := s.planOffload(ctx, req)
		if e != nil {
			s.log.Info("after watching: target skipped", "item", rule.ItemID, "target", t.Label, "err", e)
			continue
		}
		p := op.preview
		if p.CinemaWarning {
			return park("needs_review", "Cinema does not keep watch history for offloaded titles; offload these yourself if that is fine: "+p.Cinema)
		}
		if p.Blocked != nil {
			if p.Blocked.Retry {
				return park("waiting", p.Blocked.Message)
			}
			continue
		}
		// The preview widens a multi-episode file; the plan already only
		// chose whole files, so any widening means the files changed.
		if len(p.Widened) > 0 && !subset(p.Widened, t.Episodes) {
			continue
		}
		// The Offload deletes only the files the rule chose, never a file a
		// binge plan acquired since (ADR 0033 §5).
		if !afterWatchingOwnsOffload(op, t) {
			continue
		}
		req.RequestID, req.PlanFingerprint = afterWatchingRequestID(rule.ItemID, t), p.Fingerprint
		ready = append(ready, prepared{req, p})
	}
	if len(ready) == 0 {
		return settle()
	}
	run.State, run.Detail, run.Targets = "started", "", len(ready)
	id, err := s.db.SaveAfterWatchingRun(ctx, run)
	if err != nil {
		return err
	}
	started := 0
	for _, r := range ready {
		r.req.AfterWatchingRunID = id
		if _, e := s.StartOffload(ctx, r.req); e != nil {
			s.log.Info("after watching: offload not started", "item", rule.ItemID, "scope", r.req.Scope, "err", e)
			continue
		}
		started++
	}
	if started == 0 {
		// Nothing to show for this pass; the next one tries again.
		return s.db.DismissAfterWatchingRun(ctx, id)
	}
	return nil
}

// afterWatchingOwnsOffload reports whether every media file the Offload
// would delete is one the rule chose and none carries a binge plan's id.
func afterWatchingOwnsOffload(plan *offloadPlan, t AfterWatchingTarget) bool {
	planned := map[int64]bool{}
	for _, f := range plan.item.Files {
		if f.BingePlanID != 0 {
			planned[f.ID] = true
		}
	}
	for _, f := range plan.files {
		if f.Kind == "media" && (!slices.Contains(t.fileIDs, f.FileID) || planned[f.FileID]) {
			return false
		}
	}
	return true
}

func subset(a, b []string) bool {
	for _, x := range a {
		if !slices.Contains(b, x) {
			return false
		}
	}
	return true
}
