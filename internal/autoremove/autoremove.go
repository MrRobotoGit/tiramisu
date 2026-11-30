// Package autoremove blacklists and releases the torrent behind a deleted library stub.
package autoremove

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"tiramisu/internal/bridge"
	"tiramisu/internal/library"
	"tiramisu/internal/vfs"
)

// Remover blacklists and releases the torrent behind a stub, reading the hash from the stub.
type Remover struct {
	nativeBridge *bridge.NativeClient // V160: Native Bridge
	logger       *log.Logger
	hashPattern  *regexp.Regexp // Still useful for fallback
	// release is the library's single release point (ReleaseIfUnused), set once it exists.
	release func(ctx context.Context, hash string) (bool, error)
	deps    Deps
}

// Blacklist stores the releases kept out for good.
type Blacklist interface {
	AddBlacklist(hash, title, squeezed string) (added bool, err error)
}

// Deps is what the remover reads from the rest of the process.
type Deps struct {
	Blacklist     Blacklist                    // the state DB
	AudioRegistry func() library.AudioRegistry // audio projections that may still use a torrent
	ClearNegative func(hash string)            // forget the sync's negative cache for hash
}

// SetRelease routes torrent removal through the library, which also checks the other
// stubs and tv_episodes rows: one episode of a season pack must not take the pack.
func (tr *Remover) SetRelease(fn func(ctx context.Context, hash string) (bool, error)) {
	tr.release = fn
}

// New returns a remover over the engine bridge.
func New(nativeBridge *bridge.NativeClient, logger *log.Logger, deps Deps) *Remover {
	if deps.Blacklist == nil || deps.AudioRegistry == nil || deps.ClearNegative == nil {
		panic("autoremove: every Deps field is required")
	}
	return &Remover{
		deps:         deps,
		nativeBridge: nativeBridge,
		logger:       logger,
		hashPattern:  regexp.MustCompile(`(?i)([a-f0-9]{40})`),
	}
}

// IdentifyAndBlacklist extracts the hash from a stub and blacklists it. The torrent is
// released by ReleaseHash once the stub and its registry rows are gone.
// blacklisted reports whether the release really reached the blacklist.
func (tr *Remover) IdentifyAndBlacklist(fullPath string) (hash string, blacklisted bool, err error) {
	filename := filepath.Base(fullPath)
	title := tr.DeriveTitleFromPath(fullPath)

	// V271: Extract hash from filename suffix FIRST (zero I/O, no FUSE access).
	// Previously read the file content first, which could deadlock if the file
	// was being streamed via FUSE (smbd holds read lock → Unlink blocks).
	var fullHash string
	suffixPattern := regexp.MustCompile(`(?i)_([a-f0-9]{8})\.mkv$`)
	if matches := suffixPattern.FindStringSubmatch(filename); len(matches) > 1 {
		fullHash, _, _ = tr.findFullHashBySuffix(matches[1])
	}

	// Fallback: read hash from file content (only if suffix lookup failed)
	if fullHash == "" {
		fullHash = tr.extractHashFromFile(fullPath)
	}

	// CRITICAL FIX: Ensure hash is valid and 40 chars before proceeding
	fullHash = strings.ToLower(fullHash)
	if len(fullHash) != 40 {
		return "", false, fmt.Errorf("invalid or missing hash (%s) for: %s", fullHash, filename)
	}

	tr.logger.Printf("AutoRemove: identified hash %s for %s", fullHash[:8], title)

	// 2. ALWAYS add to blacklist (FASE 5.1)
	blacklisted = true
	if err := tr.AddToBlacklist(fullHash, title); err != nil {
		blacklisted = false
		tr.logger.Printf("AutoRemove: WARNING: %s not blacklisted, the sync may add it back: %v", fullHash[:8], err)
	}

	return fullHash, blacklisted, nil
}

// ReleaseHash removes the torrent when nothing references it any more.
func (tr *Remover) ReleaseHash(hash string) (bool, error) {
	if tr.release != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return tr.release(ctx, hash) // the library's OnRelease cleans the SSD warmup files
	}
	return tr.removeTorrent(hash)
}

