package vfs

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cespare/xxhash/v2"
	"tiramisu/internal/metadb"
)

// V133: Deterministic Inode Mapping for Plex/SMB Stability
// V298: Sharded architecture to eliminate global lock contention.
// Generates stable inodes based on torrent content identity (infohash+index)
// instead of filename, ensuring Plex doesn't see "new files" after restarts.

const (
	// Namespace bits to avoid collisions between files and directories
	InodeFileMask = 0x7FFFFFFFFFFFFFFF // bit 63 = 0 for files
	InodeDirMask  = 0x8000000000000000 // bit 63 = 1 for directories

	// Special inodes
	InodeRoot = 1

	// Save interval
	InodeSaveInterval = 60 * time.Second
)

// InodeMap manages persistent content -> inode mapping
type InodeMap struct {
	shards    [32]*inodeShard
	shardMask uint64

	// Persistence
	dirty    int32 // V298: Atomic dirty flag
	stopChan chan struct{}
	stopOnce sync.Once
	saveMu   sync.Mutex // Serialize SaveToDisk
	db       *metadb.DB // V1.7.1: Optional SQLite backend

	// loadFailed: the DB could not be read, so the map in memory is not the saved one and
	// must not be written over it.
	loadFailed atomic.Bool

	// GC guard: the last large removal refused, and on how many runs in a row it was seen.
	pruneMu   sync.Mutex
	pruneSeen [2]int
	pruneRuns int

	// Statistics
	hits   int64
	misses int64

	logger Logger
}

type inodeShard struct {
	mu sync.RWMutex
	// Core mappings per shard
	fileMap     map[string]uint64 // "infohash:index" -> inode
	dirMap      map[string]uint64 // "/relative/path" -> inode
	nameMap     map[string]string // "/full/path/filename.mkv" -> "infohash:index"
	fastFileMap map[string]uint64 // "filename.mkv" -> inode
}

// Logger interface for compatibility
type Logger interface {
	Printf(format string, v ...interface{})
}

// NewInodeMap creates a new sharded inode map
func NewInodeMap(logger Logger) *InodeMap {
	im := &InodeMap{
		shardMask: 31,
		stopChan:  make(chan struct{}),
		logger:    &loggerWrapper{logger},
	}

	for i := range im.shards {
		im.shards[i] = &inodeShard{
			fileMap:     make(map[string]uint64),
			dirMap:      make(map[string]uint64),
			nameMap:     make(map[string]string),
			fastFileMap: make(map[string]uint64),
		}
	}

	// Pre-populate root inode in shard 0
	im.shards[0].dirMap["/"] = InodeRoot

	return im
}

// SetDB enables SQLite persistence for the inode map.
func (im *InodeMap) SetDB(db *metadb.DB) {
	im.db = db
}

// HasDB reports whether SQLite persistence is attached.
func (im *InodeMap) HasDB() bool {
	return im.db != nil
}

func (im *InodeMap) getShard(key string) *inodeShard {
	return im.shards[xxhash.Sum64String(key)&im.shardMask]
}

func (im *InodeMap) setDirty(isDirty bool) {
	if isDirty {
		atomic.StoreInt32(&im.dirty, 1)
	} else {
		atomic.StoreInt32(&im.dirty, 0)
	}
}

// IsDirty returns whether the map has unsaved changes
func (im *InodeMap) IsDirty() bool {
	return atomic.LoadInt32(&im.dirty) == 1
}

// loggerWrapper wraps the external logger
type loggerWrapper struct {
	l Logger
}

func (w *loggerWrapper) Printf(format string, v ...interface{}) {
	if w.l != nil {
		w.l.Printf(format, v...)
	}
}

// LoadFromDisk loads the inode map from the state DB and distributes entries across
// shards; without a DB (tests) the map starts empty.
func (im *InodeMap) LoadFromDisk() error {
	if im.db == nil {
		return nil
	}
	return im.loadFromDB()
}

