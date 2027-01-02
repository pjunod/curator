package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/pjunod/monarr/internal/domain/hdr"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
	"github.com/pjunod/monarr/internal/domain/quality"
	sqlitegen "github.com/pjunod/monarr/internal/infra/sqlite/gen"
)

// FileQuality is everything the system knows about one library file's quality:
// the canonical (source, resolution) pair, the measured record behind it, and
// the provenance/confidence that say how much to trust the source axis.
//
// Known is deliberately separate from Quality being the zero value. "We looked
// and found nothing" and "we never looked" are different states, and conflating
// them is the bug ADR 0013 exists to fix.
type FileQuality struct {
	FileID      int64
	MediaItemID int64
	CopyID      int64 // 0 = the primary copy
	Path        string
	Size        int64
	Quality     quality.Quality
	Known       bool
	Info        mediainfo.Info
	Probed      bool
	Provenance  mediainfo.Provenance
	Confidence  mediainfo.Confidence
	ProbedAt    time.Time
}

// SourceVerified reports whether this file's SOURCE can be trusted enough to
// justify replacing it (ADR 0013 §5 don't-churn). Resolution is not in
// question — once a probe succeeds it is measured fact.
func (f FileQuality) SourceVerified() bool {
	return f.Provenance.Verified(f.Confidence)
}

// NeedsProbe reports whether this file should be (re)measured.
//
// Never probed, or probed at a different size — size is the cheap cache key,
// since a file whose bytes changed is a different file wearing the same path.
//
// Plus one case that is easy to get wrong: a probe that FAILED to read the
// file retries. A failure usually means something outside the file — a
// permission monarr did not have, a mount that was not up — and those get
// fixed. Recording "we tried once" and never trying again strands the file in
// "unreadable" forever, with no way back short of touching it on disk.
//
// A container monarr deliberately does not deep-parse (AVI, TS, WMV) is NOT a
// failure of that kind: nothing about the next scan will make it parseable, so
// it stays cached and does not burn a read on every sweep.
func (f FileQuality) NeedsProbe(sizeOnDisk int64) bool {
	if !f.Probed {
		return true
	}
	if f.Size != sizeOnDisk {
		return true
	}
	if f.Provenance == mediainfo.ProvenanceFailed && !mediainfo.IsUnsupported(f.Info.Container) {
		return true
	}
	// A measurement from an older prober may be missing facts the current
	// one reads (mediainfo.ProberRevision). Provenance has no say in it: it
	// names where the SOURCE came from, and a file whose source is its name's,
	// its release's or a person's word was measured all the same. The probe
	// keeps a stated source. A record that measured no picture stays at no
	// revision however often it is read, so it is not read again for that.
	return f.Info.Measured() && f.Info.Outdated()
}

// CopyDiskState is what one copy of an item actually has on disk.
//
// It replaces BestQualityForItem's single ambiguous ok, which meant BOTH "no
// files" and "files whose quality we could not determine" — and every caller
// read it as the first. That conflation is the whole of Failure B: a 17 GB file
// reported as missing, hunted, replaced, and left behind as a duplicate.
type CopyDiskState struct {
	// HasFiles: files exist for this copy, whatever we know about them.
	HasFiles bool
	// Best is the highest-ranked KNOWN quality among them; nil when files
	// exist but none has a determined quality.
	Best *quality.Quality
	// SourceVerified reports whether Best's source axis is trustworthy. False
	// when the source was inferred at medium/low confidence — at which point
	// a target that is otherwise met counts as met anyway rather than
	// triggering a replacement on a guess.
	SourceVerified bool
	// Audio is what the file behind Best declares on its audio tracks
	// (ADR 0022). The zero value when Best is nil or the file was never
	// probed, which never makes an item wanted.
	Audio quality.Audio
	// HDR is the measured HDR tier of the file behind Best (ADR 0031);
	// unknown when Best is nil or the file was never probed.
	HDR hdr.Tier
}

