package libraryview

import (
	"net/url"
	"strings"
	"time"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/mkvinfo"
)

// headProbe is how much of the warm head is read to find the duration in the MKV header.
const headProbe = 2 << 20

// Detail is the drawer of one film: what the engine knows, nothing fetched from the swarm.
type Detail struct {
	Film
	Audio       []string      `json:"audio"`
	Release     string        `json:"release,omitempty"` // torrent name
	TorrentAdd  int64         `json:"torrent_added,omitempty"`
	LastUsed    int64         `json:"last_used,omitempty"`
	HeadBytes   int64         `json:"head_bytes"`
	TailReady   bool          `json:"tail_ready"`
	DurationSec int64         `json:"duration_sec,omitempty"`
	BitrateKbps int64         `json:"bitrate_kbps,omitempty"`
	Director    string        `json:"director,omitempty"`
	People      []tmdb.Credit `json:"people,omitempty"`   // the directors, with the ids their pages take
	Cast        []tmdb.Credit `json:"cast,omitempty"`     // the first billed actors
	Plot        string        `json:"plot,omitempty"`     // TMDB's overview
	OpenIn      string        `json:"open_in,omitempty"`  // "Plex" or "Jellyfin"
	OpenURL     string        `json:"open_url,omitempty"` // that server's web app, searching this title
	Failures    int           `json:"failures,omitempty"`
	FirstFail   int64         `json:"first_fail,omitempty"`
	LastFail    int64         `json:"last_fail,omitempty"`
}

// Title returns the drawer for a film, by its FUSE-relative path; false when unknown.
func (v *View) Title(path string) (*Detail, bool, error) {
	if _, err := v.Overview(); err != nil {
		return nil, false, err
	}
	v.mu.Lock()
	idx := v.idx
	v.mu.Unlock()
	f, ok := idx.films[path]
	if !ok {
		return nil, false, nil
	}
	d := &Detail{Film: f, Audio: audioTags(f.physical)}
	if d.Audio == nil {
		d.Audio = []string{}
	}
	if r, ok := idx.refs[strings.ToLower(f.Hash)]; ok {
		d.Release, d.TorrentAdd, d.LastUsed = r.Title, r.Timestamp, r.LastUsed
	}
	if fl, ok := idx.failures[strings.ToLower(f.Hash)]; ok {
		d.Failures, d.FirstFail, d.LastFail = fl.Count, fl.First, fl.Last
	}
	if d.Release != "" {
		d.Audio = mergeTags(d.Audio, audioTags(d.Release))
	}
	if w := v.d.Warm(); w != nil && f.Hash != "" {
		d.HeadBytes, _, d.TailReady = w.Peek(f.Hash, f.fileIdx)
		if d.HeadBytes > 0 {
			buf := make([]byte, min(d.HeadBytes, headProbe))
			if n, _ := w.PeekHead(f.Hash, f.fileIdx, buf); n > 0 {
				if dur, ok := mkvinfo.Duration(buf[:n]); ok && dur > 0 {
					d.DurationSec = int64(dur / time.Second)
					if d.DurationSec > 0 && f.Size > 0 {
						d.BitrateKbps = f.Size * 8 / d.DurationSec / 1000
					}
				}
			}
		}
	}
	d.OpenIn, d.OpenURL = v.openLink(f.Title)
	return d, true, nil
}

// openLink points at the media server's own web app, searching the title: the server knows
// where it filed the file, Tiramisu only knows the stub.
func (v *View) openLink(title string) (string, string) {
	if v.d.MediaServer == nil {
		return "", ""
	}
	kind, base := v.d.MediaServer()
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", ""
	}
	q := url.QueryEscape(title)
	switch strings.ToLower(kind) {
	case "jellyfin":
		return "Jellyfin", base + "/web/#/search.html?query=" + q
	case "plex", "":
		return "Plex", base + "/web/index.html#!/search?query=" + q
	}
	return "", ""
}

func mergeTags(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range append(append([]string{}, a...), b...) {
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	if out == nil {
		return []string{}
	}
	return out
}
