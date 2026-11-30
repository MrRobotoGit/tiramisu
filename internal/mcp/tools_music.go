package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"tiramisu/internal/musicimport"
	"tiramisu/internal/prowlarr"
)

// maxAlbumQuery caps a free-text album search: room for an artist's discography.
const maxAlbumQuery = 40

// musicCandidates is how many lossless releases a search offers per album.
const musicCandidates = 5

var musicLog = log.New(os.Stdout, "[MCPMusic] ", log.LstdFlags)

func (b *realBackend) musicLogf() func(string, ...any) { return musicLog.Printf }

// musicLibrary is the Library API the music sync files through: same path, same result.
func (b *realBackend) musicLibrary() *musicimport.Tiramisu {
	return musicimport.NewTiramisu(fmt.Sprintf("http://127.0.0.1:%d", b.config().MetricsPort)).WithToken(b.token)
}

// Store keeps upstream answers across restarts (tiramisu.db); nil keeps them in memory only.
type Store interface {
	CacheGet(key string, maxAge time.Duration) ([]byte, bool)
	CachePut(key string, value []byte)
}

// mbCache keeps MusicBrainz answers for discTTL, in memory and in the store: one request a
// second for the whole process makes every repeated lookup a wait. Errors are never kept.
type mbCache struct {
	store Store
	mu    sync.Mutex
	m     map[string]mbEntry
}

type mbEntry struct {
	at  time.Time
	v   any
	ttl time.Duration // 0 = discTTL
}

// cacheGet answers from memory, then from the store (a restart empties memory).
func cacheGet[T any](c *mbCache, key string) (T, bool) {
	c.mu.Lock()
	e, ok := c.m[key]
	c.mu.Unlock()
	ttl := discTTL
	if ok && e.ttl > 0 {
		ttl = e.ttl
	}
	if ok && time.Since(e.at) < ttl {
		if v, ok := e.v.(T); ok {
			return v, true
		}
	}
	var v T
	if c.store == nil {
		return v, false
	}
	data, ok := c.store.CacheGet("mb:"+key, discTTL)
	if !ok || json.Unmarshal(data, &v) != nil {
		return v, false
	}
	return v, true
}

func (c *mbCache) put(key string, v any) {
	c.mu.Lock()
	if c.m == nil || len(c.m) > 1000 {
		c.m = map[string]mbEntry{}
	}
	c.m[key] = mbEntry{at: time.Now(), v: v}
	c.mu.Unlock()
	if c.store != nil {
		if data, err := json.Marshal(v); err == nil {
			c.store.CachePut("mb:"+key, data)
		}
	}
}

// putBrief keeps v in memory only, for ttl: a stand-in answer, not MusicBrainz's.
func (c *mbCache) putBrief(key string, v any, ttl time.Duration) {
	c.mu.Lock()
	if c.m == nil || len(c.m) > 1000 {
		c.m = map[string]mbEntry{}
	}
	c.m[key] = mbEntry{at: time.Now(), v: v, ttl: ttl}
	c.mu.Unlock()
}

func mbKey(parts ...string) string {
	for i, p := range parts {
		parts[i] = strings.ToLower(strings.TrimSpace(p))
	}
	return strings.Join(parts, "\x00")
}

// mbDiscographyBudget is how long a discography waits for MusicBrainz before Deezer answers.
const mbDiscographyBudget = 6 * time.Second

// ArtistAlbums is the artist's discography from MusicBrainz, a day in cache. When MusicBrainz
// fails, is slow or does not know the artist, Deezer's answers instead: its albums carry no
// release group, which search_album then looks up on MusicBrainz.
func (b *realBackend) ArtistAlbums(ctx context.Context, artist string) ([]musicimport.ArtistReleaseGroup, error) {
	types := b.config().MusicDiscovery.AlbumTypes
	key := mbKey("artist-albums", artist, strings.Join(types, ","))
	if v, ok := cacheGet[[]musicimport.ArtistReleaseGroup](&b.mb, key); ok {
		return v, nil
	}
	mctx, cancel := context.WithTimeout(ctx, mbDiscographyBudget)
	groups, err := b.artistAlbums(mctx, artist, types)
	cancel()
	if err == nil && len(groups) > 0 {
		b.mb.put(key, groups)
		return groups, nil
	}
	var derr error
	if b.deezer != nil && ctx.Err() == nil {
		var dz []musicimport.ArtistReleaseGroup
		var found bool
		dz, found, derr = b.deezer.ArtistDiscography(ctx, artist, types)
		if derr == nil && found && len(dz) > 0 {
			if err != nil {
				musicLog.Printf("discography of %q from Deezer: MusicBrainz %v", artist, err)
			}
			// An hour, not a day: MusicBrainz's own answer replaces it once it is back.
			b.mb.putBrief(key, dz, time.Hour)
			return dz, nil
		}
	}
	if err != nil {
		return nil, err
	}
	// MusicBrainz knows the artist but lists nothing: kept a day only when Deezer agreed.
	if derr == nil {
		b.mb.put(key, groups)
	}
	return groups, nil
}

