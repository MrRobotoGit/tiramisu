package libraryview

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/musicimport"
)

const (
	posterMaxBytes = 1 << 20
	posterMissTTL  = 7 * 24 * time.Hour // no title or no image upstream: ask again a week later
	posterTimeout  = 20 * time.Second
	directorWait   = 4 * time.Second // the drawer does not wait longer for a first fetch
)

var (
	reIMDB = regexp.MustCompile(`^tt\d{7,10}$`)
	// imageBase is TMDB's image CDN at the width the page draws (122 px, 2x).
	imageBase = "https://image.tmdb.org/t/p/w342"
	// coverBase is the Cover Art Archive, by MusicBrainz release group.
	coverBase = "https://coverartarchive.org/release-group/"
)

// posters fetches the images the page shows once per title and keeps them on disk: the image
// (<stem>.img) and a small record (<stem>.meta) with the people credited. Films and shows come
// from TMDB, whose key the syncs share; album covers from MusicBrainz and the Cover Art Archive.
type posters struct {
	pruned atomic.Int64 // unix time of the last search-poster prune
	dir    string
	key    func() string
	client *http.Client
	logf   func(string, ...any)

	mu       sync.Mutex
	inflight map[string]chan struct{}
	sem      chan struct{} // TMDB fetches
	mbSem    chan struct{} // MusicBrainz fetches: paced at one a second, they queue apart
	tmdb     *tmdb.Client
	tmdbKey  string
	mb       *musicimport.MusicBrainz
	dz       *musicimport.Deezer
	dzBase   string // Deezer's API, "" for the real one (tests point it elsewhere)
}

// meta is what upstream said about a title. Found false: it does not know it. People are the
// film's directors or the show's creators, Cast a film's first billed actors; Director holds the
// names of records written before V 2, which are asked for again.
type meta struct {
	Found    bool          `json:"found"`
	V        int           `json:"v,omitempty"`
	Director []string      `json:"director,omitempty"`
	People   []tmdb.Credit `json:"people,omitempty"`
	Cast     []tmdb.Credit `json:"cast,omitempty"`
	Plot     string        `json:"plot,omitempty"`
}

// metaVersion is the record a details read trusts: V 1 lacks the people's ids, V 2 the plot
// and a show's cast.
const metaVersion = 3

// fetchFunc asks upstream about one title: the record, the image URL ("" for none), and an
// error about the record alone (the image is still stored, the record is asked for again).
type fetchFunc func(ctx context.Context) (m meta, image string, recErr error, err error)

func newPosters(dir string, key func() string, logf func(string, ...any)) *posters {
	// Temp files a crash left behind, and the miss markers of the first poster cache.
	for _, pattern := range []string{".poster-*", "*.none"} {
		old, _ := filepath.Glob(filepath.Join(dir, pattern))
		for _, f := range old {
			os.Remove(f)
		}
	}
	return &posters{dir: dir, key: key, logf: logf, client: &http.Client{Timeout: posterTimeout},
		inflight: map[string]chan struct{}{}, sem: make(chan struct{}, 3), mbSem: make(chan struct{}, 1)}
}

var (
	errNoPoster = errors.New("no poster")
	errNoKey    = errors.New("no TMDB key configured")
)

// Stems name a title's files: the IMDb id for a film, a digest of the folder or of artist and
// album otherwise (they are free text).
func showStem(folder string) string { return "tv-" + digest(folder) }
func albumStem(artist, album string) string {
	return "al-" + digest(strings.ToLower(artist)+"\x00"+strings.ToLower(album))
}
func digest(s string) string { h := sha1.Sum([]byte(s)); return hex.EncodeToString(h[:10]) }

