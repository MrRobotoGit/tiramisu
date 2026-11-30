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

// musicStateSchema holds the music sync's discovery state, one JSON document loaded and
// saved whole; a document that does not parse is copied aside before a fresh start.
const musicStateSchema = `
CREATE TABLE IF NOT EXISTS music_state (
    id         INTEGER PRIMARY KEY CHECK (id = 1),
    doc        BLOB NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS music_state_quarantine (
    at  INTEGER NOT NULL,
    doc BLOB NOT NULL
);`

func (d *DB) execMusicStateSchema() error {
	if _, err := d.db.Exec(musicStateSchema); err != nil {
		return err
	}
	_, _ = d.db.Exec(`INSERT OR IGNORE INTO schema_version (version, description) VALUES (26, 'add music_state')`)
	return nil
}

// MusicState returns the stored discovery state; ok is false before the first save.
func (d *DB) MusicState() (doc []byte, ok bool, err error) {
	err = d.db.QueryRow(`SELECT doc FROM music_state WHERE id = 1`).Scan(&doc)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	return doc, err == nil, err
}

// SaveMusicState replaces the discovery state.
func (d *DB) SaveMusicState(doc []byte) error {
	_, err := d.db.Exec(`INSERT INTO music_state (id, doc, updated_at) VALUES (1, ?, ?)
		ON CONFLICT(id) DO UPDATE SET doc = excluded.doc, updated_at = excluded.updated_at`, doc, time.Now().Unix())
	return err
}

// QuarantineMusicState sets an unreadable state aside and drops it, in one transaction.
func (d *DB) QuarantineMusicState(doc []byte) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO music_state_quarantine (at, doc) VALUES (?, ?)`, time.Now().Unix(), doc); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM music_state WHERE id = 1`); err != nil {
		return err
	}
	return tx.Commit()
}

// importMusicStateJSON takes the legacy music-discovery-state.json once, unless the DB
// already holds a state. A file that is not JSON is an error, tried again next start.
func (d *DB) importMusicStateJSON(path string) (bool, error) {
	return d.importOnce("music-discovery-state.json", func(tx *sql.Tx) (int, error) {
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		if !json.Valid(data) {
			return 0, fmt.Errorf("%s: not valid JSON", path)
		}
		r, err := tx.Exec(`INSERT OR IGNORE INTO music_state (id, doc, updated_at) VALUES (1, ?, ?)`, data, time.Now().Unix())
		if err != nil {
			return 0, err
		}
		n, _ := r.RowsAffected()
		return int(n), nil
	})
}
