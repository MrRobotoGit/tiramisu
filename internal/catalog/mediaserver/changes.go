package mediaserver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const changesTimeout = 2 * time.Minute

// SettleDelay lets a stub written just now reach the media server's own mount.
// A variable for the tests.
var SettleDelay = 15 * time.Second

// ChangeNotifier is implemented by servers that can be told which files changed.
type ChangeNotifier interface {
	UpdateChanges(ctx context.Context, created, removed []string) error
}

// Changes collects the stubs a sync wrote and removed. They stay pending until a refresh
// succeeds, so a stopped run hands its own to the next one. The zero value is ready to use.
type Changes struct {
	mu     sync.Mutex
	paths  map[string]change // by path relative to the library root, "movies/a.mkv"
	synced bool              // a full scan has succeeded since the process started
}

type change struct {
	abs     string
	created bool
}

// Created records a stub written under the library folder dir.
func (c *Changes) Created(dir, path string) { c.record(dir, path, true) }

// Removed records a stub or folder deleted under the library folder dir.
func (c *Changes) Removed(dir, path string) { c.record(dir, path, false) }

func (c *Changes) record(dir, path string, created bool) {
	rel, err := filepath.Rel(dir, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.paths == nil {
		c.paths = map[string]change{}
	}
	c.paths[filepath.ToSlash(filepath.Join(filepath.Base(dir), rel))] = change{path, created}
}

func (c *Changes) take() map[string]change {
	c.mu.Lock()
	defer c.mu.Unlock()
	taken := c.paths
	c.paths = nil
	return taken
}

func (c *Changes) restore(taken map[string]change) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.paths == nil {
		c.paths = map[string]change{}
	}
	for p, ch := range taken {
		if _, newer := c.paths[p]; !newer {
			c.paths[p] = ch
		}
	}
}

// fullScan refreshes the library and, when that fails, keeps the changes for the next run.
func (c *Changes) fullScan(ctx context.Context, client Client, section int, taken map[string]change) error {
	if err := client.RefreshLibrary(context.WithoutCancel(ctx), section); err != nil {
		c.restore(taken)
		return err
	}
	c.mu.Lock()
	c.synced = true
	c.mu.Unlock()
	return nil
}

func (c *Changes) scanned() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.synced
}

// Refresh reports the collected changes, falling back to a library refresh when that fails.
// A server that cannot take single paths gets the library refresh when scan is true. So does
// the first scan after a start: changes pending when the process stopped are not on record.
// ctx only cuts the settle delay short: a stop request must not lose the notification.
func (c *Changes) Refresh(ctx context.Context, client Client, section int, scan bool, logf func(string, ...any)) error {
	taken := c.take()
	notifier, ok := client.(ChangeNotifier)
	if !ok {
		if !scan {
			return nil
		}
		return client.RefreshLibrary(context.WithoutCancel(ctx), section)
	}
	if j, ok := client.(*JellyfinClient); ok && !j.configured() {
		return nil
	}
	var created, removed []string
	for p, ch := range taken {
		// Removed since by the Library API or an unlink, which do not report here.
		if _, err := os.Stat(ch.abs); ch.created && !os.IsNotExist(err) {
			created = append(created, p)
		} else {
			removed = append(removed, p)
		}
	}
	if len(created) > 0 {
		select {
		case <-ctx.Done():
		case <-time.After(SettleDelay):
		}
	}
	if scan && !c.scanned() {
		return c.fullScan(ctx, client, section, taken)
	}
	if len(taken) == 0 {
		return nil
	}
	reqCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), changesTimeout)
	err := notifier.UpdateChanges(reqCtx, created, removed)
	cancel()
	if err == nil {
		logf("Media server told of %d new and %d removed path(s)", len(created), len(removed))
		return nil
	}
	logf("Warning: targeted media server refresh failed: %v; falling back to a full scan", err)
	return c.fullScan(ctx, client, section, taken)
}
