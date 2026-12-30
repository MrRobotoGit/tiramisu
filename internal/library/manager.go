package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tiramisu/internal/metadb"
)

const (
	defaultMetadataWait = 60
	maxMetadataWait     = 300
)

var reInfoHash = regexp.MustCompile(`^[a-f0-9]{40}$|^[a-z2-7]{32}$`)

// EpisodeRegistry is the subset of the state DB the manager writes to. A TV stub that
// is not registered is deleted by the next TV sync as orphaned, so this is required for
// TV adds.
type EpisodeRegistry interface {
	UpsertEpisode(key string, entry metadb.EpisodeEntry) error
	GetEpisode(key string) (*metadb.EpisodeEntry, bool, error)
	DeleteEpisode(key string) error
	EpisodesByFilePath(path string) ([]metadb.EpisodeEntry, error)
}

// Config wires the manager to the on-disk layout and the engine.
type Config struct {
	MoviesDir  string
	TVDir      string
	GoStormURL string
	GoStorm    GoStorm
	Registry   EpisodeRegistry
	// ReadRange reads a torrent file in-process (cue splitting): the bridge's ReadRange.
	ReadRange func(ctx context.Context, hash string, index int, off int64, p []byte) (int, error)
	// InvalidatePath, when set, drops the FUSE layer's cached state for a removed stub.
	InvalidatePath func(string)
	// Blacklist, when set, records a removed release the way the FUSE unlink handler
	// does, so the sync engines do not add it back. Called only when the caller asks.
	Blacklist func(path, hash string) error
	// Gaps, when set, reports the episodes the reaper removed and has not been able to
	// replace. Read-only: what to do about a hole is a decision for the client, which
	// can ask the user; the engine only says which ones are open.
	Gaps   func() ([]Gap, error)
	Logger *log.Logger
	// MediaServer, when set, is asked to rescan the section a stub was added to or
	// removed from. MovieSection and TVSection are its library ids.
	MediaServer  MediaServer
	MovieSection int
	TVSection    int
	// MusicSection is the music library id: an audio add or removal is invisible to
	// the media server until it rescans, like a stub. 0 leaves Plex alone.
	MusicSection int
	// RefreshDelay is how long refreshes are coalesced for; 0 means the default.
	RefreshDelay time.Duration
	// AudioRegistry, when set, is asked whether an audio projection still
	// references a torrent before it is dropped. An audio projection is a registry
	// row rather than a stub under the media directories, so the filesystem scan
	// cannot see it.
	AudioRegistry AudioRegistry
	// AudioRoot is the physical directory holding the audio section roots.
	AudioRoot string
	// AudioProjections is the registry an audio add stages, commits and rolls
	// back through. *metadb.DB satisfies it.
	AudioProjections AudioProjectionRegistry
	// PublishAudioPath, when set, adds a committed batch of projections to the
	// namespace the VFS dispatches on, in one update so a Readdir cannot see half an
	// album. Without it the projections are invisible until reconciliation.
	PublishAudioPath func([]AudioProjection)
	// AudioRemoval is the removal half of the projection registry: claiming a row,
	// forgetting it and counting references. *metadb.DB satisfies it; it is separate
	// from AudioProjections so read-only seams stay minimal.
	AudioRemoval AudioRemovalRegistry
	// UnpublishAudioPath, when set, drops a removed projection from the namespace the
	// VFS dispatches on, before its stub is unlinked.
	UnpublishAudioPath func(AudioProjection)
	// OnRelease, when set, runs after ReleaseIfUnused removed a torrent (SSD warmup files).
	OnRelease func(hash string)
	// ActiveSession, when set, reports whether a hash has an open playback session.
	// The list exposes it so a reaper can skip an album that is being listened to.
	ActiveSession func(hash string) bool
	// Diagnostics, when set, is what the read-only consistency check reads. *metadb.DB satisfies it.
	Diagnostics DiagnosticsDB
	// RowFiles, when set, lists the files of a stored torrent without hydrating it (Mirror).
	RowFiles func(hash string) ([]FileStat, bool)
	// LibraryMaster, when set, names the friend this node's video library comes from ("" none).
	LibraryMaster func() string
}

// Manager adds and removes library entries on behalf of external clients: it does what
// the sync engines do for one title, without any of the discovery.
type Manager struct {
	cfg Config

	mu        sync.Mutex
	hashLocks *keyLocks // one lock per info hash
	showLocks *keyLocks // one per show: exclusive for packs, shared for single episodes

	refreshes map[int]*refreshState

	diagMu   sync.Mutex // one consistency check at a time
	lastDiag atomic.Pointer[Diagnosis]
}

func New(cfg Config) *Manager {
	if cfg.Logger == nil {
		cfg.Logger = log.New(os.Stdout, "", log.LstdFlags)
	}
	cfg.GoStormURL = strings.TrimRight(cfg.GoStormURL, "/")
	return &Manager{cfg: cfg, hashLocks: newKeyLocks(), showLocks: newKeyLocks()}
}

// Error carries the HTTP status the handler should answer with.
type Error struct {
	Status  int
	Message string
	// Err is an optional sentinel a caller can route on with errors.Is, while
	// Status stays what a client is told.
	Err error
}

func (e *Error) Error() string { return e.Message }

// Unwrap lets one value carry both an HTTP status and a sentinel, so a caller
// can route on errors.Is while a client still gets a status.
func (e *Error) Unwrap() error { return e.Err }

func errf(status int, format string, args ...interface{}) *Error {
	return &Error{Status: status, Message: fmt.Sprintf(format, args...)}
}

