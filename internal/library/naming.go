// Package library holds the stub-file format and filename conventions shared by the
// sync engines and by the external /api/library endpoints. Both must agree: a stub
// created through the API under a different name would be a duplicate of the same
// title on disk, and a TV episode filed under a different registry key is deleted by
// the next sync as orphaned.
package library

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var (
	reHDR   = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])hdr(?:$|[^A-Za-z0-9])|hdr10\+?`)
	reDV    = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])dv(?:$|[^A-Za-z0-9])|dovi|dolby.?vision`)
	reAtmos = regexp.MustCompile(`(?i)atmos`)
	re51    = regexp.MustCompile(`(?i)5\.1|dts|ddp5|ddp|dd\+|eac3|ac3`)
	// No separator required before the word: "BDRemux" and "UHDRemux" are common
	// spellings, and requiring one dropped the tag from names that announce it.
	reRemux     = regexp.MustCompile(`(?i)remux(?:$|[^A-Za-z0-9])`)
	reTitleYear = regexp.MustCompile(`(.+?)[._\s]\(?((?:19|20)\d{2})\)?`)

	reMovieUnsafe = regexp.MustCompile(`[^a-zA-Z0-9._-]`)
	reUnderscores = regexp.MustCompile(`_+`)
	reShowUnsafe  = regexp.MustCompile(`[<>:"/\\|?*'"&]`)
	reSpaces      = regexp.MustCompile(`\s+`)
	reNonWord     = regexp.MustCompile(`[^a-z0-9]`)
	reEpSxxExx    = regexp.MustCompile(`[Ss](\d+)[ ._-]?[Ee](\d+)`) // also s04.e01
	// Season 0 in a file name (not the "0x264" of "AAC2.0x264"), or the folder of the specials.
	reSpecial    = regexp.MustCompile(`[Ss]0+[ ._-]*[Ee]\d|(?:^|\D)0+x\d{1,2}(?:\D|$)`)
	reSpecialDir = regexp.MustCompile(`(?i)^(?:specials|(?:season|s)[ ._-]?0+)$`)
	reEpNxN      = regexp.MustCompile(`(\d+)x(\d+)`)

	// Anime names are read only by the manual add path; the scheduled sync keeps
	// ParseSeasonEpisode so it never files an absolute number under a made-up season.
	reEpWord       = regexp.MustCompile(`(?i)\b(?:episode|ep)\b\.?[ ._-]*(\d{1,4})(?:\.(\d+))?(v\d+)?\b`)
	reEpDash       = regexp.MustCompile(`(?:^|[^A-Za-z0-9])[._\s]*-[._\s]*(\d{1,4})(?:\.(\d+))?(v\d+)?`)
	reEpSpecial    = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(])(?:ova|oad|specials?|sp)(?:$|[\s._\-\]\)])`)
	reSeasonFolder = regexp.MustCompile(`(?i)^(?:season|series|s)[ ._-]*(\d{1,2})$`)
	reExtraDir     = regexp.MustCompile(`(?i)^(?:extras?|featurettes?|bonus(?:[ ._-]features)?|special[ ._-]features?|behind[ ._-]the[ ._-]scenes|deleted[ ._-]scenes|interviews?|trailers?|samples?)$`)
	reExtraName    = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(])(?:featurette|extras?|behind[ ._-]the[ ._-]scenes|deleted[ ._-]scenes|bloopers?|making[ ._-]of|trailer|interview|sample)(?:$|[\s._\-\]\)])`)
	reReleaseTrail = regexp.MustCompile(`(?i)^(?:end|fin|final|complete|v\d+|\d{3,4}p|4k|uhd|web(?:-?dl|-?rip)?|webrip|blu-?ray|bd(?:rip)?|hdtv|dvd(?:rip)?|remux|x26[45]|h\.?26[45]|hevc|avc|aac|flac|dual(?:[ ._-]?audio)?|multi|subs?)(?:$|[\s._()\[\]-])`)
)

// MovieName is everything the movie filename is built from. ReleaseTitle is the raw
// release name the quality tags are read out of; Hash is the full info hash.
type MovieName struct {
	Title        string
	ReleaseDate  string
	ReleaseTitle string
	Is4K         bool
	Hash         string
}

