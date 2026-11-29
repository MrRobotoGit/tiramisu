package musicimport

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type deezerAlbum struct {
	ID          int    `json:"id"`
	Title       string `json:"title"`
	ReleaseDate string `json:"release_date"`
	RecordType  string `json:"record_type"`
	Artist      struct {
		Name string `json:"name"`
	} `json:"artist"`
}

// reLiveTitle spots a live recording, which Deezer files as a plain album.
var reLiveTitle = regexp.MustCompile(`(?i)[(\[][^)\]]*\blive\b`)

// reEdition is a trailing note naming an edition of the same recording ("(Remastered 2021)",
// "[Super Deluxe Edition]", " - 2011 Remaster"): MusicBrainz, Prowlarr and the folder name
// want the bare title. A note naming another work stays: "(Taylor's Version)", "(Drumless
// Edition)", "(Karaoke Version)".
var reEdition = regexp.MustCompile(`(?i)\s*(?:[(\[]\s*(?:\d{4}\s+)?(?:` + editionNote + `)(?:\s+\d{4})?\s*[)\]]|\s-\s(?:\d{4}\s+)?(?:` + editionNote + `)(?:\s+\d{4})?)\s*$`)

const editionNote = `(?:digitally\s+)?remaster(?:ed)?(?:\s+(?:version|edition))?|(?:super\s+)?deluxe(?:\s+(?:edition|version))?|deluxe\s*/\s*remaster(?:ed)?|remaster(?:ed)?\s*/\s*deluxe|` +
	`(?:expanded|anniversary|\d+(?:st|nd|rd|th)\s+anniversary|special|collector'?s|limited|bonus\s+tracks?|legacy)(?:\s+(?:deluxe\s+)?edition)?|` +
	`(?:mono|stereo|album|explicit|clean)(?:\s+version)?|reissue`

// CleanAlbumTitle drops the trailing edition notes Deezer appends to a title.
func CleanAlbumTitle(title string) string {
	for {
		clean := strings.TrimSpace(reEdition.ReplaceAllString(title, ""))
		if clean == title || clean == "" {
			return title
		}
		title = clean
	}
}

// albumSet collects Deezer albums of the wanted types, cleaned and deduplicated.
type albumSet struct {
	keep map[string]bool
	seen map[string]bool
	out  []ArtistReleaseGroup
}

func newAlbumSet(types []string) *albumSet {
	keep := map[string]bool{}
	for _, t := range types {
		keep[strings.ToLower(t)] = true
	}
	if len(keep) == 0 {
		keep["album"], keep["ep"] = true, true
	}
	return &albumSet{keep: keep, seen: map[string]bool{}}
}

func (c *albumSet) add(a deezerAlbum, artist string) {
	kind := strings.ToLower(a.RecordType)
	if !c.keep[kind] || reLiveTitle.MatchString(a.Title) {
		return
	}
	a.Title = strings.TrimSpace(a.Title)
	// Deezer often prefixes a compilation with the artist: "Lucio Dalla - 1968 Recording Session".
	if pre := artist + " - "; len(a.Title) > len(pre) && strings.EqualFold(a.Title[:len(pre)], pre) {
		a.Title = a.Title[len(pre):]
	}
	a.Title = CleanAlbumTitle(a.Title)
	key := artistIdentity(artist) + "\x00" + strings.ToLower(a.Title)
	if c.seen[key] {
		return
	}
	c.seen[key] = true
	primary := map[string]string{"album": "Album", "ep": "EP", "single": "Single"}[kind]
	c.out = append(c.out, ArtistReleaseGroup{Title: a.Title, Artist: artist, PrimaryType: primary,
		FirstReleaseDate: a.ReleaseDate, DeezerID: a.ID})
}

// discography adds the artist's albums, newest first; a reissue folds into the original.
func (d *Deezer) discography(ctx context.Context, artist DeezerArtist, c *albumSet) error {
	var all []deezerAlbum
	// Up to three pages: a prolific artist's first page holds only the recent years.
	for index := 0; index < 300; index += 100 {
		var page struct {
			Data []deezerAlbum `json:"data"`
			Next string        `json:"next"`
		}
		q := map[string][]string{"limit": {"100"}, "index": {strconv.Itoa(index)}}
		if err := d.get(ctx, "/artist/"+strconv.Itoa(artist.ID)+"/albums", q, &page); err != nil {
			if index == 0 {
				return err
			}
			break
		}
		all = append(all, page.Data...)
		if page.Next == "" || len(page.Data) == 0 {
			break
		}
	}
	// Oldest first so a remaster folds into the original and keeps its year, then newest first.
	sort.SliceStable(all, func(i, j int) bool { return all[i].ReleaseDate < all[j].ReleaseDate })
	from := len(c.out)
	for _, a := range all {
		c.add(a, artist.Name)
	}
	for i, j := from, len(c.out)-1; i < j; i, j = i+1, j-1 {
		c.out[i], c.out[j] = c.out[j], c.out[i]
	}
	return nil
}

// ArtistDiscography is the discography of the artist of that exact name on Deezer, newest
// first, of the given types; found=false when Deezer has no such artist. Results carry
// DeezerID and no release group id.
func (d *Deezer) ArtistDiscography(ctx context.Context, name string, types []string) ([]ArtistReleaseGroup, bool, error) {
	artist, found, err := d.FindArtist(ctx, name)
	if err != nil || !found {
		return nil, found, err
	}
	c := newAlbumSet(types)
	if err := d.discography(ctx, artist, c); err != nil {
		return nil, true, err
	}
	return c.out, true, nil
}

// SearchAlbumsText is the free-text album search on Deezer: the discography of the artist the
// text names (newest first), then the albums Deezer matches, of the given types (Album, EP,
// Single; empty = Album and EP). Results carry DeezerID and no release group id.
func (d *Deezer) SearchAlbumsText(ctx context.Context, text string, types []string, limit int) ([]ArtistReleaseGroup, error) {
	c := newAlbumSet(types)
	artist, found, err := d.FindArtist(ctx, text)
	if err != nil {
		return nil, err
	}
	if found {
		if err := d.discography(ctx, artist, c); err != nil {
			return nil, err
		}
	}
	var hits struct {
		Data []deezerAlbum `json:"data"`
	}
	if err := d.get(ctx, "/search/album", map[string][]string{"q": {text}, "limit": {strconv.Itoa(limit)}}, &hits); err != nil {
		if len(c.out) > 0 {
			return c.out, nil
		}
		return nil, err
	}
	for _, a := range hits.Data {
		c.add(a, a.Artist.Name)
	}
	return c.out, nil
}

// AlbumCover finds the Deezer album of that artist and title, for its cover: the Cover Art
// Archive has none for many small releases. ok=false when no result names both.
func (d *Deezer) AlbumCover(ctx context.Context, artist, album string) (id int, ok bool, err error) {
	var hits struct {
		Data []deezerAlbum `json:"data"`
	}
	q := fmt.Sprintf(`artist:"%s" album:"%s"`, strings.ReplaceAll(artist, `"`, ""), strings.ReplaceAll(album, `"`, ""))
	if err := d.get(ctx, "/search/album", map[string][]string{"q": {q}, "limit": {"10"}}, &hits); err != nil {
		return 0, false, err
	}
	want := albumKey(artist, CleanAlbumTitle(album))
	for _, a := range hits.Data {
		if albumKey(a.Artist.Name, CleanAlbumTitle(a.Title)) == want {
			return a.ID, true, nil
		}
	}
	return 0, false, nil
}
