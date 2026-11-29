package musicimport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// errMusicBrainzNotFound is a 404 answer, which for this pipeline is a normal
// outcome (a stale Plex id) rather than a failure.
var errMusicBrainzNotFound = errors.New("musicbrainz: not found")

// errMusicBrainzBadRequest is a 400: for an id lookup, an id that is not an MBID.
var errMusicBrainzBadRequest = errors.New("musicbrainz: bad request")

// errMusicBrainzBusy marks an answer the server may give differently a moment later.
var errMusicBrainzBusy = errors.New("musicbrainz: temporarily unavailable")

// ReleaseGroup is the album-level identity the Library API stores for a projection.
type ReleaseGroup struct {
	ID     string
	Artist string
	Title  string
}

// ReleaseTrack is one entry of a release's tracklist. Plex stores and sends the
// track id, not the recording id: MusicBrainz has no lookup endpoint for it, but the
// release's own tracklist is where it lives.
type ReleaseTrack struct {
	ID        string // MusicBrainz track id, the one Plex speaks
	Recording string
	Medium    int
	Position  string // the track's number inside its medium, verbatim
	Title     string
}

// MusicBrainz resolves release ids and searches release groups. Its requests are
// spaced at MusicBrainz's one per second, cached by the caller's state file.
type MusicBrainz struct {
	baseURL string
	userAg  string
	rate    time.Duration
	http    *http.Client

	mu         sync.Mutex
	next       time.Time
	shared     bool
	background bool // yields the shared pace to interactive requests
}

var (
	sharedMu   sync.Mutex
	sharedNext time.Time
	// sharedWaiting counts interactive requests queued on the shared pace.
	sharedWaiting int
)

func NewMusicBrainz() *MusicBrainz {
	return &MusicBrainz{
		baseURL: "https://musicbrainz.org/ws/2",
		userAg:  "tiramisu-musicimport/1.0 (https://github.com/MrRobotoGit/tiramisu)",
		rate:    1100 * time.Millisecond,
		http:    &http.Client{Timeout: 30 * time.Second},
		shared:  true,
	}
}

// NewMusicBrainzBackground is a client for work nobody is waiting on (the music sync,
// library covers): it never books a slot ahead, so a search from the page goes first.
func NewMusicBrainzBackground() *MusicBrainz {
	m := NewMusicBrainz()
	m.background = true
	return m
}

