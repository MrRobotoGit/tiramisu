package musicimport

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// splitLibrary is the slice of the Library API refiling a pack needs.
type splitLibrary interface {
	libraryWriter
	AudioRows(ctx context.Context) ([]AudioRow, error)
	RemovePath(ctx context.Context, path string) error
}

// packBrainz is the slice of MusicBrainz a pack split needs: each album's release group
// and its tracklist.
type packBrainz interface {
	AlbumBrainz
	SearchReleaseGroup(ctx context.Context, artist, album string) (ReleaseGroup, bool, error)
}

// PackAlbumResult is one album of a split pack.
type PackAlbumResult struct {
	Title  string `json:"title"`
	RGID   string `json:"rg_id,omitempty"`
	Tracks int    `json:"tracks"`
	Error  string `json:"error,omitempty"`
}

// PackSplit is what SplitPack did.
type PackSplit struct {
	Artist string            `json:"artist"`
	Albums []PackAlbumResult `json:"albums"`
}

// ErrNotAPack is a torrent that holds a single album: there is nothing to split.
var ErrNotAPack = errors.New("the release holds a single album")

// SplitPack refiles a torrent of several albums that was filed as one album: each album
// goes to its own folder, with its release group and track ids. The torrent's
// projections are removed first (the same sources cannot be filed twice), so an album
// whose add fails is put back where it was.
func SplitPack(ctx context.Context, library splitLibrary, brainz packBrainz, hash, idStyle string, logf func(string, ...any)) (PackSplit, error) {
	hash = strings.ToLower(strings.TrimSpace(hash))
	rows, err := library.AudioRows(ctx)
	if err != nil {
		return PackSplit{}, fmt.Errorf("library: %w", err)
	}
	var own []AudioRow
	for _, r := range rows {
		if strings.EqualFold(r.Hash, hash) {
			own = append(own, r)
		}
	}
	if len(own) == 0 {
		return PackSplit{}, fmt.Errorf("nothing of release %s is in the library", hash)
	}
	artist, _, _ := strings.Cut(own[0].Path, "/")
	files, err := library.Inspect(ctx, hash, artist, nil)
	if err != nil {
		return PackSplit{}, fmt.Errorf("inspect %s: %w", hash, err)
	}
	albums := packAlbums(files, artist)
	if len(albums) < 2 {
		return PackSplit{}, ErrNotAPack
	}
	// Only the albums the library already held part of: the split moves them, it does
	// not file the rest of the discography.
	filed := map[string]bool{}
	for _, r := range own {
		filed[r.SourcePath] = true
	}
	var held []packAlbum
	for _, a := range albums {
		for _, f := range a.Files {
			if filed[f.SourcePath] {
				held = append(held, a)
				break
			}
		}
	}
	albums = held

	// Every album's identity first: MusicBrainz failing must not leave the pack half split.
	type plan struct {
		title string
		adds  []AddFile
		res   PackAlbumResult
	}
	var plans []plan
	for _, a := range albums {
		title := a.Title
		g, ok, err := brainz.SearchReleaseGroup(ctx, artist, title)
		if err != nil {
			return PackSplit{}, fmt.Errorf("MusicBrainz, %s / %s: %w", artist, title, err)
		}
		var tracks []ReleaseTrack
		group := ReleaseGroup{Artist: artist, Title: title}
		if ok && g.ID != "" && MatchesAlbum(g, artist, title) {
			group.ID, title = g.ID, g.Title
			tracks = groupTracks(ctx, brainz, g.ID, logf)
		}
		adds := albumAdds(artist, title, hash, a.Files, a.Dir, group, tracks, idStyle)
		plans = append(plans, plan{title: title, adds: adds, res: PackAlbumResult{Title: title, RGID: group.ID, Tracks: len(adds)}})
	}

	// From here on the library is half moved: a cancelled job must still put back what it
	// took out, so the rest runs to the end.
	ctx = context.WithoutCancel(ctx)
	for i, r := range own {
		if err := library.RemovePath(ctx, r.Path); err != nil {
			restore(ctx, library, hash, artist, own[:i], logf) // only what is already gone
			return PackSplit{}, fmt.Errorf("remove %s: %w", r.Path, err)
		}
	}
	out := PackSplit{Artist: artist}
	var failed []AddFile
	for _, p := range plans {
		if len(p.adds) == 0 {
			continue
		}
		if _, err := library.Add(ctx, hash, artist+" - "+p.title, nil, p.adds); err != nil {
			p.res.Error = err.Error()
			failed = append(failed, p.adds...)
			logf("split %s: %s / %s: %v", hash, artist, p.title, err)
		}
		out.Albums = append(out.Albums, p.res)
	}
	if len(failed) > 0 {
		// The failed albums' tracks go back to their old paths, so nothing goes missing.
		bySource := map[string]bool{}
		for _, a := range failed {
			bySource[fmt.Sprint(a.SourcePath, "\x00", a.CueTrack)] = true
		}
		var back []AudioRow
		for _, r := range own {
			if bySource[fmt.Sprint(r.SourcePath, "\x00", r.CueTrack)] {
				back = append(back, r)
			}
		}
		restore(ctx, library, hash, artist, back, logf)
	}
	return out, nil
}

// groupTracks reads the tracklist of the release group's best release, nil when unknown.
func groupTracks(ctx context.Context, brainz AlbumBrainz, rgID string, logf func(string, ...any)) []ReleaseTrack {
	releases, err := brainz.GroupReleases(ctx, rgID)
	if err != nil {
		logf("releases of %s: %v", rgID, err)
		return nil
	}
	var best *RecordingRelease
	for i := range releases {
		if best == nil || betterRelease(releases[i], *best) {
			best = &releases[i]
		}
	}
	if best == nil {
		return nil
	}
	_, tracks, ok, err := brainz.ReleaseDetails(ctx, best.ReleaseID)
	if err != nil || !ok {
		return nil
	}
	return tracks
}

// restore files rows back at their old paths with their old ids. A cue track comes back
// without the tags it was filed with: the registry does not keep them.
func restore(ctx context.Context, library splitLibrary, hash, artist string, rows []AudioRow, logf func(string, ...any)) {
	if len(rows) == 0 {
		return
	}
	adds := make([]AddFile, 0, len(rows))
	for _, r := range rows {
		adds = append(adds, AddFile{SourcePath: r.SourcePath, Path: r.Path, ExternalID: r.ExternalID, ExternalIDNamespace: "musicbrainz", CueTrack: r.CueTrack})
	}
	if _, err := library.Add(ctx, hash, artist, nil, adds); err != nil {
		logf("split %s: could not put %d track(s) back: %v", hash, len(adds), err)
	}
}