// serveImage answers with the stem's image, fetching it once through fetch.
func (p *posters) serveImage(w http.ResponseWriter, r *http.Request, stem string, fetch fetchFunc) {
	path, err := p.get(r.Context(), stem, fetch)
	switch {
	case errors.Is(err, errNoPoster):
		w.Header().Set("Cache-Control", "max-age=86400")
		http.Error(w, "no image", http.StatusNotFound)
		return
	case err != nil:
		p.logf("[Library] image %s: %s", stem, redact(err))
		http.Error(w, "image unavailable", http.StatusBadGateway)
		return
	}
	// The type comes from the bytes: the system MIME table maps .img to a disk image.
	ct, err := sniff(path)
	if err != nil || !strings.HasPrefix(ct, "image/") {
		http.Error(w, "image unavailable", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "max-age=604800")
	http.ServeFile(w, r, path)
}

func sniff(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	return http.DetectContentType(head[:n]), nil
}

var reAPIKey = regexp.MustCompile(`api_key=[^&\s"']*`)

// redact keeps the TMDB key out of the log: net/http errors print the whole request URL.
func redact(err error) string { return reAPIKey.ReplaceAllString(err.Error(), "api_key=REDACTED") }

func (p *posters) paths(stem string) (img, rec string) {
	return filepath.Join(p.dir, stem+".img"), filepath.Join(p.dir, stem+".meta")
}

// known reports whether the cache answers for stem without asking upstream. For the image: the
// image, or a record young enough to trust its "no image". For the details: the record.
func (p *posters) known(stem string, details bool) bool {
	img, rec := p.paths(stem)
	fi, err := os.Stat(rec)
	if details {
		return err == nil && readMeta(rec).V >= metaVersion
	}
	if _, ierr := os.Stat(img); ierr == nil {
		return true
	}
	return err == nil && time.Since(fi.ModTime()) < posterMissTTL
}

// get returns the image file, fetching once when the cache does not know the title.
func (p *posters) get(ctx context.Context, stem string, fetch fetchFunc) (string, error) {
	err := p.ensure(ctx, stem, false, fetch)
	img, _ := p.paths(stem)
	if _, serr := os.Stat(img); serr == nil {
		return img, nil // a record failure does not hide an image the fetch did store
	}
	if err != nil {
		return "", err
	}
	return "", errNoPoster
}

// credits returns the people and cast upstream credits, nil when unknown; the drawer waits
// directorWait at most.
func (p *posters) credits(ctx context.Context, stem string, fetch fetchFunc) (people, cast []tmdb.Credit, plot string) {
	_, rec := p.paths(stem)
	if !p.known(stem, true) {
		wctx, cancel := context.WithTimeout(ctx, directorWait)
		defer cancel()
		if err := p.ensure(wctx, stem, true, fetch); err != nil && !errors.Is(err, context.DeadlineExceeded) &&
			!errors.Is(err, context.Canceled) && !errors.Is(err, errNoKey) {
			p.logf("[Library] details %s: %s", stem, redact(err))
		}
	}
	m := readMeta(rec)
	if m.V < 2 { // an old record while the new one is on its way: names without ids
		for _, n := range m.Director {
			people = append(people, tmdb.Credit{Name: n})
		}
		return people, nil, ""
	}
	return m.People, m.Cast, m.Plot
}

func readMeta(path string) meta {
	var m meta
	if data, err := os.ReadFile(path); err == nil {
		json.Unmarshal(data, &m)
	}
	return m
}

// names joins credits the way the drawer prints them.
func names(cs []tmdb.Credit) string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.Name)
	}
	return strings.Join(out, " & ")
}

// movieCredits is credits for a film.
func (p *posters) movieCredits(ctx context.Context, imdb string) (people, cast []tmdb.Credit, plot string) {
	if !reIMDB.MatchString(imdb) {
		return nil, nil, ""
	}
	return p.credits(ctx, imdb, p.movieFetch(imdb))
}

