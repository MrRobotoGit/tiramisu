package metadb

import (
	"database/sql"
	"errors"
	"sync/atomic"
	"time"
)

// upstreamSchema keeps what external services answered (MusicBrainz, Deezer, TMDB pages) so a
// restart does not ask them again: values are opaque JSON, each with the time it was stored.
const upstreamSchema = `
CREATE TABLE IF NOT EXISTS upstream_cache (
    key       TEXT PRIMARY KEY,
    value     BLOB NOT NULL,
    stored_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_upstream_cache_stored ON upstream_cache(stored_at);`

// upstreamKeep is how long a row is kept at all: readers ask for less, the prune drops the rest.
const upstreamKeep = 7 * 24 * time.Hour

func (d *DB) execUpstreamSchema() error {
	if _, err := d.db.Exec(upstreamSchema); err != nil {
		return err
	}
	_, _ = d.db.Exec(`INSERT OR IGNORE INTO schema_version (version, description) VALUES (22, 'add upstream_cache')`)
	return nil
}

var upstreamPruned atomic.Int64 // unix time of the last prune

// CacheGet returns the value stored under key if it is younger than maxAge.
func (d *DB) CacheGet(key string, maxAge time.Duration) ([]byte, bool) {
	if d == nil {
		return nil, false
	}
	var v []byte
	err := d.db.QueryRow(`SELECT value FROM upstream_cache WHERE key = ? AND stored_at >= ?`,
		key, time.Now().Add(-maxAge).Unix()).Scan(&v)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) && d.logger != nil {
			d.logger.Printf("[StateDB] upstream cache read: %v", err)
		}
		return nil, false
	}
	return v, true
}

// CachePut stores value under key; at most once an hour it drops the rows older than upstreamKeep.
func (d *DB) CachePut(key string, value []byte) {
	if d == nil || d.readOnly {
		return
	}
	now := time.Now()
	if _, err := d.db.Exec(`INSERT INTO upstream_cache (key, value, stored_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, stored_at = excluded.stored_at`, key, value, now.Unix()); err != nil {
		if d.logger != nil {
			d.logger.Printf("[StateDB] upstream cache write: %v", err)
		}
		return
	}
	if last := upstreamPruned.Load(); now.Unix()-last >= 3600 && upstreamPruned.CompareAndSwap(last, now.Unix()) {
		_, _ = d.db.Exec(`DELETE FROM upstream_cache WHERE stored_at < ?`, now.Add(-upstreamKeep).Unix())
	}
}
