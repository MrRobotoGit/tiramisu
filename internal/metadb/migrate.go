package metadb

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// MigrateFromJSON reads legacy JSON state files and populates the SQLite database.
// Migration is granular per table: only tables whose JSON source file still exists
// are cleared and re-migrated. Tables whose JSON is already .migrated are left intact.
// This prevents a single recreated JSON file from wiping unrelated DB tables.
func (d *DB) MigrateFromJSON(stateDir string) error {
	inodePath := filepath.Join(stateDir, "inode_map.json")
	negPath := filepath.Join(stateDir, "no_mkv_hashes.json")
	fullPath := filepath.Join(stateDir, "tv_fullpacks.json")
	epPath := filepath.Join(stateDir, "tv_episode_registry.json")

	needsInodes := fileExists(inodePath)
	// Only the negative half is ingested: tv_fullpacks.json has had no reader since
	// the Go port. Keying on it too would let a leftover file wipe the live negatives.
	needsCaches := fileExists(negPath)
	needsEpisodes := fileExists(epPath)

	if !needsInodes && !needsCaches && !needsEpisodes {
		if d.logger != nil {
			d.logger.Printf("[StateDB] Migration already completed (all JSON files renamed)")
		}
		return nil
	}

	// Each table is cleared inside its own import transaction, and its file renamed as soon as
	// that commits: a later failure must not reload a table from a stale file at every start.
	rename := func(paths ...string) {
		for _, p := range paths {
			if !fileExists(p) {
				continue
			}
			if err := os.Rename(p, p+".migrated"); err != nil && d.logger != nil {
				d.logger.Printf("[StateDB] Warning: failed to rename %s: %v", p, err)
			}
		}
	}
	var inodeCount, cacheCount, epCount int
	var errs []error
	if needsInodes {
		if n, err := d.migrateInodes(inodePath); err != nil {
			errs = append(errs, fmt.Errorf("metadb: migrate inodes: %w", err))
		} else {
			inodeCount = n
			rename(inodePath)
		}
	}
	if needsCaches {
		if n, err := d.migrateCaches(negPath); err != nil {
			errs = append(errs, fmt.Errorf("metadb: migrate caches: %w", err))
		} else {
			cacheCount = n
			rename(negPath, fullPath)
		}
	}
	if needsEpisodes {
		if n, err := d.migrateEpisodes(epPath); err != nil {
			errs = append(errs, fmt.Errorf("metadb: migrate episodes: %w", err))
		} else {
			epCount = n
			rename(epPath)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}

	if d.logger != nil {
		d.logger.Printf("[StateDB] Migration complete: %d inodes, %d caches, %d episodes", inodeCount, cacheCount, epCount)
	}
	return nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// migrateInodes reads inode_map.json and inserts all entries.
// The actual JSON format is:
//
//	{
//	  "version": 2,
//	  "files": {"infohash:index": "inode"},
//	  "dirs": {"/relative/path": "inode"},
//	  "filename_index": {"/full/path/file.mkv": "infohash:index"}
//	}
//
// V1 uses uint64 values instead of strings for files/dirs.
func (d *DB) migrateInodes(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}

	// Try V2 first (string values for inodes)
	var v2Data InodeMapDataV2
	if err := json.Unmarshal(data, &v2Data); err == nil && v2Data.Version == 2 {
		return d.insertInodesV2(v2Data)
	}

	// Fallback to V1 (uint64 values)
	var v1Data InodeMapDataV1
	if err := json.Unmarshal(data, &v1Data); err == nil && v1Data.Version == 1 {
		return d.insertInodesV1(v1Data)
	}

	return 0, fmt.Errorf("inode_map.json: unrecognized format")
}

// InodeMapDataV2 matches the current V2 JSON format.
type InodeMapDataV2 struct {
	Version       int               `json:"version"`
	Files         map[string]string `json:"files"`
	Dirs          map[string]string `json:"dirs"`
	FilenameIndex map[string]string `json:"filename_index"`
}

// InodeMapDataV1 matches the legacy V1 JSON format.
type InodeMapDataV1 struct {
	Version       int               `json:"version"`
	Files         map[string]uint64 `json:"files"`
	Dirs          map[string]uint64 `json:"dirs"`
	FilenameIndex map[string]string `json:"filename_index"`
}

func (d *DB) insertInodesV1(data InodeMapDataV1) (int, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM inodes"); err != nil {
		return 0, fmt.Errorf("clear inodes: %w", err)
	}

	stmt, err := tx.Prepare(
		"INSERT OR REPLACE INTO inodes (type, infohash, file_idx, full_path, basename, inode_value) VALUES (?, ?, ?, ?, ?, ?)")
	if err != nil {
		return 0, err
	}
	defer stmt.Close()

	count := 0

	// Build reverse map: infohash:index -> inode
	for key, inodeVal := range data.Files {
		_, err := stmt.Exec("file", key, 0, "", pathBase(key), int64(inodeVal))
		if err != nil {
			return 0, err
		}
		count++
	}

	for relPath, inodeVal := range data.Dirs {
		_, err := stmt.Exec("dir", "", 0, relPath, pathBase(relPath), int64(inodeVal))
		if err != nil {
			return 0, err
		}
		count++
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}

	if d.logger != nil {
		d.logger.Printf("[StateDB] Migrated inode_map.json (V1 format)")
	}
	return count, nil
}