func SanitizeMovieName(s string) string {
	s = reMovieUnsafe.ReplaceAllString(s, "_")
	s = reUnderscores.ReplaceAllString(s, "_")
	return strings.Trim(s, "_")
}

// BuildMovieFilename returns the stub name for a movie. The trailing 8 chars are the
// tail of the info hash: that suffix is how an already-present title is recognised.
func BuildMovieFilename(n MovieName) string {
	year := ""
	if len(n.ReleaseDate) >= 4 {
		year = n.ReleaseDate[:4]
	} else if m := reTitleYear.FindStringSubmatch(n.Title); len(m) > 2 {
		year = m[2]
	}

	base := SanitizeMovieName(n.Title)
	if year != "" {
		base = fmt.Sprintf("%s_%s", base, year)
	}

	if n.Is4K {
		base += "_2160p"
	} else {
		base += "_1080p"
	}

	if reDV.MatchString(n.ReleaseTitle) {
		base += "_DV"
	} else if reHDR.MatchString(n.ReleaseTitle) {
		base += "_HDR"
	}

	if reAtmos.MatchString(n.ReleaseTitle) {
		base += "_Atmos"
	} else if re51.MatchString(n.ReleaseTitle) {
		base += "_5.1"
	}

	if reRemux.MatchString(n.ReleaseTitle) {
		base += "_REMUX"
	}

	return fmt.Sprintf("%s_%s.mkv", base, HashSuffix(n.Hash))
}

// HashSuffix is the last 8 hash chars used in movie filenames.
func HashSuffix(hash string) string {
	if len(hash) <= 8 {
		return hash
	}
	return hash[len(hash)-8:]
}

// HashPrefix is the first 8 hash chars used in episode filenames.
func HashPrefix(hash string) string {
	if len(hash) <= 8 {
		return hash
	}
	return hash[:8]
}

// SanitizeShowName turns a show name into one safe directory component. Titles reach
// here from HTTP requests, so a name made of dots must not survive as "." or "..".
func SanitizeShowName(name string) string {
	clean := reShowUnsafe.ReplaceAllString(name, "")
	clean = reSpaces.ReplaceAllString(clean, "_")
	clean = reUnderscores.ReplaceAllString(clean, "_")
	clean = strings.Trim(clean, "_")
	clean = strings.TrimLeft(clean, ".")
	if clean == "" {
		return "untitled"
	}
	return clean
}

func ShowFolderName(showName, firstAirDate string) string {
	clean := SanitizeShowName(showName)
	if len(firstAirDate) >= 4 {
		return fmt.Sprintf("%s (%s)", clean, firstAirDate[:4])
	}
	return clean
}

func EpisodeFilename(show string, season, episode int, hash8 string) string {
	return fmt.Sprintf("%s_S%02dE%02d_%s.mkv", SanitizeShowName(show), season, episode, hash8)
}

// EpisodeKey is the TV registry key. The sync deletes every stub under the TV dir whose
// path is not registered, so an API-created episode must use this exact form.
func EpisodeKey(show string, season, episode int) string {
	return fmt.Sprintf("%s_s%02de%02d", reNonWord.ReplaceAllString(strings.ToLower(show), ""), season, episode)
}

// ParseSeasonEpisode reads S01E05 (also s01.e05) or 1x05 out of a filename, returning 0,0 when the
// name carries neither.
func ParseSeasonEpisode(filename string) (int, int) {
	for _, re := range []*regexp.Regexp{reEpSxxExx, reEpNxN} {
		if m := re.FindStringSubmatch(filename); len(m) >= 3 {
			season, _ := strconv.Atoi(m[1])
			episode, _ := strconv.Atoi(m[2])
			return season, episode
		}
	}
	return 0, 0
}

// isExtraPath reports whether a path sits in an extras folder or names an extra in
// its filename. Manual adds must not file a behind-the-scenes clip as an episode.
func isExtraPath(path string) bool {
	parts := strings.Split(filepath.ToSlash(path), "/")
	for _, dir := range parts[:len(parts)-1] {
		if reExtraDir.MatchString(strings.TrimSpace(dir)) {
			return true
		}
	}
	base := parts[len(parts)-1]
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	return reExtraName.MatchString(stem)
}