// loadFromDB populates in-memory maps from SQLite.
func (im *InodeMap) loadFromDB() error {
	entries, err := im.db.LoadAll()
	if err != nil {
		im.loadFailed.Store(true)
		return fmt.Errorf("inodemap: load from DB: %w (saving is off until a restart, so the saved map stays as it is)", err)
	}
	im.loadFailed.Store(false)

	var totalFiles, totalDirs int
	for _, e := range entries {
		if e.Type == "file" {
			key := fmt.Sprintf("%s:%d", e.Infohash, e.FileIdx)
			sName := im.getShard(e.FullPath)
			sFile := im.getShard(key)
			sFast := im.getShard(e.Basename)

			sName.mu.Lock()
			sName.nameMap[e.FullPath] = key
			sName.mu.Unlock()

			sFile.mu.Lock()
			sFile.fileMap[key] = e.InodeValue
			sFile.mu.Unlock()

			sFast.mu.Lock()
			sFast.fastFileMap[e.Basename] = e.InodeValue
			sFast.mu.Unlock()

			totalFiles++
		} else if e.Type == "dir" {
			s := im.getShard(e.RelPath)
			s.mu.Lock()
			s.dirMap[e.RelPath] = e.InodeValue
			s.mu.Unlock()
			totalDirs++
		}
	}

	im.logger.Printf("InodeMap: Loaded %d files, %d dirs from StateDB", totalFiles, totalDirs)
	return nil
}

// SaveToDisk persists the inode map to the state DB; without a DB it stays in memory.
func (im *InodeMap) SaveToDisk() error {
	im.saveMu.Lock()
	defer im.saveMu.Unlock()
	if im.db == nil {
		return nil
	}
	return im.saveToDB()
}

// saveToDB writes all shard entries to SQLite in a single transaction.
// The shards are snapshotted first: the transaction must not run while holding a
// shard lock (SQL under RLock stalls AddFile), and taking a second shard RLock
// inside the first deadlocks when a path and its key land on the same shard.
func (im *InodeMap) saveToDB() error {
	if im.loadFailed.Load() {
		return errors.New("inodemap: not saved, the map was not loaded from the DB and would overwrite it")
	}
	nameMap := make(map[string]string) // fullPath -> "infohash:fileIdx"
	fileMap := make(map[string]uint64) // "infohash:fileIdx" -> inode
	dirMap := make(map[string]uint64)  // relPath -> inode
	for _, s := range im.shards {
		s.mu.RLock()
		for k, v := range s.nameMap {
			nameMap[k] = v
		}
		for k, v := range s.fileMap {
			fileMap[k] = v
		}
		for k, v := range s.dirMap {
			dirMap[k] = v
		}
		s.mu.RUnlock()
	}

	tx, err := im.db.SQL().Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Clear existing inodes before rewrite
	if _, err := tx.Exec("DELETE FROM inodes"); err != nil {
		return err
	}

	stmtFile, err := tx.Prepare(
		"INSERT OR REPLACE INTO inodes (type, infohash, file_idx, full_path, basename, inode_value) VALUES (?, ?, ?, ?, ?, ?)")
	if err != nil {
		return err
	}
	defer stmtFile.Close()

	stmtDir, err := tx.Prepare(
		"INSERT OR REPLACE INTO inodes (type, full_path, rel_path, basename, inode_value) VALUES (?, ?, ?, ?, ?)")
	if err != nil {
		return err
	}
	defer stmtDir.Close()

	fileCount := 0
	dirCount := 0

	// One row per path, not per content key: several paths can map to the same
	// "infohash:fileIdx", and keying the rewrite by content dropped all but one.
	for fullPath, key := range nameMap {
		infohash, fileIdx := splitInodeKey(key)
		inode, ok := fileMap[key]
		if !ok {
			inode = GenerateFileInode(infohash, fileIdx) // pure function of the key
		}
		if _, err := stmtFile.Exec("file", infohash, fileIdx, fullPath, pathBase(fullPath), int64(inode)); err != nil {
			return fmt.Errorf("inodemap: save file %s: %w", fullPath, err)
		}
		fileCount++
	}

	for relPath, inode := range dirMap {
		if _, err := stmtDir.Exec("dir", relPath, relPath, pathBase(relPath), int64(inode)); err != nil {
			return fmt.Errorf("inodemap: save dir %s: %w", relPath, err)
		}
		dirCount++
	}

	if err := tx.Commit(); err != nil {
		return err
	}

	im.setDirty(false)
	im.logger.Printf("InodeMap: Saved %d files, %d dirs to StateDB", fileCount, dirCount)
	return nil
}