// HDROf reads the ADR 0031 HDR tier out of a file record. A file that was
// never probed, or whose probe failed, is unknown — never SDR.
func (f FileQuality) HDROf() hdr.Tier {
	if !f.Probed || f.Provenance == mediainfo.ProvenanceFailed {
		return hdr.TierUnknown
	}
	return f.Info.HDRTier()
}

// AudioOf reads the ADR 0022 language facts out of a file record.
func (f FileQuality) AudioOf() quality.Audio {
	if !f.Probed {
		return quality.Audio{}
	}
	langs, known := f.Info.AudioLanguages()
	return quality.Audio{Languages: langs, Known: known}
}

// FileQualityRecords returns the quality record for every file of an item.
func (d *DB) FileQualityRecords(ctx context.Context, itemID int64) ([]FileQuality, error) {
	rows, err := d.Read.ListFileQualityRecordsForItem(ctx, sql.NullInt64{Int64: itemID, Valid: true})
	if err != nil {
		return nil, err
	}
	out := make([]FileQuality, 0, len(rows))
	for _, r := range rows {
		fq := FileQuality{
			FileID: r.ID, MediaItemID: itemID, Path: r.Path, Size: r.Size,
			Provenance: mediainfo.Provenance(r.QualityProvenance),
			Confidence: mediainfo.Confidence(r.QualityConfidence),
		}
		if r.CopyID.Valid {
			fq.CopyID = r.CopyID.Int64
		}
		fq.applyQuality(r.Quality, r.MediaInfo, r.ProbedAt)
		out = append(out, fq)
	}
	return out, nil
}

// GetFileQuality returns one file's quality record, or ErrNotFound.
func (d *DB) GetFileQuality(ctx context.Context, fileID int64) (FileQuality, error) {
	r, err := d.Read.GetMediaFile(ctx, fileID)
	if err != nil {
		return FileQuality{}, wrapNotFound(err)
	}
	fq := FileQuality{
		FileID: r.ID, Path: r.Path, Size: r.Size,
		Provenance: mediainfo.Provenance(r.QualityProvenance),
		Confidence: mediainfo.Confidence(r.QualityConfidence),
	}
	if r.MediaItemID.Valid {
		fq.MediaItemID = r.MediaItemID.Int64
	}
	if r.CopyID.Valid {
		fq.CopyID = r.CopyID.Int64
	}
	fq.applyQuality(r.Quality, r.MediaInfo, r.ProbedAt)
	return fq, nil
}

func (f *FileQuality) applyQuality(qualityStr, infoJSON string, probedAt int64) {
	if qualityStr != "" {
		f.Quality, f.Known = quality.FromString(qualityStr), true
	}
	if infoJSON != "" {
		if err := json.Unmarshal([]byte(infoJSON), &f.Info); err == nil {
			f.Probed = true
		}
	}
	if probedAt > 0 {
		f.ProbedAt = time.UnixMilli(probedAt)
		f.Probed = true
	}
}

// DiskStateForItem reports what ONE copy of an item has on disk (copyID 0 =
// primary). Copies never see each other's files — the 4K primary must not
// convince the 720p copy it is satisfied, or the reverse.
func (d *DB) DiskStateForItem(ctx context.Context, itemID, copyID int64) (CopyDiskState, error) {
	records, err := d.FileQualityRecords(ctx, itemID)
	if err != nil {
		return CopyDiskState{}, err
	}
	var state CopyDiskState
	var bestRecord *FileQuality
	for i := range records {
		r := records[i]
		if r.CopyID != copyID {
			continue
		}
		// A file we measured and disbelieved does not count as being here.
		//
		// This is the one place the distinction between "unreadable" and
		// "impossible" has to be spent, and it has to be spent in opposite
		// directions. HasFiles is what stops monarr replacing a 17 GB file it
		// merely could not parse (ADR 0013 §5) — protection against acting on
		// ignorance. There is no ignorance here: the bytes were read and they
		// refute themselves, so leaving HasFiles set would use a rule designed
		// to protect good files to protect a fake one, and the item would sit
		// satisfied forever holding 500 MB of nothing.
		//
		// The row stays in the library and stays visible; it just stops
		// voting on whether the item is done.
		if r.Provenance == mediainfo.ProvenanceImplausible {
			continue
		}
		state.HasFiles = true
		if !r.Known {
			continue
		}
		if bestRecord == nil || quality.Better(r.Quality, bestRecord.Quality) {
			rr := r
			bestRecord = &rr
		}
	}
	if bestRecord != nil {
		q := bestRecord.Quality
		state.Best = &q
		state.SourceVerified = bestRecord.SourceVerified()
		state.Audio = bestRecord.AudioOf()
		state.HDR = bestRecord.HDROf()
	}
	return state, nil
}