// AddRequest describes one title to file into the library. Either Hash or Magnet is
// required; everything else shapes the filename and the stub.
type AddRequest struct {
	Type         string `json:"type"` // "movie" (default) or "tv"
	Hash         string `json:"hash"`
	Magnet       string `json:"magnet"`
	Title        string `json:"title"`
	ReleaseTitle string `json:"release_title"`
	ReleaseDate  string `json:"release_date"`
	Year         int    `json:"year"`
	// IMDB is written into a movie stub. Episode stubs carry none: see addEpisodes.
	IMDB string `json:"imdb"`
	// Is4K overrides the resolution read out of ReleaseTitle.
	Is4K    *bool `json:"is_4k"`
	Season  int   `json:"season"`
	Episode int   `json:"episode"` // 0 with Season set means "season pack"
	// SeasonEpisodeCounts caps season-less anime numbers against TMDB's episode
	// count, so "Show - 25" requested as season 2 is refused rather than filed as
	// S02E25. Optional; 0 or missing leaves the number uncapped.
	SeasonEpisodeCounts map[int]int `json:"season_episode_counts,omitempty"`
	SeasonEpisodeCount  int         `json:"season_episode_count,omitempty"`
	FirstAirDate        string      `json:"first_air_date"`
	// FileIndex picks one file inside the torrent; 0 means the largest video file.
	FileIndex int `json:"file_index"`
	// TorrentFile is the release's .torrent (base64 in JSON), when the caller fetched
	// one: the engine gets the metadata at once and keeps the file's own trackers.
	TorrentFile []byte `json:"torrent_file,omitempty"`
	// QualityScore is stored in the TV registry. Left at 0, the next TV sync is free
	// to replace the episode with any release it scores above zero.
	QualityScore int `json:"quality_score"`
	MetadataWait int `json:"metadata_wait"`
	// Files carries the requested projections for an audio type: one torrent
	// can back many of them, and the caller names each one.
	Files []AudioFileRequest `json:"files"`
	// AcceptFiles vets the torrent's file list once metadata arrives; an error drops
	// the torrent and becomes a 422. Not part of the HTTP contract.
	AcceptFiles func(paths []string) error `json:"-"`
	// SelectFiles, after AcceptFiles, returns the files the add may use; an error drops the
	// torrent and becomes a 422.
	SelectFiles func(files []FileStat) ([]FileStat, error) `json:"-"`
	// MissingOnly files only what the library lacks: a film already there is refused with
	// ErrInLibrary, a pack replaces no episode.
	MissingOnly bool `json:"-"`
	// ShowIMDB is stored in the episode registry; empty keeps the id already there. With
	// MissingOnly it also tells the show from another of the same name.
	ShowIMDB string `json:"-"`
}

// AddedFile is one stub written to disk.
type AddedFile struct {
	Path      string `json:"path"`
	FusePath  string `json:"fuse_path"`
	Size      int64  `json:"size"`
	FileIndex int    `json:"file_index"`
	Season    int    `json:"season,omitempty"`
	Episode   int    `json:"episode,omitempty"`
}

type AddResponse struct {
	Hash           string      `json:"hash"`
	Title          string      `json:"title"`
	Type           string      `json:"type"`
	Files          []AddedFile `json:"files"`
	AlreadyPresent bool        `json:"already_present"`
}

type RemoveRequest struct {
	// Type routes audio removal ("music", "audiobook"); video requests predate it
	// and may omit it.
	Type string `json:"type"`
	Path string `json:"path"`
	// Prefix removes every projection under a section-relative album prefix. Path
	// and Prefix are mutually exclusive.
	Prefix string `json:"prefix"`
	Hash   string `json:"hash"`
	// Blacklist keeps the release out: without it the sync engines are free to add the
	// title back on their next run, which is what you want when removing to upgrade
	// and not what you want when removing for good.
	Blacklist bool `json:"blacklist"`
	// DropTorrent (audio only) also removes the torrent and its failure counter once
	// no projection or stub references it; audio removal otherwise leaves it in place.
	DropTorrent bool `json:"drop_torrent"`
}

// Gap is an episode removed because its release died and nothing live replaced it.
type Gap struct {
	EpisodeKey string `json:"episode_key"`
	Show       string `json:"show"`
	Season     int    `json:"season"`
	ShowIMDB   string `json:"show_imdb,omitempty"`
	Path       string `json:"path"`
	DeadHash   string `json:"dead_hash"`
	RemovedAt  int64  `json:"removed_at"`
	// LastAttempt is when the engine last re-searched this hole, zero when it never
	// has. No omitempty: the client needs to tell "never tried" from "tried at 0".
	LastAttempt int64 `json:"last_attempt"`
}

// maxGaps caps one listing: the client pages through nothing, it acts on what it
// sees, and an unbounded backlog should not become an unbounded response.
const maxGaps = 500

// ListGaps returns the open holes, oldest first, along with how many there are in
// total: the response is capped, and a client cannot tell a full page from a
// truncated one by its length alone.
func (m *Manager) ListGaps() ([]Gap, int, error) {
	if m.cfg.Gaps == nil {
		return []Gap{}, 0, nil
	}
	gaps, err := m.cfg.Gaps()
	if err != nil {
		// The driver error names the database file: it is logged, not returned, since
		// this endpoint carries no authentication.
		m.cfg.Logger.Printf("[LibraryAPI] WARNING: cannot read the episode gaps: %v", err)
		return nil, 0, errf(http.StatusInternalServerError, "cannot read the episode gaps")
	}
	if gaps == nil {
		gaps = []Gap{}
	}
	total := len(gaps)
	if len(gaps) > maxGaps {
		gaps = gaps[:maxGaps]
	}
	return gaps, total, nil
}

type RemoveResponse struct {
	Removed []string `json:"removed"`
	// Warnings names removals asked for good whose release could not be blacklisted:
	// the sync may add those titles back.
	Warnings []string `json:"warnings,omitempty"`
	// TorrentErrors names torrents the engine failed to remove: the stubs are gone, the
	// orphan collection takes the torrent later.
	TorrentErrors []string `json:"torrent_errors,omitempty"`
}

// Item is one stub as reported by List.
type Item struct {
	Path      string `json:"path"`
	FusePath  string `json:"fuse_path"`
	Size      int64  `json:"size"`
	Hash      string `json:"hash"`
	IMDB      string `json:"imdb,omitempty"`
	FileIndex int    `json:"file_index,omitempty"`
	Season    int    `json:"season,omitempty"`
	Episode   int    `json:"episode,omitempty"`
}

var (
	reStubHash  = regexp.MustCompile(`link=([a-fA-F0-9]{40})`)
	reStubIndex = regexp.MustCompile(`index=(\d+)`)
	reStubIMDB  = regexp.MustCompile(`tt\d{7,10}`)
)

// cleanupCtx is what the rollback paths use: the request context may already be
// cancelled (the client hung up during the metadata wait) and the cleanup still has to
// reach the engine, or the torrent stays hydrated with no stub pointing at it.
func cleanupCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
}

// dropTorrent reports whether the engine removed the torrent.
func (m *Manager) dropTorrent(ctx context.Context, hash string) bool {
	return m.removeTorrent(ctx, hash) == nil
}