// extractHashFromFile reads the virtual mkv to get the hash.
// Supports both JSON (new) and line-based (legacy) formats.
func (tr *Remover) extractHashFromFile(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	content := string(data)
	trimmed := strings.TrimSpace(content)

	// Detect JSON format
	if strings.HasPrefix(trimmed, "{") {
		var j vfs.MkvJSON
		if err := json.Unmarshal([]byte(content), &j); err != nil {
			return ""
		}
		match := tr.hashPattern.FindString(j.URL)
		return strings.ToLower(match)
	}

	// Legacy line-based: read first line and extract hash
	scanner := bufio.NewScanner(strings.NewReader(content))
	if scanner.Scan() {
		line := scanner.Text()
		match := tr.hashPattern.FindString(line)
		return strings.ToLower(match)
	}
	return ""
}

// DeriveTitleFromPath gets the show or movie name from the directory structure
func (tr *Remover) DeriveTitleFromPath(path string) string {
	// Example: /mnt/torrserver/tv/9-1-1_Nashville (2025)/Season.01/file.mkv
	// We want "9-1-1_Nashville (2025)"
	parts := strings.Split(filepath.Dir(path), string(os.PathSeparator))

	// Default to filename if path is shallow
	if len(parts) < 2 {
		return filepath.Base(path)
	}

	// If it's a TV show (contains "Season.XX"), take the parent
	lastDir := parts[len(parts)-1]
	if strings.HasPrefix(lastDir, "Season.") && len(parts) >= 2 {
		return parts[len(parts)-2]
	}

	return lastDir
}

// AddToBlacklist keeps hash out for good; a title also keeps out every release of it.
func (tr *Remover) AddToBlacklist(hash, title string) error {
	hash = strings.ToLower(hash) // readers look the hash up lowercased
	added, err := tr.deps.Blacklist.AddBlacklist(hash, title, squeezeTitle(title))
	if err != nil {
		return fmt.Errorf("blacklist %s: %w", hash, err)
	}
	if added {
		tr.logger.Printf("BLACKLISTED: %s (%s)", hash[:min(8, len(hash))], title)
	}
	return nil
}

var (
	reBlacklistYear     = regexp.MustCompile(`\(?\d{4}\)?`)
	reBlacklistNonAlnum = regexp.MustCompile(`[^a-z0-9]`)
)

// squeezeTitle is the title as the blacklist matches it: lowercase, no year, letters and
// digits only ("Grey's Anatomy" -> "greysanatomy", "9-1-1" -> "911").
func squeezeTitle(title string) string {
	t := strings.ToLower(title)
	t = strings.ReplaceAll(t, "_", " ")
	t = strings.ReplaceAll(t, ".", " ")
	t = reBlacklistYear.ReplaceAllString(t, "")
	return reBlacklistNonAlnum.ReplaceAllString(t, "")
}

// findFullHashBySuffix (Fallback logic)
func (tr *Remover) findFullHashBySuffix(suffix string) (string, string, error) {
	// Use Native Bridge to list torrents (O(N) operation but in-memory so fast)
	torrents, err := tr.nativeBridge.ListTorrents()
	if err != nil {
		return "", "", err
	}

	for _, t := range torrents {
		if strings.HasSuffix(strings.ToLower(t.Hash), strings.ToLower(suffix)) {
			return t.Hash, t.Title, nil
		}
	}
	return "", "", nil
}

// removeTorrent calls the Tentacle API to remove a torrent
func (tr *Remover) removeTorrent(hash string) (bool, error) {
	// Unlinking a video stub must not take a torrent an audio projection is still
	// projected from: audio lives in the registry, not as a file under the video
	// directories, so nothing above this point can see it. Fails closed.
	registry := tr.deps.AudioRegistry()
	allowed, err := library.MayDropTorrent(registry, hash)
	if err != nil {
		tr.logger.Printf("AutoRemove: keeping torrent %s, cannot check its audio projections: %v", hash[:8], err)
		return false, nil
	}
	if !allowed {
		tr.logger.Printf("AutoRemove: keeping torrent %s, an audio projection still references it", hash[:8])
		return false, nil
	}

	// Use Native Bridge to remove torrent
	if err := tr.nativeBridge.RemoveTorrent(hash); err != nil {
		return false, err
	}

	tr.deps.ClearNegative(hash)
	return true, nil
}

// BlacklistHash keeps one release out without blacklisting its title: the show or film stays
// wanted, another release of it may come. Safe on a nil Remover.
func (tr *Remover) BlacklistHash(hash string) error {
	if tr == nil {
		return fmt.Errorf("the torrent remover is not running")
	}
	return tr.AddToBlacklist(hash, "")
}
