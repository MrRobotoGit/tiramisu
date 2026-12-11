// Package playctl applies the engine effects of a confirmed playback start or stop: friends
// session, torrent priority, aggressive mode, pump, shield, tail fill and expiry.
package playctl

import "path/filepath"

// Deps are the engine operations a Controller drives; every field is required.
type Deps struct {
	Logf         func(format string, args ...any)
	Friends      func(hash, path, source string, on bool) // opens or closes the friends session
	Priority     func(hash string, on bool) bool          // false when the torrent is not in RAM
	Aggressive   func(hash string, on bool, masterLimit int)
	Limit        func() int             // master concurrency limit for aggressive mode
	StopPumps    func(path string) bool // true when a pump was running
	ResetShield  func(hash string)
	EnsureTail   func(path string)            // fetches the rest of the tail window
	KeepPriority func(hash, path string) bool // another file of hash is still being read
	Expire       func(hash string)            // starts the torrent's 30s expiry grace
}

// Controller performs the start and stop effects in the order the Plex webhook always has.
// The caller updates its PlaybackState (healthy, stopped) before calling it.
type Controller struct{ d Deps }

func New(d Deps) *Controller { return &Controller{d: d} }

// Start opens the playback session of path; source names who confirmed it ("webhook", "app").
func (c *Controller) Start(hash, path, source string) {
	c.d.Friends(hash, path, source, true)
	if hash == "" || !c.d.Priority(hash, true) {
		return
	}
	c.d.Aggressive(hash, true, c.d.Limit())
	c.d.Logf("[PLEX] High Priority + Aggressive Mode for: %s", hash)
}

// Stop closes the playback session of path. Priority stays on while a sibling file of the
// same torrent is still read (season packs share the hash).
func (c *Controller) Stop(hash, path string) {
	c.d.Friends(hash, path, "", false)
	if c.d.StopPumps(path) {
		c.d.Logf("[PLEX] STOP: force-terminated pump for %s", filepath.Base(path))
	}
	c.d.ResetShield(hash)
	c.d.Logf("[AdaptiveShield] Shield reset on media.stop")
	// With the pump gone, tail requests no longer compete with the download front.
	c.d.EnsureTail(path)
	if c.d.KeepPriority(hash, path) || !c.d.Priority(hash, false) {
		return
	}
	c.d.Aggressive(hash, false, 0)
	c.d.Expire(hash)
	c.d.Logf("[PLEX] STOP detected. Grace period 30s for: %s", hash)
}
