package library

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tiramisu/internal/metadb"
)

type memoryEpisodeRegistry struct {
	entries map[string]metadb.EpisodeEntry
}

func newMemoryEpisodeRegistry() *memoryEpisodeRegistry {
	return &memoryEpisodeRegistry{entries: map[string]metadb.EpisodeEntry{}}
}

func (r *memoryEpisodeRegistry) UpsertEpisode(key string, entry metadb.EpisodeEntry) error {
	r.entries[key] = entry
	return nil
}

func (r *memoryEpisodeRegistry) GetEpisode(key string) (*metadb.EpisodeEntry, bool, error) {
	entry, ok := r.entries[key]
	if !ok {
		return nil, false, nil
	}
	copy := entry
	return &copy, true, nil
}

func (r *memoryEpisodeRegistry) DeleteEpisode(key string) error {
	delete(r.entries, key)
	return nil
}

func (r *memoryEpisodeRegistry) EpisodesByFilePath(path string) ([]metadb.EpisodeEntry, error) {
	var out []metadb.EpisodeEntry
	for _, entry := range r.entries {
		if entry.FilePath == path {
			out = append(out, entry)
		}
	}
	return out, nil
}

type memoryGoStorm struct {
	hash  string
	files []FileStat
}

func (g *memoryGoStorm) AddTorrent(context.Context, string, string) (string, error) {
	return g.hash, nil
}

func (g *memoryGoStorm) GetTorrentInfo(context.Context, string, int) (*TorrentStats, error) {
	return &TorrentStats{Hash: g.hash, FileStats: g.files}, nil
}

func (g *memoryGoStorm) RemoveTorrent(context.Context, string) error { return nil }

func (g *memoryGoStorm) ListTorrentRefs(context.Context) ([]TorrentRef, error) {
	return nil, nil
}

func TestReplacedEpisodeSchedulesFullRefresh(t *testing.T) {
	tvDir := t.TempDir()
	registry := newMemoryEpisodeRegistry()
	oldHash := strings.Repeat("a", 40)
	newHash := strings.Repeat("b", 40)
	title := "Show"
	firstAir := "2020-01-01"
	key := EpisodeKey(title, 1, 1)
	oldPath := filepath.Join(tvDir, "Old Folder", "Season.01", "Show_S01E01_aaaaaaaa.mkv")
	if err := WriteStub(oldPath, "http://engine/stream?link="+oldHash+"&index=1&play", 1024, "magnet:?xt=urn:btih:"+oldHash, ""); err != nil {
		t.Fatal(err)
	}
	registry.entries[key] = metadb.EpisodeEntry{
		EpisodeKey: key,
		Hash:       oldHash,
		FilePath:   oldPath,
		Source:     "sync",
		Created:    time.Now().Unix(),
	}

	fake := newFakeMediaServer()
	manager := New(Config{
		TVDir:        tvDir,
		Registry:     registry,
		GoStorm:      &memoryGoStorm{hash: newHash, files: []FileStat{{ID: 1, Path: "Show.S01E01.mkv", Length: 124}}},
		GoStormURL:   "http://engine",
		MediaServer:  fake,
		RefreshDelay: 20 * time.Millisecond,
		Logger:       log.New(io.Discard, "", 0),
	})
	if _, err := manager.Add(context.Background(), AddRequest{
		Type: "tv", Hash: newHash, Title: title, FirstAirDate: firstAir, Season: 1,
	}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("replaced stub still exists: %v", err)
	}
	newPath := filepath.Join(tvDir, ShowFolderName(title, firstAir), "Season.01", EpisodeFilename(title, 1, 1, newHash[:8]))
	if _, err := os.Stat(newPath); err != nil {
		t.Fatalf("new stub missing: %v", err)
	}
	waitRefresh(t, "full refresh for replaced episode", func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return fake.full == 1
	})
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.updates) != 0 || fake.full != 1 {
		t.Fatalf("updates=%#v full=%d, want full refresh only", fake.updates, fake.full)
	}
}