func (b *realBackend) artistAlbums(ctx context.Context, artist string, types []string) ([]musicimport.ArtistReleaseGroup, error) {
	id, ok, err := b.brainz.SearchArtist(ctx, artist)
	if err != nil {
		return nil, fmt.Errorf("musicbrainz artist search: %w", err)
	}
	if !ok {
		return nil, fmt.Errorf("no MusicBrainz artist named %q", artist)
	}
	// One page of the artist's own records, filtered on MusicBrainz: paging through every
	// release group of a prolific artist (Bob Dylan: over a thousand) outlasts the budget.
	return b.brainz.ArtistAlbumsPage(ctx, id, types, 100)
}

type foundGroup struct {
	G  musicimport.ReleaseGroup `json:"g"`
	OK bool                     `json:"ok"`
}

func (b *realBackend) FindAlbum(ctx context.Context, artist, album string) (musicimport.ReleaseGroup, bool, error) {
	key := mbKey("find", artist, album)
	if f, ok := cacheGet[foundGroup](&b.mb, key); ok {
		return f.G, f.OK, nil
	}
	g, ok, err := b.brainz.SearchReleaseGroup(ctx, artist, album)
	if err == nil {
		b.mb.put(key, foundGroup{G: g, OK: ok})
	}
	return g, ok, err
}

func (b *realBackend) AlbumByID(ctx context.Context, rgID string) (musicimport.ReleaseGroup, bool, error) {
	key := mbKey("rg", rgID)
	if f, ok := cacheGet[foundGroup](&b.mb, key); ok {
		return f.G, f.OK, nil
	}
	g, ok, err := b.brainz.ReleaseGroupByID(ctx, rgID)
	if err == nil {
		b.mb.put(key, foundGroup{G: g, OK: ok})
	}
	return g, ok, err
}

func (b *realBackend) CommittedMusic(ctx context.Context) (musicimport.CommittedSet, error) {
	return b.musicLibrary().Committed(ctx)
}

func (b *realBackend) SearchAlbum(ctx context.Context, artist, album string) ([]musicimport.Candidate, error) {
	c := b.config()
	if !c.Prowlarr.Enabled {
		return nil, fmt.Errorf("prowlarr is not configured: music has no other source")
	}
	d := c.MusicDiscovery
	return musicimport.SearchAlbumCandidates(ctx, prowlarr.NewClient(c.Prowlarr), nil, artist, album,
		d.MinSeeders, int64(d.MaxSizeGB*float64(1<<30)), musicCandidates, b.musicLogf()), nil
}

// SearchAlbums puts first the discography of the artist the text names, newest first, then the
// albums matching the text. Deezer answers it at once; MusicBrainz, one request a second and
// often busy, only when Deezer fails, and then a discography it could not give is said in the
// warning. Deezer results carry no release group: search_album resolves it.
func (b *realBackend) SearchAlbums(ctx context.Context, text string) ([]musicimport.ArtistReleaseGroup, string, error) {
	if b.deezer != nil {
		groups, err := b.deezer.SearchAlbumsText(ctx, text, b.config().MusicDiscovery.AlbumTypes, 25)
		if err == nil && len(groups) > 0 {
			return groups, "", nil
		}
		if err != nil {
			musicLog.Printf("deezer album search %q: %v", text, err)
		}
	}
	return b.searchAlbumsBrainz(ctx, text)
}