// ensure runs one fetch per title at a time: later askers wait for it and share its outcome.
func (p *posters) ensure(ctx context.Context, stem string, details bool, fetch fetchFunc) error {
	if p.known(stem, details) {
		return nil
	}
	p.mu.Lock()
	if p.known(stem, details) { // a fetch ended between the check and the lock
		p.mu.Unlock()
		return nil
	}
	if wait, busy := p.inflight[stem]; busy {
		p.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
		if p.known(stem, details) {
			return nil
		}
		return errors.New("the shared fetch for this title failed (logged by its first asker)")
	}
	done := make(chan struct{})
	p.inflight[stem] = done
	p.mu.Unlock()
	// The fetch keeps going when the asker gives up, and stays the only one for this title
	// until it ends: the next view uses what it stores.
	var ferr error
	go func() {
		ferr = p.store(stem, fetch)
		p.mu.Lock()
		delete(p.inflight, stem)
		p.mu.Unlock()
		close(done)
	}()
	select {
	case <-done:
		return ferr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// store runs fetch on its own deadline, not the asker's, and writes what it returns.
func (p *posters) store(stem string, fetch fetchFunc) error {
	fctx, cancel := context.WithTimeout(context.Background(), posterTimeout)
	defer cancel()
	sem := p.sem
	if strings.HasPrefix(stem, "al-") {
		sem = p.mbSem
	}
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-fctx.Done():
		return errors.New("too many fetches in flight")
	}
	img, rec := p.paths(stem)
	m, image, recErr, err := fetch(fctx)
	if err != nil {
		return err
	}
	if image != "" {
		if _, serr := os.Stat(img); serr != nil {
			if err := p.download(fctx, image, img); err != nil && !errors.Is(err, errNoPoster) {
				return err
			}
		}
	}
	if recErr != nil {
		return recErr
	}
	return writeMeta(rec, m)
}

func (p *posters) tmdbClient() (*tmdb.Client, error) {
	key := ""
	if p.key != nil {
		key = strings.TrimSpace(p.key())
	}
	if key == "" {
		return nil, errNoKey
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tmdb == nil || p.tmdbKey != key {
		p.tmdb, p.tmdbKey = tmdb.NewClient(key), key
	}
	return p.tmdb, nil
}

// movieFetch: poster and directors from TMDB. The poster does not depend on the credits.
func (p *posters) movieFetch(imdb string) fetchFunc {
	return func(ctx context.Context) (meta, string, error, error) {
		c, err := p.tmdbClient()
		if err != nil {
			return meta{}, "", nil, err
		}
		id, poster, plot, err := c.FindMovieInfo(ctx, imdb)
		if errors.Is(err, tmdb.ErrNotFound) {
			return meta{V: metaVersion}, "", nil, nil
		}
		if err != nil {
			return meta{}, "", nil, err
		}
		directors, cast, derr := c.MovieCredits(ctx, id)
		return meta{Found: true, V: metaVersion, People: directors, Cast: cast, Plot: plot}, tmdbImage(poster), derr, nil
	}
}

// tmdbCreditsFetch: a title to add's directors and first actors (a film) or creators (a show).
func (p *posters) tmdbCreditsFetch(kind string, id int) fetchFunc {
	return func(ctx context.Context) (meta, string, error, error) {
		c, err := p.tmdbClient()
		if err != nil {
			return meta{}, "", nil, err
		}
		if kind == "movie" {
			directors, cast, err := c.MovieCredits(ctx, id)
			if err != nil {
				return meta{}, "", nil, err
			}
			return meta{Found: true, V: metaVersion, People: directors, Cast: cast}, "", nil, nil
		}
		plot, creators, cast, err := c.TVPeople(ctx, id)
		if err != nil {
			return meta{}, "", nil, err
		}
		return meta{Found: true, V: metaVersion, People: creators, Cast: cast, Plot: plot}, "", nil, nil
	}
}

// showFetch: poster and creators from TMDB, by the folder's name and year.
func (p *posters) showFetch(name, year string) fetchFunc {
	return func(ctx context.Context) (meta, string, error, error) {
		c, err := p.tmdbClient()
		if err != nil {
			return meta{}, "", nil, err
		}
		poster, plot, creators, cast, err := c.TVInfo(ctx, name, year)
		if errors.Is(err, tmdb.ErrNotFound) {
			return meta{V: metaVersion}, "", nil, nil
		}
		if err != nil {
			return meta{}, "", nil, err
		}
		return meta{Found: true, V: metaVersion, People: creators, Cast: cast, Plot: plot}, tmdbImage(poster), nil, nil
	}
}

// searchTTL is how long a search poster (a title not in the library) is kept.
const searchTTL = 7 * 24 * time.Hour

// pruneSearch removes the search posters older than searchTTL, at most once an hour: the
// search must not grow the cache for good.
func (p *posters) pruneSearch() {
	now := time.Now()
	last := p.pruned.Load()
	if now.Unix()-last < 3600 || !p.pruned.CompareAndSwap(last, now.Unix()) {
		return
	}
	go func() {
		files, _ := filepath.Glob(filepath.Join(p.dir, "tmdb-*"))
		for _, f := range files {
			if st, err := os.Stat(f); err == nil && now.Sub(st.ModTime()) > searchTTL {
				os.Remove(f)
			}
		}
	}()
}

// coverFetch: an album's front cover by its release group, for a search result; Deezer's
// when the Cover Art Archive has none and the artist and title are known.
func (p *posters) coverFetch(rg, artist, album string) fetchFunc {
	return func(ctx context.Context) (meta, string, error, error) {
		url, err := p.caaOrDeezer(ctx, coverBase+rg+"/front-250", artist, album)
		if err != nil {
			return meta{}, "", nil, err
		}
		return meta{Found: true}, url, nil, nil
	}
}

// caaOrDeezer returns the Cover Art Archive URL when it holds an image, else the cover of the
// matching Deezer album, else the archive URL (its 404 is then recorded as no image). A Deezer
// failure is an error, so a passing outage is not recorded as "no image" for a week.
func (p *posters) caaOrDeezer(ctx context.Context, caa, artist, album string) (string, error) {
	if strings.TrimSpace(artist) == "" || strings.TrimSpace(album) == "" {
		return caa, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, caa, nil)
	if err != nil {
		return caa, nil
	}
	req.Header.Set("User-Agent", "tiramisu-library/1.0 (https://github.com/MrRobotoGit/tiramisu)")
	// The archive answers a redirect when it holds the image: that is enough, without
	// following it to the file the download fetches next anyway.
	head := &http.Client{Transport: p.client.Transport, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := head.Do(req)
	if err != nil {
		return caa, nil
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		return caa, nil
	}
	url, err := p.deezerCover(ctx, artist, album)
	if err != nil {
		return "", err
	}
	if url != "" {
		return url, nil
	}
	return caa, nil
}

// deezerCover is the cover URL of the Deezer album of that artist and title, "" when Deezer
// has none.
func (p *posters) deezerCover(ctx context.Context, artist, album string) (string, error) {
	p.mu.Lock()
	if p.dz == nil {
		p.dz = musicimport.NewDeezerAt(p.dzBase)
	}
	dz := p.dz
	p.mu.Unlock()
	id, ok, err := dz.AlbumCover(ctx, artist, album)
	if err != nil {
		return "", fmt.Errorf("deezer cover: %w", err)
	}
	if !ok {
		return "", nil
	}
	return "https://api.deezer.com/album/" + strconv.Itoa(id) + "/image?size=big", nil
}

// deezerCoverFetch: an album's cover by its Deezer id, for a search result.
func (p *posters) deezerCoverFetch(id string) fetchFunc {
	return func(context.Context) (meta, string, error, error) {
		return meta{Found: true}, "https://api.deezer.com/album/" + id + "/image?size=big", nil, nil
	}
}

// pathFetch: a TMDB poster by its path, for a search result.
func (p *posters) pathFetch(path string) fetchFunc {
	return func(context.Context) (meta, string, error, error) {
		return meta{Found: true}, tmdbImage(path), nil, nil
	}
}

// albumFetch: the release group from MusicBrainz (one request a second for the whole process),
// its front cover from the Cover Art Archive.
func (p *posters) albumFetch(artist, album string) fetchFunc {
	return func(ctx context.Context) (meta, string, error, error) {
		p.mu.Lock()
		if p.mb == nil {
			p.mb = musicimport.NewMusicBrainzBackground()
		}
		mb := p.mb
		p.mu.Unlock()
		rg, ok, err := mb.SearchReleaseGroup(ctx, artist, album)
		if err != nil {
			return meta{}, "", nil, err
		}
		if !ok || rg.ID == "" {
			// MusicBrainz does not know it; Deezer often does.
			url, err := p.deezerCover(ctx, artist, album)
			if err != nil {
				return meta{}, "", nil, err
			}
			if url != "" {
				return meta{Found: true}, url, nil, nil
			}
			return meta{}, "", nil, nil
		}
		url, err := p.caaOrDeezer(ctx, coverBase+rg.ID+"/front-250", artist, album)
		if err != nil {
			return meta{}, "", nil, err
		}
		return meta{Found: true}, url, nil, nil
	}
}

func tmdbImage(path string) string {
	if path == "" {
		return ""
	}
	return imageBase + path
}

// download stores one image; errNoPoster when the server has none (404).
func (p *posters) download(ctx context.Context, url, img string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "tiramisu-library/1.0 (https://github.com/MrRobotoGit/tiramisu)")
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return errNoPoster
	}
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "image/") {
		return fmt.Errorf("image host answered %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, posterMaxBytes+1))
	if err != nil {
		return err
	}
	if len(data) > posterMaxBytes {
		return errors.New("image larger than 1 MB")
	}
	return writeAtomic(img, data)
}

func writeMeta(path string, m meta) error {
	data, _ := json.Marshal(m)
	return writeAtomic(path, data)
}

func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".poster-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