// removeTorrent asks the engine to delete the torrent and clears its failure counter.
func (m *Manager) removeTorrent(ctx context.Context, hash string) error {
	cctx, cancel := cleanupCtx(ctx)
	defer cancel()
	removeErr := m.cfg.GoStorm.RemoveTorrent(cctx, hash)
	if removeErr != nil {
		m.cfg.Logger.Printf("[LibraryAPI] WARNING: cannot remove torrent %s: %v", hash, removeErr)
	}
	// The failure counter outlives the torrent otherwise: the same release added again
	// later would arrive already condemned, and the reaper would drop it on sight.
	if cf, ok := m.cfg.Registry.(interface{ ClearMetadataFailure(string) error }); ok {
		if err := cf.ClearMetadataFailure(hash); err != nil {
			m.cfg.Logger.Printf("[LibraryAPI] WARNING: cannot clear the failure counter for %s: %v", hash, err)
		}
	}
	return removeErr
}

// Add registers the torrent with Tentacle, waits for its file list, and writes the stub
// files the FUSE layer serves. On any failure after the torrent was added it is removed
// again, so a failed call leaves nothing hydrated.
func (m *Manager) Add(ctx context.Context, req AddRequest) (*AddResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, errf(http.StatusRequestTimeout, "request cancelled: %v", err)
	}
	if err := m.LocalChange(req.Type, true); err != nil {
		return nil, err
	}
	// Registered first so it runs after the unlocks below: dropping a torrent takes its
	// own hash lock, and nesting that inside the one this add holds is how two adds
	// replacing each other's episodes would deadlock. Every drop is reference-checked -
	// an earlier add of the same hash may still have stubs streaming from it.
	dropped := map[string]bool{}
	defer func() {
		// The engine keys torrents by hex; a base32 request spelling would match nothing.
		for h := range dropped {
			m.dropTorrentIfUnused(ctx, canonicalHashKey(h))
		}
	}()

	kind, hash, err := m.validate(&req)
	if err != nil {
		return nil, err
	}

	// Two clients asking for the same release at once would otherwise both pay the
	// metadata wait and write two stubs; the second one waits here and finds the
	// title already present.
	unlock := m.lockHash(hash)
	defer unlock()

	// Two releases of the same episode arriving at once carry different hashes, so the
	// lock above does not cover them: they would both write and race on the registry
	// key, leaving the loser's stub unregistered and its torrent running.
	// Two releases of the same episode carry different hashes, so the lock above does
	// not cover them: they would both write and race on the registry key. A pack takes
	// the show exclusively, because it writes episodes for seasons it discovers in the
	// file names and the requested season does not bound them; a single episode only
	// shares the show and locks its own key, so filing a season episode by episode
	// still runs in parallel.
	if kind == "tv" {
		show := "show:" + EpisodeKey(req.Title, 0, 0)
		if req.Episode > 0 {
			defer m.showLocks.RLock(show)()
			defer m.hashLocks.Lock("ep:" + EpisodeKey(req.Title, req.Season, req.Episode))()
		} else {
			defer m.showLocks.Lock(show)()
		}
	}

	// The stub already on disk is the cheap answer: it saves the metadata wait, and
	// re-adding would duplicate the title under a second name. For TV only an exact
	// episode counts, because one multi-season pack is a single hash behind several
	// seasons: matching by hash alone would report season 2 as already filed.
	if existing, err := m.alreadyPresent(kind, hash, req); err != nil {
		return nil, err
	} else if len(existing) > 0 {
		return &AddResponse{Hash: hash, Title: req.Title, Type: kind, Files: existing, AlreadyPresent: true}, nil
	}

	file, err := releaseFile(req.TorrentFile, hash)
	if err != nil {
		return nil, err
	}
	magnet := req.Magnet
	if magnet == "" {
		magnet = BuildMagnet(hash, req.Title, MergeTrackers(DefaultTrackers(), file.Trackers))
	}
	magnet = SanitizeMagnet(magnet)

	requestedHash := hash
	m.uploadReleaseFile(ctx, file, req.Title)
	addedHash, err := m.cfg.GoStorm.AddTorrent(ctx, magnet, req.Title)
	if err != nil || addedHash == "" {
		// An interrupted request may still have been taken, and the engine saves it;
		// dropTorrentIfUnused spares a torrent another stub already uses.
		dropped[requestedHash] = true
		return nil, errf(http.StatusBadGateway, "Tentacle rejected the torrent: %v", err)
	}
	// The filename builders slice the hash, so a malformed answer must stop here.
	hash = strings.ToLower(strings.TrimSpace(addedHash))
	if !reInfoHash.MatchString(hash) {
		// The torrent is hydrated under the hash we asked for; drop it rather than
		// leaving it running with no stub pointing at it.
		dropped[requestedHash] = true
		return nil, errf(http.StatusBadGateway, "Tentacle returned a malformed info hash %q", addedHash)
	}
	// A base32 magnet comes back in hex: everything from here on is keyed on the
	// spelling the engine reported, so the lock has to cover it too, or a cleanup
	// elsewhere sees the hash free and removes the torrent from under this add.
	if hash != requestedHash {
		defer m.lockHash(hash)()
	}

	wait := req.MetadataWait
	if wait <= 0 {
		wait = defaultMetadataWait
	} else if wait > maxMetadataWait {
		wait = maxMetadataWait
	}

	info, err := m.cfg.GoStorm.GetTorrentInfo(ctx, hash, wait)
	if err != nil || info == nil {
		dropped[hash] = true
		return nil, errf(http.StatusGatewayTimeout, "no metadata after %ds: %v", wait, err)
	}

	if req.AcceptFiles != nil {
		paths := make([]string, 0, len(info.FileStats))
		for _, f := range info.FileStats {
			paths = append(paths, f.Path)
		}
		if err := req.AcceptFiles(paths); err != nil {
			dropped[hash] = true
			return nil, &Error{Status: http.StatusUnprocessableEntity, Message: err.Error(), Err: err}
		}
	}

	if req.SelectFiles != nil {
		selected, err := req.SelectFiles(info.FileStats)
		if err != nil {
			dropped[hash] = true
			return nil, &Error{Status: http.StatusUnprocessableEntity, Message: err.Error(), Err: err}
		}
		vetted := *info
		vetted.FileStats = selected
		info = &vetted
	}

	var files []AddedFile
	var replaced bool
	if kind == "tv" {
		files, replaced, err = m.addEpisodes(ctx, req, hash, magnet, info, dropped)
	} else {
		files, err = m.addMovie(req, hash, magnet, info)
	}
	if err != nil {
		dropped[hash] = true
		return nil, err
	}

	// A replaced episode deleted an old stub, possibly under another folder: only a
	// full refresh of the section reports that removal to the media server.
	if replaced {
		m.scheduleRefresh(m.section(kind))
	} else {
		m.scheduleRefresh(m.section(kind), mediaPaths(files)...)
	}
	m.cfg.Logger.Printf("[LibraryAPI] Added %s %q (%s): %d file(s)", kind, req.Title, hash[:8], len(files))
	return &AddResponse{Hash: hash, Title: req.Title, Type: kind, Files: files}, nil
}