// ReleaseDetails follows the release Plex stored to its release group and reads its
// tracklist in the same call. The tracklist is the only place a track id resolves.
func (m *MusicBrainz) ReleaseDetails(ctx context.Context, releaseID string) (ReleaseGroup, []ReleaseTrack, bool, error) {
	if strings.TrimSpace(releaseID) == "" {
		return ReleaseGroup{}, nil, false, nil
	}
	var release struct {
		Title        string `json:"title"`
		ReleaseGroup struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"release-group"`
		ArtistCredit []struct {
			Name string `json:"name"`
		} `json:"artist-credit"`
		Media []struct {
			Position int `json:"position"`
			Tracks   []struct {
				ID        string `json:"id"`
				Number    string `json:"number"`
				Title     string `json:"title"`
				Recording struct {
					ID string `json:"id"`
				} `json:"recording"`
			} `json:"tracks"`
		} `json:"media"`
	}
	err := m.get(ctx, "/release/"+url.PathEscape(releaseID), url.Values{"inc": {"release-groups+artist-credits+recordings"}}, &release)
	if errors.Is(err, errMusicBrainzNotFound) {
		return ReleaseGroup{}, nil, false, nil
	}
	if err != nil {
		return ReleaseGroup{}, nil, false, err
	}
	if release.ReleaseGroup.ID == "" {
		return ReleaseGroup{}, nil, false, nil
	}
	var tracks []ReleaseTrack
	for _, medium := range release.Media {
		for _, track := range medium.Tracks {
			tracks = append(tracks, ReleaseTrack{
				ID:        track.ID,
				Recording: track.Recording.ID,
				Medium:    medium.Position,
				Position:  track.Number,
				Title:     track.Title,
			})
		}
	}
	return ReleaseGroup{
		ID:     release.ReleaseGroup.ID,
		Title:  release.ReleaseGroup.Title,
		Artist: strings.Join(artistNames(release.ArtistCredit), ", "),
	}, tracks, true, nil
}

// SearchReleaseGroup looks a release group up by artist and title, for albums Plex
// never matched or whose stored id no longer resolves.
func (m *MusicBrainz) SearchReleaseGroup(ctx context.Context, artist, title string) (ReleaseGroup, bool, error) {
	if strings.TrimSpace(title) == "" {
		return ReleaseGroup{}, false, nil
	}
	query := fmt.Sprintf(`releasegroup:"%s"`, strings.ReplaceAll(title, `"`, " "))
	if strings.TrimSpace(artist) != "" {
		query += fmt.Sprintf(` AND artist:"%s"`, strings.ReplaceAll(artist, `"`, " "))
	}
	var result struct {
		ReleaseGroups []struct {
			ID             string   `json:"id"`
			Title          string   `json:"title"`
			Score          int      `json:"score"`
			PrimaryType    string   `json:"primary-type"`
			SecondaryTypes []string `json:"secondary-types"`
			AC             []struct {
				Name string `json:"name"`
			} `json:"artist-credit"`
		} `json:"release-groups"`
	}
	if err := m.get(ctx, "/release-group", url.Values{"query": {query}, "limit": {"5"}}, &result); err != nil {
		return ReleaseGroup{}, false, err
	}
	best := ReleaseGroup{}
	bestScore, bestKind := 0, 0
	for _, rg := range result.ReleaseGroups {
		if rg.ID == "" {
			continue
		}
		// Prefer an exact title match over a fuzzier, higher-scored suggestion.
		score := rg.Score
		if strings.EqualFold(strings.TrimSpace(rg.Title), strings.TrimSpace(title)) {
			score += 100
		}
		// On a tie a studio album wins, then any album: an interview or a single sharing
		// the title is the wrong record. A zero score never wins on its type alone.
		kind := 0
		if strings.EqualFold(rg.PrimaryType, "Album") {
			kind = 1
			if len(rg.SecondaryTypes) == 0 {
				kind = 2
			}
		}
		if score > bestScore || (score > 0 && score == bestScore && kind > bestKind) {
			bestScore, bestKind = score, kind
			best = ReleaseGroup{
				ID:     rg.ID,
				Title:  rg.Title,
				Artist: strings.Join(artistNames(rg.AC), ", "),
			}
		}
	}
	return best, best.ID != "", nil
}

func artistNames(credit []struct {
	Name string `json:"name"`
}) []string {
	names := make([]string, 0, len(credit))
	for _, ac := range credit {
		if name := strings.TrimSpace(ac.Name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// RecordingRelease is one release a recommended recording appears on, projected down
// to what the discovery needs: the release (its tracklist), the group (the album
// identity) and the group's type. Tags are JSON because the discovery state caches
// the answer.
type RecordingRelease struct {
	ReleaseID         string   `json:"release_id"`
	ReleaseGroupID    string   `json:"release_group_id"`
	ReleaseGroupTitle string   `json:"release_group_title,omitempty"`
	PrimaryType       string   `json:"primary_type,omitempty"`
	SecondaryTypes    []string `json:"secondary_types,omitempty"`
	Status            string   `json:"status,omitempty"`
	Date              string   `json:"date,omitempty"`
}

// RecordingReleases lists the releases a recording appears on. A recording that
// disappeared from MusicBrainz (merged ids) answers 404: an empty list, not a failure,
// the recommendation is simply unusable.
func (m *MusicBrainz) RecordingReleases(ctx context.Context, recordingMBID string) ([]RecordingRelease, error) {
	if strings.TrimSpace(recordingMBID) == "" {
		return nil, nil
	}
	var result struct {
		Releases []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Date   string `json:"date"`
			Group  struct {
				ID             string   `json:"id"`
				Title          string   `json:"title"`
				PrimaryType    string   `json:"primary-type"`
				SecondaryTypes []string `json:"secondary-types"`
			} `json:"release-group"`
		} `json:"releases"`
	}
	err := m.get(ctx, "/recording/"+url.PathEscape(recordingMBID),
		url.Values{"inc": {"releases+release-groups"}}, &result)
	if errors.Is(err, errMusicBrainzNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]RecordingRelease, 0, len(result.Releases))
	for _, r := range result.Releases {
		if r.ID == "" || r.Group.ID == "" {
			continue
		}
		out = append(out, RecordingRelease{
			ReleaseID:         r.ID,
			ReleaseGroupID:    r.Group.ID,
			ReleaseGroupTitle: r.Group.Title,
			PrimaryType:       r.Group.PrimaryType,
			SecondaryTypes:    r.Group.SecondaryTypes,
			Status:            r.Status,
			Date:              r.Date,
		})
	}
	return out, nil
}

// ReleaseGroupOfRelease projects a release id down to its release group, the identity
// the dedup compares. Lighter than ReleaseDetails: no tracklist.
func (m *MusicBrainz) ReleaseGroupOfRelease(ctx context.Context, releaseID string) (string, bool, error) {
	if strings.TrimSpace(releaseID) == "" {
		return "", false, nil
	}
	var result struct {
		ReleaseGroup struct {
			ID string `json:"id"`
		} `json:"release-group"`
	}
	err := m.get(ctx, "/release/"+url.PathEscape(releaseID), url.Values{"inc": {"release-groups"}}, &result)
	if errors.Is(err, errMusicBrainzNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return result.ReleaseGroup.ID, result.ReleaseGroup.ID != "", nil
}

// ArtistReleaseGroup is one album of an artist's discography, with the date of its
// first edition: a reissue keeps the original date, so it never looks new.
type ArtistReleaseGroup struct {
	ID               string
	Title            string
	Artist           string   // the credit as MusicBrainz prints it, join phrases included
	ArtistMBIDs      []string // every artist of the credit
	PrimaryType      string
	SecondaryTypes   []string
	FirstReleaseDate string
	DeezerID         int // set on a Deezer search result, which has no release group yet
}

// RecentReleaseGroups searches the release groups credited to any of the artists whose
// first edition falls between from and to, restricted to the given primary types
// (empty = all). The filter runs on MusicBrainz, so one request covers a batch of
// artists instead of paging through each discography.
func (m *MusicBrainz) RecentReleaseGroups(ctx context.Context, artistMBIDs []string, types []string, from, to time.Time) ([]ArtistReleaseGroup, error) {
	if len(artistMBIDs) == 0 {
		return nil, nil
	}
	query := fmt.Sprintf("arid:(%s) AND firstreleasedate:[%s TO %s]",
		strings.Join(artistMBIDs, " OR "), from.Format("2006-01-02"), to.Format("2006-01-02"))
	return m.searchReleaseGroups(ctx, query+typeClause(types))
}

// ArtistAlbums lists the release groups of one artist restricted to the given primary
// types: enough to date a debut, which for a new artist is a single page.
func (m *MusicBrainz) ArtistAlbums(ctx context.Context, artistMBID string, types []string) ([]ArtistReleaseGroup, error) {
	if strings.TrimSpace(artistMBID) == "" {
		return nil, nil
	}
	return m.searchReleaseGroups(ctx, "arid:"+artistMBID+typeClause(types))
}

func typeClause(types []string) string {
	if len(types) == 0 {
		return ""
	}
	clauses := make([]string, len(types))
	for i, t := range types {
		clauses[i] = "primarytype:" + strings.ToLower(t)
	}
	return " AND (" + strings.Join(clauses, " OR ") + ")"
}

// searchReleaseGroups runs a release-group search and follows its pages.
func (m *MusicBrainz) searchReleaseGroups(ctx context.Context, query string) ([]ArtistReleaseGroup, error) {
	var out []ArtistReleaseGroup
	for {
		groups, count, err := m.releaseGroupPage(ctx, query, 100, len(out))
		if err != nil {
			return nil, err
		}
		out = append(out, groups...)
		if len(groups) == 0 || len(out) >= count {
			return out, nil
		}
	}
}

// SearchAlbums is a free-text album search on the title or the artist, best matches first: one
// page, for a search box.
func (m *MusicBrainz) SearchAlbums(ctx context.Context, text string, limit int) ([]ArtistReleaseGroup, error) {
	// Lower case: MusicBrainz matches case-insensitively, and AND/OR/NOT typed in capitals
	// would otherwise be read as operators.
	words := strings.Fields(strings.ToLower(text))
	if len(words) == 0 {
		return nil, nil
	}
	groups, _, err := m.releaseGroupPage(ctx, albumQuery(words, false), limit, 0)
	if err != nil || len(groups) > 0 {
		return groups, err
	}
	// Nothing exact: one misspelt letter ("pip millet" for Pip Millett) is a typo, not a miss.
	groups, _, err = m.releaseGroupPage(ctx, albumQuery(words, true), limit, 0)
	return groups, err
}

// albumQuery requires every word, in the title or in the artist: "dune part two" is not
// "America Part Two". fuzzy lets each word differ by its typoBudget.
func albumQuery(words []string, fuzzy bool) string {
	q := strings.Join(queryTerms(words, fuzzy), " AND ")
	return fmt.Sprintf("(releasegroup:(%s) OR artist:(%s)) AND primarytype:album", q, q)
}

func queryTerms(words []string, fuzzy bool) []string {
	terms := make([]string, len(words))
	for i, w := range words {
		terms[i] = luceneEscape(w)
		if n := typoBudget(w); fuzzy && n > 0 {
			terms[i] += fmt.Sprintf("~%d", n)
		}
	}
	return terms
}

// typoBudget is the edits a typed word may differ by: none under four letters, where one
// edit makes another word, one up to seven, two from eight.
func typoBudget(w string) int {
	switch n := len([]rune(w)); {
	case n >= 8:
		return 2
	case n >= 4:
		return 1
	}
	return 0
}

// sameNameTolerant says whether typed names candidate, word for word, each word within its typoBudget.
func sameNameTolerant(typed, candidate string) bool {
	a, b := strings.Fields(strings.ToLower(typed)), strings.Fields(strings.ToLower(candidate))
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if editDistance(a[i], b[i]) > typoBudget(a[i]) {
			return false
		}
	}
	return true
}

func editDistance(a, b string) int {
	x, y := []rune(a), []rune(b)
	prev := make([]int, len(y)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(x); i++ {
		cur := make([]int, len(y)+1)
		cur[0] = i
		for j := 1; j <= len(y); j++ {
			cost := 1
			if x[i-1] == y[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(y)]
}

// luceneEscape neutralises the query syntax of MusicBrainz's search in user text.
func luceneEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune(`+-&|!(){}[]^"~*?:\/`, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (m *MusicBrainz) releaseGroupPage(ctx context.Context, query string, limit, offset int) ([]ArtistReleaseGroup, int, error) {
	var page struct {
		Count  int `json:"count"`
		Groups []struct {
			ID             string   `json:"id"`
			Title          string   `json:"title"`
			PrimaryType    string   `json:"primary-type"`
			SecondaryTypes []string `json:"secondary-types"`
			FirstRelease   string   `json:"first-release-date"`
			Credit         []struct {
				Name       string `json:"name"`
				JoinPhrase string `json:"joinphrase"`
				Artist     struct {
					ID string `json:"id"`
				} `json:"artist"`
			} `json:"artist-credit"`
		} `json:"release-groups"`
	}
	values := url.Values{"query": {query}, "limit": {fmt.Sprint(limit)}, "offset": {fmt.Sprint(offset)}}
	if err := m.get(ctx, "/release-group", values, &page); err != nil {
		return nil, 0, err
	}
	out := make([]ArtistReleaseGroup, 0, len(page.Groups))
	for _, g := range page.Groups {
		var credit strings.Builder
		group := ArtistReleaseGroup{ID: g.ID, Title: g.Title, PrimaryType: g.PrimaryType, SecondaryTypes: g.SecondaryTypes, FirstReleaseDate: g.FirstRelease}
		for _, c := range g.Credit {
			credit.WriteString(c.Name + c.JoinPhrase)
			if c.Artist.ID != "" {
				group.ArtistMBIDs = append(group.ArtistMBIDs, c.Artist.ID)
			}
		}
		group.Artist = strings.TrimSpace(credit.String())
		out = append(out, group)
	}
	return out, page.Count, nil
}

// ReleaseGroupByID reads one release group's title and credit: the check that an id
// names the album the caller means. A group MusicBrainz does not know is not found.
func (m *MusicBrainz) ReleaseGroupByID(ctx context.Context, rgID string) (ReleaseGroup, bool, error) {
	if strings.TrimSpace(rgID) == "" {
		return ReleaseGroup{}, false, nil
	}
	var rg struct {
		ID    string `json:"id"`
		Title string `json:"title"`
		AC    []struct {
			Name string `json:"name"`
		} `json:"artist-credit"`
	}
	err := m.get(ctx, "/release-group/"+url.PathEscape(rgID), url.Values{"inc": {"artist-credits"}}, &rg)
	if errors.Is(err, errMusicBrainzNotFound) || errors.Is(err, errMusicBrainzBadRequest) {
		return ReleaseGroup{}, false, nil
	}
	if err != nil {
		return ReleaseGroup{}, false, err
	}
	return ReleaseGroup{ID: rg.ID, Title: rg.Title, Artist: strings.Join(artistNames(rg.AC), ", ")}, rg.ID != "", nil
}

// MatchesAlbum reports whether g is the album named artist / title, by the names the
// library compares on. A collaboration matches any of its credited artists.
func MatchesAlbum(g ReleaseGroup, artist, title string) bool {
	if nameKey(g.Title) != nameKey(title) {
		return false
	}
	want := artistIdentity(artist)
	for _, credited := range strings.Split(g.Artist, ", ") {
		if artistIdentity(credited) == want {
			return true
		}
	}
	return artistIdentity(g.Artist) == want
}

// GroupReleases lists the official releases of a release group: the editions a
// tracklist can be read from.
func (m *MusicBrainz) GroupReleases(ctx context.Context, rgID string) ([]RecordingRelease, error) {
	if strings.TrimSpace(rgID) == "" {
		return nil, nil
	}
	var result struct {
		Releases []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
			Date   string `json:"date"`
		} `json:"releases"`
	}
	err := m.get(ctx, "/release", url.Values{"release-group": {rgID}, "status": {"official"}, "limit": {"100"}}, &result)
	if errors.Is(err, errMusicBrainzNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]RecordingRelease, 0, len(result.Releases))
	for _, r := range result.Releases {
		if r.ID != "" {
			out = append(out, RecordingRelease{ReleaseID: r.ID, ReleaseGroupID: rgID, Status: r.Status, Date: r.Date})
		}
	}
	return out, nil
}

// SearchArtist resolves an artist name to its MusicBrainz id: the seed fallback for
// the artists Plex never matched. An exact name beats a higher fuzzy score.
func (m *MusicBrainz) SearchArtist(ctx context.Context, name string) (string, bool, error) {
	if strings.TrimSpace(name) == "" {
		return "", false, nil
	}
	var result struct {
		Artists []struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			Score int    `json:"score"`
		} `json:"artists"`
	}
	query := fmt.Sprintf(`artist:"%s"`, strings.ReplaceAll(name, `"`, " "))
	if err := m.get(ctx, "/artist", url.Values{"query": {query}, "limit": {"5"}}, &result); err != nil {
		return "", false, err
	}
	best, bestScore := "", 0
	for _, a := range result.Artists {
		if a.ID == "" {
			continue
		}
		score := a.Score
		if strings.EqualFold(strings.TrimSpace(a.Name), strings.TrimSpace(name)) {
			score += 100
		}
		if score > bestScore {
			best, bestScore = a.ID, score
		}
	}
	return best, best != "", nil
}

// ArtistAlbumsPage is one page of an artist's release groups of the given primary types: enough
// for a search box, where ArtistAlbums would page through hundreds of a prolific artist.
func (m *MusicBrainz) ArtistAlbumsPage(ctx context.Context, artistMBID string, types []string, limit int) ([]ArtistReleaseGroup, error) {
	if strings.TrimSpace(artistMBID) == "" {
		return nil, nil
	}
	// The artist's own records only: no live, compilation, remix or other secondary type, except
	// soundtracks. Without it a prolific artist's page fills with bootlegs and reissues.
	kinds := strings.TrimPrefix(typeClause(types), " AND ")
	if kinds == "" {
		kinds = "primarytype:*"
	}
	q := fmt.Sprintf("arid:%s AND ((%s AND NOT secondarytype:*) OR secondarytype:soundtrack)", artistMBID, kinds)
	groups, _, err := m.releaseGroupPage(ctx, q, limit, 0)
	return groups, err
}

// ArtistNamed finds the artist whose name is name (case aside): a search box's words are an
// artist only when they are its whole name, "radiohead" yes, "radiohead covers" no. With no
// exact name, a typo per word is allowed: "pip millet" is Pip Millett.
func (m *MusicBrainz) ArtistNamed(ctx context.Context, name string) (string, bool, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", false, nil
	}
	exact := fmt.Sprintf(`artist:"%s"`, strings.ReplaceAll(name, `"`, " "))
	id, ok, err := m.artistMatching(ctx, exact, func(n string) bool { return strings.EqualFold(n, name) })
	if err != nil || ok {
		return id, ok, err
	}
	words := strings.Fields(strings.ToLower(name))
	fuzzy := "artist:(" + strings.Join(queryTerms(words, true), " AND ") + ")"
	if fuzzy == "artist:("+strings.Join(queryTerms(words, false), " AND ")+")" {
		return "", false, nil // every word too short for a typo: the exact search was the answer
	}
	return m.artistMatching(ctx, fuzzy, func(n string) bool { return sameNameTolerant(name, n) })
}

// artistMatching returns the best-scored artist the query finds whose name passes match:
// MusicBrainz ranks the well-known homonym first.
func (m *MusicBrainz) artistMatching(ctx context.Context, query string, match func(string) bool) (string, bool, error) {
	var result struct {
		Artists []struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			Score int    `json:"score"`
		} `json:"artists"`
	}
	if err := m.get(ctx, "/artist", url.Values{"query": {query}, "limit": {"5"}}, &result); err != nil {
		return "", false, err
	}
	for _, a := range result.Artists {
		if a.ID != "" && match(strings.TrimSpace(a.Name)) {
			return a.ID, true, nil
		}
	}
	return "", false, nil
}

// musicBrainzRetries is how many times a throttled or unavailable answer is tried
// again. MusicBrainz returns 503 under load and 429 when the rate is exceeded, both
// transient: without a retry a whole album is dropped for a reason that has nothing
// to do with the match, and over a few thousand albums that loss adds up.
const musicBrainzRetries = 3

func (m *MusicBrainz) get(ctx context.Context, path string, query url.Values, out interface{}) error {
	var err error
	for attempt := 0; attempt <= musicBrainzRetries; attempt++ {
		if attempt > 0 {
			// Backs off on top of the rate limiter's own spacing: a server already
			// saying "too fast" is not helped by arriving on schedule.
			delay := time.Duration(attempt) * time.Second
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		err = m.getOnce(ctx, path, query, out)
		if !isTransientMusicBrainz(err) {
			return err
		}
	}
	return err
}

// isTransientMusicBrainz reports whether the answer is worth asking for again.
func isTransientMusicBrainz(err error) bool {
	return err != nil && (errors.Is(err, errMusicBrainzBusy))
}

func (m *MusicBrainz) getOnce(ctx context.Context, path string, query url.Values, out interface{}) error {
	if err := m.wait(ctx); err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, m.baseURL+path+"?"+query.Encode(), nil)
	if err != nil {
		return err
	}
	request.Header.Set("User-Agent", m.userAg)
	request.Header.Set("Accept", "application/json")
	response, err := m.http.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK:
		return json.NewDecoder(response.Body).Decode(out)
	case http.StatusNotFound:
		return errMusicBrainzNotFound
	case http.StatusBadRequest:
		return fmt.Errorf("musicbrainz %s: status 400: %w", path, errMusicBrainzBadRequest)
	case http.StatusServiceUnavailable, http.StatusTooManyRequests, http.StatusBadGateway, http.StatusGatewayTimeout:
		return fmt.Errorf("musicbrainz %s: status %d: %w", path, response.StatusCode, errMusicBrainzBusy)
	default:
		return fmt.Errorf("musicbrainz %s: status %d", path, response.StatusCode)
	}
}

