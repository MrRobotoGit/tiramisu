package metadb

// watchSchema holds where each player left a title, keyed by IMDb id (and episode);
// rows are never deleted, so a title that leaves and returns keeps its progress.
const watchSchema = `
CREATE TABLE IF NOT EXISTS watch_state (
    work_key   TEXT PRIMARY KEY,
    position_s REAL NOT NULL,
    duration_s REAL NOT NULL,
    watched    INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL
);`

// WatchState is one title's progress; UpdatedAt is Unix seconds.
type WatchState struct {
	Key       string
	Position  float64
	Duration  float64
	Watched   bool
	UpdatedAt int64
}

func (d *DB) execWatchSchema() error {
	if _, err := d.db.Exec(watchSchema); err != nil {
		return err
	}
	_, _ = d.db.Exec(`INSERT OR IGNORE INTO schema_version (version, description) VALUES (27, 'add watch_state')`)
	return nil
}

// PutWatchState inserts or replaces the state of w.Key.
func (d *DB) PutWatchState(w WatchState) error {
	_, err := d.db.Exec(`INSERT INTO watch_state (work_key, position_s, duration_s, watched, updated_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(work_key) DO UPDATE SET position_s = excluded.position_s, duration_s = excluded.duration_s,
		watched = excluded.watched, updated_at = excluded.updated_at`, w.Key, w.Position, w.Duration, w.Watched, w.UpdatedAt)
	return err
}

// PutWatchProgress stores a position and leaves the watched flag as it is (0 on a new row).
func (d *DB) PutWatchProgress(key string, pos, dur float64, at int64) error {
	_, err := d.db.Exec(`INSERT INTO watch_state (work_key, position_s, duration_s, watched, updated_at) VALUES (?, ?, ?, 0, ?)
		ON CONFLICT(work_key) DO UPDATE SET position_s = excluded.position_s, duration_s = excluded.duration_s,
		updated_at = excluded.updated_at`, key, pos, dur, at)
	return err
}

// ListWatchStates returns every stored state, ordered by key.
func (d *DB) ListWatchStates() ([]WatchState, error) {
	rows, err := d.db.Query(`SELECT work_key, position_s, duration_s, watched, updated_at FROM watch_state ORDER BY work_key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WatchState{}
	for rows.Next() {
		var w WatchState
		if err := rows.Scan(&w.Key, &w.Position, &w.Duration, &w.Watched, &w.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}
