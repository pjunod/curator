package acquisition

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/filename"
	"github.com/pjunod/monarr/internal/domain/hdr"
	"github.com/pjunod/monarr/internal/domain/language"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
	"github.com/pjunod/monarr/internal/domain/naming"
	"github.com/pjunod/monarr/internal/domain/parser"
	"github.com/pjunod/monarr/internal/domain/quality"
	"github.com/pjunod/monarr/internal/infra/probe"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

// FileOutcome is what happened to one file in an import, including — above
// all — why it did not land.
//
// This exists because "no files imported from <path>" was the entire story a
// user got when an import declined every file. The reasons were computed, they
// were even logged, and then they were dropped on the floor before reaching the
// one person who needed them. A refusal without a reason is indistinguishable
// from a bug.
type FileOutcome struct {
	Name                    string `json:"name"`
	SourcePath              string `json:"sourcePath,omitempty"`
	ReplacementOperationID  string `json:"replacementOperationId,omitempty"`
	ReplacementDisposition  string `json:"replacementDisposition,omitempty"`
	PlacementID             string `json:"placementId,omitempty"`
	FileGeneration          string `json:"fileGeneration,omitempty"`
	SourceFileGeneration    string `json:"sourceFileGeneration,omitempty"`
	SourcePayloadGeneration string `json:"sourcePayloadGeneration,omitempty"`
	SourceGeneration        string `json:"sourceGeneration,omitempty"`
	Imported                bool   `json:"imported"`
	Upgrade                 bool   `json:"upgrade,omitempty"`
	Quality                 string `json:"quality,omitempty"`
	Reason                  string `json:"reason,omitempty"`
	// LibraryBlocked marks a refusal caused by what the library already
	// holds at the destination, not by this file: no other release can be
	// placed there either, so the refusal must not trigger the next grab.
	LibraryBlocked bool `json:"libraryBlocked,omitempty"`
	// Retryable marks a file that failed on the environment (a full disk,
	// a mount that went away) rather than on its own merits — worth trying
	// again unchanged, unlike a quality decision.
	Retryable bool `json:"retryable,omitempty"`
	// Path is where the file landed — absolute, as Monarr sees it. Empty
	// when the file was skipped.
	Path string `json:"path,omitempty"`
}

// ImportResult is the outcome of one payload.
type ImportResult struct {
	Imported int
	Upgraded bool
	Files    []FileOutcome
	// Blocked is set when the import stopped on the environment rather
	// than finishing: the remaining files were never attempted, and the
	// download must not be treated as done.
	Blocked error
	// Sidecars lists the subtitles a standalone manual import placed beside
	// its videos (they leave with them when Remove original is set).
	Sidecars []sqlite.HandoffRemoval
}

// ErrImportBlocked marks an import that stopped on something about the
// machine — a full volume, a mount that went away — rather than on the
// payload. The retry sweep looks for exactly this.
var ErrImportBlocked = errors.New("import stopped")

// ErrNoFilesImported marks a complete import attempt where every selected
// file was declined. Delivery admission may resolve this only when durable
// outcome records prove that every selected file is already redundant.
var ErrNoFilesImported = errors.New("no files imported")

var errReplacementFileOutsideScope = errors.New("replacement file is outside selected episode scope")

// HistoryImportBlocked records a half-finished import, so "where did the
// second half of that season go" has an answer that is not the server log.
const HistoryImportBlocked = "import_blocked"

// importedEvent assembles the ImportCompleted for one finished payload.
//
// Only files that actually landed are listed. A skipped file has no path,
// and a consumer told to index one would either 404 or — worse, if the
// rejected file is still sitting in the download folder — index a copy of it
// from outside the library.
func importedEvent(item domain.MediaItem, dl sqlite.Download, r ImportResult) ImportCompleted {
	paths := make([]string, 0, r.Imported)
	var dirs []string
	var expected map[string][]ports.ExpectedFile
	seen := map[string]bool{}
	for _, f := range r.Files {
		if !f.Imported || f.Path == "" {
			continue
		}
		paths = append(paths, f.Path)
		dir := filepath.Dir(f.Path)
		// What the file is once placed, so Cinema's report can be held to
		// it: a same-path replacement with the same size differs only here.
		if fi, err := os.Stat(f.Path); err == nil {
			if expected == nil {
				expected = map[string][]ports.ExpectedFile{}
			}
			expected[dir] = append(expected[dir], ports.ExpectedFile{Path: f.Path, Bytes: fi.Size(), MtimeNs: fi.ModTime().UnixNano()})
		}
		// Unique, in first-seen order. A season pack is one directory and a
		// dozen files: one request that names the directory beats a dozen
		// that name the same directory twelve times over, and stable order
		// keeps the trace readable across runs.
		if !seen[dir] {
			seen[dir] = true
			dirs = append(dirs, dir)
		}
	}
	event := ImportCompleted{
		MediaItemID:   item.ID,
		Release:       dl.ReleaseTitle,
		Files:         r.Imported,
		Upgrade:       r.Upgraded,
		Paths:         paths,
		Dirs:          dirs,
		MediaItemKind: string(item.Kind),
		Title:         item.Title,
		TmdbID:        item.IDs.TMDB,
		ImdbID:        item.IDs.IMDB,
		DownloadID:    dl.ID,
		Transfer:      dl.Transfer,
		Expected:      expected,
	}
	if item.Kind == domain.KindBook {
		event.BookTitle = curatorBookText(item.Title)
		event.BookAuthor = curatorBookText(item.Author)
		event.BookMedium = importedBookMedium(item, dl)
		event.BookWorkID = curatorBookWorkID(item)
		event.BookEditionID = fmt.Sprintf("curator:item:%d:%s", item.ID, event.BookMedium)
		event.BookCoverURL = openLibraryCoverURL(item.PosterPath)
		// An incomplete legacy row should still trigger the same targeted scan,
		// but not attach a malformed `book` object that Cinema must reject.
		if event.BookMedium == "" {
			event.BookWorkID = ""
			event.BookEditionID = ""
		}
	}
	return event
}

func curatorBookText(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 512 {
		return ""
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return ""
		}
	}
	return value
}

func importedBookMedium(item domain.MediaItem, dl sqlite.Download) string {
	if dl.CopyID == 0 && quality.ValidBookType(item.BookType) {
		return string(item.BookType)
	}
	for _, copy := range item.Copies {
		if copy.ID == dl.CopyID && quality.ValidBookType(copy.BookType) {
			return string(copy.BookType)
		}
	}
	medium := quality.BookTypeForSource(dl.Quality.Source)
	if quality.ValidBookType(medium) {
		return string(medium)
	}
	return ""
}

func curatorBookWorkID(item domain.MediaItem) string {
	olid := strings.TrimSpace(item.IDs.OLID)
	if isOpenLibraryWorkID(olid) {
		return "curator:openlibrary:" + olid
	}
	return fmt.Sprintf("curator:item:%d", item.ID)
}

