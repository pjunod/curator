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
	defer func() { _ = rows.Close() }()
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

// ReleaseOutcome says a release was imported for a movie or an episode and
// has nothing more to give while Standing (the file held and the profile's
// rules) is what it was then.
type ReleaseOutcome struct {
	MediaItemID, CopyID int64
	ReleaseKey          string
	PostKey             string // one indexer post; "" = the release name
	Season, Episode     int    // WholeRelease for a movie
	Standing            string
}

// RecordReleaseOutcome stores an outcome, replacing the release's last one.
func (d *DB) RecordReleaseOutcome(ctx context.Context, o ReleaseOutcome) error {
	_, err := d.W.ExecContext(ctx, `INSERT INTO release_outcomes
		(media_item_id,copy_id,release_key,post_key,season,episode,standing,recorded_at) VALUES(?,?,?,?,?,?,?,?)
		ON CONFLICT(media_item_id,copy_id,release_key,post_key,season,episode)
		DO UPDATE SET standing=excluded.standing,recorded_at=excluded.recorded_at`,
		o.MediaItemID, o.CopyID, o.ReleaseKey, o.PostKey, o.Season, o.Episode, o.Standing, time.Now().UnixMilli())
	return err
}

// ReleaseOutcomes lists the outcomes of a title's releases.
func (d *DB) ReleaseOutcomes(ctx context.Context, mediaItemID int64) ([]ReleaseOutcome, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT copy_id,release_key,post_key,season,episode,standing
		FROM release_outcomes WHERE media_item_id=?`, mediaItemID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ReleaseOutcome
	for rows.Next() {
		o := ReleaseOutcome{MediaItemID: mediaItemID}
		if err := rows.Scan(&o.CopyID, &o.ReleaseKey, &o.PostKey, &o.Season, &o.Episode, &o.Standing); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// ShortDelivery is one episode (or the movie) that one indexer post of a
// release delivered cut short.
type ShortDelivery struct {
	MediaItemID     int64
	ReleaseKey      string
	PostKey         string // the indexer and the post's GUID
	Season, Episode int    // WholeRelease for a movie
	Downloads       int    // how many downloads delivered it so; read only
}

// RecordShortDelivery stores that a download delivered a post cut short. The
// same download (its generation key) again is the same delivery.
func (d *DB) RecordShortDelivery(ctx context.Context, s ShortDelivery, downloadKey string) error {
	_, err := d.W.ExecContext(ctx, `INSERT INTO release_short_deliveries
		(media_item_id,release_key,post_key,season,episode,download_key,recorded_at) VALUES(?,?,?,?,?,?,?)
		ON CONFLICT DO NOTHING`,
		s.MediaItemID, s.ReleaseKey, s.PostKey, s.Season, s.Episode, downloadKey, time.Now().UnixMilli())
	return err
}

// ForgetShortDeliveries drops what was held against a post that has now
// delivered the whole file.
func (d *DB) ForgetShortDeliveries(ctx context.Context, s ShortDelivery) error {
	_, err := d.W.ExecContext(ctx, `DELETE FROM release_short_deliveries
		WHERE media_item_id=? AND release_key=? AND post_key=? AND season=? AND episode=?`,
		s.MediaItemID, s.ReleaseKey, s.PostKey, s.Season, s.Episode)
	return err
}

// ShortDeliveries counts the cut-short deliveries of a title's posts.
func (d *DB) ShortDeliveries(ctx context.Context, mediaItemID int64) ([]ShortDelivery, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT release_key,post_key,season,episode,COUNT(*)
		FROM release_short_deliveries WHERE media_item_id=? GROUP BY release_key,post_key,season,episode`, mediaItemID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ShortDelivery
	for rows.Next() {
		s := ShortDelivery{MediaItemID: mediaItemID}
		if err := rows.Scan(&s.ReleaseKey, &s.PostKey, &s.Season, &s.Episode, &s.Downloads); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