func (b *realBackend) searchAlbumsBrainz(ctx context.Context, text string) ([]musicimport.ArtistReleaseGroup, string, error) {
	out, warning := b.discography(ctx, text)
	var more []musicimport.ArtistReleaseGroup
	key := mbKey("search", text)
	v, cached := cacheGet[[]musicimport.ArtistReleaseGroup](&b.mb, key)
	var err error
	// An empty answer is not kept: a day of "nothing" would outlive a fix or a new MusicBrainz entry.
	if cached && len(v) > 0 {
		more = v
	} else if more, err = b.brainz.SearchAlbums(ctx, text, 25); err == nil && len(more) > 0 {
		b.mb.put(key, more)
	}
	if err != nil {
		if len(out) > 0 {
			return out, "", nil // the discography is the answer that matters
		}
		return nil, "", err
	}
	out = append([]musicimport.ArtistReleaseGroup(nil), out...) // the discography is the cache's: never append to it
	seen := make(map[string]bool, len(out))
	for _, g := range out {
		seen[g.ID] = true
	}
	for _, g := range more {
		if !seen[g.ID] {
			out = append(out, g)
		}
	}
	return out, warning, nil
}

const discTTL = 24 * time.Hour

// discography returns the discography of the artist text names, from a day's cache when it can.
func (b *realBackend) discography(ctx context.Context, text string) ([]musicimport.ArtistReleaseGroup, string) {
	key := mbKey("discography-tolerant", text, strings.Join(b.config().MusicDiscovery.AlbumTypes, ","))
	if groups, ok := cacheGet[[]musicimport.ArtistReleaseGroup](&b.mb, key); ok {
		return groups, ""
	}
	busy := "MusicBrainz is busy: the discography of " + strings.TrimSpace(text) + " could not be read, only the title matches are shown. Try again in a moment."
	id, ok, err := b.brainz.ArtistNamed(ctx, text)
	if err != nil {
		musicLog.Printf("artist lookup %q: %v", text, err)
		return nil, busy
	}
	var groups []musicimport.ArtistReleaseGroup
	if ok {
		if groups, err = b.brainz.ArtistAlbumsPage(ctx, id, b.config().MusicDiscovery.AlbumTypes, 100); err != nil {
			musicLog.Printf("discography of %q: %v", text, err)
			return nil, busy
		}
		sort.SliceStable(groups, func(i, j int) bool { return groups[i].FirstReleaseDate > groups[j].FirstReleaseDate })
	}
	b.mb.put(key, groups)
	return groups, ""
}

func studioOrSoundtrack(secondary []string) bool {
	for _, t := range secondary {
		if !strings.EqualFold(t, "Soundtrack") {
			return false
		}
	}
	return true
}

func (b *realBackend) SplitPack(ctx context.Context, hash string) (musicimport.PackSplit, error) {
	return musicimport.SplitPack(ctx, b.musicLibrary(), b.brainz, hash,
		musicimport.IDStyleForPlayer(b.config().MediaServerType), b.musicLogf())
}

func (b *realBackend) AddAlbum(ctx context.Context, artist, album, rgID string, cand musicimport.Candidate) (musicimport.AddResult, error) {
	c := b.config()
	if !c.Prowlarr.Enabled {
		return musicimport.AddResult{}, fmt.Errorf("prowlarr is not configured: music has no other source")
	}
	return musicimport.AddAlbum(ctx, b.musicLibrary(), b.brainz, prowlarr.NewClient(c.Prowlarr), artist, album, rgID, cand,
		musicimport.IDStyleForPlayer(c.MediaServerType), b.musicLogf())
}

type AlbumInput struct {
	Artist string `json:"artist,omitempty" jsonschema:"required unless query is given"`
	Album  string `json:"album,omitempty" jsonschema:"omit to list the artist's discography"`
	Query  string `json:"query,omitempty" jsonschema:"free text matched against album titles and artists, instead of artist/album"`
}

type Album struct {
	RGID    string `json:"rg_id"`
	Title   string `json:"title"`
	Artist  string `json:"artist"`
	Year    int    `json:"year,omitempty"`
	Type    string `json:"type,omitempty"`
	Present bool   `json:"present"`
	// DeezerID marks a Deezer search result: rg_id is then empty, search_album finds it.
	DeezerID int `json:"deezer_id,omitempty"`
}