// ItemRuntime returns the runtime the metadata provider gave for an item, in
// minutes, or 0 when it is unknown or the item is gone.
//
// It exists so the probe path can ask "how long should this be?" without
// loading an item's whole season and episode tree — a probe backfill runs once
// per file over an entire library, and GetMediaItemFull on a 200-episode
// series to read one integer is not a thing to do 200 times.
//
// A missing item is not an error here. The probe that wanted the runtime is
// still worth recording without it; the duration rule simply does not run.
func (d *DB) ItemRuntime(ctx context.Context, itemID int64) int {
	if itemID == 0 {
		return 0
	}
	r, err := d.Read.GetMediaItem(ctx, itemID)
	if err != nil {
		return 0
	}
	return int(r.Runtime)
}

// EpisodesRuntime is ItemRuntime for a file or release of the given episodes:
// the shortest of them whose own length is known, else the item's.
func (d *DB) EpisodesRuntime(ctx context.Context, itemID int64, episodeIDs []int64) int {
	shortest := 0
	for _, id := range episodeIDs {
		var n int
		if d.R.QueryRowContext(ctx, `SELECT runtime FROM episodes WHERE id=? AND media_item_id=?`, id, itemID).Scan(&n) == nil &&
			n > 0 && (shortest == 0 || n < shortest) {
			shortest = n
		}
	}
	if shortest > 0 {
		return shortest
	}
	return d.ItemRuntime(ctx, itemID)
}

// FileRuntime is how long a library file should run, by the episodes it holds.
func (d *DB) FileRuntime(ctx context.Context, itemID, fileID int64) int {
	var n int
	if d.R.QueryRowContext(ctx, `SELECT COALESCE(MIN(e.runtime),0) FROM media_file_episodes l JOIN episodes e ON e.id=l.episode_id
		WHERE l.media_file_id=? AND e.runtime>0`, fileID).Scan(&n) == nil && n > 0 {
		return n
	}
	return d.ItemRuntime(ctx, itemID)
}

// EpisodeDiskState is the same idea per episode: which episodes of one copy
// have files, and the best known quality among them.
type EpisodeDiskState struct {
	HasFile        bool
	Best           *quality.Quality
	SourceVerified bool
}

// SetFileMediaInfo records a probe result: the measured record, where the
// quality now comes from, and when the measurement happened.
//
// A failed probe is still a result — provenance `failed`, probed_at set — so
// the next scan does not re-probe an unreadable file forever.
func (d *DB) SetFileMediaInfo(ctx context.Context, fileID int64, info mediainfo.Info,
	prov mediainfo.Provenance, conf mediainfo.Confidence, at time.Time) error {
	raw := ""
	if info.Container != "" {
		if b, err := json.Marshal(info); err == nil {
			raw = string(b)
		}
	}
	if !prov.Valid() {
		prov = mediainfo.ProvenanceUnknown
	}
	if !conf.Valid() {
		conf = mediainfo.ConfidenceNone
	}
	if err := d.Write.SetFileMediaInfo(ctx, sqlitegen.SetFileMediaInfoParams{
		MediaInfo: raw, AudioLanguages: audioLanguagesColumn(info), HdrTier: hdrTierColumn(info, prov), QualityProvenance: string(prov),
		QualityConfidence: string(conf), ProbedAt: at.UnixMilli(), ID: fileID,
	}); err != nil {
		return err
	}
	if el := discEnhancementLayer(info, prov); el != "" {
		f, err := d.Read.GetMediaFile(ctx, fileID)
		if err != nil || !f.MediaItemID.Valid {
			return err
		}
		return d.RecordDiscEnhancementLayer(ctx, f.MediaItemID.Int64, el)
	}
	return nil
}