// splitInodeKey splits an "infohash:index" map key. A key without a valid index
// degrades to 0 rather than being dropped.
func splitInodeKey(key string) (string, int) {
	parts := strings.SplitN(key, ":", 2)
	if len(parts) != 2 {
		return key, 0
	}
	idx, err := strconv.Atoi(parts[1])
	if err != nil {
		return parts[0], 0
	}
	return parts[0], idx
}

func (im *InodeMap) StartBackgroundSaver() {
	go func() {
		ticker := time.NewTicker(InodeSaveInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if im.IsDirty() {
					im.SaveToDisk()
				}
			case <-im.stopChan:
				if im.IsDirty() {
					im.SaveToDisk()
				}
				return
			}
		}
	}()
}

func (im *InodeMap) Stop() {
	im.stopOnce.Do(func() {
		close(im.stopChan)
		if im.IsDirty() {
			im.SaveToDisk()
		}
	})
}

func (im *InodeMap) AddFile(fullPath, infohash string, index int) uint64 {
	if infohash == "" {
		return 0
	}

	key := fmt.Sprintf("%s:%d", strings.ToLower(infohash), index)
	inode := GenerateFileInode(infohash, index)

	sName := im.getShard(fullPath)
	sFile := im.getShard(key)
	sFast := im.getShard(filepath.Base(fullPath))

	sName.mu.Lock()
	if existingKey, ok := sName.nameMap[fullPath]; ok && existingKey == key {
		sName.mu.Unlock()
		return inode
	}
	sName.nameMap[fullPath] = key
	sName.mu.Unlock()

	sFile.mu.Lock()
	sFile.fileMap[key] = inode
	sFile.mu.Unlock()

	sFast.mu.Lock()
	sFast.fastFileMap[filepath.Base(fullPath)] = inode
	sFast.mu.Unlock()

	im.setDirty(true)
	return inode
}

func (im *InodeMap) AddDir(relativePath string) uint64 {
	inode := GenerateDirInode(relativePath)
	s := im.getShard(relativePath)

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.dirMap[relativePath]; !ok {
		s.dirMap[relativePath] = inode
		im.setDirty(true)
	}
	return inode
}

func (im *InodeMap) GetFileInode(fullPath string) uint64 {
	sName := im.getShard(fullPath)
	sName.mu.RLock()
	key, ok := sName.nameMap[fullPath]
	sName.mu.RUnlock()

	if ok {
		sFile := im.getShard(key)
		sFile.mu.RLock()
		inode, ok2 := sFile.fileMap[key]
		sFile.mu.RUnlock()
		if ok2 {
			atomic.AddInt64(&im.hits, 1)
			return inode
		}
	}

	atomic.AddInt64(&im.misses, 1)
	return 0
}

func (im *InodeMap) GetFileInodeByName(filename string) uint64 {
	s := im.getShard(filename)
	s.mu.RLock()
	defer s.mu.RUnlock()

	if inode, ok := s.fastFileMap[filename]; ok {
		atomic.AddInt64(&im.hits, 1)
		return inode
	}
	atomic.AddInt64(&im.misses, 1)
	return 0
}

func (im *InodeMap) GetDirInode(relativePath string) uint64 {
	if relativePath == "/" || relativePath == "" {
		return InodeRoot
	}

	s := im.getShard(relativePath)
	s.mu.RLock()
	inode, ok := s.dirMap[relativePath]
	s.mu.RUnlock()

	if ok {
		return inode
	}
	return im.AddDir(relativePath)
}

func (im *InodeMap) RemoveFile(fullPath string) {
	sName := im.getShard(fullPath)
	sName.mu.Lock()
	key, ok := sName.nameMap[fullPath]
	if ok {
		delete(sName.nameMap, fullPath)
		sName.mu.Unlock()

		sFile := im.getShard(key)
		sFile.mu.Lock()
		targetInode := sFile.fileMap[key]
		delete(sFile.fileMap, key)
		sFile.mu.Unlock()

		filename := filepath.Base(fullPath)
		sFast := im.getShard(filename)
		sFast.mu.Lock()
		if currentInode, exists := sFast.fastFileMap[filename]; exists && currentInode == targetInode {
			delete(sFast.fastFileMap, filename)
		}
		sFast.mu.Unlock()

		im.setDirty(true)
	} else {
		sName.mu.Unlock()
	}
}