// alreadyPresent reports the stubs this request would create that are already on disk.
// A TV pack is never short-circuited: which episodes it holds is only known once the
// file list arrives.
func (m *Manager) alreadyPresent(kind, hash string, req AddRequest) ([]AddedFile, error) {
	if kind != "tv" {
		return m.findByHash(kind, hash)
	}
	if req.Episode <= 0 {
		return nil, nil
	}
	if req.MissingOnly {
		path, err := m.episodeStub(req.Title, req.FirstAirDate, req.ShowIMDB, req.Season, req.Episode)
		if err != nil || path == "" {
			return nil, err
		}
		st := readStub(path)
		return []AddedFile{{Path: path, FusePath: m.fusePath(path), Size: st.Size, FileIndex: st.FileIndex,
			Season: req.Season, Episode: req.Episode}}, nil
	}
	path := filepath.Join(m.cfg.TVDir, ShowFolderName(req.Title, req.FirstAirDate),
		fmt.Sprintf("Season.%02d", req.Season),
		EpisodeFilename(req.Title, req.Season, req.Episode, hash[:8]))
	if _, err := os.Stat(path); err != nil {
		return nil, nil
	}
	st := readStub(path)
	return []AddedFile{{
		Path: path, FusePath: m.fusePath(path), Size: st.Size, FileIndex: st.FileIndex,
		Season: req.Season, Episode: req.Episode,
	}}, nil
}

// lockHash serialises work on one info hash.
func (m *Manager) lockHash(hash string) func() { return m.hashLocks.Lock(hash) }

// validate normalises the request and returns the content kind and the info hash.
func (m *Manager) validate(req *AddRequest) (string, string, error) {
	kind := strings.ToLower(strings.TrimSpace(req.Type))
	switch kind {
	case "", "movie", "movies", "film":
		kind = "movie"
	case "tv", "show", "series", "episode":
		kind = "tv"
	default:
		return "", "", errf(http.StatusBadRequest, "unknown type %q: use movie or tv", req.Type)
	}

	req.Title = strings.TrimSpace(req.Title)
	if req.Title == "" {
		return "", "", errf(http.StatusBadRequest, "title is required")
	}
	if req.ReleaseTitle == "" {
		req.ReleaseTitle = req.Title
	}
	if req.ReleaseDate == "" && req.Year > 0 {
		req.ReleaseDate = fmt.Sprintf("%d", req.Year)
	}

	hash := strings.ToLower(strings.TrimSpace(req.Hash))
	if req.Magnet != "" {
		if h := HashFromMagnet(req.Magnet); h != "" {
			hash = h
		} else if hash == "" {
			return "", "", errf(http.StatusBadRequest, "magnet carries no info hash")
		}
	}
	if hash == "" {
		return "", "", errf(http.StatusBadRequest, "hash or magnet is required")
	}
	if !reInfoHash.MatchString(hash) {
		return "", "", errf(http.StatusBadRequest, "malformed info hash %q", hash)
	}
	// Locks, stub names and rows key on hex: a base32 lock taken here and the hex one
	// taken after the engine answers would invert the order against a hex add.
	hash = canonicalHashKey(hash)

	if kind == "tv" {
		if req.Episode <= 0 && req.FileIndex > 0 {
			return "", "", errf(http.StatusBadRequest,
				"file_index needs an episode: a season pack files every file it can name")
		}
		if req.Season <= 0 {
			return "", "", errf(http.StatusBadRequest, "season is required for tv")
		}
		if m.cfg.Registry == nil {
			return "", "", errf(http.StatusServiceUnavailable,
				"the episode registry is unavailable: a tv stub added now would be deleted by the next sync")
		}
		if m.cfg.TVDir == "" {
			return "", "", errf(http.StatusServiceUnavailable, "no tv directory configured")
		}
	} else if m.cfg.MoviesDir == "" {
		return "", "", errf(http.StatusServiceUnavailable, "no movies directory configured")
	}
	return kind, hash, nil
}

func (m *Manager) addMovie(req AddRequest, hash, magnet string, info *TorrentStats) ([]AddedFile, error) {
	file, err := m.pickFile(req.FileIndex, info.FileStats)
	if err != nil {
		return nil, err
	}

	is4K := reIs4K.MatchString(req.ReleaseTitle)
	if req.Is4K != nil {
		is4K = *req.Is4K
	}

	name := BuildMovieFilename(MovieName{
		Title: req.Title, ReleaseDate: req.ReleaseDate, ReleaseTitle: req.ReleaseTitle,
		Is4K: is4K, Hash: hash,
	})
	path := filepath.Join(m.cfg.MoviesDir, name)
	if req.MissingOnly {
		if has, err := m.HasMovie(req.IMDB, req.Title, req.Year); err != nil {
			return nil, err
		} else if has {
			return nil, &Error{Status: http.StatusConflict, Message: ErrInLibrary.Error(), Err: ErrInLibrary}
		}
	}
	if err := WriteStub(path, m.streamURL(hash, file.ID), file.Length, magnet, req.IMDB); err != nil {
		return nil, errf(http.StatusInternalServerError, "cannot write %s: %v", name, err)
	}
	return []AddedFile{{
		Path: path, FusePath: m.fusePath(path), Size: file.Length, FileIndex: file.ID,
	}}, nil
}

var reIs4K = regexp.MustCompile(`(?i)2160p|\buhd\b|\b4k\b`)

