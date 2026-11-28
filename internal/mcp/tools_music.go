package mcp

import (
	"context"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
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

func (b *realBackend) ArtistAlbums(ctx context.Context, artist string) ([]musicimport.ArtistReleaseGroup, error) {
	id, ok, err := b.brainz.SearchArtist(ctx, artist)
	if err != nil {
		return nil, fmt.Errorf("musicbrainz artist search: %w", err)
	}
	if !ok {
		return nil, fmt.Errorf("no MusicBrainz artist named %q", artist)
	}
	return b.brainz.ArtistAlbums(ctx, id, b.config().MusicDiscovery.AlbumTypes)
}

func (b *realBackend) FindAlbum(ctx context.Context, artist, album string) (musicimport.ReleaseGroup, bool, error) {
	return b.brainz.SearchReleaseGroup(ctx, artist, album)
}

func (b *realBackend) AlbumByID(ctx context.Context, rgID string) (musicimport.ReleaseGroup, bool, error) {
	return b.brainz.ReleaseGroupByID(ctx, rgID)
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
// albums whose title or artist holds every word. A discography MusicBrainz could not give is
// said in the warning, not hidden behind the title matches.
func (b *realBackend) SearchAlbums(ctx context.Context, text string) ([]musicimport.ArtistReleaseGroup, string, error) {
	out, warning := b.discography(ctx, text)
	more, err := b.brainz.SearchAlbums(ctx, text, 25)
	if err != nil {
		if len(out) > 0 {
			return out, "", nil // the discography is the answer that matters
		}
		return nil, "", err
	}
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
	key := strings.ToLower(strings.TrimSpace(text))
	b.discMu.Lock()
	if e, ok := b.disc[key]; ok && time.Since(e.at) < discTTL {
		b.discMu.Unlock()
		return e.groups, ""
	}
	b.discMu.Unlock()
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
	b.discMu.Lock()
	if b.disc == nil || len(b.disc) > 500 {
		b.disc = map[string]discEntry{}
	}
	b.disc[key] = discEntry{groups: groups, artist: ok, at: time.Now()}
	b.discMu.Unlock()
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
}

type AlbumsOutput struct {
	Albums []Album `json:"albums"`
	// Warning says present could not be checked: every false is then unknown.
	Warning string `json:"warning,omitempty"`
}

type AlbumSearchInput struct {
	Artist string `json:"artist"`
	Album  string `json:"album"`
	RGID   string `json:"rg_id" jsonschema:"from resolve_album"`
}

type AlbumCandidate struct {
	Hash    string `json:"hash"`
	Name    string `json:"name"`
	SizeMB  int64  `json:"size_mb"`
	Seeders int    `json:"seeders"`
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
}

// albumJob is what add_album needs from the search that found the release.
type albumJob struct {
	Artist, Album, RGID string
	Candidates          []musicimport.Candidate
	Warning             string
}

type AddAlbumInput struct {
	JobID string `json:"job_id" jsonschema:"the search_album job"`
	Hash  string `json:"hash" jsonschema:"the chosen candidate"`
}

func (s *server) registerMusic(srv *sdk.Server) {
	sdk.AddTool(srv, &sdk.Tool{
		Name:        "resolve_album",
		Description: "MusicBrainz identity of an album, or with no album the artist's discography (album types from music_discovery, no live or compilation), or with query a free-text search: the discography of the artist it names first, then albums whose title or artist holds every word. present=true means it is already in the library.",
	}, s.resolveAlbum)
	sdk.AddTool(srv, &sdk.Tool{
		Name:        "search_album",
		Description: "Start the music sync's own search for one album: Prowlarr, lossless only (FLAC), seeder floor and size cap from music_discovery. An album released only as MP3 returns no candidate. Returns a job_id.",
	}, s.searchAlbum)
	sdk.AddTool(srv, &sdk.Tool{
		Name:        "add_album",
		Description: "File the album release the user chose, exactly as the music sync would: MusicBrainz track ids, library naming, cue images split per track. Returns a job_id.",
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
			out.Albums = append(out.Albums, Album{RGID: g.ID, Title: g.Title, Artist: g.Artist, Year: yearOf(g.FirstReleaseDate), Type: typ})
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
			out.Albums = append(out.Albums, Album{RGID: g.ID, Title: g.Title, Artist: g.Artist, Year: yearOf(g.FirstReleaseDate), Type: g.PrimaryType})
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
		a.Present = committed.HasAlbumNamed(a.Artist, a.Title, a.RGID)
	}
	return nil, out, nil
}

func (s *server) searchAlbum(_ context.Context, _ *sdk.CallToolRequest, in AlbumSearchInput) (*sdk.CallToolResult, JobStarted, error) {
	if strings.TrimSpace(in.Artist) == "" || strings.TrimSpace(in.Album) == "" || in.RGID == "" {
		return errResult(fmt.Errorf("artist, album and rg_id are required: resolve_album returns them")), JobStarted{}, nil
	}
	job, err := s.jobs.Start("search_album", func(ctx context.Context) (any, error) {
		warning, err := s.checkReleaseGroup(ctx, in.Artist, in.Album, in.RGID)
		if err != nil {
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
	cand := *chosen
	job, err := s.jobs.Start("add_album", func(ctx context.Context) (any, error) {
		res, err := s.deps.Backend.AddAlbum(ctx, aj.Artist, aj.Album, aj.RGID, cand)
		if err != nil {
			return nil, err
		}
		added := &AlbumAdded{AlreadyPresent: res.AlreadyPresent, Files: []string{}}
		for _, f := range res.Files {
			added.Files = append(added.Files, f.Path)
		}
		return added, nil
	})
	if err != nil {
		return errResult(err), JobStarted{}, nil
	}
	return nil, JobStarted{JobID: job.ID}, nil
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

func albumView(aj *albumJob) *AlbumSearchView {
	v := &AlbumSearchView{Artist: aj.Artist, Album: aj.Album, RGID: aj.RGID, Candidates: []AlbumCandidate{}, Warning: aj.Warning}
	for _, c := range aj.Candidates {
		v.Candidates = append(v.Candidates, AlbumCandidate{Hash: c.Hash, Name: c.Title, SizeMB: c.Size >> 20, Seeders: c.Seeders})
	}
	return v
}
