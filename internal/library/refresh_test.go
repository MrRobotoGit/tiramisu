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
	mu            sync.Mutex
	updates       [][]string
	full          int
	updateErr     error
	blockUpdate   bool
	updateCtxErr  error
	refreshCtxErr error
}

func newFakeMediaServer() *fakeMediaServer {
	return &fakeMediaServer{}
}

func (f *fakeMediaServer) RefreshLibrary(ctx context.Context, _ int) error {
	f.mu.Lock()
	f.full++
	f.refreshCtxErr = ctx.Err()
	f.mu.Unlock()
	return nil
}

func (f *fakeMediaServer) UpdatePaths(ctx context.Context, paths []string) error {
	if f.blockUpdate {
		<-ctx.Done()
	}
	f.mu.Lock()
	f.updates = append(f.updates, append([]string(nil), paths...))
	f.updateCtxErr = ctx.Err()
	err := f.updateErr
	if f.blockUpdate {
		err = ctx.Err()
	}
	f.mu.Unlock()
	return err
}

func waitRefresh(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("refresh not reached: %s", what)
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
	waitRefresh(t, "targeted refresh", func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return len(fake.updates) == 1
	})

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
	waitRefresh(t, "full refresh", func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return fake.full == 1
	})

	failing := newFakeMediaServer()
	failing.updateErr = errors.New("404")
	failingManager := newRefreshManager(failing)
	failingManager.scheduleRefresh(0, "movies/A.mkv")
	waitRefresh(t, "failed update followed by full fallback", func() bool {
		failing.mu.Lock()
		defer failing.mu.Unlock()
		return len(failing.updates) == 1 && failing.full == 1
	})
	failing.mu.Lock()
	updates, full = failing.updates, failing.full
	failing.mu.Unlock()
	if len(updates) != 1 || full != 1 {
		t.Fatalf("updates=%#v full=%d", updates, full)
	}
}

func TestRefreshFallbackGetsItsOwnTimeout(t *testing.T) {
	previous := refreshRequestTimeout
	refreshRequestTimeout = 25 * time.Millisecond
	defer func() { refreshRequestTimeout = previous }()

	fake := newFakeMediaServer()
	fake.blockUpdate = true
	manager := newRefreshManager(fake)
	manager.scheduleRefresh(0, "movies/A.mkv")
	waitRefresh(t, "full refresh after update timeout", func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return fake.full == 1
	})

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.updateCtxErr != context.DeadlineExceeded {
		t.Fatalf("targeted update context error = %v, want deadline exceeded", fake.updateCtxErr)
	}
	if fake.refreshCtxErr != nil {
		t.Fatalf("fallback refresh received an expired context: %v", fake.refreshCtxErr)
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
