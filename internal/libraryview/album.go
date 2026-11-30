package libraryview

import (
	"sort"
	"strings"
)

// AlbumDetail is the drawer of one album: its row, where it is filed and the release it came from.
type AlbumDetail struct {
	Album
	Folder    string `json:"folder"`  // section-relative "Artist/Album": the prefix Remove takes
	Release   string `json:"release"` // the torrent's name, or its folder for the album
	Torrents  int    `json:"torrents"`
	Size      int64  `json:"size"`
	Failures  int64  `json:"failures,omitempty"`   // failed checks of its torrents
	FirstFail int64  `json:"first_fail,omitempty"` // unix seconds
	LastFail  int64  `json:"last_fail,omitempty"`
	OpenIn    string `json:"open_in,omitempty"`
	OpenURL   string `json:"open_url,omitempty"`
}

// AlbumDetail returns the drawer for an album by artist and title as the library files them.
func (v *View) AlbumDetail(artist, album string) (*AlbumDetail, bool, error) {
	if _, err := v.Overview(); err != nil {
		return nil, false, err
	}
	v.mu.Lock()
	idx := v.idx
	v.mu.Unlock()
	x, ok := idx.albumX[albumKey(artist, album)]
	if !ok {
		return nil, false, nil
	}
	d := &AlbumDetail{Folder: x.folder, Release: x.source, Torrents: len(x.hashes), Size: x.size,
		Failures: x.failChecks(), FirstFail: x.firstFail / 1e9, LastFail: x.lastFail / 1e9}
	for _, a := range idx.albums {
		if a.Artist == artist && a.Album == album {
			d.Album = a
			break
		}
	}
	hashes := make([]string, 0, len(x.hashes))
	for h := range x.hashes {
		hashes = append(hashes, h)
	}
	sort.Strings(hashes)
	if len(hashes) == 1 {
		if r, ok := idx.refs[hashes[0]]; ok && strings.TrimSpace(r.Title) != "" {
			d.Release = r.Title
		}
	}
	d.OpenIn, d.OpenURL = v.openLink(album)
	return d, true, nil
}