// pickFile returns the requested file, or the largest video file when no index is given.
func (m *Manager) pickFile(index int, files []FileStat) (*FileStat, error) {
	if index > 0 {
		for i := range files {
			if files[i].ID == index {
				if !IsVideoFile(files[i].Path) {
					return nil, errf(http.StatusBadRequest, "file %d (%s) is not a video file", index, files[i].Path)
				}
				return &files[i], nil
			}
		}
		return nil, errf(http.StatusBadRequest, "the torrent has no file %d", index)
	}

	var best *FileStat
	for i := range files {
		if IsVideoFile(files[i].Path) && (best == nil || files[i].Length > best.Length) {
			best = &files[i]
		}
	}
	if best == nil {
		return nil, errf(http.StatusUnprocessableEntity, "the torrent holds no video file")
	}
	return best, nil
}

func (m *Manager) addEpisodes(ctx context.Context, req AddRequest, hash, magnet string, info *TorrentStats, dropped map[string]bool) ([]AddedFile, bool, error) {
	type episodeFile struct {
		file    FileStat
		season  int
		episode int
	}
	var wanted []episodeFile

	if req.Episode > 0 {
		file, err := m.pickFileForEpisode(req, info.FileStats)
		if err != nil {
			return nil, false, err
		}
		wanted = append(wanted, episodeFile{*file, req.Season, req.Episode})
	} else {
		counts := req.seasonEpisodeCounts()
		for _, f := range info.FileStats {
			if !IsVideoFile(f.Path) {
				continue
			}
			season, episodes, _, _, ok := parseManualEpisodes(f.Path, req.Season, counts)
			if !ok {
				continue
			}
			for _, episode := range episodes {
				wanted = append(wanted, episodeFile{f, season, episode})
			}
		}
		if len(wanted) == 0 {
			return nil, false, errf(http.StatusUnprocessableEntity, "no episode file could be named in this torrent")
		}
	}

	// One episode, one stub: a pack carrying a proper next to the original would
	// otherwise write the same path twice, and a rollback could only half-undo it.
	best := map[[2]int]episodeFile{}
	for _, w := range wanted {
		k := [2]int{w.season, w.episode}
		if cur, ok := best[k]; !ok || w.file.Length > cur.file.Length {
			best[k] = w
		}
	}
	wanted = wanted[:0]
	for _, w := range best {
		if req.MissingOnly {
			path, err := m.episodeStub(req.Title, req.FirstAirDate, req.ShowIMDB, w.season, w.episode)
			if err != nil {
				return nil, false, err
			}
			if path != "" {
				continue
			}
		}
		wanted = append(wanted, w)
	}
	// A special alone is not what a MissingOnly add is for: it only comes along.
	if req.MissingOnly && !slices.ContainsFunc(wanted, func(w episodeFile) bool { return w.season > 0 }) {
		return nil, false, errf(http.StatusConflict, "the library already has every episode of this torrent")
	}

	sort.Slice(wanted, func(i, j int) bool {
		if wanted[i].season != wanted[j].season {
			return wanted[i].season < wanted[j].season
		}
		return wanted[i].episode < wanted[j].episode
	})

	showDir := filepath.Join(m.cfg.TVDir, ShowFolderName(req.Title, req.FirstAirDate))
	var out []AddedFile
	// What this call found already in place. The stubs it overwrote must survive a
	// rollback, and the episodes a previous release left elsewhere are only deleted
	// once the whole pack is written: doing it as we go would leave a failure halfway
	// with neither the old episode nor the new one.
	type previous struct {
		entry    metadb.EpisodeEntry
		hadEntry bool
		hadStub  bool
		path     string
	}
	var prior []previous

	rollback := func() {
		for i, f := range out {
			if !prior[i].hadStub {
				if err := m.deleteStub(ctx, f.Path); err != nil {
					m.cfg.Logger.Printf("[LibraryAPI] WARNING: cannot undo %s: %v", f.Path, err)
				}
			}
			key := EpisodeKey(req.Title, f.Season, f.Episode)
			var err error
			if prior[i].hadEntry {
				err = m.cfg.Registry.UpsertEpisode(key, prior[i].entry)
			} else {
				err = m.cfg.Registry.DeleteEpisode(key)
			}
			if err != nil {
				m.cfg.Logger.Printf("[LibraryAPI] WARNING: cannot undo the registry entry for %s: %v", key, err)
			}
		}
	}

	for _, w := range wanted {
		seasonDir := filepath.Join(showDir, fmt.Sprintf("Season.%02d", w.season))
		path := filepath.Join(seasonDir, EpisodeFilename(req.Title, w.season, w.episode, hash[:8]))
		key := EpisodeKey(req.Title, w.season, w.episode)

		// Read the previous state before touching anything: a registry we cannot read
		// is a registry we cannot restore, so the add stops here rather than
		// overwriting a row blind.
		p := previous{path: path}
		prev, ok, err := m.cfg.Registry.GetEpisode(key)
		if err != nil {
			rollback()
			return nil, false, errf(http.StatusServiceUnavailable, "cannot read the registry entry for %s: %v", key, err)
		}
		if ok && prev != nil {
			p.entry, p.hadEntry = *prev, true
		}
		if _, err := os.Stat(path); err == nil {
			p.hadStub = true
		}

		// Episode stubs carry no imdb id, as the TV sync writes them: the webhook
		// matcher pairs a Plex episode event with an open file by looking at states
		// whose id is empty, and a series id here takes the episode out of it.
		if err := WriteStub(path, m.streamURL(hash, w.file.ID), w.file.Length, magnet, ""); err != nil {
			rollback()
			return nil, false, errf(http.StatusInternalServerError, "cannot write the stub for S%02dE%02d: %v", w.season, w.episode, err)
		}
		out = append(out, AddedFile{
			Path: path, FusePath: m.fusePath(path), Size: w.file.Length,
			FileIndex: w.file.ID, Season: w.season, Episode: w.episode,
		})
		prior = append(prior, p)

		// UpsertEpisode replaces the row, so the show id a previous sync stored would
		// be wiped by an add through the API. It is carried over instead: the id is
		// how a dead release is traced back to TMDB, and this path has none of its own.
		// Reuse the row already read above: reading again would cost a query per
		// episode and, on error, blank the id this very block exists to preserve.
		showIMDB := p.entry.ShowIMDB
		if req.ShowIMDB != "" {
			showIMDB = req.ShowIMDB
		}
		if err := m.cfg.Registry.UpsertEpisode(key, metadb.EpisodeEntry{
			EpisodeKey: key, QualityScore: req.QualityScore, Hash: hash,
			FilePath: path, Source: "api", Created: time.Now().Unix(), ShowIMDB: showIMDB,
		}); err != nil {
			rollback()
			return nil, false, errf(http.StatusInternalServerError, "cannot register S%02dE%02d: %v", w.season, w.episode, err)
		}
		// The episode is back on disk: an open gap for it is stale, and a client that
		// read the gap list and added it here would otherwise keep seeing its own hole.
		if gc, ok := m.cfg.Registry.(interface{ ClearEpisodeGap(string) error }); ok {
			if err := gc.ClearEpisodeGap(key); err != nil {
				m.cfg.Logger.Printf("[LibraryAPI] WARNING: cannot clear the gap for %s: %v", key, err)
			}
		}
	}

	// The pack is complete: now the releases it replaced can go.
	replaced := false
	for _, p := range prior {
		if !p.hadEntry || p.entry.FilePath == "" || p.entry.FilePath == p.path {
			continue
		}
		if err := m.deleteStub(ctx, p.entry.FilePath); err != nil {
			// Leaving it there keeps its torrent alive, which is the safe half of the
			// failure, but it is a leak either way.
			m.cfg.Logger.Printf("[LibraryAPI] WARNING: cannot remove the replaced stub %s: %v", p.entry.FilePath, err)
			continue
		}
		replaced = true
		if p.entry.Hash != "" && p.entry.Hash != hash {
			dropped[p.entry.Hash] = true
		}
	}
	return out, replaced, nil
}