// discEnhancementLayer is what a measurement says about the title's disc
// master (migration 0093, ADR 0031 §6): "fel" or "mel" for a profile 7
// stream whose first RPU was read, empty otherwise. Only profile 7 is a disc
// master: an encode re-made the picture and carries no enhancement layer.
func discEnhancementLayer(info mediainfo.Info, prov mediainfo.Provenance) string {
	if prov == mediainfo.ProvenanceFailed || prov == mediainfo.ProvenanceImplausible {
		return ""
	}
	switch info.HDRTier() {
	case hdr.TierDVP7FEL:
		return hdr.ELFEL
	case hdr.TierDVP7MEL:
		return hdr.ELMEL
	}
	return ""
}

// RecordDiscEnhancementLayer records a measured profile 7 enhancement layer
// for a title, from an imported file or a pre-flight probe of a release. An
// FEL, once recorded, stays: a MEL remux of an FEL disc is a different
// master, not news about the disc.
func (d *DB) RecordDiscEnhancementLayer(ctx context.Context, itemID int64, el string) error {
	if itemID == 0 || (el != hdr.ELFEL && el != hdr.ELMEL) {
		return nil
	}
	return d.Write.RecordDiscEnhancementLayer(ctx, sqlitegen.RecordDiscEnhancementLayerParams{DiscEl: el, ID: itemID})
}

// hdrTierColumn is media_files.hdr_tier (migration 0093): the measured HDR
// tier, empty for a failed probe — the same rule as FileQuality.HDROf.
func hdrTierColumn(info mediainfo.Info, prov mediainfo.Provenance) string {
	if prov == mediainfo.ProvenanceFailed {
		return ""
	}
	return string(info.HDRTier())
}

// audioLanguagesColumn renders media_files.audio_languages (ADR 0022,
// migration 0034): one entry per audio track, '+'-joined, the tag as the
// container declared it (lowercased) or "und" for an untagged track; empty
// for no audio. Readers canonicalize (audioFromColumn), which is what lets
// the migration's pure-SQL backfill and this writer produce the same
// column. Every writer of media_info goes through this so the column and
// the JSON never disagree.
func audioLanguagesColumn(info mediainfo.Info) string {
	if len(info.Audio) == 0 {
		return ""
	}
	parts := make([]string, 0, len(info.Audio))
	for _, a := range info.Audio {
		tag := strings.ToLower(strings.TrimSpace(a.Language))
		if tag == "" {
			tag = "und"
		}
		parts = append(parts, strings.NewReplacer("+", "", "~", "", ",", "").Replace(tag))
	}
	return strings.Join(parts, "+")
}

// audioFromColumn reads audio_languages back into the ADR 0022 facts.
func audioFromColumn(col string) quality.Audio {
	if col == "" {
		return quality.Audio{}
	}
	tracks := strings.Split(col, "+")
	info := mediainfo.Info{Audio: make([]mediainfo.AudioInfo, 0, len(tracks))}
	for _, t := range tracks {
		info.Audio = append(info.Audio, mediainfo.AudioInfo{Language: t})
	}
	var a quality.Audio
	a.Languages, a.Known = info.AudioLanguages()
	return a
}

// SetFileQualityFrom stores a file's quality together with where it came from.
// Prefer this over SetFileQuality: a quality with no provenance is exactly the
// ambiguity ADR 0013 set out to remove.
func (d *DB) SetFileQualityFrom(ctx context.Context, fileID int64, q quality.Quality,
	prov mediainfo.Provenance, conf mediainfo.Confidence) error {
	if !prov.Valid() {
		prov = mediainfo.ProvenanceUnknown
	}
	if !conf.Valid() {
		conf = mediainfo.ConfidenceNone
	}
	return d.Write.SetFileQualityWithProvenance(ctx, sqlitegen.SetFileQualityWithProvenanceParams{
		Quality: q.String(), QualityProvenance: string(prov),
		QualityConfidence: string(conf), ID: fileID,
	})
}
