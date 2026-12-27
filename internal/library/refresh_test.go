package library

import (
	"context"
	"errors"
	"io"
	"log"
	"sort"
	"sync"
	"testing"
	"time"
)

type fakeMediaServer struct {
	mu        sync.Mutex
	updates   [][]string
	full      int
	updateErr error
	calls     chan struct{}
}

func newFakeMediaServer() *fakeMediaServer {
	return &fakeMediaServer{calls: make(chan struct{}, 10)}
}

func (f *fakeMediaServer) RefreshLibrary(context.Context, int) error {
	f.mu.Lock()
	f.full++
	f.mu.Unlock()
	f.calls <- struct{}{}
	return nil
}

func (f *fakeMediaServer) UpdatePaths(_ context.Context, paths []string) error {
	f.mu.Lock()
	f.updates = append(f.updates, append([]string(nil), paths...))
	f.mu.Unlock()
	f.calls <- struct{}{}
	return f.updateErr
}

func waitRefreshCall(t *testing.T, f *fakeMediaServer) {
	t.Helper()
	select {
	case <-f.calls:
	case <-time.After(2 * time.Second):
		t.Fatal("refresh not called")
	}
}

func newRefreshManager(f *fakeMediaServer) *Manager {
	return New(Config{
		MediaServer:  f,
		RefreshDelay: 20 * time.Millisecond,
		Logger:       log.New(io.Discard, "", 0),
	})
}

func TestScheduleRefreshTargetsPathsAndFallsBack(t *testing.T) {
	fake := newFakeMediaServer()
	manager := newRefreshManager(fake)
	manager.scheduleRefresh(0, "movies/A.mkv")
	manager.scheduleRefresh(0, "movies/B.mkv", "movies/A.mkv")
	waitRefreshCall(t, fake)

	fake.mu.Lock()
	updates, full := append([][]string(nil), fake.updates...), fake.full
	fake.mu.Unlock()
	if full != 0 || len(updates) != 1 {
		t.Fatalf("updates=%#v full=%d", updates, full)
	}
	sort.Strings(updates[0])
	if len(updates[0]) != 2 || updates[0][0] != "movies/A.mkv" || updates[0][1] != "movies/B.mkv" {
		t.Fatalf("targeted paths = %#v", updates[0])
	}

	manager.scheduleRefresh(0)
	waitRefreshCall(t, fake)
	fake.mu.Lock()
	full = fake.full
	fake.mu.Unlock()
	if full != 1 {
		t.Fatalf("full scans = %d, want 1", full)
	}

	failing := &fakeMediaServer{updateErr: errors.New("404"), calls: make(chan struct{}, 10)}
	failingManager := newRefreshManager(failing)
	failingManager.scheduleRefresh(0, "movies/A.mkv")
	waitRefreshCall(t, failing)
	failing.mu.Lock()
	updates, full = failing.updates, failing.full
	failing.mu.Unlock()
	if len(updates) != 1 || full != 1 {
		t.Fatalf("updates=%#v full=%d", updates, full)
	}
}

func TestMediaPathsFromAddedFiles(t *testing.T) {
	got := mediaPaths([]AddedFile{
		{Path: "/mnt/real/movies/A.mkv", FusePath: "movies/A.mkv"},
		{Path: "/mnt/real/tv/Show/S01E01.mkv", FusePath: "tv/Show/S01E01.mkv"},
		{},
	})
	if len(got) != 2 || got[0] != "movies/A.mkv" || got[1] != "tv/Show/S01E01.mkv" {
		t.Fatalf("mediaPaths = %#v", got)
	}
}