// deleteStub removes one stub and drops the FUSE layer's cached state for it.
func (m *Manager) deleteStub(_ context.Context, path string) error {
	if err := RemoveStub(path); err != nil {
		return err
	}
	if m.cfg.InvalidatePath != nil {
		m.cfg.InvalidatePath(path)
	}
	return nil
}

// dropTorrentIfUnused removes a torrent only once no stub points at it any more: a
// season pack is one torrent behind many episodes, and removing one episode must not
// make the others unstreamable.
//
// It holds the hash lock while it looks and decides. Without it an Add of the same hash,
// which holds that lock across the whole metadata wait with its stub not yet written,
// would look absent here and end up registered against a torrent this call had just
// removed; two concurrent Removes would both see the last stub gone and drop twice.
// It reports whether the torrent was dropped.
func (m *Manager) dropTorrentIfUnused(ctx context.Context, hash string) bool {
	released, err := m.ReleaseIfUnused(ctx, hash)
	if err != nil {
		m.cfg.Logger.Printf("[LibraryAPI] WARNING: torrent %s not released: %v", hash, err)
	}
	return released
}

func (r AddRequest) seasonEpisodeCounts() map[int]int {
	if len(r.SeasonEpisodeCounts) > 0 {
		return r.SeasonEpisodeCounts
	}
	if r.SeasonEpisodeCount > 0 {
		return map[int]int{r.Season: r.SeasonEpisodeCount}
	}
	return nil
}

// pickFileForEpisode prefers the file whose name carries the requested episode number.
// An exact SxxEyy match always wins over a season-less anime name; extras are left out
// and a "Season N" folder has to agree with the requested season. A torrent that names
// no episodes at all falls back to its largest video file, as before.
func (m *Manager) pickFileForEpisode(req AddRequest, files []FileStat) (*FileStat, error) {
	if req.FileIndex > 0 {
		return m.pickFile(req.FileIndex, files)
	}
	counts := req.seasonEpisodeCounts()
	// A special is no episode of another season; only file_index can choose one.
	regular := slices.DeleteFunc(slices.Clone(files), func(f FileStat) bool { return isSpecial(f.Path) })
	if len(regular) < len(files) && !slices.ContainsFunc(regular, func(f FileStat) bool { return IsVideoFile(f.Path) }) {
		return nil, errf(http.StatusUnprocessableEntity, "the torrent holds only specials (season 0); file_index in /api/library/add chooses one on purpose")
	}
	files = regular

	var exact, multi, seasonless, fallback *FileStat
	recognized := false
	for i := range files {
		if !IsVideoFile(files[i].Path) {
			continue
		}
		season, episodes, explicit, episodeLike, ok := parseManualEpisodes(files[i].Path, req.Season, counts)
		if episodeLike {
			recognized = true
		}
		if !ok || season != req.Season || !slices.Contains(episodes, req.Episode) {
			continue
		}
		if explicit {
			if len(episodes) == 1 {
				if exact == nil || files[i].Length > exact.Length {
					exact = &files[i]
				}
			} else if multi == nil || files[i].Length > multi.Length {
				multi = &files[i]
			}
		} else if seasonless == nil || files[i].Length > seasonless.Length {
			seasonless = &files[i]
		}
	}
	if exact != nil {
		return exact, nil
	}
	if multi != nil {
		return multi, nil
	}
	if seasonless != nil {
		return seasonless, nil
	}
	// Fall back only when the torrent names no episode at all: a pack with other
	// episodes in it must not yield a wrong one under the requested name.
	if recognized {
		return nil, errf(http.StatusUnprocessableEntity,
			"no file in the torrent matches S%02dE%02d", req.Season, req.Episode)
	}
	for i := range files {
		if !IsVideoFile(files[i].Path) || isExtraPath(files[i].Path) {
			continue
		}
		if fallback == nil || files[i].Length > fallback.Length {
			fallback = &files[i]
		}
	}
	if fallback == nil {
		return nil, errf(http.StatusUnprocessableEntity, "the torrent holds no video file")
	}
	return fallback, nil
}

// audioSection is the media server library of an audio section; audiobooks have
// no configured id yet.
func (m *Manager) audioSection(s Section) int {
	if s == SectionMusic {
		return m.cfg.MusicSection
	}
	return 0
}

func (m *Manager) section(kind string) int {
	if kind == "tv" {
		return m.cfg.TVSection
	}
	return m.cfg.MovieSection
}

// kindOf tells which media directory a path belongs to.
func (m *Manager) kindOf(path string) string {
	if m.cfg.TVDir != "" {
		if rel, err := filepath.Rel(filepath.Clean(m.cfg.TVDir), path); err == nil && !strings.HasPrefix(rel, "..") {
			return "tv"
		}
	}
	return "movie"
}

func (m *Manager) streamURL(hash string, fileID int) string {
	return fmt.Sprintf("%s/stream?link=%s&index=%d&play", m.cfg.GoStormURL, hash, fileID)
}

