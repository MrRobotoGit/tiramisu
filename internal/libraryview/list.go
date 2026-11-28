package libraryview

import (
	"slices"
	"strings"
)

const maxPage = 200

// Page is one slice of a full list. Items is []Film, []Show or []Album.
type Page struct {
	Kind   string `json:"kind"`
	Total  int    `json:"total"`
	Offset int    `json:"offset"`
	// BuiltNS names the build the page comes from: offsets only line up within one build.
	BuiltNS int64 `json:"built_ns"`
	Items   any   `json:"items"`
}

// List pages through every film, show or album of the last build, filtered by q (case-folded
// substring of the title, show, artist or album) and, for films, sorted by sortBy:
// added (default), az, size or quality.
func (v *View) List(kind, sortBy, q string, offset, limit int) (*Page, bool, error) {
	if _, err := v.Overview(); err != nil {
		return nil, false, err
	}
	v.mu.Lock()
	idx, built := v.idx, v.ov.BuiltNS
	v.mu.Unlock()
	pg, ok := v.list(idx, kind, sortBy, q, offset, limit)
	if pg != nil {
		pg.BuiltNS = built
	}
	return pg, ok, nil
}

func (v *View) list(idx *index, kind, sortBy, q string, offset, limit int) (*Page, bool) {
	q = strings.ToLower(strings.TrimSpace(q))
	if limit <= 0 || limit > maxPage {
		limit = maxPage
	}
	offset = max(offset, 0)
	switch kind {
	case "films":
		out := filter(idx.all, func(f Film) string { return f.Title + " " + f.Year }, q)
		sortFilms(out, sortBy)
		return page(kind, out, offset, limit), true
	case "shows":
		return page(kind, filter(idx.shows, func(s Show) string { return s.Name + " " + s.Year }, q), offset, limit), true
	case "albums":
		return page(kind, filter(idx.albums, func(a Album) string { return a.Artist + " " + a.Album }, q), offset, limit), true
	}
	return nil, false
}

// filter always copies: the build's slices back the cached overview and must not be re-sorted.
func filter[T any](in []T, text func(T) string, q string) []T {
	out := make([]T, 0, len(in))
	for _, x := range in {
		if q == "" || strings.Contains(strings.ToLower(text(x)), q) {
			out = append(out, x)
		}
	}
	return out
}

func page[T any](kind string, all []T, offset, limit int) *Page {
	start := min(offset, len(all))
	end := min(start+limit, len(all))
	return &Page{Kind: kind, Total: len(all), Offset: start, Items: all[start:end]}
}

func sortFilms(fs []Film, by string) {
	switch by {
	case "az":
		slices.SortStableFunc(fs, func(a, b Film) int {
			if c := strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title)); c != 0 {
				return c
			}
			return strings.Compare(a.Year, b.Year)
		})
	case "size":
		slices.SortStableFunc(fs, func(a, b Film) int { return cmpDesc(a.Size, b.Size) })
	case "quality":
		slices.SortStableFunc(fs, func(a, b Film) int {
			if c := cmpDesc(quality(a.Tags), quality(b.Tags)); c != 0 {
				return c
			}
			return cmpDesc(a.Size, b.Size)
		})
	default: // added: already newest first
	}
}

// quality ranks resolution first, then dynamic range, then a remux.
func quality(tags []string) int {
	q := 0
	for _, t := range tags {
		switch t {
		case "2160p":
			q += 1000
		case "1080p":
			q += 500
		case "720p":
			q += 200
		case "DV":
			q += 40
		case "HDR10+":
			q += 30
		case "HDR":
			q += 20
		case "REMUX":
			q += 5
		}
	}
	return q
}

func cmpDesc[T int | int64](a, b T) int {
	switch {
	case a > b:
		return -1
	case a < b:
		return 1
	}
	return 0
}
