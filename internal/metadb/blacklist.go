package metadb

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// stateSchema holds the state that used to live in JSON files next to the DB.
// state_imports records each legacy file imported: for most the marker, not the file's
// presence, decides, so a file left in place for a rollback is not imported twice.
const stateSchema = `
CREATE TABLE IF NOT EXISTS state_imports (
    name        TEXT PRIMARY KEY,
    imported_at INTEGER NOT NULL,
    rows        INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS blacklist (
    hash     TEXT PRIMARY KEY,
    title    TEXT NOT NULL DEFAULT '',
    added_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS blacklist_titles (
    title    TEXT PRIMARY KEY,
    added_at INTEGER NOT NULL
);`

func (d *DB) execStateSchema() error {
	if _, err := d.db.Exec(stateSchema); err != nil {
		return err
	}
	_, _ = d.db.Exec(`INSERT OR IGNORE INTO schema_version (version, description) VALUES (23, 'add state_imports, blacklist')`)
	return nil
}

// importOnce runs fn in one transaction with the marker for name, unless the marker exists.
// fn returns the rows it imported; a failed fn leaves neither rows nor marker. imported
// reports rows taken, not the marker.
func (d *DB) importOnce(name string, fn func(tx *sql.Tx) (int, error)) (imported bool, err error) {
	var at int64
	switch err := d.db.QueryRow(`SELECT imported_at FROM state_imports WHERE name = ?`, name).Scan(&at); {
	case err == nil:
		return false, nil
	case !errors.Is(err, sql.ErrNoRows):
		return false, err
	}
	tx, err := d.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	n, err := fn(tx)
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(`INSERT INTO state_imports (name, imported_at, rows) VALUES (?, ?, ?)`, name, time.Now().Unix(), n); err != nil {
		return false, err
	}
	return n > 0, tx.Commit()
}

// Blacklist returns the blacklisted hashes (with the title they were removed under) and
// the squeezed titles, oldest first.
func (d *DB) Blacklist() (map[string]string, []string, error) {
	hashes := map[string]string{}
	rows, err := d.db.Query(`SELECT hash, title FROM blacklist`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var h, t string
		if err := rows.Scan(&h, &t); err != nil {
			rows.Close()
			return nil, nil, err
		}
		hashes[h] = t
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}
	titles := []string{}
	trows, err := d.db.Query(`SELECT title FROM blacklist_titles ORDER BY rowid`)
	if err != nil {
		return nil, nil, err
	}
	defer trows.Close()
	for trows.Next() {
		var t string
		if err := trows.Scan(&t); err != nil {
			return nil, nil, err
		}
		titles = append(titles, t)
	}
	return hashes, titles, trows.Err()
}

// AddBlacklist adds hash (lowercased) with its title and, when not empty, the squeezed
// title; added says whether either was new.
func (d *DB) AddBlacklist(hash, title, squeezed string) (added bool, err error) {
	tx, err := d.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	r, err := tx.Exec(`INSERT OR IGNORE INTO blacklist (hash, title, added_at) VALUES (?, ?, ?)`, strings.ToLower(hash), title, now)
	if err != nil {
		return false, err
	}
	n, _ := r.RowsAffected()
	if squeezed != "" {
		r, err := tx.Exec(`INSERT OR IGNORE INTO blacklist_titles (title, added_at) VALUES (?, ?)`, squeezed, now)
		if err != nil {
			return false, err
		}
		m, _ := r.RowsAffected()
		n += m
	}
	return n > 0, tx.Commit()
}

// ImportBlacklistJSON merges the legacy blacklist.json at every start while the file
// exists: an older binary run after a rollback may have added to it, and a merge cannot
// lose anything (no entry is ever removed). A file that does not parse returns an error.
func (d *DB) ImportBlacklistJSON(path string) (imported bool, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var bl struct {
		Hashes map[string]string `json:"hashes"`
		Titles []string          `json:"titles"`
	}
	if err := json.Unmarshal(data, &bl); err != nil {
		return false, fmt.Errorf("%s: %w", path, err)
	}
	tx, err := d.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var n int64
	for h, t := range bl.Hashes {
		r, err := tx.Exec(`INSERT OR IGNORE INTO blacklist (hash, title, added_at) VALUES (?, ?, 0)`, strings.ToLower(h), t)
		if err != nil {
			return false, err
		}
		m, _ := r.RowsAffected()
		n += m
	}
	for _, t := range bl.Titles {
		r, err := tx.Exec(`INSERT OR IGNORE INTO blacklist_titles (title, added_at) VALUES (?, 0)`, t)
		if err != nil {
			return false, err
		}
		m, _ := r.RowsAffected()
		n += m
	}
	if _, err := tx.Exec(`INSERT INTO state_imports (name, imported_at, rows) VALUES ('blacklist.json', ?, ?)
		ON CONFLICT(name) DO UPDATE SET imported_at = excluded.imported_at, rows = rows + excluded.rows`, time.Now().Unix(), n); err != nil {
		return false, err
	}
	return n > 0, tx.Commit()
}

// ImportLegacyState merges the state files that predate the DB; a failure is logged and
// tried again at the next start. The files stay where they are for a rollback.
func (d *DB) ImportLegacyState(stateDir string) {
	type legacy struct {
		name string
		run  func(string) (bool, error)
	}
	files := []legacy{
		{"blacklist.json", d.ImportBlacklistJSON},
		{"scheduler_state.json", d.ImportSchedulerJSON},
		{"music-discovery-state.json", d.importMusicStateJSON},
	}
	for _, c := range movieCacheFiles {
		kind := c.kind
		files = append(files, legacy{c.file, func(p string) (bool, error) { return d.importMovieCacheJSON(p, kind) }})
	}
	for _, f := range files {
		ok, err := f.run(filepath.Join(stateDir, f.name))
		switch {
		case err != nil && d.logger != nil:
			d.logger.Printf("WARNING: %s import failed: %v (retried at the next start)", f.name, err)
		case ok && d.logger != nil:
			d.logger.Printf("[StateDB] %s imported (the file stays for a rollback)", f.name)
		}
	}
}
