// Package fetchcache keeps indexer answers for a few minutes, for the requests that ask
// for it: a search from the Library page run again with other filters reads them back
// instead of querying the indexers a second time. The sync never asks, so it always
// sees fresh answers.
package fetchcache

import (
	"context"
	"sync"
	"time"
)

const (
	ttl        = 15 * time.Minute
	maxEntries = 200
)

type ctxKey struct{}

// With marks ctx: fetches made with it read and fill the cache.
func With(ctx context.Context) context.Context { return context.WithValue(ctx, ctxKey{}, true) }

func enabled(ctx context.Context) bool { v, _ := ctx.Value(ctxKey{}).(bool); return v }

type entry struct {
	at  time.Time
	val any
}

var (
	mu      sync.Mutex
	entries = map[string]entry{}
)

// Get returns the value stored under key when ctx asks for the cache and it is fresh.
func Get[T any](ctx context.Context, key string) (T, bool) {
	var zero T
	if !enabled(ctx) {
		return zero, false
	}
	mu.Lock()
	defer mu.Unlock()
	e, ok := entries[key]
	if !ok || time.Since(e.at) > ttl {
		return zero, false
	}
	v, ok := e.val.(T)
	return v, ok
}

// Put stores val under key when ctx asks for the cache; only complete answers belong here.
func Put(ctx context.Context, key string, val any) {
	if !enabled(ctx) {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	now := time.Now()
	if len(entries) >= maxEntries {
		for k, e := range entries {
			if now.Sub(e.at) > ttl {
				delete(entries, k)
			}
		}
		for k := range entries { // still full: drop any one
			if len(entries) < maxEntries {
				break
			}
			delete(entries, k)
		}
	}
	entries[key] = entry{at: now, val: val}
}