type AlbumsOutput struct {
	Albums []Album `json:"albums"`
	// Warning says present could not be checked: every false is then unknown.
	Warning string `json:"warning,omitempty"`
}

type AlbumSearchInput struct {
	Artist string `json:"artist"`
	Album  string `json:"album"`
	RGID   string `json:"rg_id,omitempty" jsonschema:"from resolve_album; empty for a Deezer result, then looked up on MusicBrainz"`
}

type AlbumCandidate struct {
	Hash    string `json:"hash"`
	Name    string `json:"name"`
	SizeMB  int64  `json:"size_mb"`
	Seeders int    `json:"seeders"`
	// NoPeers: an add in the last hours got no metadata from its swarm; listed last.
	NoPeers bool `json:"no_peers,omitempty"`
}

type AlbumSearchView struct {
	Artist     string           `json:"artist"`
	Album      string           `json:"album"`
	RGID       string           `json:"rg_id"`
	Candidates []AlbumCandidate `json:"candidates"`
	// Warning says rg_id may name another album: its tracklist would be filed here.
	Warning string `json:"warning,omitempty"`
}

type AlbumAdded struct {
	AlreadyPresent bool     `json:"already_present"`
	Files          []string `json:"files"`
	// Hash is the release filed: another candidate when the chosen one had no peers.
	Hash    string           `json:"hash"`
	Name    string           `json:"name"`
	Skipped []SkippedRelease `json:"skipped,omitempty"`
}

// SkippedRelease is a candidate whose swarm sent no metadata: the add moved on.
type SkippedRelease struct {
	Hash string `json:"hash"`
	Name string `json:"name"`
}

// maxAlbumTries bounds an add to the chosen release and two fallbacks: each waits a minute.
const maxAlbumTries = 3

// deadReleases remembers the candidates that sent no metadata, for a few hours: the
// next search lists them last, an add does not fall back on them.
type deadReleases struct {
	mu sync.Mutex
	at map[string]time.Time
}

const deadReleaseTTL = 6 * time.Hour

func (d *deadReleases) mark(hash string, dead bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.at == nil {
		d.at = map[string]time.Time{}
	}
	for h, t := range d.at {
		if time.Since(t) > deadReleaseTTL {
			delete(d.at, h)
		}
	}
	if dead {
		d.at[strings.ToLower(hash)] = time.Now()
	} else {
		delete(d.at, strings.ToLower(hash))
	}
}

func (d *deadReleases) has(hash string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	t, ok := d.at[strings.ToLower(hash)]
	return ok && time.Since(t) <= deadReleaseTTL
}

// albumJob is what add_album needs from the search that found the release.
type albumJob struct {
	Artist, Album, RGID string
	Candidates          []musicimport.Candidate
	Warning             string
}

type SplitPackInput struct {
	Hash string `json:"hash" jsonschema:"the torrent filed as one album, as the add_album conflict names it"`
}

type AddAlbumInput struct {
	JobID string `json:"job_id" jsonschema:"the search_album job"`
	Hash  string `json:"hash" jsonschema:"the chosen candidate"`
}

func (s *server) registerMusic(srv *sdk.Server) {
	sdk.AddTool(srv, &sdk.Tool{
		Name:        "resolve_album",
		Description: "MusicBrainz identity of an album, or with no album the artist's discography (album types from music_discovery; no live or compilation on MusicBrainz; from Deezer, with deezer_id and no rg_id and possibly compilations, when MusicBrainz is busy), or with query a free-text search (Deezer, MusicBrainz when Deezer fails): the discography of the artist it names first, then the albums matching the text; Deezer results carry deezer_id and no rg_id. present=true means it is already in the library.",
	}, s.resolveAlbum)
	sdk.AddTool(srv, &sdk.Tool{
		Name:        "search_album",
		Description: "Start the music sync's own search for one album: Prowlarr, lossless only (FLAC), seeder floor and size cap from music_discovery. An album released only as MP3 returns no candidate. Returns a job_id.",
	}, s.searchAlbum)
	sdk.AddTool(srv, &sdk.Tool{
		Name:        "split_album_pack",
		Description: "Refile a torrent of several albums (a discography) that was filed as one album: each album goes to its own folder with its MusicBrainz ids. Use it when add_album fails with an audio projection source conflict naming that torrent. Returns a job_id; the job's pack lists the albums.",
	}, s.splitPack)
	sdk.AddTool(srv, &sdk.Tool{
		Name:        "add_album",
		Description: "File the album release the user chose, exactly as the music sync would: MusicBrainz track ids, library naming, cue images split per track. If the chosen release's swarm sends no metadata, the next candidates are tried in turn (up to two): the job's album_added names the release filed and the ones skipped. Returns a job_id.",
	}, s.addAlbum)
}