// fusePath is the stub's path as seen under the FUSE mount: the media directory's own
// name plus whatever is below it.
func (m *Manager) fusePath(path string) string {
	for _, dir := range m.mediaDirs() {
		if rel, err := filepath.Rel(dir, path); err == nil && !strings.HasPrefix(rel, "..") {
			return filepath.ToSlash(filepath.Join(filepath.Base(dir), rel))
		}
	}
	return filepath.ToSlash(path)
}

func (m *Manager) mediaDirs() []string {
	var dirs []string
	if m.cfg.MoviesDir != "" {
		dirs = append(dirs, filepath.Clean(m.cfg.MoviesDir))
	}
	if m.cfg.TVDir != "" {
		dirs = append(dirs, filepath.Clean(m.cfg.TVDir))
	}
	return dirs
}

// findByHash returns the stubs on disk that point at this info hash. The hash inside the
// stub decides: names can carry another release's 8 chars (upgrades, mirrors). The name
// (movies: last 8 chars, episodes: first 8) is used only for a stub with no hash in it.
func (m *Manager) findByHash(kind, hash string) ([]AddedFile, error) {
	hash = canonicalHashKey(hash)
	dir := m.cfg.MoviesDir
	suffix := HashSuffix(hash)
	if kind == "tv" {
		dir = m.cfg.TVDir
		suffix = HashPrefix(hash)
	}
	// Legacy stubs carry the hash in the case the tracker used, so match case-insensitively:
	// readStub lowercases the hash it returns, and a mismatch here would hide sibling stubs
	// and drop a torrent still in use.
	suffix = strings.ToLower(suffix)
	var out []AddedFile
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			// A file removed during the walk is simply gone; returning it would end
			// the walk early and the release would miss the stubs after it.
			if os.IsNotExist(err) && path != dir {
				return nil
			}
			// A directory we cannot read would silently shrink the answer, and a
			// missing stub here means a duplicate add.
			return err
		}
		if info.IsDir() || !strings.HasSuffix(strings.ToLower(path), ".mkv") {
			return nil
		}
		st := readStub(path)
		if st.Hash != "" {
			if st.Hash != hash {
				return nil
			}
		} else if !strings.HasSuffix(strings.ToLower(path), "_"+suffix+".mkv") {
			return nil
		}
		season, episode := ParseSeasonEpisode(filepath.Base(path))
		out = append(out, AddedFile{
			Path: path, FusePath: m.fusePath(path), Size: st.Size,
			FileIndex: st.FileIndex, Season: season, Episode: episode,
		})
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		return nil, errf(http.StatusInternalServerError, "cannot read %s: %v", dir, err)
	}
	return out, nil
}

// Remove deletes the stubs for a title, the torrent behind them, and the registry
// entries pointing at them.
func (m *Manager) Remove(ctx context.Context, req RemoveRequest) (*RemoveResponse, error) {
	var targets []string

	switch {
	case req.Path != "":
		path, err := m.resolveInsideMediaDirs(req.Path)
		if err != nil {
			return nil, err
		}
		targets = []string{path}
	case req.Hash != "":
		hash := strings.ToLower(strings.TrimSpace(req.Hash))
		if !reInfoHash.MatchString(hash) {
			return nil, errf(http.StatusBadRequest, "malformed info hash %q", hash)
		}
		hash = canonicalHashKey(hash)
		for _, kind := range []string{"movie", "tv"} {
			found, err := m.findByHash(kind, hash)
			if err != nil {
				return nil, err
			}
			for _, f := range found {
				targets = append(targets, f.Path)
			}
		}
		if len(targets) == 0 {
			return nil, errf(http.StatusNotFound, "no stub carries hash %s", hash)
		}
	default:
		return nil, errf(http.StatusBadRequest, "path or hash is required")
	}

	resp := &RemoveResponse{Removed: []string{}}
	var failed []string
	hashes := map[string]bool{}
	for _, path := range targets {
		hash := readStub(path).Hash
		if err := m.deleteStub(ctx, path); err != nil {
			m.cfg.Logger.Printf("[LibraryAPI] WARNING: cannot delete %s: %v", path, err)
			failed = append(failed, path)
			continue
		}
		if hash != "" {
			hashes[hash] = true
		}
		if req.Blacklist {
			if w := m.blacklist(path, hash); w != "" {
				m.cfg.Logger.Printf("[LibraryAPI] WARNING: %s", w)
				resp.Warnings = append(resp.Warnings, w)
			}
		}
		m.forgetEpisode(path)
		resp.Removed = append(resp.Removed, path)
	}

	// Only now, with the stubs gone, is it safe to decide which torrents nobody needs.
	for hash := range hashes {
		if _, err := m.ReleaseIfUnused(ctx, hash); err != nil {
			m.cfg.Logger.Printf("[LibraryAPI] WARNING: torrent %s not released: %v", hash, err)
			resp.TorrentErrors = append(resp.TorrentErrors, hash+": "+err.Error())
		}
	}

	for _, path := range resp.Removed {
		m.scheduleRefresh(m.section(m.kindOf(path)))
	}
	m.cfg.Logger.Printf("[LibraryAPI] Removed %d stub(s)", len(resp.Removed))
	if len(failed) > 0 {
		return nil, errf(http.StatusInternalServerError,
			"removed %d stub(s), cannot delete: %s", len(resp.Removed), strings.Join(failed, ", "))
	}
	return resp, nil
}

// blacklist records a removal for good; a non-empty result says why it could not.
func (m *Manager) blacklist(path, hash string) string {
	switch {
	case m.cfg.Blacklist == nil:
		return fmt.Sprintf("%s removed but not blacklisted: no blacklist is configured", path)
	case hash == "":
		return fmt.Sprintf("%s removed but not blacklisted: its stub carries no info hash", path)
	}
	if err := m.cfg.Blacklist(path, hash); err != nil {
		return fmt.Sprintf("%s removed but not blacklisted: %v", path, err)
	}
	return ""
}

