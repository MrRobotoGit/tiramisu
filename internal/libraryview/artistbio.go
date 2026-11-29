package libraryview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"tiramisu/internal/musicimport"
)

var errNotFound = errors.New("not found")

const (
	bioTTL     = 7 * 24 * time.Hour // the store keeps rows a week at most
	bioMissTTL = 7 * 24 * time.Hour
)

// ArtistBio is the opening of the artist's English Wikipedia article, with its link for credit.
type ArtistBio struct {
	Text string `json:"text"`
	URL  string `json:"url,omitempty"`
}

// bioSource reaches Wikidata and Wikipedia; tests point the bases elsewhere.
type bioSource struct {
	client    *http.Client
	wikidata  string
	wikipedia string
}

func newBioSource() *bioSource {
	return &bioSource{client: &http.Client{Timeout: 15 * time.Second},
		wikidata: "https://www.wikidata.org", wikipedia: "https://en.wikipedia.org"}
}

func (b *bioSource) getJSON(ctx context.Context, u string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "tiramisu-library/1.0 (https://github.com/MrRobotoGit/tiramisu)")
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return errNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: status %d", req.URL.Host, resp.StatusCode)
	}
	// The MediaWiki API answers its errors with 200: they must not read as "no article".
	if code := resp.Header.Get("MediaWiki-API-Error"); code != "" {
		return fmt.Errorf("%s: %s", req.URL.Host, code)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

// byDeezer finds the artist's Wikipedia article through the Deezer id Wikidata records
// (property P2722): an exact match, where a search by name picks homonyms.
func (b *bioSource) byDeezer(ctx context.Context, deezerID int) (ArtistBio, bool, error) {
	var found struct {
		Query struct {
			Search []struct {
				Title string `json:"title"`
			} `json:"search"`
		} `json:"query"`
	}
	q := url.Values{"action": {"query"}, "list": {"search"}, "format": {"json"},
		"srsearch": {"haswbstatement:P2722=" + strconv.Itoa(deezerID)}, "srlimit": {"1"}}
	if err := b.getJSON(ctx, b.wikidata+"/w/api.php?"+q.Encode(), &found); err != nil {
		return ArtistBio{}, false, fmt.Errorf("wikidata: %w", err)
	}
	if len(found.Query.Search) == 0 {
		return ArtistBio{}, false, nil
	}
	qid := found.Query.Search[0].Title
	var ent struct {
		Entities map[string]struct {
			Sitelinks map[string]struct {
				Title string `json:"title"`
			} `json:"sitelinks"`
		} `json:"entities"`
	}
	q = url.Values{"action": {"wbgetentities"}, "ids": {qid}, "props": {"sitelinks"}, "sitefilter": {"enwiki"}, "format": {"json"}}
	if err := b.getJSON(ctx, b.wikidata+"/w/api.php?"+q.Encode(), &ent); err != nil {
		return ArtistBio{}, false, fmt.Errorf("wikidata: %w", err)
	}
	title := ent.Entities[qid].Sitelinks["enwiki"].Title
	if title == "" {
		return ArtistBio{}, false, nil
	}
	var sum struct {
		Type        string `json:"type"`
		Extract     string `json:"extract"`
		ContentURLs struct {
			Desktop struct {
				Page string `json:"page"`
			} `json:"desktop"`
		} `json:"content_urls"`
	}
	err := b.getJSON(ctx, b.wikipedia+"/api/rest_v1/page/summary/"+url.PathEscape(strings.ReplaceAll(title, " ", "_")), &sum)
	if errors.Is(err, errNotFound) {
		return ArtistBio{}, false, nil
	}
	if err != nil {
		return ArtistBio{}, false, fmt.Errorf("wikipedia: %w", err)
	}
	text := strings.TrimSpace(sum.Extract)
	if text == "" || sum.Type == "disambiguation" {
		return ArtistBio{}, false, nil
	}
	link := sum.ContentURLs.Desktop.Page
	if !strings.HasPrefix(link, "https://en.wikipedia.org/") {
		link = ""
	}
	return ArtistBio{Text: text, URL: link}, true, nil
}

// dz is the Deezer client the pages share.
func (pg *pages) dz() *musicimport.Deezer {
	pg.mu.Lock()
	defer pg.mu.Unlock()
	if pg.deezer == nil {
		pg.deezer = musicimport.NewDeezer()
	}
	return pg.deezer
}

// artistBio is the Wikipedia opening for an artist Deezer knows by that exact name, cached
// bioTTL (bioMissTTL when there is none). ok=false: no article; an error is not cached.
func (pg *pages) artistBio(ctx context.Context, name string) (ArtistBio, bool, error) {
	key := foldName(name)
	if pg.store != nil {
		if data, hit := pg.store.CacheGet("artist-bio:"+key, bioTTL); hit {
			var b ArtistBio
			if json.Unmarshal(data, &b) == nil {
				return b, true, nil
			}
		}
		if _, hit := pg.store.CacheGet("artist-bio-none:"+key, bioMissTTL); hit {
			return ArtistBio{}, false, nil
		}
	}
	a, found, err := pg.dz().FindArtist(ctx, name)
	if err != nil {
		return ArtistBio{}, false, fmt.Errorf("deezer: %w", err)
	}
	var b ArtistBio
	ok := false
	if found {
		pg.mu.Lock()
		if pg.bios == nil {
			pg.bios = newBioSource()
		}
		src := pg.bios
		pg.mu.Unlock()
		if b, ok, err = src.byDeezer(ctx, a.ID); err != nil {
			return ArtistBio{}, false, err
		}
	}
	if pg.store != nil {
		if ok {
			if data, err := json.Marshal(b); err == nil {
				pg.store.CachePut("artist-bio:"+key, data)
			}
		} else {
			pg.store.CachePut("artist-bio-none:"+key, []byte("{}"))
		}
	}
	return b, ok, nil
}

// artistImageFetch: the artist's picture on Deezer, for an artist the library holds.
func (p *posters) artistImageFetch(name string) fetchFunc {
	return func(ctx context.Context) (meta, string, error, error) {
		p.mu.Lock()
		if p.dz == nil {
			p.dz = musicimport.NewDeezerAt(p.dzBase)
		}
		dz := p.dz
		p.mu.Unlock()
		a, found, err := dz.FindArtist(ctx, name)
		if err != nil {
			return meta{}, "", nil, fmt.Errorf("deezer artist: %w", err)
		}
		// An artist without a picture has an empty hash in its URL: Deezer's grey placeholder.
		if !found || a.Picture == "" || strings.Contains(a.Picture, "/artist//") {
			return meta{}, "", nil, nil
		}
		return meta{Found: true}, a.Picture, nil, nil
	}
}

// hasArtist reports an artist with an album in the last build.
func (v *View) hasArtist(name string) bool {
	if _, err := v.Overview(); err != nil {
		return false
	}
	key := foldName(name)
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, a := range v.idx.albums {
		if foldName(a.Artist) == key {
			return true
		}
	}
	return false
}
