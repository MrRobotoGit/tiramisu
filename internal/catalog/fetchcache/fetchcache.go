// Package fetchcache keeps indexer answers for a few minutes, for the requests that ask
// for it: a search from the Library page run again with other filters reads them back
// instead of querying the indexers a second time. The sync never asks, so it always
// sees fresh answers.
package fetchcache

import (
	"context"
	"errors"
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

// Do returns the fresh value under key, or runs fetch once for every caller asking for key at
// the same time; waiters get its answer, cacheable or not, and only a cacheable one is stored.
// shareable reports whether the answer was a cacheable one. Without the cache it runs fetch.
func Do[T any](ctx context.Context, key string, fetch func() (T, bool, error)) (val T, shareable bool, err error) {
	if !enabled(ctx) {
		return fetch()
	}
	if v, ok := Get[T](ctx, key); ok {
		return v, true, nil
	}
	mu.Lock()
	if c, ok := inflight[key]; ok {
		mu.Unlock()
		select {
		case <-c.done:
		case <-ctx.Done():
			var zero T
			return zero, false, ctx.Err()
		}
		if v, ok := c.val.(T); ok && c.err == nil {
			return v, c.cacheable, nil
		}
		return fetch() // the shared fetch failed: try on our own
	}
	c := &call{done: make(chan struct{}), err: errAborted}
	inflight[key] = c
	mu.Unlock()
	defer func() { // also on a panic, so the key is never left waiting
		if c.err == nil && c.cacheable {
			Put(ctx, key, c.val)
		}
		mu.Lock()
		delete(inflight, key)
		mu.Unlock()
		close(c.done)
	}()
	val, shareable, err = fetch()
	c.val, c.cacheable, c.err = val, shareable, err
	return val, shareable, err
}

type call struct {
	done      chan struct{}
	val       any
	cacheable bool
	err       error
}

var (
	inflight   = map[string]*call{}
	errAborted = errors.New("shared fetch aborted")
)

// Put stores val under key when ctx asks for the cache; only complete answers belong here.
func Put(ctx context.Context, key string, val any) {
	if !enabled(ctx) {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	now := time.Now()
	for k, e := range entries { // expired answers go at once, not only when the map is full
		if now.Sub(e.at) > ttl {
			delete(entries, k)
		}
	}
	if len(entries) >= maxEntries {
		for k := range entries { // still full: drop any one
			if len(entries) < maxEntries {
				break
			}
			delete(entries, k)
		}
	}
	entries[key] = entry{at: now, val: val}
}