func (s *server) resolveAlbum(ctx context.Context, _ *sdk.CallToolRequest, in AlbumInput) (*sdk.CallToolResult, AlbumsOutput, error) {
	out := AlbumsOutput{Albums: []Album{}}
	switch {
	case strings.TrimSpace(in.Query) != "":
		groups, warning, err := s.deps.Backend.SearchAlbums(ctx, in.Query)
		if err != nil {
			return errResult(upstreamError{fmt.Errorf("musicbrainz: %w", err)}), out, nil
		}
		out.Warning = warning
		// Studio albums and soundtracks; live, compilations and remixes stay out, as in the discography.
		for _, g := range groups {
			if len(out.Albums) == maxAlbumQuery {
				break
			}
			if !studioOrSoundtrack(g.SecondaryTypes) {
				continue
			}
			typ := g.PrimaryType
			if len(g.SecondaryTypes) > 0 {
				typ = g.SecondaryTypes[0]
			}
			out.Albums = append(out.Albums, Album{RGID: g.ID, Title: g.Title, Artist: g.Artist, Year: yearOf(g.FirstReleaseDate), Type: typ, DeezerID: g.DeezerID})
		}
	case strings.TrimSpace(in.Artist) == "":
		return errResult(fmt.Errorf("artist or query is required")), out, nil
	case strings.TrimSpace(in.Album) != "":
		g, ok, err := s.deps.Backend.FindAlbum(ctx, in.Artist, in.Album)
		if err != nil {
			return errResult(fmt.Errorf("musicbrainz: %w", err)), out, nil
		}
		if ok {
			out.Albums = append(out.Albums, Album{RGID: g.ID, Title: g.Title, Artist: g.Artist})
		}
	default:
		groups, err := s.deps.Backend.ArtistAlbums(ctx, in.Artist)
		if err != nil {
			return errResult(err), out, nil
		}
		for _, g := range groups {
			if len(g.SecondaryTypes) > 0 {
				continue
			}
			out.Albums = append(out.Albums, Album{RGID: g.ID, Title: g.Title, Artist: g.Artist, Year: yearOf(g.FirstReleaseDate), Type: g.PrimaryType, DeezerID: g.DeezerID})
		}
		sort.SliceStable(out.Albums, func(i, j int) bool { return out.Albums[i].Year < out.Albums[j].Year })
	}
	committed, err := s.deps.Backend.CommittedMusic(ctx)
	if err != nil {
		out.Warning = strings.TrimSpace(out.Warning + " the library could not be read: present=false means unknown, not missing (" + err.Error() + ")")
		return nil, out, nil
	}
	for i := range out.Albums {
		a := &out.Albums[i]
		identity := a.RGID
		if identity == "" && a.DeezerID != 0 {
			// No release group: an empty identity would let a bare folder of the same name,
			// such as the artist's own folder for an eponymous album, pass for this album.
			identity = "deezer:" + strconv.Itoa(a.DeezerID)
		}
		a.Present = committed.HasAlbumNamed(a.Artist, a.Title, identity)
	}
	return nil, out, nil
}