func isOpenLibraryWorkID(value string) bool {
	if len(value) < 4 || !strings.HasPrefix(value, "OL") || !strings.HasSuffix(value, "W") {
		return false
	}
	for _, r := range value[2 : len(value)-1] {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func openLibraryCoverURL(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 2_048 {
		return ""
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() != "covers.openlibrary.org" ||
		parsed.Port() != "" || parsed.User != nil {
		return ""
	}
	return value
}

// placement is what importing one file produced: where it landed, and
// whether it replaced something. The path matters beyond bookkeeping — it is
// what a media server is told to index, and "the folder the item lives in"
// is not a good enough answer when a season pack drops six files into a
// library that is otherwise unchanged.
type placement struct {
	Path           string
	Upgrade        bool
	PlacementID    string
	FileGeneration string
}

// Skipped returns the files that did not land, in payload order.
func (r ImportResult) Skipped() []FileOutcome {
	var out []FileOutcome
	for _, f := range r.Files {
		if !f.Imported {
			out = append(out, f)
		}
	}
	return out
}

// reasons renders the per-file refusals as one line, capped so a 24-file
// season pack does not produce a wall of text. Silent truncation reads as
// "that was all of them", so the remainder is counted out loud.
func (r ImportResult) reasons(limit int) string {
	skipped := r.Skipped()
	if len(skipped) == 0 {
		return ""
	}
	parts := make([]string, 0, limit+1)
	for i, f := range skipped {
		if i == limit {
			parts = append(parts, fmt.Sprintf("and %d more", len(skipped)-limit))
			break
		}
		parts = append(parts, fmt.Sprintf("%s: %s", f.Name, f.Reason))
	}
	return strings.Join(parts, "; ")
}

// importDownload moves a completed payload into the library: parse each
// video file, map it to wantables, apply per-file upgrade decisions,
// hardlink-or-copy into the Renamer layout, link MediaFile rows, and clean
// up replaced files (blueprint §5.1 grab → import).
//
// manual marks an import the user asked for by hand. Automation is gated by
// the profile — that is the whole point of a profile — but a person who
// pointed at a folder and pressed Import has already made the decision, and
// second-guessing them with "does not improve on" is the same mistake as
// gating a manual grab (which monarr has never done).
func (s *Service) importDownload(ctx context.Context, dl sqlite.Download, savePath string, manual bool) (ImportResult, error) {
	return s.importDownloadFiles(ctx, dl, savePath, nil, manual)
}

// importDownloadFiles is the selected-file form of importDownload. A nil
// selection preserves the automatic/legacy whole-payload behavior; a
// present selection imports exactly what the manual-import scan offered.
func (s *Service) importDownloadFiles(ctx context.Context, dl sqlite.Download, savePath string, selected []string, manual bool) (ImportResult, error) {
	var controlErr error
	ctx, controlErr = s.ensureImportContext(ctx, dl)
	if controlErr != nil {
		return ImportResult{}, controlErr
	}
	var releaseTarget func()
	ctx, releaseTarget = s.lockImportTarget(ctx, dl.MediaItemID)
	defer releaseTarget()

	// A queued job may carry older custody than an operator acknowledgment.
	// Re-read every persisted row under the publication/admission lock.
	if dl.ID != 0 {
		fresh, err := s.db.GetDownload(ctx, dl.ID)
		if err != nil {
			return ImportResult{}, err
		}
		if fresh.Superseded || operatorCancelled(&fresh) {
			return ImportResult{}, fmt.Errorf("original custody was cancelled or superseded; automatic publication prohibited")
		}
		// The lock taken above is this title's; a row that now names another
		// title is not covered by it.
		if fresh.MediaItemID != dl.MediaItemID {
			return ImportResult{}, fmt.Errorf("download changed title while queued; re-queue the import")
		}
		dl = fresh
	}
	item, err := s.db.GetMediaItemFull(ctx, dl.MediaItemID)
	if err != nil {
		return ImportResult{}, err
	}
	// Files a person brought in by hand — a standalone manual import, or
	// any import they stated a source for — are named from what can be
	// known before placement: their word on the source, and a resolution
	// read from the file when the name gives none. A hand-picked release
	// keeps its release's claim, as an automatic one does.
	_, recovering := ctx.Value(recoveryPlacementKey{}).(*recoveryPlacementContext)
	_, stated := statedSource(ctx)
	handMade := !recovering && (dl.Protocol == "manual" || stated)

	// The import scope: which copy this grab was for decides the profile,
	// the destination folder, and which existing files count as "current".
	scope := importScope{DownloadID: dl.ID, Dest: item.Path, ProfileID: item.QualityProfileID,
		Release: dl.ReleaseTitle, Indexer: dl.Indexer, SourceGeneration: dl.GenerationKey, Transfer: dl.Transfer,
		SourceGUID: dl.SourceGUID, SourceIndexerID: dl.SourceIndexerID,
		ReplacementOperationID: dl.ReplacementOperationID, Attempt: dl.GenerationKey}
	if key, ok := importAttemptFrom(ctx); ok {
		scope.Attempt = fmt.Sprintf("%s/import-epoch/%d", scope.Attempt, key.Epoch)
	}
	if dl.CopyID != 0 {
		cp, err := s.db.GetMediaCopy(ctx, dl.MediaItemID, dl.CopyID)
		if err != nil {
			return ImportResult{}, fmt.Errorf("copy %d vanished: %w", dl.CopyID, err)
		}
		scope.CopyID = cp.ID
		scope.ProfileID = cp.QualityProfileID
		if cp.Path != "" {
			scope.Dest = cp.Path
		}
	}
	if scope.Dest == "" {
		return ImportResult{}, ErrNoLibraryFolder
	}
	if dl.ReplacementOperationID != "" {
		op, e := s.db.GetReplacementOperation(ctx, dl.ReplacementOperationID)
		if e != nil {
			return ImportResult{}, fmt.Errorf("replacement operation: %w", e)
		}
		if op.MediaItemID != item.ID || op.CopyID != scope.CopyID {
			return ImportResult{}, fmt.Errorf("replacement operation target changed; import refused")
		}
		if op.Scope == "episodes" {
			scope.Planned = true
			scope.AllowedEpisodeIDs = append([]int64(nil), op.EpisodeIDs...)
		}
	}

	if dl.PlanID != 0 {
		allowed, e := s.effectiveImportAllowlist(ctx, dl)
		if e != nil {
			return ImportResult{}, e
		}
		scope.Planned = true
		scope.AllowedEpisodeIDs = allowed
	}
	if dl.CopyID == 0 && dl.ReplacementOperationID == "" {
		// A binge plan grab imports only its targets' episodes that are not
		// on disk (ADR 0033 §8): a season pack never replaces a file the
		// library holds, nor brings back an episode the plan did not admit.
		allowed, binge, e := s.db.BingeImportAllowlist(ctx, dl.ID, dl.GenerationKey)
		if e != nil {
			return ImportResult{}, e
		}
		if binge {
			scope.Planned = true
			scope.AllowedEpisodeIDs = allowed
		}
	}
	if dl.Intent == GrabIntentManualAdditional && item.Kind == domain.KindSeries {
		if dl.Season < 0 {
			return ImportResult{}, fmt.Errorf("manual series request has no season scope")
		}
		requestedEpisode := 0
		for _, want := range dl.WantableIDs {
			want = strings.SplitN(want, ":c", 2)[0]
			var itemID int64
			var season, episode int
			if n, _ := fmt.Sscanf(want, "episode:%d:%d:%d", &itemID, &season, &episode); n == 3 && itemID == item.ID {
				requestedEpisode = episode
				break
			}
		}
		scope.Planned = true
		scope.AllowedEpisodeIDs = nil
		for _, season := range item.Seasons {
			if season.Number != dl.Season {
				continue
			}
			for _, episode := range season.Episodes {
				if requestedEpisode == 0 || episode.EpisodeNumber == requestedEpisode {
					scope.AllowedEpisodeIDs = append(scope.AllowedEpisodeIDs, episode.ID)
				}
			}
		}
		if len(scope.AllowedEpisodeIDs) == 0 {
			return ImportResult{}, fmt.Errorf("manual series request does not resolve to an episode in season %d", dl.Season)
		}
	}

	origin, originErr := s.db.HouseholdDownloadOrigin(ctx, dl.ID, dl.GenerationKey)
	if originErr != nil {
		return ImportResult{}, originErr
	}
	if origin != nil {
		if origin.ItemID != item.ID || origin.Kind != item.Kind || origin.TMDBID != item.IDs.TMDB || origin.Path != scope.Dest || scope.CopyID != 0 || origin.RootID != item.RootFolderID {
			return ImportResult{}, importPolicyRefusalf("household import identity or destination changed")
		}
		if s.householdCheck == nil {
			return ImportResult{}, sqlite.ErrHouseholdVerification
		}
		if err = s.householdCheck(ctx, item.ID); err != nil {
			return ImportResult{}, err
		}
		scope.Household = origin
		if item.Kind == domain.KindSeries {
			scope.Planned = true
			scope.AllowedEpisodeIDs = append([]int64(nil), origin.EpisodeIDs...)
		}
	}
	isMedia := filename.IsVideo
	if item.Kind == domain.KindBook {
		isMedia = filename.IsBook
	}
	if recovery, ok := ctx.Value(recoveryPlacementKey{}).(*recoveryPlacementContext); ok {
		// These exact paths were content-probed and digest-bound at admission.
		isMedia = func(path string) bool {
			return recovery.Files[path] != "" || recovery.Files[filepath.Join(savePath, path)] != ""
		}
	}
	var videos []string
	if selected == nil {
		videos, err = collectFiles(savePath, isMedia)
	} else {
		if len(selected) == 0 {
			return ImportResult{}, fmt.Errorf("no files selected")
		}
		videos, err = selectedFiles(savePath, selected, isMedia)
	}
	if err != nil {
		return ImportResult{}, err
	}
	if len(videos) == 0 {
		return ImportResult{}, fmt.Errorf("no media files in %s", savePath)
	}
	// Multipart audiobook names are positional. WalkDir is lexical already,
	// but manual selection order is a UI detail and must not change the track
	// numbers assigned to the same payload on a retry.
	if item.Kind == domain.KindBook {
		sort.Strings(videos)
	}
	// A movie is one file. When a payload offers several, take the biggest.
	//
	// Only one of them can win — the others are declined as "does not improve
	// on" whatever landed first — so the only question is which one gets to be
	// first, and alphabetical order is a terrible way to answer it. A payload
	// carrying the feature plus a decoy (usenet spam does this; so does the
	// occasional stray extra) would hand the library whichever one sorted
	// earlier, and "AAA-something.mkv" sorts earlier than most real releases.
	//
	// Season packs and multi-episode files are untouched: they are matched per
	// episode, so every file in them has its own slot to win.
	if item.Kind == domain.KindMovie && len(videos) > 1 {
		sort.SliceStable(videos, func(i, j int) bool { return sizeOf(videos[i]) > sizeOf(videos[j]) })
		s.log.Info("import: payload has more than one video; taking the largest",
			"release", dl.ReleaseTitle, "files", len(videos),
			"chosen", filepath.Base(videos[0]))
	}

	if key, ok := importAttemptFrom(ctx); ok {
		plan := make([]sqlite.ImportAttemptFile, 0, len(videos))
		for _, src := range videos {
			plan = append(plan, sqlite.ImportAttemptFile{Source: src, Kind: "media"})
		}
		_, deliveryPlan := ctx.Value(deliveryAttemptPlanKey{}).(bool)
		if err := s.db.SealImportAttempt(ctx, key, plan, deliveryPlan); err != nil {
			return ImportResult{}, importControlError(err)
		}
	}
	// Did we get what was advertised?
	//
	// This is the cheapest question in the whole pipeline and it was never
	// asked. The indexer states a size at grab time and monarr stores it on
	// the download row, and then nothing ever compares it to the bytes that
	// arrived. Without that comparison "the release was a 500 MB fake" and
	// "a 13 GB release arrived 500 MB short" are indistinguishable from the
	// library, and they call for opposite responses: blocklist the release,
	// or go look at the download client.
	//
	// It does not refuse the import. A short payload is a fact about the
	// transfer, not a verdict on the release, and refusing here would strand
	// legitimate imports whose indexer simply lies about size. The probe's
	// plausibility rules already stop a runt file from satisfying the item;
	// this exists to say WHY in terms a person can act on.
	s.checkDelivered(ctx, dl, item.ID, videos)

	epStates, err := s.episodeStates(ctx, item, scope.CopyID)
	if err != nil {
		return ImportResult{}, err
	}
	profile, err := s.db.GetProfile(ctx, scope.ProfileID)
	if err != nil {
		return ImportResult{}, err
	}

	// Book payloads are checked as a set before any bytes move. In particular,
	// a multipart audiobook is one edition: accepting track 01 and only then
	// discovering track 02 is the wrong family would leave a curated folder
	// that can never be complete.
	var bookQualities []quality.Quality
	var audioPlan *bookImportPlan
	if item.Kind == domain.KindBook {
		bookQualities = make([]quality.Quality, len(videos))
		outcomes := make([]FileOutcome, 0, len(videos))
		for i, src := range videos {
			q := quality.Quality{Source: quality.Source(filename.BookQualitySource(src))}
			bookQualities[i] = q
			if quality.BookTypeForSource(q.Source) != quality.BookTypeForSource(profile.Target.Source) {
				outcomes = append(outcomes, FileOutcome{
					Name: filepath.Base(src), SourcePath: src, Quality: q.Display(),
					Reason: fmt.Sprintf("%s is not accepted by the %s profile", q.Display(), profile.Name),
				})
				continue
			}
			if !manual && !profile.Acceptable(q) {
				outcomes = append(outcomes, FileOutcome{
					Name: filepath.Base(src), SourcePath: src, Quality: q.Display(),
					Reason: fmt.Sprintf("%s is below the floor for profile %q", q.Display(), profile.Name),
				})
			}
		}
		if len(outcomes) > 0 {
			result := ImportResult{Files: outcomes}
			return result, fmt.Errorf("no files imported from %s — %s", savePath, result.reasons(5))
		}
		if quality.BookTypeForSource(profile.Target.Source) == quality.BookTypeAudiobook && len(videos) > 1 {
			audioPlan, err = s.planBookImport(ctx, item, scope, profile, bookQualities, manual)
			if err != nil {
				outcomes = outcomes[:0]
				for i, src := range videos {
					outcomes = append(outcomes, FileOutcome{Name: filepath.Base(src), SourcePath: src, Quality: bookQualities[i].Display(), Reason: err.Error()})
				}
				return ImportResult{Files: outcomes}, fmt.Errorf("no files imported from %s — %v", savePath, err)
			}
		}
	}

	if audioPlan != nil {
		scope.PublishedDigests = map[string]string{}
		// A multipart audiobook is one edition: all of it or none of it.
		// Every part a manifest constrains is verified against it before
		// any part is placed (one read each, on top of the copy's own
		// stream check), so a corrupt part places nothing: the publication
		// ends import_failed and the book is grabbed again, instead of the
		// surviving parts landing as an incomplete book that no longer
		// looks wanted.
		if result, err := s.verifyBookParts(ctx, videos, bookQualities); err != nil {
			return result, err
		}
	}
	// The borrow below asks how many media files the whole payload holds,
	// not how many were selected: choosing one of two anonymous files in a
	// manual import says nothing about which episode it is.
	// A release sample is not a candidate for the episode: it never counts.
	payloadMedia := countNonSample(videos)
	if item.Kind == domain.KindSeries && selected != nil {
		payloadMedia = 0
		if all, err := collectFiles(savePath, isMedia); err == nil {
			payloadMedia = countNonSample(all)
		}
	}
	grabbedSeason, grabbedEpisodes := grabbedEpisodeTargets(dl.WantableIDs, item.ID)
	result := ImportResult{Files: make([]FileOutcome, 0, len(videos))}
	var mismatch error // the first file that did not match its manifest
	var deliveries []delivery
	if !handMade {
		// However the import ends: what is learned here is what stops the
		// next search from taking the same release again.
		defer func() { s.rememberDelivery(ctx, item, scope.CopyID, dl, profile, deliveries) }()
	}
	for fileIndex, src := range videos {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		p := parser.Parse(filepath.Base(src))
		if recovery, ok := ctx.Value(recoveryPlacementKey{}).(*recoveryPlacementContext); ok {
			if target, ok := recovery.EpisodeTargets[src]; ok {
				p.Season = target.Season
				p.Episodes = target.Episodes
			}
		}
		chosen := false
		if target, ok := manualEpisodeTargets(ctx)[filepath.Clean(src)]; ok && item.Kind == domain.KindSeries && len(target.Episodes) > 0 {
			// A person said which episode this file is: that is the answer,
			// whatever the name or the grabbed release says.
			p.Season, p.Episodes, chosen = target.Season, append([]int(nil), target.Episodes...), true
		}
		if item.Kind == domain.KindSeries && !chosen {
			if fromRelease, ok := releaseEpisodeIdentity(p, src, dl.ReleaseTitle, payloadMedia, grabbedSeason, grabbedEpisodes); ok {
				p = fromRelease
				s.log.Info("import: file name carries no episode; using the grabbed release",
					"release", dl.ReleaseTitle, "file", filepath.Base(src),
					"season", p.Season, "episodes", p.Episodes)
				_ = s.db.AddHistory(ctx, HistoryEpisodeFromRelease, item.ID, dl.ReleaseTitle,
					map[string]any{"file": filepath.Base(src), "season": p.Season, "episodes": p.Episodes})
			}
		}
		q := p.Quality
		if item.Kind == domain.KindBook {
			q = bookQualities[fileIndex]
		} else if q.Source == quality.SourceUnknown && q.Resolution == 0 {
			// Single files often carry the quality only on the release name.
			q = dl.Quality
		}
		if handMade && item.Kind != domain.KindBook {
			stated, _ := statedSource(ctx)
			q = handMadeQuality(src, q, stated)
		}

		outcome := FileOutcome{Name: filepath.Base(src), SourcePath: src, Quality: q.Display(),
			ReplacementOperationID: scope.ReplacementOperationID, SourceGeneration: scope.SourceGeneration,
			SourcePayloadGeneration: acceptedPublicationGeneration(ctx)}

		if prior, reused, reuseErr := s.reuseCommittedImport(ctx, dl, item, scope, src); reuseErr != nil {
			return result, reuseErr
		} else if reused {
			outcome.Imported = true
			outcome.Path = prior.Path
			outcome.PlacementID = prior.PlacementID
			outcome.FileGeneration = prior.FileGeneration
			if scope.ReplacementOperationID != "" {
				outcome.ReplacementDisposition = "selected"
			}
			result.Imported++
			result.Files = append(result.Files, outcome)
			continue
		}
		// Refuse a file that is provably incomplete, before it is placed.
		//
		// This is the one refusal in the import path that is not a judgement
		// call. Everywhere else monarr imports and lets the library sort it
		// out, because a file that is worse than promised is still a file. A
		// cut-short file is not: the container states its own finished length
		// and the bytes are not there, so what would land is a stump.
		//
		// Placing it anyway is worse than doing nothing. The item goes back to
		// wanted (the plausibility rules see to that), the next backlog pass
		// grabs again, gets another stump, replaces the first, and monarr
		// spends the night rediscovering the same broken transfer. Failing the
		// import stops that: the download is surfaced as failed, with the
		// numbers, and it is retryable the moment the underlying problem is
		// fixed.
		//
		// Deliberately NOT a blocklist. The release is fine — 500 MB of a
		// 60 GB remux is a transfer that stopped, and punishing the release
		// for it would burn a good one and send monarr after a worse copy.
		// The post is counted instead: one that arrives short again was never
		// whole, and automation then leaves that post alone (releaseMemory).
		measured := measureVideo(src)
		got := delivery{info: measured, size: sizeOf(src)}
		if item.Kind == domain.KindSeries {
			got.season, got.episodes = nameEpisodes(p, filepath.Base(src))
		}
		if why, cut := truncatedPayload(measured); cut {
			outcome.Reason = why
			s.log.Warn("import: refusing a file that is cut short",
				"release", dl.ReleaseTitle, "file", outcome.Name, "why", why)
			_ = s.db.AddHistory(ctx, HistoryShortDelivery, item.ID, dl.ReleaseTitle,
				map[string]any{"file": outcome.Name, "reason": why})
			got.short = true
			deliveries = append(deliveries, got)
			if e := s.recordSkippedImportFile(ctx, src); e != nil {
				return result, e
			}
			result.Files = append(result.Files, outcome)
			continue
		}
		var err error
		var put placement
		switch item.Kind {
		case domain.KindMovie:
			put, err = s.importMovieFile(ctx, item, scope, profile, src, q, importHDR(measured, dl.ReleaseTitle), dl.ReleaseTitle, manual)
		case domain.KindBook:
			put, err = s.importBookFile(ctx, item, scope, profile, src, q, manual,
				fileIndex, len(videos), audioPlan)
		default:
			put, err = s.importEpisodeFile(ctx, item, scope, profile, epStates, src, p, q, importHDR(measured, dl.ReleaseTitle), dl.ReleaseTitle, manual)
		}
		got.placed, got.noGain = err == nil, isNoGain(err)
		deliveries = append(deliveries, got)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, ErrImportControl) {
				return result, err
			}
			if errors.Is(err, errPayloadMismatch) && audioPlan == nil {
				// This file is not the bytes Runner's manifest names: its own
				// outcome, recorded in the attempt like any other refusal,
				// and the rest of the payload is still tried. Stopping here
				// made the result depend on manifest order: a mismatch listed
				// first left every good file after it unplaced (and the
				// attempt's plan unsettled, so it refused every retry). The
				// publication still ends below, keeping what was placed.
				outcome.Reason = err.Error()
				if e := s.recordSkippedImportFile(ctx, src); e != nil {
					return result, e
				}
				if mismatch == nil {
					mismatch = err
				}
				s.log.Warn("import: file does not match its manifest; the rest of the payload is still imported", "file", outcome.Name, "reason", err)
				result.Files = append(result.Files, outcome)
				continue
			}
			if !retryableIO(err) && !isImportPolicyRefusal(err) {
				return result, err
			}
			outcome.Reason = err.Error()
			outcome.LibraryBlocked = isLibraryRefusal(err)
			if errors.Is(err, errReplacementFileOutsideScope) {
				outcome.ReplacementDisposition = "excess"
			}
			if retryableIO(err) {
				// Not a verdict on the file — a condition of the machine.
				// Stop here: every remaining file would fail the same way,
				// and half a season pack imported with no error anywhere is
				// how a library ends up listing episodes it is sitting on.
				outcome.Retryable = true
				result.Files = append(result.Files, outcome)
				result.Blocked = err
				s.log.Error("import: stopped — the destination cannot take the files",
					"release", dl.ReleaseTitle, "file", outcome.Name, "err", err,
					"placed", result.Imported, "of", len(videos))
				break
			}
			if e := s.recordSkippedImportFile(ctx, src); e != nil {
				return result, e
			}
			s.log.Warn("import: file skipped", "file", outcome.Name, "reason", err)
		} else {
			outcome.Imported, outcome.Upgrade = true, put.Upgrade
			outcome.Path = put.Path
			outcome.PlacementID, outcome.FileGeneration = put.PlacementID, put.FileGeneration
			if scope.ReplacementOperationID != "" {
				outcome.ReplacementDisposition = "selected"
			}
			if scope.PublishedDigests != nil {
				if digest, e := s.libraryFileDigest(ctx, put.Path); e == nil {
					scope.PublishedDigests[put.Path] = digest
				}
			}
			result.Imported++
			result.Upgraded = result.Upgraded || put.Upgrade
		}
		result.Files = append(result.Files, outcome)
	}
	if audioPlan != nil && result.Blocked == nil && result.Imported == len(videos) && audioPlan.Upgrade && scope.ReplacementOperationID == "" {
		keep := make([]string, 0, len(result.Files))
		for _, outcome := range result.Files {
			if outcome.Imported {
				keep = append(keep, outcome.Path)
			}
		}
		s.removeExistingFiles(ctx, item, scope.CopyID, nil, keep...)
	}
	// The environment first: an import that stopped because the destination
	// could not take the bytes is a FAILED import, whether it placed none
	// of the files or all but one. Files that did land stay in the library
	// and are recorded here; the download is surfaced as failed so the
	// retry sweep finishes it once there is room, and so the payload is not
	// cleaned up out from under the half that is missing. Checked BEFORE
	// "no files imported", or a payload whose very first file hit a full
	// disk reads as an unparseable release and is never retried.
	if result.Blocked != nil {
		if !publicationImport(ctx) { // a publication's hold is recorded once, as import_held
			_ = s.db.AddHistory(ctx, HistoryImportBlocked, item.ID, dl.ReleaseTitle,
				map[string]any{"placed": result.Imported, "of": len(videos),
					"reason": result.Blocked.Error()})
		}
		s.log.Info("imported (partial)", "item", item.Title, "files", result.Imported,
			"remaining", len(videos)-result.Imported)
		return result, fmt.Errorf("%w: %d of %d files placed from %s before it stopped: %v",
			ErrImportBlocked, result.Imported, len(videos), savePath, result.Blocked)
	}
	if mismatch != nil {
		// Every file was tried; the publication cannot be imported whole.
		// The caller ends it, recording what this attempt placed.
		return result, mismatch
	}
	if result.Imported == 0 {
		// Say WHY, per file. This is the message a user actually reads when
		// an import does nothing, and "no files imported" alone told them
		// only that something went wrong somewhere.
		return result, fmt.Errorf("%w from %s — %s", ErrNoFilesImported, savePath, result.reasons(5))
	}

	if dl.Protocol == "manual" && item.Kind != domain.KindBook && !publicationImport(ctx) {
		// Subtitles travel with a manual import as they do with a runner
		// delivery: placed beside their video, named after it.
		result.Sidecars = s.placeManualSubtitles(ctx, result)
	}
	if publicationImport(ctx) {
		// A publication import writes its history and its notification in
		// its own completing transaction (pipeline v2, contract section 3.4).
		return result, nil
	}
	// The history row and every notification of it in one write: a crash
	// between them must not leave an import nobody is told about.
	event := importedEvent(item, dl, result)
	outbox, starts, err := s.importOutbox(ctx, event, legacyGeneration())
	if err == nil {
		err = s.db.RecordImported(ctx, sqlite.HistoryWrite{Type: "imported", MediaItemID: item.ID, ReleaseTitle: dl.ReleaseTitle,
			Data: map[string]any{"files": result.Imported, "upgrade": result.Upgraded}}, outbox, starts)
	}
	if err != nil {
		// The files are in the library, so the import stands (failing it now
		// would only make a retry find them already present); what is lost
		// is the record and the notifications. Said loudly, not swallowed.
		s.log.Error("import placed files but could not record them or queue their notifications",
			"item", item.Title, "download", dl.ID, "err", err)
	}
	s.publish(event)
	s.log.Info("imported", "item", item.Title, "files", result.Imported,
		"skipped", len(result.Skipped()))
	return result, nil
}

// selectedFiles validates the browser's selection at the trust boundary.
// The scan result can go stale and an API caller can submit anything, so each
// entry must still be a real media file beneath the scanned path.
func selectedFiles(root string, selected []string, isMedia func(string) bool) ([]string, error) {
	root = filepath.Clean(root)
	rootInfo, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("payload missing: %w", err)
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("payload missing: %w", err)
	}
	out := make([]string, 0, len(selected))
	seen := map[string]bool{}
	for _, raw := range selected {
		p := filepath.Clean(raw)
		resolved, resolveErr := filepath.EvalSymlinks(p)
		outside := resolveErr != nil
		if rootInfo.IsDir() && !outside {
			rel, relErr := filepath.Rel(resolvedRoot, resolved)
			outside = relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
		} else if !rootInfo.IsDir() && !outside {
			outside = resolved != resolvedRoot
		}
		if outside {
			return nil, fmt.Errorf("selected file is outside %s: %s", root, raw)
		}
		info, err := os.Stat(p)
		if err != nil || info.IsDir() || !isMedia(p) || isReleaseSample(p) {
			return nil, fmt.Errorf("selected file is not importable: %s", raw)
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out, nil
}

// measureVideo probes a video file about to be imported, once, for every
// import-time question asked of its bytes. A book, or a file the prober cannot
// read, yields the zero Info, which answers every one of them "don't know".
func measureVideo(src string) mediainfo.Info {
	if !filename.IsVideo(src) {
		return mediainfo.Info{} // a book's bytes are its own business
	}
	info, _ := probe.File(src)
	return info
}

// importHDR is the HDR of a file about to be imported: what its bytes measure
// when the probe read them, else what the release name claims (ADR 0031). The
// import decides an upgrade on it exactly as the grab did, but with the
// measurement in hand where the grab had only the name.
func importHDR(info mediainfo.Info, releaseTitle string) hdr.Evidence {
	if info.Measured() {
		return hdr.Measure(info.HDRTier())
	}
	return hdr.Claimed(parser.Parse(releaseTitle).HDR)
}

// truncatedPayload reports whether a file declares more bytes than it has, and
// says so in the user's terms.
//
// Reads the header only (the prober never reads a whole file), so this costs
// one bounded read per imported file — paid once at import, against the cost
// of a stump in the library and a search loop that never settles.
//
// Anything it cannot judge passes. A container monarr does not deep-parse, a
// muxer that declared no length, an unreadable file: none of those are proof
// of anything, and this refusal is only for the case that is.
func truncatedPayload(info mediainfo.Info) (string, bool) {
	if !info.Truncated() {
		return "", false
	}
	why, _ := mediainfo.Implausible(info)
	return why.Reason, true
}

// HistoryShortDelivery records a payload that arrived materially smaller than
// the indexer advertised.
const HistoryShortDelivery = "short_delivery"

// deliveredFloor is the fraction of the advertised size a payload has to reach
// before monarr stops caring.
//
// Half, because the advertised number is honestly approximate: a usenet post's
// size includes par2 and rar overhead the extracted media does not carry, and
// some indexers round or report the whole posting rather than the file. Real
// overhead runs 3-15%. Anything that arrives under half of what was promised
// is not overhead, it is a different thing than the one that was offered.
const deliveredFloor = 0.5

// checkDelivered compares the bytes that arrived against the bytes that were
// advertised, and says so loudly when they disagree.
func (s *Service) checkDelivered(ctx context.Context, dl sqlite.Download, itemID int64, files []string) {
	if dl.Size <= 0 || len(files) == 0 {
		return // nothing was advertised, or nothing arrived to compare
	}
	var delivered int64
	for _, f := range files {
		delivered += sizeOf(f)
	}
	if delivered <= 0 || float64(delivered) >= float64(dl.Size)*deliveredFloor {
		return
	}
	pct := float64(delivered) / float64(dl.Size) * 100
	s.log.Warn("import: payload is far smaller than the indexer advertised",
		"release", dl.ReleaseTitle, "indexer", dl.Indexer,
		"advertised", dl.Size, "delivered", delivered,
		"percent", fmt.Sprintf("%.0f%%", pct),
		"note", "check the download client before blaming the release")
	_ = s.db.AddHistory(ctx, HistoryShortDelivery, itemID, dl.ReleaseTitle, map[string]any{
		"advertised": dl.Size,
		"delivered":  delivered,
		"percent":    fmt.Sprintf("%.0f%%", pct),
		"files":      len(files),
		"indexer":    dl.Indexer,
	})
}

// HistoryEpisodeFromRelease records a payload file whose episode came from the
// grabbed release title because its own name carried none.
const HistoryEpisodeFromRelease = "episode_from_release"

// countNonSample counts the media files that are not release samples.
func countNonSample(paths []string) int {
	n := 0
	for _, p := range paths {
		if !isReleaseSample(p) {
			n++
		}
	}
	return n
}

// releaseEpisodeIdentity lends a payload file the episode identity of the
// grab monarr made, when the file's own name carries none.
//
// Field report 2026-11-01: obfuscated Usenet posts ship the episode as
// "321d9664e6a50c195e7e830b3f78b487.mkv", with par2 sets named the same way,
// so neither the client nor par2 can restore a meaningful name. Reading
// identity from the file name alone meant every such delivery failed with
// "cannot determine episodes", the episode stayed missing, and automation
// grabbed the identical release again — thirteen times for one episode,
// until the indexer's daily quota ran out.
//
// The grab record is not a guess: it is the wantable the download was
// grabbed for. It is used only when that cannot misplace anything: the
// file's own name yields no episodes and the whole payload holds exactly one
// media file that is not a sample. A grab for a single episode then names it
// outright, whatever the release title says (field data 2026-11-11: an
// obfuscated single-episode grab whose title did not parse failed "cannot
// determine episodes" and waited for a person). A grab for several episodes
// still needs the release title to name specific episodes covering every one
// of them, because one file for several episodes is the release's claim. A
// season pack of obfuscated files, a payload with several anonymous files, or
// a download with no recorded episode target is not mapped — there is no
// evidence for which file is which.
func releaseEpisodeIdentity(p parser.Parsed, src, releaseTitle string, payloadMedia, grabbedSeason int, grabbedEpisodes []int) (parser.Parsed, bool) {
	if len(p.Episodes) > 0 {
		return p, false
	}
	if fx, ok := filename.Extract(filepath.Base(src)); ok && len(fx.Episodes) > 0 {
		return p, false
	}
	if payloadMedia != 1 || len(grabbedEpisodes) == 0 || grabbedSeason < 0 {
		return p, false
	}
	// What the release title says, when it names specific episodes.
	var named []int
	namedSeason := -1
	if strings.TrimSpace(releaseTitle) != "" {
		if release := parser.Parse(releaseTitle); !release.SeasonPack && release.Season >= 0 && len(release.Episodes) > 0 {
			named, namedSeason = release.Episodes, release.Season
		}
	}
	if named != nil {
		// The title names episodes: they must cover the whole grab, in its
		// season; a title that contradicts the grab record maps nothing.
		if namedSeason != grabbedSeason {
			return p, false
		}
		for _, want := range grabbedEpisodes {
			if !slices.Contains(named, want) {
				return p, false
			}
		}
		p.Season = namedSeason
		p.Episodes = append([]int(nil), named...)
		return p, true
	}
	if len(grabbedEpisodes) != 1 {
		return p, false
	}
	// A single-episode grab with one media file: the grab record names it.
	p.Season = grabbedSeason
	p.Episodes = []int{grabbedEpisodes[0]}
	return p, true
}

// grabbedEpisodeTargets returns the season and episodes a download was
// grabbed for, from its episode wantables for this item. A download aimed at
// a season, at several seasons, or at nothing recorded returns no episodes.
func grabbedEpisodeTargets(wantables []string, itemID int64) (int, []int) {
	season := -1
	var episodes []int
	for _, id := range wantables {
		var item, s, e, copyID int64
		if !parseEpisodeWantable(id, &item, &s, &e, &copyID) || item != itemID {
			continue
		}
		if season >= 0 && int(s) != season {
			return -1, nil
		}
		season = int(s)
		episodes = append(episodes, int(e))
	}
	return season, episodes
}

func collectFiles(savePath string, isMedia func(string) bool) ([]string, error) {
	info, err := os.Stat(savePath)
	if err != nil {
		return nil, fmt.Errorf("payload missing: %w", err)
	}
	if !info.IsDir() {
		if isMedia(savePath) {
			return []string{savePath}, nil
		}
		return nil, nil
	}
	var out []string
	err = filepath.WalkDir(savePath, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !isMedia(path) {
			return err
		}
		if isReleaseSample(path) {
			return nil
		}
		out = append(out, path)
		return nil
	})
	return out, err
}

// isReleaseSample reports whether a media file is a release's sample clip:
// "sample" in its name, or a file inside the release's Sample/ folder.
//
// Every path that chooses media for the library asks this one question: the
// completed-folder scan, the manual-import browser, the Runner delivery
// selection, and the trust-boundary check on an explicit selection. They used
// to carry their own copies of it, and the delivery selection had none, so a
// release that shipped its sample was handed to a validator that refuses
// samples and failed every attempt, forever.
//
// The name test is deliberately broad: it errs toward skipping a real file
// whose title contains the word (recoverable by renaming) over placing a
// forty-megabyte clip as the episode (silent, and it blocks the real file as
// "does not improve on" what is already there).
func isReleaseSample(path string) bool {
	if strings.Contains(strings.ToLower(filepath.Base(path)), "sample") {
		return true
	}
	parent := strings.ToLower(filepath.Base(filepath.Dir(path)))
	return parent == "sample" || parent == "samples"
}

// importScope pins an import to one copy of the item: its id (0 =
// primary), its destination folder, its quality profile, and what produced
// the payload.
type importScope struct {
	Household         *domain.HouseholdOrigin
	DownloadID        int64
	AllowedEpisodeIDs []int64
	PublishedDigests  map[string]string
	Planned           bool
	Manual            bool
	Attempt           string
	DeferCleanup      bool
	CopyID            int64
	Dest              string
	ProfileID         int64
	// Release and Indexer name the thing being imported. They ride along here
	// rather than as two more parameters on three near-identical signatures,
	// and they exist so each placed file can remember its own origin —
	// without that, "this file is bad, blocklist it" has nothing to blocklist
	// once the download row leaves the queue.
	Release                string
	Indexer                string
	SourceGeneration       string
	Transfer               string
	SourceGUID             string
	SourceIndexerID        int64
	ReplacementOperationID string
}

// importLanguages reads the languages an import claims, from the release
// name and from the file's own name. Either may be the one carrying the
// tag: a grab's release name usually is, while a manual import's "release"
// is a folder name that says nothing and the file inside it says GERMAN.
// A side that is silent (the parser's English default) defers to a side
// that is not; two explicit sides are combined.
func importLanguages(releaseTitle, src string) []string {
	silent := func(l []string) bool { return len(l) == 1 && l[0] == language.English }
	fromFile := parser.Parse(filepath.Base(src)).Languages
	if releaseTitle == "" {
		return fromFile
	}
	fromRelease := parser.Parse(releaseTitle).Languages
	switch {
	case silent(fromRelease):
		return fromFile
	case silent(fromFile):
		return fromRelease
	}
	return language.Normalize(append(fromRelease, fromFile...))
}

func (s *Service) importMovieFile(ctx context.Context, item domain.MediaItem, scope importScope, profile quality.Profile, src string, q quality.Quality, srcHDR hdr.Evidence, releaseTitle string, manual bool) (placement, error) {
	scope.Manual = manual
	if err := s.checkPrecedence(ctx, item, scope.CopyID, src, 0, nil, nil); err != nil {
		return placement{}, err
	}
	state, err := s.db.DiskStateForItem(ctx, item.ID, scope.CopyID)
	if err != nil {
		return placement{}, err
	}
	upgrade := false
	if !manual && state.HasFiles && state.Best == nil {
		return placement{}, importLibraryRefusalf("existing file has unverified quality")
	}
	if state.Best != nil {
		// The import judges the language by the same claim the grab did —
		// the release name (ADR 0022). The probe that follows placement
		// records what the file really carries, and a file that turns out
		// not to have the language leaves the item wanted again.
		langs := importLanguages(releaseTitle, src)
		upgrade = profile.Upgrade(q, langs, srcHDR, *state.Best, state.SourceVerified, state.Audio, state.HDR)
		if (!profile.UpgradesAllowed || !upgrade) && !manual {
			return placement{}, importNoGainf("%s does not improve on the %s already here (profile %q)",
				q.Display(), state.Best.Display(), profile.Name)
		}
		// A manual import proceeds either way, but only REPLACES when the new
		// file actually outranks what is there. Deleting a better file because
		// somebody imported a worse one is not a thing to do silently — and a
		// file in a language the profile refuses is worse whatever its rank
		// (ADR 0022), so it sits beside the old one rather than replacing it.
		upgrade = upgrade || (quality.Better(q, *state.Best) && profile.LanguageAcceptable(langs))
	}

	dest := movieDestination(scope.Dest, item, src, q)
	if r, ok := ctx.Value(recoveryPlacementKey{}).(*recoveryPlacementContext); ok {
		dest = r.Destinations[src]
	}
	dest, err = manualPlacementDestination(ctx, src, dest, manual, upgrade)
	if err != nil {
		return placement{}, err
	}
	dest, err = replacementPlacementDestination(ctx, src, dest, scope)
	if err != nil {
		return placement{}, err
	}
	_, err = s.commitPlacement(ctx, item, scope, src, dest, q, nil, upgrade)
	if err != nil {
		return placement{}, err
	}
	placed, err := s.placementMetadata(ctx, dest, upgrade)
	if err != nil {
		return placement{}, err
	}
	if upgrade && scope.ReplacementOperationID == "" {
		s.removeExistingFiles(ctx, item, scope.CopyID, nil, dest)
	}
	return placed, nil
}

// importBookFile places one book file into <library>/<Author>/<Title>/ as
// "Title - Author.ext" (Calibre-friendly, ADR 0006), with the same
// upgrade-or-reject semantics as movies.
type bookImportPlan struct {
	Upgrade bool
}

func (s *Service) planBookImport(ctx context.Context, item domain.MediaItem, scope importScope, profile quality.Profile, qualities []quality.Quality, manual bool) (*bookImportPlan, error) {
	state, err := s.db.DiskStateForItem(ctx, item.ID, scope.CopyID)
	if err != nil {
		return nil, err
	}
	worst := qualities[0]
	for _, q := range qualities[1:] {
		if quality.Better(worst, q) {
			worst = q
		}
	}
	plan := &bookImportPlan{}
	if state.Best == nil {
		if !manual && state.HasFiles {
			return nil, fmt.Errorf("existing audiobook has unverified quality")
		}
		return plan, nil
	}
	plan.Upgrade = profile.Upgrade(worst, nil, hdr.Evidence{}, *state.Best, state.SourceVerified, state.Audio, hdr.TierUnknown)
	if (!profile.UpgradesAllowed || !plan.Upgrade) && !manual {
		return nil, fmt.Errorf("%s audiobook does not improve on the %s already here (profile %q)",
			worst.Display(), state.Best.Display(), profile.Name)
	}
	plan.Upgrade = plan.Upgrade || quality.Better(worst, *state.Best)
	return plan, nil
}

func (s *Service) importBookFile(ctx context.Context, item domain.MediaItem, scope importScope, profile quality.Profile, src string, q quality.Quality, manual bool, part, total int, plan *bookImportPlan) (placement, error) {
	scope.Manual = manual
	if err := s.checkPrecedence(ctx, item, scope.CopyID, src, 0, nil, nil); err != nil {
		return placement{}, err
	}
	if plan != nil {
		scope.DeferCleanup = true
		base := naming.BookFileName(item.Author, item.Title)
		if total > 1 {
			base += fmt.Sprintf(" - %03d", part+1)
		}
		dest := filepath.Join(scope.Dest, base+strings.ToLower(filepath.Ext(src)))
		dest, err := manualPlacementDestination(ctx, src, dest, manual, plan.Upgrade)
		if err != nil {
			return placement{}, err
		}
		dest, err = replacementPlacementDestination(ctx, src, dest, scope)
		if err != nil {
			return placement{}, err
		}
		_, err = s.commitPlacement(ctx, item, scope, src, dest, q, nil, plan.Upgrade)
		if err != nil {
			return placement{}, err
		}
		return s.placementMetadata(ctx, dest, plan.Upgrade)
	}
	state, err := s.db.DiskStateForItem(ctx, item.ID, scope.CopyID)
	if err != nil {
		return placement{}, err
	}
	upgrade := false
	if !manual && state.HasFiles && state.Best == nil {
		return placement{}, importLibraryRefusalf("existing file has unverified quality")
	}
	if state.Best != nil {
		// Books carry no language requirement (the API refuses one on a book
		// profile), so the release side is "no claim" and passes.
		upgrade = profile.Upgrade(q, nil, hdr.Evidence{}, *state.Best, state.SourceVerified, state.Audio, hdr.TierUnknown)
		if (!profile.UpgradesAllowed || !upgrade) && !manual {
			return placement{}, importPolicyRefusalf("%s does not improve on the %s already here (profile %q)",
				q.Display(), state.Best.Display(), profile.Name)
		}
		// A manual import proceeds either way, but only REPLACES when the new
		// file actually outranks what is there. Deleting a better file because
		// somebody imported a worse one is not a thing to do silently.
		upgrade = upgrade || quality.Better(q, *state.Best)
	}

	dest := filepath.Join(scope.Dest,
		naming.BookFileName(item.Author, item.Title)+strings.ToLower(filepath.Ext(src)))
	dest, err = manualPlacementDestination(ctx, src, dest, manual, upgrade)
	if err != nil {
		return placement{}, err
	}
	dest, err = replacementPlacementDestination(ctx, src, dest, scope)
	if err != nil {
		return placement{}, err
	}
	_, err = s.commitPlacement(ctx, item, scope, src, dest, q, nil, upgrade)
	if err != nil {
		return placement{}, err
	}
	// Books are not probed: the extension IS the format (ADR 0006), so the
	// provenance is the filename and there is nothing to measure.
	return s.placementMetadata(ctx, dest, upgrade)
}

func (s *Service) importEpisodeFile(ctx context.Context, item domain.MediaItem, scope importScope, profile quality.Profile, epStates map[int64]episodeState, src string, p parser.Parsed, q quality.Quality, srcHDR hdr.Evidence, releaseTitle string, manual bool) (placement, error) {
	scope.Manual = manual
	season, eps := nameEpisodes(p, filepath.Base(src))
	if len(eps) == 0 || season < 0 {
		return placement{}, importPolicyRefusalf("cannot determine episodes from %q", filepath.Base(src))
	}

	// Precedence first (pipeline v2, contract section 3.4): a file that is
	// not the current attempt's for its episodes is superseded or unresolved
	// whatever its quality would say.
	if _, ok := ctx.Value(precedenceKey{}).(*precedence); ok {
		var known []int64
		for _, epNum := range eps {
			if id, err := s.db.GetEpisodeID(ctx, item.ID, season, epNum); err == nil {
				known = append(known, id)
			}
		}
		if err := s.checkPrecedence(ctx, item, scope.CopyID, src, season, eps, known); err != nil {
			return placement{}, err
		}
	}

	// Resolve episode ids + titles; per-file upgrade check against the
	// WORST current quality among covered episodes.
	var epIDs []int64
	var epTitles []string
	var worst *quality.Quality
	worstVerified := true
	worstAudio := quality.Audio{}
	worstHDR := hdr.TierUnknown
	missing := false
	for _, epNum := range eps {
		epID, err := s.db.GetEpisodeID(ctx, item.ID, season, epNum)
		if err != nil {
			if !errors.Is(err, sqlite.ErrNotFound) && !errors.Is(err, sql.ErrNoRows) {
				return placement{}, err
			}
			return placement{}, importPolicyRefusalf("indivisible file includes unknown episode S%02dE%02d", season, epNum)
		}
		if scope.Planned && !slices.Contains(scope.AllowedEpisodeIDs, epID) {
			selectedSibling := false
			allEpisodesKnown := true
			for _, candidateEpisode := range eps {
				candidateID, candidateErr := s.db.GetEpisodeID(ctx, item.ID, season, candidateEpisode)
				if candidateErr != nil {
					if !errors.Is(candidateErr, sqlite.ErrNotFound) && !errors.Is(candidateErr, sql.ErrNoRows) {
						return placement{}, candidateErr
					}
					allEpisodesKnown = false
					break
				}
				if slices.Contains(scope.AllowedEpisodeIDs, candidateID) {
					selectedSibling = true
				}
			}
			if scope.ReplacementOperationID != "" && allEpisodesKnown && !selectedSibling {
				return placement{}, importPolicyRefusalf("%w: episode %d", errReplacementFileOutsideScope, epNum)
			}
			return placement{}, importPolicyRefusalf("episode %d outside planned import allowlist", epNum)
		}
		epIDs = append(epIDs, epID)
		for _, se := range item.Seasons {
			if se.Number != season {
				continue
			}
			for _, e := range se.Episodes {
				if e.ID == epID {
					epTitles = append(epTitles, e.Title)
				}
			}
		}
		st := epStates[epID]
		if !manual {
			if st.HasFile && st.Have == nil {
				return placement{}, importLibraryRefusalf("episode %d has unverified existing file", epNum)
			}
			if st.Have != nil && (!profile.UpgradesAllowed || !profile.Upgrade(q, importLanguages(releaseTitle, src), srcHDR, *st.Have, st.Verified, st.Audio, st.HDR)) {
				return placement{}, importNoGainf("episode %d is protected by current policy", epNum)
			}
		}
		if st.Have == nil {
			// Nothing known here. If a file exists it is unverified rather
			// than missing, and either way this import is not an upgrade
			// over something we cannot compare against.
			missing = true
		} else if worst == nil || quality.Better(*worst, *st.Have) {
			worst = st.Have
			worstVerified = st.Verified
			worstAudio = st.Audio
			worstHDR = st.HDR
		}
	}
	if len(epIDs) == 0 {
		return placement{}, importPolicyRefusalf("no known episodes for S%02d %v", season, eps)
	}

	upgrade := !manual && worst != nil
	if !missing && worst != nil {
		langs := importLanguages(releaseTitle, src)
		upgrade = profile.Upgrade(q, langs, srcHDR, *worst, worstVerified, worstAudio, worstHDR)
		if (!profile.UpgradesAllowed || !upgrade) && !manual {
			return placement{}, importNoGainf("%s does not improve on the %s already here (profile %q)",
				q.Display(), worst.Display(), profile.Name)
		}
		upgrade = upgrade || (quality.Better(q, *worst) && profile.LanguageAcceptable(langs))
	}

	title := ""
	if len(epTitles) > 0 {
		title = epTitles[0]
	}
	dest := episodeDestination(scope.Dest, item, src, q, season, eps, title)
	if r, ok := ctx.Value(recoveryPlacementKey{}).(*recoveryPlacementContext); ok {
		dest = r.Destinations[src]
	}
	dest, err := manualPlacementDestination(ctx, src, dest, manual, upgrade)
	if err != nil {
		return placement{}, err
	}
	dest, err = replacementPlacementDestination(ctx, src, dest, scope)
	if err != nil {
		return placement{}, err
	}
	_, err = s.commitPlacement(ctx, item, scope, src, dest, q, epIDs, upgrade)
	if err != nil {
		return placement{}, err
	}
	placed, err := s.placementMetadata(ctx, dest, upgrade)
	if err != nil {
		return placement{}, err
	}
	if upgrade && scope.ReplacementOperationID == "" {
		s.removeExistingFiles(ctx, item, scope.CopyID, epIDs, dest)
	}
	return placed, nil
}

func (s *Service) placementMetadata(ctx context.Context, path string, upgrade bool) (placement, error) {
	custody, err := s.db.GetMediaFileCustodyByPath(ctx, path)
	if err != nil {
		return placement{}, err
	}
	return placement{Path: path, Upgrade: upgrade, PlacementID: custody.PlacementID, FileGeneration: custody.FileGeneration}, nil
}

func movieDestination(root string, item domain.MediaItem, src string, q quality.Quality) string {
	name := naming.Render(naming.MovieFileTemplate, map[string]string{"Movie Title": item.Title, "Release Year": strconv.Itoa(item.Year), "Quality Full": q.Display()})
	return filepath.Join(root, naming.SafeFileName(name)+filepath.Ext(src))
}
func episodeDestination(root string, item domain.MediaItem, src string, q quality.Quality, season int, eps []int, title string) string {
	token := fmt.Sprintf("S%02dE%02d", season, eps[0])
	if len(eps) > 1 {
		token += fmt.Sprintf("-E%02d", eps[len(eps)-1])
	}
	base := fmt.Sprintf("%s - %s - %s [%s]", item.Title, token, title, q.Display())
	return filepath.Join(root, naming.Render(naming.SeasonFolderTemplate, map[string]string{"season": strconv.Itoa(season)}), naming.SafeFileName(base)+filepath.Ext(src))
}

// removeExistingFiles deletes replaced files (rows + disk) for the target
// scope: all of ONE COPY's item files for movies, or that copy's files
// linked to the given episodes. Other copies' files are never touched —
// upgrading the 4K primary must not delete the 720p copy.
func (s *Service) removeExistingFiles(ctx context.Context, item domain.MediaItem, copyID int64, episodeIDs []int64, keep ...string) {
	files, err := s.db.ListFilesForItem(ctx, item.ID)
	if err != nil {
		return
	}
	covered := map[int64]bool{}
	kept := map[string]bool{}
	for _, path := range keep {
		kept[path] = true
	}
	for _, id := range episodeIDs {
		covered[id] = true
	}
	for _, f := range files {
		if kept[f.Path] || f.CopyID != copyID {
			continue
		}
		if episodeIDs != nil {
			hit := false
			for _, id := range f.EpisodeIDs {
				if covered[id] {
					hit = true
				}
			}
			if !hit {
				continue
			}
		}
		if err := rejectSymlinks(f.Path, true); err != nil {
			continue
		}
		if rmErr := os.Remove(f.Path); rmErr != nil && !os.IsNotExist(rmErr) {
			s.log.Warn("import: could not remove replaced file; keeping its record", "path", f.Path, "err", rmErr)
			continue
		}
		if err := syncPath(filepath.Dir(f.Path)); err != nil {
			continue
		}
		// The subtitles Curator placed for the replaced file go with it.
		s.removePlacedSubtitles(ctx, f.Path, 0)
		var deleteErr error
		if recovery, ok := ctx.Value(recoveryPlacementKey{}).(*recoveryPlacementContext); ok {
			deleteErr = s.db.DeleteRecoverySuperseded(ctx, f.ID, recovery.ImportID)
		} else {
			deleteErr = s.db.DeleteFile(ctx, f.ID)
		}
		if deleteErr != nil {
			s.log.Warn("import: removed file metadata pending", "path", f.Path, "err", deleteErr)
		}
	}
}

// place hardlinks src to dest, falling back to copy across filesystems, and
// sets the result's permissions explicitly.
//
// The explicit chmod is not decoration. The copy path uses os.CreateTemp,
// which creates files mode 0600 — so every cross-filesystem import produced a
// file that no media server could open and no other user could even probe,
// while reporting complete success. The hardlink path is the same hazard
// wearing different clothes: the file keeps whatever mode the download client
// gave it. Neither is a mode monarr chose, so monarr now chooses.
//
// A hardlink shares one inode with the source, so the chmod is visible to the
// download client's copy too. That is the intended trade and the same one
// upstream makes: a seeding file that is readable is strictly better than a
// library file that is not.
// placeFile is `place`, behind a seam. The one thing a test cannot
// otherwise produce on demand is a destination that refuses the bytes —
// running as root makes a permission-denied fixture pass, and nobody can
// fill a volume in a unit test — and "what happens when the copy fails
// halfway" is the whole defect this package now guards against.
var placeFile = placeContext

func place(src, dest string, onBytes func(done, total int64)) error {
	return placeContext(context.Background(), src, dest, onBytes)
}

func placeContext(ctx context.Context, src, dest string, onBytes func(done, total int64)) error {
	if stage, ok := ctx.Value(namedPlacementStageKey{}).(namedPlacementStage); ok {
		if stage.source != src || stage.target != dest {
			return fmt.Errorf("journaled stage binding changed")
		}
		return stage.write(ctx, onBytes)
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	dir := filepath.Dir(dest)
	// Record which folders do not exist yet, so the chmod below touches only
	// the ones monarr is about to create. Walking up and fixing whatever it
	// finds would eventually chmod the root folder — or the filesystem root —
	// which is not monarr's to change.
	created := missingDirs(dir)
	if err := os.MkdirAll(dir, dirMode()); err != nil {
		return err
	}
	// MkdirAll is subject to the process umask; chmod is not. Under umask 077
	// the folder would be 0700 and the file inside unreachable however
	// correct its own mode.
	for _, d := range created {
		_ = applyMode(d, dirMode())
	}
	// A file already at the destination is only "already imported" if it is
	// the SAME file. Anything else sharing that name is a stranger.
	//
	// This used to be a bare existence check, and it quietly defeated every
	// same-quality replacement in the product. The destination name is
	// rendered from the quality, so re-grabbing a bad "Bluray 2160p" as a good
	// "Bluray 2160p" produces the identical path: place() saw the file, said
	// "already imported", copied nothing — and then removeExistingFiles
	// skipped the old file too, because it is the one being kept. The row was
	// updated from sizeOf(dest), which re-read the OLD bytes, so the library
	// reported the new release at the old file's size and the user re-grabbed
	// the same movie over and over watching nothing change.
	if existing, err := os.Stat(dest); err == nil {
		if srcInfo, serr := os.Stat(src); serr == nil && os.SameFile(existing, srcInfo) {
			recordStageLinked(ctx)
			return applyMode(dest, fileMode()) // genuinely the same file
		}
		// Fall through and replace it. The write below goes to a temp file and
		// renames over the destination, so the old bytes survive right up
		// until the new ones are complete.
	}

	// Both paths land the file at a temp name first and rename over the
	// destination. Rename is atomic and, unlike Link, does not refuse when
	// something is already there — which is what makes replacement safe.
	tmp, err := placeTemp(ctx, dir, src, onBytes)
	if err != nil {
		return err
	}
	// Chmod the temp file BEFORE the rename, so the file is never visible at
	// its final path with the wrong mode.
	if err := applyMode(tmp, fileMode()); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// placeTemp materialises src next to dest under a temporary name, hardlinking
// when the filesystem allows it and copying when it does not, and returns that
// name. The caller renames it into place.
func placeTemp(ctx context.Context, dir, src string, onBytes func(done, total int64)) (string, error) {
	// A hardlink is free and is what makes seeding-while-imported possible;
	// it only works within one filesystem, so a failure here is expected
	// rather than exceptional and falls through to the copy.
	//
	// CreateTemp reserves a name nothing else will pick, which matters because
	// two imports into one folder used to be able to choose the same one. The
	// file is removed immediately: Link needs the name free, and the window
	// between is smaller than the one a fixed name leaves open forever.
	if reserved, err := os.CreateTemp(dir, ".monarr-link-*"); err == nil {
		_, recoveryCopy := ctx.Value(recoveryPlacementKey{}).(*recoveryPlacementContext)
		link := reserved.Name()
		_ = reserved.Close()
		_ = os.Remove(link)
		if !recoveryCopy {
			if err := os.Link(src, link); err == nil {
				recordStageLinked(ctx)
				return link, nil
			}
		}
		_ = os.Remove(link)
	}

	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()
	out, err := os.CreateTemp(dir, ".monarr-import-*")
	if err != nil {
		return "", err
	}
	tmp := out.Name()
	// The copy reports itself. This is the only place in Monarr where it
	// moves a large amount of data, and until it was instrumented a 20 GB
	// cross-filesystem copy was invisible: no bytes, no rate, no started-at,
	// nothing on any page. The one observable symptom was an unrelated
	// scheduled task showing a seventeen-minute duration.
	total := int64(0)
	if fi, serr := in.Stat(); serr == nil {
		total = fi.Size()
	}
	reader := &contextReader{ctx: ctx, r: &countingReader{r: in, total: total, on: onBytes}}
	// The copy is hashed as it is written: that digest is the proof of the
	// bytes (no read-back pass).
	digest := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, digest), reader); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return "", err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return "", err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	recordStageDigest(ctx, hex.EncodeToString(digest.Sum(nil)))
	return tmp, nil
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r *contextReader) Read(p []byte) (int, error) {
	select {
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	default:
		return r.r.Read(p)
	}
}

// missingDirs returns the folders between dir and its nearest existing
// ancestor, outermost first — exactly the set MkdirAll is about to create,
// and therefore exactly the set monarr may set permissions on.
func missingDirs(dir string) []string {
	var missing []string
	for i := 0; i < 16; i++ {
		if _, err := os.Stat(dir); err == nil {
			break
		}
		missing = append(missing, dir)
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	// Reverse: create-order, so a parent is chmodded before its child.
	for i, j := 0, len(missing)-1; i < j; i, j = i+1, j-1 {
		missing[i], missing[j] = missing[j], missing[i]
	}
	return missing
}

func sizeOf(path string) int64 {
	if info, err := os.Stat(path); err == nil {
		return info.Size()
	}
	return 0
}

// countingReader reports how far a copy has got, without changing what it
// copies. Wrapping the READER rather than the writer means the count is bytes
// genuinely read from the source, so a short write shows as a stall rather
// than as a copy that raced ahead of itself.
type countingReader struct {
	r     io.Reader
	done  int64
	total int64
	on    func(done, total int64)
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.done += int64(n)
		if c.on != nil {
			// The callback throttles itself (transfers.Handle.Bytes); this
			// loop runs tens of thousands of times for a large file and must
			// not decide anything about how often anyone wants to hear.
			c.on(c.done, c.total)
		}
	}
	return n, err
}

// verifyBookParts checks every part of a multipart audiobook that an
// accepted manifest constrains against its digest and size before any part
// is placed. A mismatch records every part as skipped (the attempt's plan
// settles) and returns errPayloadMismatch, so nothing is placed and the
// publication ends with its want grabbed again.
func (s *Service) verifyBookParts(ctx context.Context, parts []string, qualities []quality.Quality) (ImportResult, error) {
	expected, _ := ctx.Value(expectedSourceDigestsKey{}).(map[string]string)
	sizes, _ := ctx.Value(expectedSourceSizesKey{}).(map[string]int64)
	if len(expected) == 0 {
		return ImportResult{}, nil
	}
	var bad error
	for _, src := range parts {
		want := expected[filepath.Clean(src)]
		if want == "" {
			continue
		}
		if err := rejectSymlinks(src, false); err != nil {
			return ImportResult{}, err
		}
		if n, known := sizes[filepath.Clean(src)]; known {
			if info, err := os.Lstat(src); err != nil {
				return ImportResult{}, err
			} else if info.Size() != n {
				bad = fmt.Errorf("%w: %s is %d bytes, the manifest says %d", errPayloadMismatch, src, info.Size(), n)
				break
			}
		}
		sum, _, err := fileDigest(ctx, src)
		if err != nil {
			return ImportResult{}, err
		}
		if sum != want {
			bad = fmt.Errorf("%w: source file no longer matches its accepted delivery manifest: %s", errPayloadMismatch, src)
			break
		}
	}
	if bad == nil {
		return ImportResult{}, nil
	}
	result := ImportResult{Files: make([]FileOutcome, 0, len(parts))}
	for i, src := range parts {
		o := FileOutcome{Name: filepath.Base(src), SourcePath: src, Reason: "the audiobook is placed whole or not at all: " + bad.Error()}
		if i < len(qualities) {
			o.Quality = qualities[i].Display()
		}
		if e := s.recordSkippedImportFile(ctx, src); e != nil {
			return result, e
		}
		result.Files = append(result.Files, o)
	}
	s.log.Warn("import: an audiobook part does not match its manifest; nothing of it is placed", "reason", bad)
	return result, bad
}