// seasonFromFolders returns the season named by the innermost "Season N" (or "S02")
// directory, or 0 when the path has none.
func seasonFromFolders(path string) int {
	parts := strings.Split(filepath.ToSlash(path), "/")
	season := 0
	for _, dir := range parts[:len(parts)-1] {
		if m := reSeasonFolder.FindStringSubmatch(strings.TrimSpace(dir)); len(m) >= 2 {
			if n, err := strconv.Atoi(m[1]); err == nil && n >= 0 {
				season = n
			}
		}
	}
	return season
}

func seasonEpisodeCap(seasonCounts map[int]int, season int) int {
	if seasonCounts == nil {
		return 0
	}
	if n := seasonCounts[season]; n > 0 {
		return n
	}
	return 0
}

func dashTrailerOK(rem string) bool {
	rem = strings.TrimLeft(rem, " ._-")
	if rem == "" || rem[0] == '[' || rem[0] == '(' {
		return true
	}
	return reReleaseTrail.MatchString(rem)
}

// parseAnimeEpisode reads the season-less anime forms ("Episode 05 - Tryouts",
// "Show - 01 [1080p]", "Show - 01v2", "Show_-_01_[1080p]"). It returns found=true
// whenever the name looks like an episode even if the number is refused, so the
// caller does not fall back to picking it as an unnamed file.
func parseAnimeEpisode(stem string) (episode int, found bool, ok bool) {
	// An episode title at the start ("Episode 05 - Tryouts") is the clearest form.
	if m := reEpWord.FindStringSubmatch(stem); len(m) >= 2 {
		if len(m) >= 3 && m[2] != "" {
			return 0, true, false // ".5" episodes are ambiguous
		}
		n, err := strconv.Atoi(m[1])
		if err != nil || n <= 0 {
			return 0, true, false
		}
		return n, true, true
	}

	// Dash-numbered names: "Show - 01 [1080p]". The number must end the name or
	// be followed only by release tags, so "Show 105 - 24 Hours Later" (a title
	// starting with a number) is not mistaken for episode 24.
	var picked []int
	for _, loc := range reEpDash.FindAllStringSubmatchIndex(stem, -1) {
		found = true
		end := loc[1]
		// A decimal episode ("12.5") is refused rather than truncated to 12.
		if len(loc) >= 6 && loc[4] >= 0 && loc[5] > loc[4] {
			return 0, true, false
		}
		n, err := strconv.Atoi(stem[loc[2]:loc[3]])
		if err != nil || n <= 0 {
			continue
		}
		if !dashTrailerOK(stem[end:]) {
			continue
		}
		picked = append(picked, n)
	}
	if len(picked) == 0 {
		return 0, found, false
	}
	for _, n := range picked[1:] {
		if n != picked[0] {
			return 0, true, false // two different numbers: do not guess
		}
	}
	return picked[0], true, true
}

// parseManualEpisode is the shared implementation of ParseManualEpisode and the
// stricter picker. episodeLike says the filename named an episode even when the
// value was refused (extra, ambiguous number, OVA, past the season count).
func parseManualEpisode(path string, seasonHint int, seasonCounts map[int]int) (season, episode int, episodeLike, ok bool) {
	if isExtraPath(path) {
		return 0, 0, true, false
	}
	base := filepath.Base(path)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	folderSeason := seasonFromFolders(path)
	if s, e := ParseSeasonEpisode(stem); e > 0 {
		if s < 0 || (s == 0 && !reSpecial.MatchString(stem)) {
			return 0, 0, true, false
		}
		if s > 0 {
			if max := seasonEpisodeCap(seasonCounts, s); max > 0 && e > max {
				return 0, 0, true, false
			}
		}
		return s, e, true, true
	}
	if isSpecial(path) || reEpSpecial.MatchString(stem) {
		return 0, 0, true, false
	}
	ep, found, ok := parseAnimeEpisode(stem)
	if !ok {
		return 0, 0, found, false
	}
	season = folderSeason
	if season <= 0 {
		season = seasonHint
	}
	if max := seasonEpisodeCap(seasonCounts, season); max > 0 && ep > max {
		return 0, 0, true, false
	}
	return season, ep, true, true
}