// wait spaces requests at the configured rate, the way the API terms require.
func (m *MusicBrainz) wait(ctx context.Context) error {
	// Clients made by NewMusicBrainz share one pace: the music sync, MCP and the Library
	// page each hold one, and the limit is per IP, not per client.
	mu, next := &m.mu, &m.next
	if m.shared {
		mu, next = &sharedMu, &sharedNext
		if m.background {
			return m.waitBackground(ctx)
		}
		sharedMu.Lock()
		sharedWaiting++
		sharedMu.Unlock()
		defer func() { sharedMu.Lock(); sharedWaiting--; sharedMu.Unlock() }()
	}
	mu.Lock()
	now := time.Now()
	slot := *next
	if slot.Before(now) {
		slot = now
	}
	*next = slot.Add(m.rate)
	mu.Unlock()

	delay := time.Until(slot)
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// waitBackground takes the shared pace only when it is free now and no interactive request
// is queued; otherwise it waits for the next slot and looks again.
func (m *MusicBrainz) waitBackground(ctx context.Context) error {
	for {
		sharedMu.Lock()
		now := time.Now()
		if sharedWaiting == 0 && !sharedNext.After(now) {
			sharedNext = now.Add(m.rate)
			sharedMu.Unlock()
			return nil
		}
		delay := time.Until(sharedNext)
		if delay <= 0 || delay > m.rate {
			delay = m.rate
		}
		sharedMu.Unlock()
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
