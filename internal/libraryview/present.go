package libraryview

import (
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// ShowRef names a show to add: its TMDB name and first-air year.
type ShowRef struct {
	Name string `json:"name"`
	Year int    `json:"year"`
}

// Presence says which of the search's titles the library already holds.
type Presence struct {
	IMDB  []string `json:"imdb"`  // the film ids held
	Shows []int    `json:"shows"` // indexes into the request's shows
}

// Present checks the search's titles against the whole library: films by IMDb id, shows by
// name and year as the TV sync names their folders.
func (v *View) Present(imdb []string, shows []ShowRef) (*Presence, error) {
	if _, err := v.Overview(); err != nil {
		return nil, err
	}
	v.mu.Lock()
	idx := v.idx
	v.mu.Unlock()
	out := &Presence{IMDB: []string{}, Shows: []int{}}
	held := map[string]bool{}
	for _, f := range idx.all {
		if f.IMDB != "" {
			held[f.IMDB] = true
		}
	}
	for _, id := range imdb {
		if held[id] {
			out.IMDB = append(out.IMDB, id)
		}
	}
	years := map[string][]string{} // folded name -> years of the shows held under it
	for _, sd := range idx.series {
		n := foldName(sd.Name)
		years[n] = append(years[n], sd.Year)
	}
	for i, s := range shows {
		ys, ok := years[foldName(s.Name)]
		if !ok {
			continue
		}
		// A year on both sides must agree: remakes share a name.
		match := s.Year == 0
		for _, y := range ys {
			match = match || y == "" || y == strconv.Itoa(s.Year)
		}
		if match {
			out.Shows = append(out.Shows, i)
		}
	}
	return out, nil
}

// foldName compares titles the way folders lose them: accents, case and punctuation dropped,
// "&" read as "and" (TMDB's "Deadpool & Wolverine" is "Deadpool.and.Wolverine" on disk).
func foldName(s string) string {
	s = strings.ReplaceAll(s, "&", " and ")
	var b strings.Builder
	space := false
	for _, r := range norm.NFKD.String(s) {
		switch {
		case unicode.Is(unicode.Mn, r):
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteRune(unicode.ToLower(r))
			space = false
		default:
			space = true
		}
	}
	return b.String()
}
