package metadb

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// movieCacheSchema holds the movie sync's caches (no streams, recheck, add failures, the
// TMDB->IMDb map): one JSON document per key, replaced whole for a kind at the end of a run.
const movieCacheSchema = `
CREATE TABLE IF NOT EXISTS movie_caches (
    kind TEXT NOT NULL,
    key  TEXT NOT NULL,
    doc  TEXT NOT NULL,
    PRIMARY KEY (kind, key)
);`

func (d *DB) execMovieCacheSchema() error {
	if _, err := d.db.Exec(movieCacheSchema); err != nil {
		return err
	}
	_, _ = d.db.Exec(`INSERT OR IGNORE INTO schema_version (version, description) VALUES (25, 'add movie_caches')`)
	return nil
}

// MovieCache returns the documents of one cache kind by key.
func (d *DB) MovieCache(kind string) (map[string][]byte, error) {
	rows, err := d.db.Query(`SELECT key, doc FROM movie_caches WHERE kind = ?`, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]byte{}
	for rows.Next() {
		var k, doc string
		if err := rows.Scan(&k, &doc); err != nil {
			return nil, err
		}
		out[k] = []byte(doc)
	}
	return out, rows.Err()
}

// ReplaceMovieCache stores docs as the whole content of kind, in one transaction.
func (d *DB) ReplaceMovieCache(kind string, docs map[string][]byte) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM movie_caches WHERE kind = ?`, kind); err != nil {
		return err
	}
	for k, doc := range docs {
		if _, err := tx.Exec(`INSERT INTO movie_caches (kind, key, doc) VALUES (?, ?, ?)`, kind, k, string(doc)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// movieCacheFiles maps each legacy cache file to its kind.
var movieCacheFiles = []struct{ file, kind string }{
	{"movie_no_streams_cache.json", "no_streams"},
	{"movie_recheck_cache.json", "recheck"},
	{"movie_add_fail_cache.json", "add_fail"},
	{"movie_imdb_cache.json", "imdb"},
}

// importMovieCacheJSON merges one legacy movie cache file once; rows already there win.
func (d *DB) importMovieCacheJSON(path, kind string) (bool, error) {
	return d.importOnce(filepath.Base(path), func(tx *sql.Tx) (int, error) {
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(data, &m); err != nil {
			return 0, fmt.Errorf("%s: %w", path, err)
		}
		for k, doc := range m {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO movie_caches (kind, key, doc) VALUES (?, ?, ?)`, kind, k, string(doc)); err != nil {
				return 0, err
			}
		}
		return len(m), nil
	})
}
