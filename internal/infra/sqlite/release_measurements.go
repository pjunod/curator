package sqlite

import (
	"context"
	"time"

	"github.com/pjunod/monarr/internal/domain/hdr"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
)

// WholeRelease is the season and episode of a measurement that speaks for the
// whole release rather than one episode of it.
const WholeRelease = -1

// ReleaseMeasurement is what a release was measured to carry (ADR 0031
// §11): by a pre-flight probe of one indexer post (PostKey set), or by the
// import of what the release delivered (PostKey empty).
type ReleaseMeasurement struct {
	MediaItemID int64
	ReleaseKey  string // the normalized release name
	PostKey     string // one indexer post; "" = an import
	Season      int    // WholeRelease unless the import placed an episode
	Episode     int
	Tier        hdr.Tier
	Resolution  int // an import's measured resolution; 0 = not measured
}

// RecordReleaseMeasurement stores a measurement, replacing an earlier one of
// the same release, post and episode.
func (d *DB) RecordReleaseMeasurement(ctx context.Context, m ReleaseMeasurement) error {
	_, err := d.W.ExecContext(ctx, `INSERT INTO release_measurements
		(media_item_id,release_key,post_key,season,episode,tier,resolution,prober,measured_at) VALUES(?,?,?,?,?,?,?,?,?)
		ON CONFLICT(media_item_id,release_key,post_key,season,episode)
		DO UPDATE SET tier=excluded.tier,resolution=excluded.resolution,prober=excluded.prober,measured_at=excluded.measured_at`,
		m.MediaItemID, m.ReleaseKey, m.PostKey, m.Season, m.Episode, string(m.Tier), m.Resolution,
		mediainfo.ProberRevision, time.Now().UnixMilli())
	return err
}

// ReleaseMeasurements lists what the current prober measured of a title's
// releases.
func (d *DB) ReleaseMeasurements(ctx context.Context, mediaItemID int64) ([]ReleaseMeasurement, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT release_key,post_key,season,episode,tier,resolution
		FROM release_measurements WHERE media_item_id=? AND prober>=?`, mediaItemID, mediainfo.ProberRevision)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReleaseMeasurement
	for rows.Next() {
		m := ReleaseMeasurement{MediaItemID: mediaItemID}
		if err := rows.Scan(&m.ReleaseKey, &m.PostKey, &m.Season, &m.Episode, &m.Tier, &m.Resolution); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
