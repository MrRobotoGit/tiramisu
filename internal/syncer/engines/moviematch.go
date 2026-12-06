package engines

import (
	"context"
	"log"
	"path"
	"regexp"
	"strconv"
	"strings"

	"tiramisu/internal/catalog/tmdb"
)

var reMovieTechnical = regexp.MustCompile(`(?i)\b(?:2160p|1080[pi]|720p|480p|uhd|bluray|blu ray|bdrip|brrip|web dl|webrip|hdtv|remux|x264|x265|h264|h265|hevc)\b`)
var reMovieEdition = regexp.MustCompile(`(?: (?:extended(?: edition| cut)?|directors cut|director s cut|theatrical(?: cut)?|unrated|uncut|remastered|imax|proper|repack))+$`)
var reMovieOpaque = regexp.MustCompile(`^(?:[a-f0-9]{12,}|[0-9]+|movie|video|film|main|feature|sample|output|title [0-9]+)$`)

// fileMatchesMovie examines only the selected video's basename, never the uploader's
// enclosing directory. Missing evidence is undecidable, not a mismatch.
func fileMatchesMovie(filename string, knownTitles []string, year int) (matched, decidable bool) {
	name := path.Base(strings.ReplaceAll(filename, `\`, "/"))
	name = normalizeShowTitle(strings.TrimSuffix(name, path.Ext(name)))
	var known []string
	for _, title := range knownTitles {
		if n := normalizeShowTitle(title); n != "" {
			known = append(known, n)
		}
	}
	if len(known) == 0 || name == "" {
		return true, false
	}
	equals := func(s string) bool {
		for _, k := range known {
			if squashSpaces(s) == squashSpaces(k) {
				return true
			}
		}
		return false
	}
	// A numeric title (1917, Blade Runner 2049) is not itself a release year.
	if equals(name) {
		return true, true
	}
	bounded := false
	if loc := reMovieTechnical.FindStringIndex(name); loc != nil {
		name = strings.TrimSpace(name[:loc[0]])
		bounded = true
	}
	if equals(name) {
		return true, true
	}
	words := strings.Fields(name)
	fileYear := 0
	for i := len(words) - 1; i > 0; i-- {
		if n, err := strconv.Atoi(words[i]); err == nil && n >= 1900 && n <= 2099 {
			fileYear = n
			name = strings.Join(words[:i], " ")
			bounded = true
			break
		}
	}
	name = reMovieEdition.ReplaceAllString(name, "")
	if name == "" || (!equals(name) && reMovieOpaque.MatchString(name)) {
		return true, false
	}
	if !bounded && !equals(name) {
		return true, false
	}
	if !equals(name) {
		return false, true
	}
	// Adjacent years can reflect festival versus local theatrical release dates.
	if year > 0 && fileYear > 0 && (fileYear < year-1 || fileYear > year+1) {
		return false, true
	}
	return true, true
}

// One validator is shared by the candidates for a title. TMDB is read lazily, once,
// only after a candidate supplies a usable video file.
type movieFilenameValidator struct {
	mode, imdb string
	client     *tmdb.Client
	logger     *log.Logger
	loaded     bool
	titles     []string
	year       int
}

func (v *movieFilenameValidator) allows(ctx context.Context, filename, release, hash string) bool {
	if v.mode != "report" && v.mode != "enforce" {
		return true
	}
	if !v.loaded {
		v.loaded = true
		movies, _, err := v.client.FindByIMDB(ctx, v.imdb)
		if err == nil && len(movies) == 1 && movies[0].ID > 0 {
			movie := movies[0]
			var aliases []string
			aliases, err = v.client.MovieAlternativeTitles(ctx, movie.ID)
			if err == nil {
				v.titles = append([]string{movie.Title, movie.OriginalTitle}, aliases...)
				if len(movie.ReleaseDate) >= 4 {
					v.year, _ = strconv.Atoi(movie.ReleaseDate[:4])
				}
			}
		}
		if len(v.titles) == 0 {
			v.logger.Printf("[MovieMatch] imdb=%s: title metadata unavailable; accepting undecidable filenames", v.imdb)
		}
	}
	if ctx.Err() != nil {
		return false
	}
	matched, decidable := fileMatchesMovie(filename, v.titles, v.year)
	if matched || !decidable {
		return true
	}
	v.logger.Printf("[MovieMatch] mode=%s imdb=%s hash=%s file=%q release=%q: filename contradicts TMDB titles/year", v.mode, v.imdb, hash, filename, release)
	return v.mode != "enforce"
}
