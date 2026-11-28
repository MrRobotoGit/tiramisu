package libraryview

import (
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/musicimport"
)

const (
	pageTTL   = 24 * time.Hour // a person's or artist's page is asked upstream again a day later
	pageCache = 200            // pages kept in memory; the oldest goes first
	maxToAdd  = 60             // titles not in the library listed on a person's page
)

// PersonPage is someone's page in the drawer: what the library holds of theirs, then what TMDB
// credits them with that it does not.
type PersonPage struct {
	ID        int         `json:"id"`
	Name      string      `json:"name"`
	KnownFor  string      `json:"known_for,omitempty"` // Directing, Acting, Writing…
	Born      string      `json:"born,omitempty"`      // year
	Died      string      `json:"died,omitempty"`
	Place     string      `json:"place,omitempty"`
	Bio       string      `json:"bio,omitempty"`
	InLibrary []HeldTitle `json:"in_library"`
	ToAdd     []CreditRow `json:"to_add"`
}

// HeldTitle is a title of theirs the library holds: a film by path, a show by key.
type HeldTitle struct {
	Kind  string `json:"kind"` // film or series
	Path  string `json:"path,omitempty"`
	Key   string `json:"key,omitempty"`
	IMDB  string `json:"imdb,omitempty"`
	Title string `json:"title"`
	Year  string `json:"year,omitempty"`
	Role  string `json:"role"`
}

// CreditRow is a title the library lacks, with what the Add drawer needs to search it.
type CreditRow struct {
	Kind     string `json:"kind"` // movie or tv, as the Add drawer names them
	TMDBID   int    `json:"tmdb_id"`
	Title    string `json:"title"`
	Year     int    `json:"year,omitempty"`
	Poster   string `json:"poster,omitempty"`
	Overview string `json:"overview,omitempty"`
	Role     string `json:"role"`
}

// credited is one title of a person's credits, its roles merged.
type credited struct {
	tmdb.PersonCredit
	roles []string
	year  int
}

// Store keeps upstream answers across restarts (tiramisu.db); nil keeps them in memory only.
type Store interface {
	CacheGet(key string, maxAge time.Duration) ([]byte, bool)
	CachePut(key string, value []byte)
}

// pages keeps the upstream half of the person and artist pages for pageTTL, in memory and in
// the store.
type pages struct {
	store  Store
	mu     sync.Mutex
	person map[int]personEntry
	artist map[string]artistEntry
	deezer *musicimport.Deezer
}

type personEntry struct {
	at      time.Time
	p       *tmdb.Person
	credits []credited
}

// storedPerson is what the store keeps of a person: TMDB's answer, merged again on load.
type storedPerson struct {
	Person  *tmdb.Person        `json:"person"`
	Credits []tmdb.PersonCredit `json:"credits"`
}

type artistEntry struct {
	at      time.Time
	related []string
}

func (pg *pages) getPerson(id int) (personEntry, bool) {
	pg.mu.Lock()
	e, ok := pg.person[id]
	pg.mu.Unlock()
	if ok && time.Since(e.at) < pageTTL {
		return e, true
	}
	if pg.store == nil {
		return personEntry{}, false
	}
	data, ok := pg.store.CacheGet("tmdb-person:"+strconv.Itoa(id), pageTTL)
	var sp storedPerson
	if !ok || json.Unmarshal(data, &sp) != nil || sp.Person == nil {
		return personEntry{}, false
	}
	return personEntry{at: time.Now(), p: sp.Person, credits: mergeCredits(sp.Credits)}, true
}

func (pg *pages) putPerson(id int, e personEntry, raw []tmdb.PersonCredit) {
	pg.mu.Lock()
	if pg.person == nil || len(pg.person) >= pageCache {
		pg.person = map[int]personEntry{}
	}
	pg.person[id] = e
	pg.mu.Unlock()
	if pg.store != nil {
		if data, err := json.Marshal(storedPerson{Person: e.p, Credits: raw}); err == nil {
			pg.store.CachePut("tmdb-person:"+strconv.Itoa(id), data)
		}
	}
}