func (s *server) searchAlbum(_ context.Context, _ *sdk.CallToolRequest, in AlbumSearchInput) (*sdk.CallToolResult, JobStarted, error) {
	if strings.TrimSpace(in.Artist) == "" || strings.TrimSpace(in.Album) == "" {
		return errResult(fmt.Errorf("artist and album are required: resolve_album returns them")), JobStarted{}, nil
	}
	job, err := s.jobs.Start("search_album", func(ctx context.Context) (any, error) {
		var warning string
		var err error
		if in.RGID == "" {
			id, ierr := s.identifyAlbum(ctx, in.Artist, in.Album)
			switch {
			case errors.Is(ierr, errMusicBrainzDown):
				// The releases do not need MusicBrainz: show them, identify when one is added.
				warning = "MusicBrainz is busy: the album is identified when a release is added"
			case ierr != nil:
				return nil, ierr
			default:
				in.Artist, in.Album, in.RGID, warning = id.artist, id.album, id.rgID, id.warning
			}
		} else if warning, err = s.checkReleaseGroup(ctx, in.Artist, in.Album, in.RGID); err != nil {
			return nil, err
		}
		cands, err := s.deps.Backend.SearchAlbum(ctx, in.Artist, in.Album)
		if err != nil {
			return nil, err
		}
		return &albumJob{Artist: in.Artist, Album: in.Album, RGID: in.RGID, Candidates: cands, Warning: warning}, nil
	})
	if err != nil {
		return errResult(err), JobStarted{}, nil
	}
	return nil, JobStarted{JobID: job.ID}, nil
}

func (s *server) addAlbum(ctx context.Context, _ *sdk.CallToolRequest, in AddAlbumInput) (*sdk.CallToolResult, JobStarted, error) {
	snap, err := s.jobs.Wait(ctx, in.JobID, 0)
	if err != nil {
		return errResult(err), JobStarted{}, nil
	}
	if err := finished(snap, "search_album"); err != nil {
		return errResult(err), JobStarted{}, nil
	}
	aj, ok := snap.Result.(*albumJob)
	if !ok {
		return errResult(fmt.Errorf("job %s holds no albumJob result", in.JobID)), JobStarted{}, nil
	}
	var chosen *musicimport.Candidate
	for i := range aj.Candidates {
		if strings.EqualFold(aj.Candidates[i].Hash, in.Hash) {
			chosen = &aj.Candidates[i]
		}
	}
	if chosen == nil {
		return errResult(fmt.Errorf("hash %s is not among that search's candidates", in.Hash)), JobStarted{}, nil
	}
	// The chosen release first, then the next candidates in rank order, if its swarm is dead.
	tries := []musicimport.Candidate{*chosen}
	for _, c := range aj.Candidates {
		if len(tries) < maxAlbumTries && !strings.EqualFold(c.Hash, chosen.Hash) && !s.dead.has(c.Hash) {
			tries = append(tries, c)
		}
	}
	job, err := s.jobs.Start("add_album", func(ctx context.Context) (any, error) {
		artist, album, rgID := aj.Artist, aj.Album, aj.RGID
		if rgID == "" { // MusicBrainz was busy during the search
			id, err := s.identifyAlbum(ctx, artist, album)
			if err != nil {
				return nil, err
			}
			if id.warning != "" { // nobody saw it before choosing: never file another album's tracklist
				return nil, fmt.Errorf("%s: search the album again to see that before adding", id.warning)
			}
			artist, album, rgID = id.artist, id.album, id.rgID
		}
		var skipped []SkippedRelease
		for _, cand := range tries {
			res, err := s.deps.Backend.AddAlbum(ctx, artist, album, rgID, cand)
			if errors.Is(err, musicimport.ErrNoMetadata) && ctx.Err() == nil {
				s.dead.mark(cand.Hash, true)
				skipped = append(skipped, SkippedRelease{Hash: cand.Hash, Name: cand.Title})
				continue
			}
			if err != nil {
				if len(skipped) > 0 {
					return nil, fmt.Errorf("%d release(s) had no peers, then %w", len(skipped), err)
				}
				return nil, err
			}
			s.dead.mark(cand.Hash, false)
			added := &AlbumAdded{AlreadyPresent: res.AlreadyPresent, Files: []string{}, Hash: cand.Hash, Name: cand.Title, Skipped: skipped}
			for _, f := range res.Files {
				added.Files = append(added.Files, f.Path)
			}
			return added, nil
		}
		return nil, fmt.Errorf("%s / %s: no peer sent the metadata of %d release(s) in a minute each, their swarms look dead: search again later or pick another", artist, album, len(skipped))
	})
	if err != nil {
		return errResult(err), JobStarted{}, nil
	}
	return nil, JobStarted{JobID: job.ID}, nil
}

