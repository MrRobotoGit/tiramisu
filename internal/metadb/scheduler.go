package metadb

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"
)

// schedulerSchema holds the scheduler's job state, one JSON document per job.
const schedulerSchema = `
CREATE TABLE IF NOT EXISTS scheduler_jobs (
    job        TEXT PRIMARY KEY,
    state      TEXT NOT NULL,
    updated_at INTEGER NOT NULL
);`

func (d *DB) execSchedulerSchema() error {
	if _, err := d.db.Exec(schedulerSchema); err != nil {
		return err
	}
	_, _ = d.db.Exec(`INSERT OR IGNORE INTO schema_version (version, description) VALUES (24, 'add scheduler_jobs')`)
	return nil
}

// SchedulerJobs returns each job's stored state document.
func (d *DB) SchedulerJobs() (map[string][]byte, error) {
	rows, err := d.db.Query(`SELECT job, state FROM scheduler_jobs`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]byte{}
	for rows.Next() {
		var job string
		var state []byte
		if err := rows.Scan(&job, &state); err != nil {
			return nil, err
		}
		out[job] = state
	}
	return out, rows.Err()
}

// SaveSchedulerJobs stores every job's state document in one transaction.
func (d *DB) SaveSchedulerJobs(jobs map[string][]byte) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	for job, state := range jobs {
		if _, err := tx.Exec(`INSERT INTO scheduler_jobs (job, state, updated_at) VALUES (?, ?, ?)
			ON CONFLICT(job) DO UPDATE SET state = excluded.state, updated_at = excluded.updated_at`, job, string(state), now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ImportSchedulerJSON merges the legacy scheduler_state.json once; jobs already in the
// table are kept.
func (d *DB) ImportSchedulerJSON(path string) (bool, error) {
	return d.importOnce("scheduler_state.json", func(tx *sql.Tx) (int, error) {
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		var sf struct {
			Jobs map[string]json.RawMessage `json:"jobs"`
		}
		if err := json.Unmarshal(data, &sf); err != nil {
			return 0, fmt.Errorf("%s: %w", path, err)
		}
		now := time.Now().Unix()
		for job, state := range sf.Jobs {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO scheduler_jobs (job, state, updated_at) VALUES (?, ?, ?)`, job, string(state), now); err != nil {
				return 0, err
			}
		}
		return len(sf.Jobs), nil
	})
}