// Person builds someone's page from TMDB (asked once a day per person) and the library.
func (v *View) Person(ctx context.Context, p *posters, pg *pages, id int) (*PersonPage, error) {
	e, ok := pg.getPerson(id)
	if !ok {
		c, err := p.tmdbClient()
		if err != nil {
			return nil, err
		}
		person, raw, err := c.PersonDetails(ctx, id)
		if err != nil {
			return nil, err
		}
		e = personEntry{at: time.Now(), p: person, credits: mergeCredits(raw)}
		pg.putPerson(id, e, raw)
	}
	if _, err := v.Overview(); err != nil {
		return nil, err
	}
	v.mu.Lock()
	idx := v.idx
	v.mu.Unlock()
	out := &PersonPage{ID: e.p.ID, Name: e.p.Name, KnownFor: e.p.KnownFor, Place: e.p.PlaceOfBirth,
		Bio: e.p.Biography, Born: yearStr(e.p.Birthday), Died: yearStr(e.p.Deathday),
		InLibrary: []HeldTitle{}, ToAdd: []CreditRow{}}
	films := map[string][]Film{} // folded title -> films held under it
	for _, f := range idx.all {
		films[foldName(f.Title)] = append(films[foldName(f.Title)], f)
	}
	shows := map[string][]*seriesData{}
	for _, sd := range idx.series {
		shows[foldName(sd.Name)] = append(shows[foldName(sd.Name)], sd)
	}
	role := func(c credited) string { return strings.Join(c.roles, ", ") }
	for _, c := range e.credits {
		if held, ok := holds(c, films, shows); ok {
			held.Role = role(c)
			out.InLibrary = append(out.InLibrary, held)
			continue
		}
		if len(out.ToAdd) < maxToAdd && !(len(c.roles) == 1 && c.roles[0] == "self") {
			out.ToAdd = append(out.ToAdd, CreditRow{Kind: c.MediaType, TMDBID: c.ID, Title: c.title(), Year: c.year,
				Poster: c.PosterPath, Overview: c.Overview, Role: role(c)})
		}
	}
	return out, nil
}

func (c credited) title() string {
	if c.MediaType == "tv" {
		return c.Name
	}
	return c.Title
}

// holds finds a credit in the library: films and shows by folded title and year, as the syncs
// name them (the original title too, for films filed under it).
func holds(c credited, films map[string][]Film, shows map[string][]*seriesData) (HeldTitle, bool) {
	year := strconv.Itoa(c.year)
	if c.MediaType == "tv" {
		for _, n := range []string{c.Name, c.OriginalName} {
			for _, sd := range shows[foldName(n)] {
				if sd.Year == "" || sd.Year == year {
					return HeldTitle{Kind: "series", Key: sd.Key, Title: sd.Name, Year: sd.Year}, true
				}
			}
		}
		return HeldTitle{}, false
	}
	for _, n := range []string{c.Title, c.OriginalTitle} {
		for _, f := range films[foldName(n)] {
			if f.Year == "" || f.Year == year {
				return HeldTitle{Kind: "film", Path: f.Path, IMDB: f.IMDB, Title: f.Title, Year: f.Year}, true
			}
		}
	}
	return HeldTitle{}, false
}

// skipGenres are TMDB's talk and news shows: guest spots, not someone's work.
var skipGenres = map[int]bool{10767: true, 10763: true}

// mergeCredits keeps the credits that are someone's work (released, not a talk show, the main
// crew jobs; appearances as themselves marked "self"), one row per title with its roles, newest first.
func mergeCredits(raw []tmdb.PersonCredit) []credited {
	byKey := map[string]*credited{}
	var order []string
	for _, r := range raw {
		y := yearOf(r.ReleaseDate)
		if r.MediaType == "tv" {
			y = yearOf(r.FirstAirDate)
		}
		if y == 0 || (r.MediaType != "movie" && r.MediaType != "tv") || hasGenre(r.GenreIDs, skipGenres) {
			continue
		}
		var role string
		switch {
		case r.Job != "":
			role = crewRole(r.Job)
		case selfCredit(r.Character):
			role = "self" // kept to recognise a documentary held; never offered to add
		default:
			role = "actor"
		}
		if role == "" {
			continue
		}
		k := r.MediaType + strconv.Itoa(r.ID)
		c, ok := byKey[k]
		if !ok {
			c = &credited{PersonCredit: r, year: y}
			byKey[k] = c
			order = append(order, k)
		}
		if !contains(c.roles, role) {
			c.roles = append(c.roles, role)
		}
	}
	out := make([]credited, 0, len(order))
	for _, k := range order {
		out = append(out, *byKey[k])
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].year > out[b].year })
	return out
}

