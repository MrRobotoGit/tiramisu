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

var reMovieTechnical = regexp.MustCompile(`(?i)\b(?:2160p|1080[pi]|720p|480p|4k|uhd|hdr(?:10)?|dv|10bit|bluray|blu ray|bdrip|brrip|web dl|webrip|hdtv|remux|x264|x265|h264|h265|hevc)\b`)
var reMovieEdition = regexp.MustCompile(`(?: (?:extended(?: edition| cut)?|directors cut|director s cut|theatrical(?: cut)?|unrated|uncut|remastered|imax|criterion|proper|repack))+$`)
var reMovieOpaque = regexp.MustCompile(`^(?:tt[0-9]+|[a-f0-9]{12,}|[0-9]+|movie|video|film|main|feature|sample|output|title [0-9]+)$`)

var reMovieGroupPrefix = regexp.MustCompile(`^\s*\[[^\]]+\][\s._-]*`)
var reMovieSitePrefix = regexp.MustCompile(`(?i)^\s*(?:www\.)?[a-z0-9][a-z0-9.-]*\.[a-z]{2,}\s+-\s*`)
var reMovieLanguage = regexp.MustCompile(`\b(?:ita|eng|multi|sub|dual|spa|fre|fra|ger|deu|rus|jpn)\b`)

// movieTitleKey recognizes numbered installment spellings without treating a
// missing subtitle as proof that two films are identical.
func movieTitleKey(title string) string {
	words := strings.Fields(title)
	if len(words) > 1 && (words[0] == "the" || words[0] == "a" || words[0] == "an") {
		words = words[1:]
	}
	var out []string
	for i := 0; i < len(words); i++ {
		if words[i] == "part" && i+1 < len(words) {
			number := words[i+1]
			switch number {
			case "one", "i":
				number = "1"
			case "two", "ii":
				number = "2"
			case "three", "iii":
				number = "3"
			case "four", "iv":
				number = "4"
			case "five", "v":
				number = "5"
			case "six", "vi":
				number = "6"
			}
			if n, err := strconv.Atoi(number); err == nil && n > 0 {
				out = append(out, number)
				i++
				continue
			}
		}
		out = append(out, words[i])
	}
	return strings.Join(out, " ")
}

func movieTitlesRelated(a, b string) bool {
	for _, word := range strings.Fields(a) {
		switch word {
		case "the", "a", "an", "and", "of", "in", "on", "to", "part", "chapter":
			continue
		}
		if _, err := strconv.Atoi(word); err == nil {
			continue
		}
		for _, other := range strings.Fields(b) {
			if word == other {
				return true
			}
		}
	}
	return false
}

// matchMovieName is shared by release labels and selected video filenames.
// Missing evidence is undecidable; only known video extensions are stripped.
func matchMovieName(filename string, knownTitles []string, year int) (matched, decidable bool, reason string) {
	filename, _, _ = strings.Cut(filename, "\n")
	name := path.Base(strings.ReplaceAll(filename, `\`, "/"))
	ext := path.Ext(name)
	switch strings.ToLower(ext) {
	case ".mkv", ".mp4", ".avi", ".mov", ".m4v", ".wmv", ".webm", ".ts", ".m2ts", ".mpg", ".mpeg", ".vob", ".flv":
		name = strings.TrimSuffix(name, ext)
	}
	for {
		trimmed := reMovieSitePrefix.ReplaceAllString(reMovieGroupPrefix.ReplaceAllString(name, ""), "")
		if trimmed == name {
			break
		}
		name = trimmed
	}
	name = normalizeShowTitle(name)
	var known []string
	for _, title := range knownTitles {
		if n := normalizeShowTitle(title); n != "" {
			known = append(known, movieTitleKey(n))
		}
	}
	if len(known) == 0 || name == "" {
		return true, false, "undecidable"
	}
	equals := func(s string) bool {
		s = movieTitleKey(s)
		for _, k := range known {
			if squashSpaces(s) == squashSpaces(k) {
				return true
			}
		}
		return false
	}
	// A numeric title (1917, Blade Runner 2049) is not itself a release year.
	if equals(name) {
		return true, true, "match"
	}
	bounded := false
	if loc := reMovieTechnical.FindStringIndex(name); loc != nil {
		name = strings.TrimSpace(name[:loc[0]])
		bounded = true
	}
	if equals(name) {
		return true, true, "match"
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
	if !equals(name) {
		if loc := reMovieLanguage.FindStringIndex(name); loc != nil && loc[0] > 0 {
			name = strings.TrimSpace(name[:loc[0]])
			bounded = true
		}
	}
	name = reMovieEdition.ReplaceAllString(name, "")
	if name == "" || (!equals(name) && reMovieOpaque.MatchString(name)) {
		return true, false, "undecidable"
	}
	if !bounded && !equals(name) {
		return true, false, "undecidable"
	}
	// Adjacent years can reflect festival versus local theatrical release dates.
	yearConflict := year > 0 && fileYear > 0 && (fileYear < year-1 || fileYear > year+1)
	if equals(name) {
		if yearConflict {
			return false, true, "year_mismatch"
		}
		return true, true, "match"
	}
	key := movieTitleKey(name)
	related, partial := false, false
	for _, k := range known {
		related = related || movieTitlesRelated(key, k)
		partial = partial || strings.HasPrefix(key, k+" ") || strings.HasPrefix(k, key+" ")
	}
	if !related || (partial && !yearConflict) {
		return true, false, "undecidable"
	}
	if yearConflict {
		return false, true, "title_and_year_mismatch"
	}
	return false, true, "title_mismatch"
}

// fileMatchesMovie retains the filename check's two-result interface.
func fileMatchesMovie(filename string, knownTitles []string, year int) (matched, decidable bool) {
	matched, decidable, _ = matchMovieName(filename, knownTitles, year)
	return matched, decidable
}

// One validator shares lazy TMDB lookups across release and filename checks
// for all candidates in a single title search.
type movieFilenameValidator struct {
	mode, imdb string
	client     *tmdb.Client
	logger     *log.Logger
	loaded     bool
	titles     []string
	year       int
}

func (v *movieFilenameValidator) allows(ctx context.Context, filename, release, hash string) bool {
	return v.allowsName(ctx, v.mode, filename, release, hash, false)
}

func (v *movieFilenameValidator) allowsRelease(ctx context.Context, mode, release, hash string) bool {
	return v.allowsName(ctx, mode, release, release, hash, true)
}

func (v *movieFilenameValidator) allowsName(ctx context.Context, mode, name, release, hash string, releaseCheck bool) bool {
	if ctx.Err() != nil || (mode != "report" && mode != "enforce") {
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
			v.logger.Printf("[MovieMatch] imdb=%s: title metadata unavailable; accepting undecidable names", v.imdb)
		}
	}
	// Cancellation is handled by the caller, never as a filename contradiction.
	if ctx.Err() != nil {
		return true
	}
	matched, decidable, reason := matchMovieName(name, v.titles, v.year)
	if matched || !decidable {
		return true
	}
	if releaseCheck {
		v.logger.Printf("[MovieReleaseMatch] mode=%s imdb=%s hash=%s release=%q expected_titles=%q expected_year=%d reason=%s", mode, v.imdb, hash, release, v.titles, v.year, reason)
	} else {
		v.logger.Printf("[MovieMatch] mode=%s imdb=%s hash=%s file=%q release=%q: filename contradicts TMDB titles/year", mode, v.imdb, hash, name, release)
	}
	return mode != "enforce"
}
