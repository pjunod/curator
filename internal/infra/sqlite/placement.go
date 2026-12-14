package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
	"github.com/pjunod/monarr/internal/domain/quality"
	sqlitegen "github.com/pjunod/monarr/internal/infra/sqlite/gen"
)

// Placement is an intent persisted before a library rename. Its metadata is
// sufficient to reconcile a published file after a crash without recopying it.
type Placement struct {
	ImportEpoch             *int64               `json:"import_attempt_epoch,omitempty"`
	DownloadID              int64                `json:"download_id,omitempty"`
	SourceGeneration        string               `json:"source_generation,omitempty"`
	SourceTransfer          string               `json:"source_transfer,omitempty"`
	SourcePayloadGeneration string               `json:"source_payload_generation,omitempty"`
	SourceFileGeneration    string               `json:"source_file_generation,omitempty"`
	SourceGUID              string               `json:"source_guid,omitempty"`
	SourceIndexerID         int64                `json:"source_indexer_id,omitempty"`
	ReplacementOperationID  string               `json:"replacement_operation_id,omitempty"`
	CleanupSuperseded       bool                 `json:"cleanup_superseded,omitempty"`
	SupersededDigests       map[string]string    `json:"superseded_digests,omitempty"`
	Superseded              []domain.MediaFile   `json:"superseded,omitempty"`
	ID                      string               `json:"id"`
	Source                  string               `json:"source"`
	Target                  string               `json:"target"`
	Temporary               string               `json:"temporary"`
	Backup                  string               `json:"backup"`
	SHA256                  string               `json:"sha256"`
	PreviousSHA256          string               `json:"previous_sha256"`
	TargetObserved          bool                 `json:"target_observed,omitempty"`
	TargetFileGeneration    string               `json:"target_file_generation,omitempty"`
	TargetAfterBackupGen    string               `json:"target_after_backup_generation,omitempty"`
	TemporaryFileGeneration string               `json:"temporary_file_generation,omitempty"`
	TemporaryObjectIdentity string               `json:"temporary_object_identity,omitempty"`
	PublishedFileGeneration string               `json:"published_file_generation,omitempty"`
	StorageRoot             string               `json:"storage_root,omitempty"`
	StorageIdentity         string               `json:"storage_identity,omitempty"`
	StorageRootIdentity     string               `json:"storage_root_identity,omitempty"`
	TargetParentIdentity    string               `json:"target_parent_identity,omitempty"`
	Size                    int64                `json:"size"`
	ItemID                  int64                `json:"item_id"`
	CopyID                  int64                `json:"copy_id"`
	EpisodeIDs              []int64              `json:"episode_ids"`
	Quality                 quality.Quality      `json:"quality"`
	Info                    mediainfo.Info       `json:"info"`
	Provenance              mediainfo.Provenance `json:"provenance"`
	Confidence              mediainfo.Confidence `json:"confidence"`
	Release                 string               `json:"release"`
	Indexer                 string               `json:"indexer"`
	RecoveryImport          string               `json:"recovery_import,omitempty"`
	RecoveryFile            string               `json:"recovery_file,omitempty"`
	State                   string               `json:"state"`
}

var ErrPlacementGenerationChanged = errors.New("placement receipt no longer identifies the current library generation")

func (d *DB) PreparePlacement(ctx context.Context, p Placement) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, `INSERT INTO import_placements(id,target,state,data,updated_at) VALUES(?,?,?,?,?) ON CONFLICT(id) DO NOTHING`, p.ID, p.Target, p.State, string(raw), time.Now().UnixMilli()); err != nil {
		return err
	}
	var existing string
	if err = tx.QueryRowContext(ctx, `SELECT data FROM import_placements WHERE id=?`, p.ID).Scan(&existing); err != nil {
		return err
	}
	var prior Placement
	if err = json.Unmarshal([]byte(existing), &prior); err != nil {
		return err
	}
	if placementEpoch(prior) != placementEpoch(p) || prior.Source != p.Source || prior.Target != p.Target || prior.SHA256 != p.SHA256 {
		return ErrPlacementGenerationChanged
	}
	return tx.Commit()
}