func (d *DB) insertInodesV2(data InodeMapDataV2) (int, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM inodes"); err != nil {
		return 0, fmt.Errorf("clear inodes: %w", err)
	}

	stmt, err := tx.Prepare(
		"INSERT OR REPLACE INTO inodes (type, infohash, file_idx, full_path, basename, inode_value) VALUES (?, ?, ?, ?, ?, ?)")
	if err != nil {
		return 0, err
	}
	defer stmt.Close()

	count := 0

	// Parse file keys: "infohash:fileindex" -> inode (string)
	for key, inodeStr := range data.Files {
		inodeVal, err := strconv.ParseUint(inodeStr, 10, 64)
		if err != nil {
			continue
		}
		_, err = stmt.Exec("file", key, 0, "", pathBase(key), int64(inodeVal))
		if err != nil {
			return 0, err
		}
		count++
	}

	for relPath, inodeStr := range data.Dirs {
		inodeVal, err := strconv.ParseUint(inodeStr, 10, 64)
		if err != nil {
			continue
		}
		_, err = stmt.Exec("dir", "", 0, relPath, pathBase(relPath), int64(inodeVal))
		if err != nil {
			return 0, err
		}
		count++
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}

	if d.logger != nil {
		d.logger.Printf("[StateDB] Migrated inode_map.json (V2 format)")
	}
	return count, nil
}

// migrateCaches reads no_mkv_hashes.json, whose format is
// {"hash": {"hash": "...", "timestamp": "..."}}.
func (d *DB) migrateCaches(negPath string) (int, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM sync_caches"); err != nil {
		return 0, fmt.Errorf("clear sync_caches: %w", err)
	}

	stmt, err := tx.Prepare(
		"INSERT OR REPLACE INTO sync_caches (hash, cache_type, title, timestamp) VALUES (?, ?, ?, ?)")
	if err != nil {
		return 0, err
	}
	defer stmt.Close()

	count := 0

	// Negative caches
	if fileExists(negPath) {
		data, err := os.ReadFile(negPath)
		if err != nil {
			return 0, err
		}
		var negData map[string]NegativeCacheEntryJSON
		if err := json.Unmarshal(data, &negData); err == nil {
			for hash, entry := range negData {
				ts := entry.Timestamp
				if ts == "" {
					ts = time.Now().UTC().Format(time.RFC3339)
				}
				_, err := stmt.Exec(hash, "negative", "", ts)
				if err != nil {
					return 0, err
				}
				count++
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}

	return count, nil
}

// NegativeCacheEntryJSON matches the JSON format of no_mkv_hashes.json entries.
type NegativeCacheEntryJSON struct {
	Hash      string `json:"hash"`
	Timestamp string `json:"timestamp"`
}

// migrateEpisodes reads tv_episode_registry.json.
// Format: {"Show_S01E01": {"quality_score": 85, "hash": "...", "file_path": "...", "source": "...", "created": 1712400000}}
func (d *DB) migrateEpisodes(path string) (int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}

	var epData map[string]EpisodeEntryJSON
	if err := json.Unmarshal(data, &epData); err != nil {
		return 0, err
	}

	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM tv_episodes"); err != nil {
		return 0, fmt.Errorf("clear tv_episodes: %w", err)
	}

	stmt, err := tx.Prepare(
		"INSERT OR REPLACE INTO tv_episodes (episode_key, quality_score, hash, file_path, source, created) VALUES (?, ?, ?, ?, ?, ?)")
	if err != nil {
		return 0, err
	}
	defer stmt.Close()

	count := 0
	for key, entry := range epData {
		_, err := stmt.Exec(key, entry.QualityScore, entry.Hash, entry.FilePath, entry.Source, entry.Created)
		if err != nil {
			return 0, err
		}
		count++
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}

	return count, nil
}

// EpisodeEntryJSON matches the JSON format of tv_episode_registry.json entries.
type EpisodeEntryJSON struct {
	QualityScore int    `json:"quality_score"`
	Hash         string `json:"hash"`
	FilePath     string `json:"file_path"`
	Source       string `json:"source"`
	Created      int64  `json:"created"`
}