// RemoveAny routes a removal to the audio or video path, as the HTTP handler does.
// The returned value is the concrete response of the path taken.
func (m *Manager) RemoveAny(ctx context.Context, req RemoveRequest) (any, error) {
	if section, canonical := SectionForType(req.Type); canonical && IsAudioSection(section) {
		switch {
		case req.Path != "" && req.Prefix != "":
			return nil, errf(http.StatusBadRequest, "path and prefix are mutually exclusive")
		case req.Path == "" && req.Prefix == "":
			return nil, errf(http.StatusBadRequest, "path or prefix is required")
		case req.Prefix != "":
			resp, err := m.RemoveAudioPrefix(ctx, req)
			if err != nil {
				return nil, err
			}
			return resp, nil
		}
	}
	audio, err := m.RemoveAudio(ctx, req)
	if !errors.Is(err, ErrRequestNotAudio) {
		if err != nil {
			return nil, err
		}
		return audio, nil
	}
	// Video, or no type at all: a slave's library is its master's.
	if err := m.LocalChange("movie", false); err != nil {
		return nil, err
	}
	resp, err := m.Remove(ctx, req)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (m *Manager) forgetEpisode(path string) {
	if m.cfg.Registry == nil {
		return
	}
	entries, err := m.cfg.Registry.EpisodesByFilePath(path)
	if err != nil {
		m.cfg.Logger.Printf("[LibraryAPI] WARNING: registry lookup for %s: %v", path, err)
		return
	}
	for _, e := range entries {
		if err := m.cfg.Registry.DeleteEpisode(e.EpisodeKey); err != nil {
			m.cfg.Logger.Printf("[LibraryAPI] WARNING: cannot unregister %s: %v", e.EpisodeKey, err)
		}
	}
}

// resolveInsideMediaDirs accepts an absolute path, a path relative to a media
// directory, or the fuse_path the add response returned ("movies/x.mkv"), and refuses
// anything that escapes the configured directories.
func (m *Manager) resolveInsideMediaDirs(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errf(http.StatusBadRequest, "empty path")
	}
	candidates := []string{path}
	if !filepath.IsAbs(path) {
		for _, dir := range m.mediaDirs() {
			candidates = append(candidates,
				filepath.Join(filepath.Dir(dir), path),
				filepath.Join(dir, path))
		}
	}

	inBounds := ""
	for _, c := range candidates {
		clean := filepath.Clean(c)
		if !filepath.IsAbs(clean) || !m.insideMediaDirs(clean) {
			continue
		}
		if info, err := os.Stat(clean); err == nil {
			if info.IsDir() || !strings.HasSuffix(strings.ToLower(clean), ".mkv") {
				return "", errf(http.StatusBadRequest, "%s is not a stub file", path)
			}
			return clean, nil
		}
		if inBounds == "" {
			inBounds = clean
		}
	}
	if inBounds != "" {
		return "", errf(http.StatusNotFound, "no stub at %s", path)
	}
	return "", errf(http.StatusBadRequest, "%s is outside the media directories", path)
}

func (m *Manager) insideMediaDirs(clean string) bool {
	for _, dir := range m.mediaDirs() {
		if rel, err := filepath.Rel(dir, clean); err == nil &&
			rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// List reports the stubs on disk. It is how a client with no filesystem access knows
// what the library already holds.
func (m *Manager) List(kind string) ([]Item, error) {
	return m.list(context.Background(), kind)
}

// stubWalker visits every .mkv under root. An entry that vanishes between being listed and
// being read is skipped: a stub rewrite renames its .tmp away and the syncs delete stubs,
// and stopping there returned a partial list as if it were whole.
func stubWalker(ctx context.Context, root string, visit func(path string)) filepath.WalkFunc {
	return func(path string, info os.FileInfo, err error) error {
		if err != nil {
			if os.IsNotExist(err) && path != root {
				return nil
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !info.IsDir() && strings.HasSuffix(strings.ToLower(path), ".mkv") {
			visit(path)
		}
		return nil
	}
}

func (m *Manager) list(ctx context.Context, kind string) ([]Item, error) {
	dir := m.cfg.MoviesDir
	if strings.HasPrefix(strings.ToLower(kind), "tv") {
		dir = m.cfg.TVDir
	}
	items := []Item{}
	if dir == "" {
		return items, nil
	}
	err := filepath.Walk(dir, stubWalker(ctx, dir, func(path string) {
		st := readStub(path)
		season, episode := ParseSeasonEpisode(filepath.Base(path))
		items = append(items, Item{
			Path: path, FusePath: m.fusePath(path), Size: st.Size, Hash: st.Hash,
			IMDB: st.IMDB, FileIndex: st.FileIndex, Season: season, Episode: episode,
		})
	}))
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if err != nil && !os.IsNotExist(err) {
		return nil, errf(http.StatusInternalServerError, "cannot read %s: %v", dir, err)
	}
	return items, nil
}

// stub is what a virtual .mkv on disk says about itself.
type stub struct {
	Size      int64
	Hash      string
	IMDB      string
	FileIndex int
}

// readStub reads a stub file. Legacy line-based stubs carry the stream URL on the first
// line and nothing else.
func readStub(path string) stub {
	data, err := os.ReadFile(path)
	if err != nil {
		return stub{}
	}
	content := strings.TrimSpace(string(data))

	url := ""
	out := stub{}
	if strings.HasPrefix(content, "{") {
		var obj struct {
			URL  string `json:"url"`
			Size int64  `json:"size"`
			IMDB string `json:"imdb"`
		}
		if err := json.Unmarshal(data, &obj); err != nil {
			return stub{}
		}
		url, out.Size, out.IMDB = obj.URL, obj.Size, obj.IMDB
	} else {
		// Legacy line-based stub: URL, size, magnet, imdb id, one per line. The size
		// is there like in the JSON form, so reading only the URL would report every
		// one of these as a zero-byte entry with no id.
		lines := strings.Split(content, "\n")
		url = strings.TrimSpace(lines[0])
		if len(lines) > 1 {
			out.Size, _ = strconv.ParseInt(strings.TrimSpace(lines[1]), 10, 64)
		}
		if len(lines) > 3 && strings.HasPrefix(strings.TrimSpace(lines[3]), "tt") {
			out.IMDB = strings.TrimSpace(lines[3])
		} else if m := reStubIMDB.FindString(content); m != "" {
			out.IMDB = m
		}
	}

	// Older builds wrote the URL verbatim, hash in caps included, so normalise it:
	// everything downstream compares lowercase, and an empty hash would leave the
	// torrent in the engine and blacklist the release without its id.
	if m := reStubHash.FindStringSubmatch(url); len(m) > 1 {
		out.Hash = strings.ToLower(m[1])
	}
	if m := reStubIndex.FindStringSubmatch(url); len(m) > 1 {
		out.FileIndex, _ = strconv.Atoi(m[1])
	}
	return out
}