// ParseManualEpisode reads an episode from a torrent file path for the manual add
// path (Library API / MCP). It knows S01E05 and 1x05 first (with an explicit S00
// kept as a special), then anime-style names without a season ("Episode 05",
// "Show - 01", "Show - 01v2"). A "Season N" folder sets the season for
// season-less names; otherwise seasonHint applies. Extras, OVA/special markers,
// fractional numbers and numbers past the season's episode count in seasonCounts
// are refused rather than guessed.
func ParseManualEpisode(path string, seasonHint int, seasonCounts map[int]int) (int, int) {
	season, episode, _, ok := parseManualEpisode(path, seasonHint, seasonCounts)
	if !ok {
		return 0, 0
	}
	return season, episode
}

// PackEpisode is the episode a pack's file names; season 0 is a special. Not ok when it names
// none, or only looks like season 0 ("AAC2.0x264").
func PackEpisode(path string) (season, episode int, ok bool) {
	name := filepath.Base(path)
	season, episode = ParseSeasonEpisode(name)
	return season, episode, episode > 0 && (season > 0 || reSpecial.MatchString(name))
}

// isSpecial reports a file of season 0, by its name or its folder, as opposed to one that names
// no season. A name with a regular season and episode wins over the folder.
func isSpecial(path string) bool {
	name := filepath.Base(path)
	if season, episode := ParseSeasonEpisode(name); season > 0 && episode > 0 {
		return false
	}
	return reSpecial.MatchString(name) || reSpecialDir.MatchString(filepath.Base(filepath.Dir(path)))
}

func IsVideoFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mkv", ".mp4", ".avi", ".mov", ".m4v":
		return true
	}
	return false
}

// WriteStub writes the virtual .mkv: a small JSON file the FUSE layer exposes at the
// declared size.
func WriteStub(path, streamURL string, size int64, magnet, imdbID string) error {
	data, err := json.Marshal(map[string]interface{}{
		"url":    streamURL,
		"size":   size,
		"magnet": magnet,
		"imdb":   imdbID,
	})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	return WriteStubData(path, data)
}

// WriteStubData writes a stub only when its content changes, through a rename. The stub's mtime
// is the virtual file's mtime: rewriting identical content made Plex re-analyse the file, and an
// in-place write let a concurrent lookup read truncated JSON and answer ENOENT.
func WriteStubData(path string, data []byte) error {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
		return nil
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp") // one per writer
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(tmp, 0644)
	}
	if werr != nil {
		os.Remove(tmp)
		return werr
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	notifyStub(path)
	return nil
}

// DuplicateStub returns another stub under root that already serves the same torrent file as
// streamURL (same link and index). Two names for one torrent file share one FUSE inode, so the
// second name inherits the first one's path for playback state, webhooks and removal. Episode
// names end with the hash's first 8 characters, so only those stubs are read.
func DuplicateStub(root, path, streamURL string) (string, bool) {
	link, idx, ok := stubTarget(streamURL)
	if !ok || len(link) < 8 {
		return "", false
	}
	h8 := strings.ToLower(link[:8])
	for _, pat := range []string{"*_" + h8 + ".mkv", "*/*_" + h8 + ".mkv", "*/*/*_" + h8 + ".mkv"} {
		matches, _ := filepath.Glob(filepath.Join(root, pat))
		for _, m := range matches {
			if m == path {
				continue
			}
			data, err := os.ReadFile(m)
			if err != nil {
				continue
			}
			var st struct {
				URL string `json:"url"`
			}
			if json.Unmarshal(data, &st) != nil {
				continue
			}
			if l, i, ok := stubTarget(st.URL); ok && strings.EqualFold(l, link) && i == idx {
				return m, true
			}
		}
	}
	return "", false
}

func stubTarget(streamURL string) (link string, index int, ok bool) {
	u, err := url.Parse(streamURL)
	if err != nil {
		return "", 0, false
	}
	q := u.Query()
	link = q.Get("link")
	index, err = strconv.Atoi(q.Get("index"))
	return link, index, link != "" && err == nil
}