func (im *InodeMap) Stats() (files, dirs, hits, misses int64) {
	for _, s := range im.shards {
		s.mu.RLock()
		files += int64(len(s.fileMap))
		dirs += int64(len(s.dirMap))
		s.mu.RUnlock()
	}
	hits = atomic.LoadInt64(&im.hits)
	misses = atomic.LoadInt64(&im.misses)
	return
}

func (im *InodeMap) PruneMissing(foundFiles map[string]bool) int {
	var toRemove []string
	known := 0

	// Pass 1: Identify under read locks
	for _, s := range im.shards {
		s.mu.RLock()
		for fullPath := range s.nameMap {
			known++
			if !foundFiles[fullPath] {
				toRemove = append(toRemove, fullPath)
			}
		}
		s.mu.RUnlock()
	}

	// A source that shows none of the known files is a mount that is missing or not ready:
	// pruning would give every file a new inode once the map is saved. Never trusted. Less
	// than half is trusted only once the same view repeats on consecutive runs (a real
	// deletion), so the GC cannot stay off for good.
	if !im.pruneAllowed(known, len(toRemove)) {
		return 0
	}

	// Pass 2: Remove from in-memory maps
	for _, path := range toRemove {
		im.RemoveFile(path)
	}

	// Pass 3: Also remove from SQLite if available
	if im.db != nil && len(toRemove) > 0 {
		pruned, err := im.db.PruneMissing(foundFiles)
		if err != nil {
			im.logger.Printf("InodeMap: Warning - failed to prune from DB: %v", err)
		} else if pruned > 0 {
			im.logger.Printf("InodeMap GC: Pruned %d entries from StateDB", pruned)
		}
	}

	if len(toRemove) > 0 {
		im.setDirty(true)
		im.logger.Printf("InodeMap GC: Pruned %d ghost entries from memory", len(toRemove))
	}
	return len(toRemove)
}

// pruneTrustRuns is how many consecutive runs must see the same large removal before it is trusted.
const pruneTrustRuns = 3

func (im *InodeMap) pruneAllowed(known, removing int) bool {
	im.pruneMu.Lock()
	defer im.pruneMu.Unlock()
	if removing == 0 || removing*2 <= known {
		im.pruneSeen, im.pruneRuns = [2]int{}, 0
		return true
	}
	view := [2]int{known, removing}
	if known-removing > 0 && view == im.pruneSeen {
		im.pruneRuns++
	} else {
		if view != im.pruneSeen {
			im.logger.Printf("InodeMap GC: WARN skipped, %d of %d known files missing from the source (not mounted or not ready?)",
				removing, known)
		}
		im.pruneSeen, im.pruneRuns = view, 1
	}
	if known-removing > 0 && im.pruneRuns >= pruneTrustRuns {
		im.logger.Printf("InodeMap GC: the same %d of %d files missing on %d runs in a row, pruning them", removing, known, im.pruneRuns)
		im.pruneSeen, im.pruneRuns = [2]int{}, 0
		return true
	}
	return false
}

// --- Helper functions for extracting hash and index from URLs ---

func GenerateFileInode(infohash string, index int) uint64 {
	key := fmt.Sprintf("%s:%d", strings.ToLower(infohash), index)
	return xxhash.Sum64String(key) & InodeFileMask
}

func GenerateDirInode(relativePath string) uint64 {
	if relativePath == "/" || relativePath == "" {
		return InodeRoot
	}
	return xxhash.Sum64String(relativePath) | InodeDirMask
}

// pathBase returns the base name of a path (equivalent to filepath.Base).
func pathBase(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			return p[i+1:]
		}
	}
	return p
}

var (
	hashPattern  = regexp.MustCompile(`link=([a-fA-F0-9]{40})`)
	indexPattern = regexp.MustCompile(`index=(\d+)`)
)

// ExtractHashAndIndex extracts the torrent hash and file index from a stream URL
func ExtractHashAndIndex(url string) (string, int) {
	hash := ""
	index := 0

	if matches := hashPattern.FindStringSubmatch(url); len(matches) > 1 {
		hash = strings.ToLower(matches[1])
	}

	if matches := indexPattern.FindStringSubmatch(url); len(matches) > 1 {
		if idx, err := strconv.Atoi(matches[1]); err == nil {
			index = idx
		}
	}

	return hash, index
}