// errMusicBrainzDown is a release group search MusicBrainz could not answer.
var errMusicBrainzDown = errors.New("MusicBrainz could not be reached")

type albumIdentity struct{ artist, album, rgID, warning string }

// identifyAlbum finds the release group of a Deezer result: the tracklist and ids are
// MusicBrainz's, so the album must be there. MusicBrainz's spelling names the folder.
func (s *server) identifyAlbum(ctx context.Context, artist, album string) (albumIdentity, error) {
	g, ok, err := s.deps.Backend.FindAlbum(ctx, artist, album)
	switch {
	case err != nil:
		return albumIdentity{}, fmt.Errorf("%w to identify %s / %s, try again in a moment: %v", errMusicBrainzDown, artist, album, err)
	case !ok || g.ID == "":
		return albumIdentity{}, fmt.Errorf("MusicBrainz has no release group for %s / %s, and filing needs its track ids: look for another edition of the album", artist, album)
	}
	id := albumIdentity{artist: artist, album: album, rgID: g.ID}
	if !musicimport.MatchesAlbum(g, artist, album) {
		id.warning = fmt.Sprintf("MusicBrainz names it %s / %s: that tracklist would be filed", g.Artist, g.Title)
	} else if g.Title != "" {
		id.album = g.Title
		if g.Artist != "" {
			id.artist = g.Artist
		}
	}
	return id, nil
}

// checkReleaseGroup holds rg_id to the album it is filed under: add_album reads the
// tracklist from rg_id alone. Unknown fails; a mismatch or a MusicBrainz error warns.
func (s *server) checkReleaseGroup(ctx context.Context, artist, album, rgID string) (string, error) {
	g, ok, err := s.deps.Backend.AlbumByID(ctx, rgID)
	switch {
	case err != nil:
		return fmt.Sprintf("rg_id %s could not be checked against %s / %s: %v", rgID, artist, album, err), nil
	case !ok:
		return "", fmt.Errorf("rg_id %s is not a MusicBrainz release group: take it from resolve_album", rgID)
	case !musicimport.MatchesAlbum(g, artist, album):
		return fmt.Sprintf("rg_id %s is %s / %s, not %s / %s: adding would file that album's tracklist", rgID, g.Artist, g.Title, artist, album), nil
	}
	return "", nil
}

func (s *server) albumView(aj *albumJob) *AlbumSearchView {
	v := &AlbumSearchView{Artist: aj.Artist, Album: aj.Album, RGID: aj.RGID, Candidates: []AlbumCandidate{}, Warning: aj.Warning}
	for _, c := range aj.Candidates {
		v.Candidates = append(v.Candidates, AlbumCandidate{Hash: c.Hash, Name: c.Title, SizeMB: c.Size >> 20, Seeders: c.Seeders, NoPeers: s.dead.has(c.Hash)})
	}
	sort.SliceStable(v.Candidates, func(i, j int) bool { return !v.Candidates[i].NoPeers && v.Candidates[j].NoPeers })
	return v
}

func (s *server) splitPack(_ context.Context, _ *sdk.CallToolRequest, in SplitPackInput) (*sdk.CallToolResult, JobStarted, error) {
	hash := strings.ToLower(strings.TrimSpace(in.Hash))
	if !reHexHash.MatchString(hash) {
		return errResult(fmt.Errorf("hash is a 40-character info hash")), JobStarted{}, nil
	}
	if _, busy := splitting.LoadOrStore(hash, true); busy {
		return errResult(fmt.Errorf("release %s is already being split", hash)), JobStarted{}, nil
	}
	job, err := s.jobs.Start("split_album_pack", func(ctx context.Context) (any, error) {
		defer splitting.Delete(hash)
		res, err := s.deps.Backend.SplitPack(ctx, hash)
		if err != nil {
			return nil, err
		}
		return &res, nil
	})
	if err != nil {
		splitting.Delete(hash)
		return errResult(err), JobStarted{}, nil
	}
	return nil, JobStarted{JobID: job.ID}, nil
}

// splitting holds the hashes a split runs on: two at once would remove each other's adds.
var splitting sync.Map

var reHexHash = regexp.MustCompile(`^[0-9a-f]{40}$`)