// UpdatePreparedPlacement persists the filesystem identities collected during
// unlocked staging. These are immutable authority snapshots for the later
// short rename/metadata critical section.
func (d *DB) UpdatePreparedPlacement(ctx context.Context, p Placement) error {
	if p.ID == "" || p.State != "prepared" {
		return fmt.Errorf("prepared placement identity required")
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	result, err := d.W.ExecContext(ctx, `UPDATE import_placements SET data=?,updated_at=? WHERE id=? AND state='prepared' AND COALESCE(json_extract(data,'$.import_attempt_epoch'),-1)=?`, string(raw), time.Now().UnixMilli(), p.ID, placementEpoch(p))
	if err != nil {
		return err
	}
	if rows, err := result.RowsAffected(); err != nil {
		return err
	} else if rows != 1 {
		return ErrPlacementGenerationChanged
	}
	return nil
}

// UpdateObservedPlacement can reopen a retained journal only after the
// coordinator proved its already-installed object. It grants no new writer.
func (d *DB) UpdateObservedPlacement(ctx context.Context, p Placement) error {
	if p.ID == "" || p.PublishedFileGeneration == "" || (p.State != "prepared" && p.State != "retained") {
		return ErrPlacementGenerationChanged
	}
	p.State = "prepared"
	raw, e := json.Marshal(p)
	if e != nil {
		return e
	}
	result, e := d.W.ExecContext(ctx, `UPDATE import_placements SET state='prepared',data=?,updated_at=? WHERE id=? AND state IN ('prepared','retained') AND json_extract(data,'$.source_generation')=? AND target=? AND COALESCE(json_extract(data,'$.import_attempt_epoch'),-1)=?`, string(raw), time.Now().UnixMilli(), p.ID, p.SourceGeneration, p.Target, placementEpoch(p))
	if e != nil {
		return e
	}
	n, e := result.RowsAffected()
	if e != nil {
		return e
	}
	if n != 1 {
		return ErrPlacementGenerationChanged
	}
	return nil
}

func (d *DB) GetPlacement(ctx context.Context, id string) (Placement, error) {
	var raw string
	err := d.R.QueryRowContext(ctx, `SELECT data FROM import_placements WHERE id=?`, id).Scan(&raw)
	var p Placement
	if err != nil {
		return p, err
	}
	err = json.Unmarshal([]byte(raw), &p)
	return p, err
}

// CommittedPlacementForTarget returns the newest committed (or cleaned)
// placement that published target with digest sha256 (any digest when it
// is ""): the record publication cleanup decides a library copy by, instead
// of reading it. ok is false when no placement recorded it (a historical or
// v1 import).
func (d *DB) CommittedPlacementForTarget(ctx context.Context, target, sha256 string) (Placement, bool, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT data FROM import_placements WHERE target=? AND state IN ('committed','cleaned') ORDER BY updated_at DESC`, target)
	if err != nil {
		return Placement{}, false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var raw string
		if err = rows.Scan(&raw); err != nil {
			return Placement{}, false, err
		}
		var p Placement
		if err = json.Unmarshal([]byte(raw), &p); err != nil {
			return Placement{}, false, err
		}
		if sha256 == "" || p.SHA256 == sha256 {
			return p, true, nil
		}
	}
	return Placement{}, false, rows.Err()
}

func (d *DB) PendingPlacements(ctx context.Context) ([]Placement, error) {
	return d.unresolvedPlacements(ctx, true)
}

// UnresolvedPlacementReferences is complete: destructive checks cannot use
// the bounded recovery-work batch as absence evidence.
func (d *DB) UnresolvedPlacementReferences(ctx context.Context) ([]Placement, error) {
	return d.unresolvedPlacements(ctx, false)
}
func (d *DB) unresolvedPlacements(ctx context.Context, batch bool) ([]Placement, error) {
	query := `SELECT data FROM import_placements WHERE state IN ('prepared','committed','retained','detached') ORDER BY updated_at`
	if batch {
		query = `SELECT data FROM import_placements WHERE state IN ('prepared','committed') ORDER BY updated_at`
	}
	if batch {
		query += ` LIMIT 100`
	}
	rows, err := d.R.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Placement
	for rows.Next() {
		var raw string
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		var p Placement
		if err = json.Unmarshal([]byte(raw), &p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()
	if !batch {
		sidecars, e := d.unresolvedSidecarReferences(ctx)
		if e != nil {
			return nil, e
		}
		out = append(out, sidecars...)
	}
	return out, nil
}

func placementEpoch(p Placement) int64 {
	if p.ImportEpoch == nil {
		return -1
	}
	return *p.ImportEpoch
}

// CommitPlacement couples library metadata, episode links and the per-file
// recovery result. The outbox is assembled exclusively from these receipts.
func (d *DB) CommitPlacement(ctx context.Context, p Placement) (int64, error) {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var state, preparedRaw string
	if err = tx.QueryRowContext(ctx, `SELECT state,data FROM import_placements WHERE id=?`, p.ID).Scan(&state, &preparedRaw); err != nil {
		return 0, err
	}
	var prepared Placement
	if err = json.Unmarshal([]byte(preparedRaw), &prepared); err != nil {
		return 0, err
	}
	if placementEpoch(prepared) != placementEpoch(p) || (state != "prepared" && state != "committed" && state != "cleaned") {
		return 0, ErrPlacementGenerationChanged
	}
	if state == "prepared" {
		if err = validateHouseholdPlacementTx(ctx, tx, p); err != nil {
			return 0, err
		}
	}
	if observed, ok := ctx.Value(observedPlacementCommit{}).(observedPlacementCommit); ok {
		if observed.ID != p.ID || observed.Generation != p.PublishedFileGeneration || prepared.PublishedFileGeneration != observed.Generation {
			return 0, ErrPlacementGenerationChanged
		}
	}
	if p.ImportEpoch != nil {
		publication, e := placementPublication(p)
		if e != nil {
			return 0, e
		}
		if e = commitImportPublication(ctx, tx, publication); e != nil {
			return 0, e
		}
	} else if p.DownloadID != 0 {
		var held int
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM import_attempt_controls WHERE download_id=? AND generation_key=? AND outcome IN ('pending','cancelled')`, p.DownloadID, p.SourceGeneration).Scan(&held); err != nil {
			return 0, err
		}
		if held > 0 {
			return 0, ErrImportCancelled
		}
	}
	if state == "committed" || state == "cleaned" {
		var fid int64
		var generation, sourceGeneration, sourceTransfer, sourcePayloadGeneration, operationID, sourceFileGeneration, path, digest string
		err = tx.QueryRowContext(ctx, `SELECT media_file_id,file_generation,source_generation,source_transfer,source_payload_generation,
			replacement_operation_id,source_file_generation,path,sha256 FROM media_file_placements WHERE placement_id=?`, p.ID).Scan(
			&fid, &generation, &sourceGeneration, &sourceTransfer, &sourcePayloadGeneration, &operationID, &sourceFileGeneration, &path, &digest)
		if err != nil {
			return 0, err
		}
		if sourceGeneration != p.SourceGeneration || sourceTransfer != p.SourceTransfer || sourcePayloadGeneration != p.SourcePayloadGeneration ||
			operationID != p.ReplacementOperationID || sourceFileGeneration != p.SourceFileGeneration || path != p.Target || digest != p.SHA256 {
			return 0, ErrPlacementGenerationChanged
		}
		var currentID int64
		var currentGeneration string
		err = tx.QueryRowContext(ctx, `SELECT id,file_generation FROM media_files WHERE id=? AND path=? AND media_item_id=? AND COALESCE(copy_id,0)=?`, fid, p.Target, p.ItemID, p.CopyID).Scan(&currentID, &currentGeneration)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return 0, ErrPlacementGenerationChanged
			}
			return 0, err
		}
		if currentID != fid || currentGeneration != generation {
			return 0, ErrPlacementGenerationChanged
		}
		if err := recordPlacementDeliveryOutcome(ctx, tx, p); err != nil {
			return 0, err
		}
		return fid, tx.Commit()
	}
	if p.RecoveryImport != "" {
		if err = checkRecoveryRevision(ctx, tx, p.RecoveryImport); err != nil {
			return 0, err
		}
		// The lease and the import authority cover the recovery's own title.
		// A file row at its destination owned by anything else is outside both:
		// the upsert below would hand it to this title.
		var foreign bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM media_files WHERE path=? AND media_item_id IS NOT ?)`, p.Target, p.ItemID).Scan(&foreign); err != nil {
			return 0, err
		}
		if foreign {
			return 0, fmt.Errorf("recovery destination %s is recorded for another title; a fresh preview is required", p.Target)
		}
	}
	if p.ReplacementOperationID != "" {
		var intent, scope, rawEpisodes string
		e := tx.QueryRowContext(ctx, `SELECT intent,scope,episode_ids FROM replacement_operations WHERE operation_id=?`, p.ReplacementOperationID).Scan(&intent, &scope, &rawEpisodes)
		if e != nil {
			return 0, e
		}
		var allowedEpisodes []int64
		if e = json.Unmarshal([]byte(rawEpisodes), &allowedEpisodes); e != nil {
			return 0, e
		}
		allowed := map[int64]bool{}
		for _, id := range allowedEpisodes {
			allowed[id] = true
		}
		if scope == "episodes" || len(allowedEpisodes) > 0 {
			if len(p.EpisodeIDs) == 0 {
				return 0, fmt.Errorf("replacement placement has no selected episode scope")
			}
			for _, id := range p.EpisodeIDs {
				if !allowed[id] {
					return 0, fmt.Errorf("replacement placement exceeds selected episode scope")
				}
			}
		}
		rows, e := tx.QueryContext(ctx, `SELECT media_file_id,file_generation,path,episode_ids,disposition,removal_state FROM replacement_operation_files WHERE operation_id=?`, p.ReplacementOperationID)
		if e != nil {
			return 0, e
		}
		matched := 0
		coveredEpisodes := map[int64]bool{}
		for rows.Next() {
			var fileID int64
			var generation, path, rawFileEpisodes, disposition, removal string
			if e = rows.Scan(&fileID, &generation, &path, &rawFileEpisodes, &disposition, &removal); e != nil {
				_ = rows.Close()
				return 0, e
			}
			var fileEpisodes []int64
			if e = json.Unmarshal([]byte(rawFileEpisodes), &fileEpisodes); e != nil {
				_ = rows.Close()
				return 0, e
			}
			relevant := len(p.EpisodeIDs) == 0 && len(fileEpisodes) == 0
			for _, target := range p.EpisodeIDs {
				for _, source := range fileEpisodes {
					if target == source {
						relevant = true
						coveredEpisodes[target] = true
					}
				}
			}
			if !relevant {
				continue
			}
			matched++
			if intent == "replace_bad" && disposition == "selected" && removal != "removed" {
				_ = rows.Close()
				return 0, fmt.Errorf("bad replacement source has not completed its approved cleanup")
			}
			if disposition == "preserved" {
				continue
			}
			var currentID int64
			var currentGeneration string
			e = tx.QueryRowContext(ctx, `SELECT id,file_generation FROM media_files WHERE id=? AND path=?`, fileID, path).Scan(&currentID, &currentGeneration)
			if removal == "removed" {
				if e == nil && currentID == fileID && currentGeneration == generation {
					_ = rows.Close()
					return 0, fmt.Errorf("replacement source file reappeared after removal: %s", path)
				}
				if e != nil && !errors.Is(e, sql.ErrNoRows) {
					_ = rows.Close()
					return 0, e
				}
			} else if intent == "replace_bad" {
				if e != nil {
					_ = rows.Close()
					return 0, fmt.Errorf("replacement source file disappeared before commit: %w", e)
				}
				if currentID != fileID || currentGeneration != generation {
					_ = rows.Close()
					return 0, fmt.Errorf("replacement source generation changed before commit")
				}
			}
		}
		if e = rows.Err(); e != nil {
			_ = rows.Close()
			return 0, e
		}
		_ = rows.Close()
		if matched == 0 {
			return 0, fmt.Errorf("replacement placement is outside the snapshotted source scope")
		}
		for _, episodeID := range p.EpisodeIDs {
			if !coveredEpisodes[episodeID] {
				return 0, fmt.Errorf("replacement placement episode %d is outside the snapshotted source scope", episodeID)
			}
		}
	}
	q := d.Write.WithTx(tx)
	// Whether this placement replaces a primary file already in the library
	// (at its path, or for one of its episodes), read before the upsert: a
	// plan grab never tags a file it put in place of one (ADR 0033 §8).
	epJSON, err := json.Marshal(p.EpisodeIDs)
	if err != nil {
		return 0, err
	}
	// A file this placement's own download already put there (an earlier
	// file of the same pack, or this file on a replay) is not one replaced.
	var replacing bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM media_files f WHERE f.media_item_id=? AND f.copy_id IS NULL
		AND NOT (?<>'' AND f.source_generation=?)
		AND (f.path=? OR EXISTS(SELECT 1 FROM media_file_episodes fe JOIN json_each(?) j ON j.value=fe.episode_id WHERE fe.media_file_id=f.id)))`,
		p.ItemID, p.SourceGeneration, p.SourceGeneration, p.Target, string(epJSON)).Scan(&replacing); err != nil {
		return 0, err
	}
	fid, err := q.UpsertMediaFile(ctx, sqlitegen.UpsertMediaFileParams{MediaItemID: sql.NullInt64{Int64: p.ItemID, Valid: p.ItemID != 0}, CopyID: sql.NullInt64{Int64: p.CopyID, Valid: p.CopyID != 0}, Path: p.Target, Size: p.Size, AddedAt: time.Now().UnixMilli()})
	if err != nil {
		return 0, err
	}
	if err = q.UpdateMediaFileCopy(ctx, sqlitegen.UpdateMediaFileCopyParams{ID: fid, CopyID: sql.NullInt64{Int64: p.CopyID, Valid: p.CopyID != 0}}); err != nil {
		return 0, err
	}
	if err = q.ClearFileEpisodeLinks(ctx, fid); err != nil {
		return 0, err
	}
	for _, ep := range p.EpisodeIDs {
		if err = q.LinkFileEpisode(ctx, sqlitegen.LinkFileEpisodeParams{MediaFileID: fid, EpisodeID: ep}); err != nil {
			return 0, err
		}
	}
	if err = q.SetMediaFileSource(ctx, sqlitegen.SetMediaFileSourceParams{ID: fid, SourceRelease: p.Release, SourceIndexer: p.Indexer}); err != nil {
		return 0, err
	}
	fileGeneration := p.ID
	result, err := tx.ExecContext(ctx, `UPDATE media_files SET file_generation=?,source_generation=?,source_transfer=?,source_payload_generation=?,source_file_generation=?,source_guid=?,source_indexer_id=? WHERE id=?`, fileGeneration, p.SourceGeneration, p.SourceTransfer, p.SourcePayloadGeneration, p.SourceFileGeneration, p.SourceGUID, p.SourceIndexerID, fid)
	if err != nil {
		return 0, err
	}
	if n, e := result.RowsAffected(); e != nil || n != 1 {
		if e != nil {
			return 0, e
		}
		return 0, ErrNotFound
	}
	// The binge plan id comes only from this placement's own grab (ADR 0033
	// §8): a new primary file a plan grab placed carries its plan while the
	// plan is open, when every episode in it is one of the plan's targets
	// this grab covers (live and waiting, or following this grab). Every
	// other placement — an upgrade, an owner's Re-acquire, a file put in
	// place of one already there — leaves the file with none. It is decided
	// once, when the placement first commits: a replay of a committed or
	// cleaned placement leaves the tag as that commit wrote it.
	if state == "prepared" {
		if _, err = tx.ExecContext(ctx, `UPDATE media_files SET binge_plan_id=(SELECT o.plan_id FROM binge_download_origins o
		JOIN binge_plans b ON b.id=o.plan_id WHERE o.download_id=? AND o.generation=? AND ?='' AND ?=0 AND ?=0
		AND b.media_item_id=? AND b.state NOT IN ('ended','declined')
		AND EXISTS(SELECT 1 FROM media_file_episodes fe WHERE fe.media_file_id=?)
		AND NOT EXISTS(SELECT 1 FROM media_file_episodes fe JOIN episodes e ON e.id=fe.episode_id WHERE fe.media_file_id=?
			AND NOT EXISTS(SELECT 1 FROM binge_targets t WHERE t.plan_id=o.plan_id AND t.season=e.season_number AND t.episode=e.episode_number
				AND (t.download_id=o.download_id OR (t.download_id IS NULL AND t.state NOT IN ('ready','retired'))))))
		WHERE id=?`,
			p.DownloadID, p.SourceGeneration, p.ReplacementOperationID, p.CopyID, replacing, p.ItemID, fid, fid, fid); err != nil {
			return 0, err
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO media_file_placements(placement_id,media_file_id,file_generation,source_generation,source_transfer,source_payload_generation,source_guid,source_indexer_id,replacement_operation_id,source_file_generation,path,sha256,committed_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, p.ID, fid, fileGeneration, p.SourceGeneration, p.SourceTransfer, p.SourcePayloadGeneration, p.SourceGUID, p.SourceIndexerID, p.ReplacementOperationID, p.SourceFileGeneration, p.Target, p.SHA256, time.Now().UnixMilli()); err != nil {
		return 0, err
	}
	if err = q.SetFileQualityWithProvenance(ctx, sqlitegen.SetFileQualityWithProvenanceParams{ID: fid, Quality: p.Quality.String(), QualityProvenance: string(p.Provenance), QualityConfidence: string(p.Confidence)}); err != nil {
		return 0, err
	}
	info, err := json.Marshal(p.Info)
	if err != nil {
		return 0, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE media_files SET media_info=?,audio_languages=?,hdr_tier=?,probed_at=? WHERE id=?`, string(info), audioLanguagesColumn(p.Info), hdrTierColumn(p.Info, p.Provenance), time.Now().UnixMilli(), fid); err != nil {
		return 0, err
	}
	if el := discEnhancementLayer(p.Info, p.Provenance); el != "" && p.ItemID != 0 {
		if err = q.RecordDiscEnhancementLayer(ctx, sqlitegen.RecordDiscEnhancementLayerParams{DiscEl: el, ID: p.ItemID}); err != nil {
			return 0, err
		}
	}
	p.State = "committed"
	raw, err := json.Marshal(p)
	if err != nil {
		return 0, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE import_placements SET state='committed',data=?,updated_at=? WHERE id=?`, string(raw), time.Now().UnixMilli(), p.ID); err != nil {
		return 0, err
	}
	if p.RecoveryImport != "" {
		receipt, err := json.Marshal(map[string]any{"id": p.RecoveryFile, "bytes": p.Size, "sha256": p.SHA256, "result": "imported"})
		if err != nil {
			return 0, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO recovery_file_results(import_id,file_id,result) VALUES(?,?,?) ON CONFLICT(import_id,file_id) DO UPDATE SET result=excluded.result`, p.RecoveryImport, p.RecoveryFile, string(receipt)); err != nil {
			return 0, err
		}
	}
	if p.RecoveryImport != "" {
		if err = advanceRecoveryRevision(ctx, tx, p.RecoveryImport); err != nil {
			return 0, err
		}
	}
	if err := recordPlacementDeliveryOutcome(ctx, tx, p); err != nil {
		return 0, err
	}
	return fid, tx.Commit()
}

type observedPlacementCommit struct{ ID, Generation string }

// CommitObservedPlacement records bytes already published under the original
// grant. It grants no writer permission and cannot publish an old intention.
// The placement coordinator proves and pins the installed object immediately
// before this call while holding the download, title and storage authority.
func (d *DB) CommitObservedPlacement(ctx context.Context, p Placement) (int64, error) {
	if p.ID == "" || p.PublishedFileGeneration == "" || p.ImportEpoch == nil {
		return 0, ErrPlacementGenerationChanged
	}
	recorded, e := d.GetPlacement(ctx, p.ID)
	if e != nil {
		return 0, e
	}
	if recorded.PublishedFileGeneration != p.PublishedFileGeneration || recorded.SourceGeneration != p.SourceGeneration || recorded.Target != p.Target {
		return 0, ErrPlacementGenerationChanged
	}
	return d.CommitPlacement(context.WithValue(ctx, observedPlacementCommit{}, observedPlacementCommit{ID: p.ID, Generation: p.PublishedFileGeneration}), p)
}

func (d *DB) LibraryRevision(ctx context.Context) (int64, error) {
	var revision int64
	err := d.R.QueryRowContext(ctx, `SELECT revision FROM lifecycle_library_revision WHERE id=1`).Scan(&revision)
	return revision, err
}

// RecoveryLease is what a recovery import's preview depends on: its own
// title's revision and the revision of the settings every placement reads.
// Another title's edits advance neither.
type RecoveryLease struct {
	Item   int64 `json:"item"`
	Shared int64 `json:"shared"`
}

const recoveryLeaseItemSQL = `IFNULL((SELECT revision FROM lifecycle_item_revision WHERE media_item_id=?),0)`
const recoveryLeaseSharedSQL = `(SELECT revision FROM lifecycle_shared_revision WHERE id=1)`

// RecoveryLease reads the current lease for one media item.
func (d *DB) RecoveryLease(ctx context.Context, itemID int64) (RecoveryLease, error) {
	var lease RecoveryLease
	err := d.R.QueryRowContext(ctx, `SELECT `+recoveryLeaseItemSQL+`,`+recoveryLeaseSharedSQL, itemID).Scan(&lease.Item, &lease.Shared)
	return lease, err
}

// checkRecoveryRevision fails unless the import's accepted lease is still
// current. An import without one (accepted by an older binary against the
// library-wide revision) is never current.
func checkRecoveryRevision(ctx context.Context, tx *sql.Tx, id string) error {
	var matches bool
	if err := tx.QueryRowContext(ctx, `SELECT IFNULL(
 json_extract(data,'$.accepted_lease.item')=IFNULL((SELECT revision FROM lifecycle_item_revision WHERE media_item_id=json_extract(data,'$.request.media_item_id')),0)
 AND json_extract(data,'$.accepted_lease.shared')=`+recoveryLeaseSharedSQL+`,0)
 FROM recovery_imports WHERE id=?`, id).Scan(&matches); err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("this title or the library settings changed during recovery; a fresh preview is required")
	}
	return nil
}

// advanceRecoveryRevision accepts the import's own committed change into its
// lease, inside the transaction that made it.
func advanceRecoveryRevision(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `UPDATE recovery_imports SET data=json_set(data,
 '$.accepted_lease.item',IFNULL((SELECT revision FROM lifecycle_item_revision WHERE media_item_id=json_extract(data,'$.request.media_item_id')),0),
 '$.accepted_lease.shared',`+recoveryLeaseSharedSQL+`) WHERE id=?`, id)
	return err
}

// DeleteRecoverySuperseded preserves the revision lease while retiring an old
// file row. Filesystem removal has already succeeded; a failed CAS keeps the
// old row visible for reconciliation instead of overwriting another edit.
func (d *DB) DeleteRecoverySuperseded(ctx context.Context, fileID int64, importID string) error {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err = checkRecoveryRevision(ctx, tx, importID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM media_files WHERE id=?`, fileID); err != nil {
		return err
	}
	if err = advanceRecoveryRevision(ctx, tx, importID); err != nil {
		return err
	}
	return tx.Commit()
}

// supersededStageWhere selects a prepared stage no import will ever use
// again: a download's placement from an attempt epoch below the attempt's
// current one, of an attempt that has completed, of a cancelled attempt
// whose entire publication was removed as superseded, or of an open attempt
// whose download has publications but none left to import (each ended:
// imported, import_failed or removed). Nothing resumes such an attempt; an
// explicit retry opens a new epoch with its own stage names. Without this a
// publication ended under its open attempt (a stall, the attempt cap) left its
// stage in the library folder for ever (download 3523, 2026-12-09). No publication
// authorization may name the stage. Placement ids carry their epoch, so a later attempt
// writes its own stage and never adopts this one; reconciliation would keep
// it prepared for ever (download 1196, 2026-11-12).
const supersededStageWhere = `p.state='prepared' AND COALESCE(json_extract(p.data,'$.recovery_import'),'')=''
	AND COALESCE(json_extract(p.data,'$.download_id'),0)!=0
	AND EXISTS(SELECT 1 FROM import_attempt_controls c WHERE c.download_id=json_extract(p.data,'$.download_id') AND c.generation_key=json_extract(p.data,'$.source_generation')
		AND (c.outcome='completed' OR (c.outcome='cancelled' AND EXISTS(SELECT 1 FROM publications q WHERE q.download_id=c.download_id AND q.kind='completed' AND q.state='removed')
            AND EXISTS(SELECT 1 FROM publications q JOIN publication_files f ON f.publication_id=q.id WHERE q.download_id=c.download_id)
            AND NOT EXISTS(SELECT 1 FROM publications q WHERE q.download_id=c.download_id AND q.state!='removed')
            AND NOT EXISTS(SELECT 1 FROM publications q JOIN publication_files f ON f.publication_id=q.id WHERE q.download_id=c.download_id AND (f.outcome!='discarded' OR f.discard_reason!='superseded' OR f.removed_at=0)))
		OR (c.outcome='' AND EXISTS(SELECT 1 FROM publications q WHERE q.download_id=c.download_id)
			AND NOT EXISTS(SELECT 1 FROM publications q WHERE q.download_id=c.download_id AND q.state IN ('discovered','importing')))
		OR (json_extract(p.data,'$.import_attempt_epoch') IS NOT NULL AND json_extract(p.data,'$.import_attempt_epoch')<c.attempt_epoch)))
	AND NOT EXISTS(SELECT 1 FROM import_publication_authorizations a WHERE a.placement_id=p.id)`

// SupersededStages lists one download's superseded stages (every download's
// for 0).
func (d *DB) SupersededStages(ctx context.Context, downloadID int64) ([]Placement, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT p.data FROM import_placements p WHERE (?=0 OR json_extract(p.data,'$.download_id')=?) AND `+supersededStageWhere+` ORDER BY p.updated_at`, downloadID, downloadID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Placement
	for rows.Next() {
		var raw string
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		var p Placement
		if err = json.Unmarshal([]byte(raw), &p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// IsSupersededStage reports whether placement id is a superseded stage.
func (d *DB) IsSupersededStage(ctx context.Context, id string) (bool, error) {
	var ok bool
	err := d.R.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM import_placements p WHERE p.id=? AND `+supersededStageWhere+`)`, id).Scan(&ok)
	return ok, err
}

// RollBackSupersededStage marks a superseded stage rolled back, only while it
// still is one. The caller has removed its temporary file.
func (d *DB) RollBackSupersededStage(ctx context.Context, id string) (bool, error) {
	res, err := d.W.ExecContext(ctx, `UPDATE import_placements SET state='rolled_back',data=json_set(data,'$.state','rolled_back'),updated_at=?
		WHERE id IN (SELECT p.id FROM import_placements p WHERE p.id=? AND `+supersededStageWhere+`)`, time.Now().UnixMilli(), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}