// crewRole names the jobs a page lists; others (editing, sound…) are not the person's own work.
func crewRole(job string) string {
	switch job {
	case "Director":
		return "director"
	case "Screenplay", "Writer", "Story", "Novel", "Author":
		return "writer"
	case "Creator":
		return "creator"
	case "Original Music Composer", "Music":
		return "composer"
	}
	return ""
}

func selfCredit(character string) bool {
	c := strings.ToLower(character)
	return c == "self" || c == "himself" || c == "herself" || c == "themselves" ||
		strings.HasPrefix(c, "self ") || strings.HasPrefix(c, "self -") || strings.Contains(c, "(archive footage)")
}

func hasGenre(ids []int, set map[int]bool) bool {
	for _, id := range ids {
		if set[id] {
			return true
		}
	}
	return false
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func yearOf(date string) int {
	if len(date) < 4 {
		return 0
	}
	y, _ := strconv.Atoi(date[:4])
	return y
}

func yearStr(date string) string {
	if y := yearOf(date); y > 0 {
		return strconv.Itoa(y)
	}
	return ""
}

// ArtistPage is an artist's page: the albums the library holds and the related artists it holds
// too. The discography to add comes from the public resolve-album endpoint.
type ArtistPage struct {
	Name      string   `json:"name"`
	InLibrary []Album  `json:"in_library"`
	Related   []string `json:"related"`
	// Warning says the related artists could not be read: the list is empty, not known empty.
	Warning string `json:"warning,omitempty"`
}

// Artist builds an artist's page: their albums from the library, related artists from Deezer
// (asked once a day per artist), kept to those the library holds.
func (v *View) Artist(ctx context.Context, pg *pages, name string) (*ArtistPage, error) {
	if _, err := v.Overview(); err != nil {
		return nil, err
	}
	v.mu.Lock()
	idx := v.idx
	v.mu.Unlock()
	key := foldName(name)
	out := &ArtistPage{Name: name, InLibrary: []Album{}, Related: []string{}}
	held := map[string]string{} // folded artist -> the library's spelling
	for _, a := range idx.albums {
		f := foldName(a.Artist)
		if f == key {
			out.InLibrary = append(out.InLibrary, a)
		} else if _, ok := held[f]; !ok {
			held[f] = a.Artist
		}
	}
	sort.SliceStable(out.InLibrary, func(i, j int) bool { return out.InLibrary[i].Year > out.InLibrary[j].Year })
	related, err := pg.related(ctx, name)
	if err != nil {
		v.d.Logf("[Library] related artists of %s: %v", name, err)
		out.Warning = "Deezer did not answer: related artists are not shown. Try again in a moment."
	}
	for _, r := range related {
		if n, ok := held[foldName(r)]; ok && !contains(out.Related, n) {
			out.Related = append(out.Related, n)
		}
	}
	return out, nil
}

// related asks Deezer for the artists related to name, cached for pageTTL.
func (pg *pages) related(ctx context.Context, name string) ([]string, error) {
	key := foldName(name)
	pg.mu.Lock()
	if e, ok := pg.artist[key]; ok && time.Since(e.at) < pageTTL {
		pg.mu.Unlock()
		return e.related, nil
	}
	pg.mu.Unlock()
	if pg.store != nil {
		var cached []string
		if data, ok := pg.store.CacheGet("deezer-related:"+key, pageTTL); ok && json.Unmarshal(data, &cached) == nil {
			return cached, nil
		}
	}
	pg.mu.Lock()
	if pg.deezer == nil {
		pg.deezer = musicimport.NewDeezer()
	}
	dz := pg.deezer
	pg.mu.Unlock()
	a, found, err := dz.FindArtist(ctx, name)
	if err != nil {
		return nil, err
	}
	var out []string
	if found {
		rel, err := dz.RelatedArtists(ctx, a.ID)
		if err != nil {
			return nil, err
		}
		for _, r := range rel {
			out = append(out, r.Name)
		}
	}
	pg.mu.Lock()
	if pg.artist == nil || len(pg.artist) >= pageCache {
		pg.artist = map[string]artistEntry{}
	}
	pg.artist[key] = artistEntry{at: time.Now(), related: out}
	pg.mu.Unlock()
	if pg.store != nil {
		if data, err := json.Marshal(out); err == nil {
			pg.store.CachePut("deezer-related:"+key, data)
		}
	}
	return out, nil
}
