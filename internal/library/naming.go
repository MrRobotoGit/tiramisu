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
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

const maxMovieTitleBytes = 180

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
	reEpCont       = regexp.MustCompile(`(?i)^[ ._-]?[Ee](\d{1,4})`)
	reEpSpecial    = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(])(?:ova|oad|specials?|sp|ncop|nced|creditless)(?:$|[\s._\-\]\)])`)
	reSeasonFolder = regexp.MustCompile(`(?i)(?:^|[\s._-])(?:season|series|s)[ ._-]?(\d{1,2})(?:$|[\s._-])`)
	reSeasonInName = regexp.MustCompile(`(?i)(?:^|[\s._-])(?:season|series|s)[ ._-]?(\d{1,2})(?:$|[\s._-])`)
	reExtraDir     = regexp.MustCompile(`(?i)^(?:extras?|featurettes?|bonus(?:[ ._-]features)?|special[ ._-]features?|behind[ ._-]the[ ._-]scenes|deleted[ ._-]scenes|interviews?|trailers?)$`)
	reExtraName    = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(])(?:featurette|extras?|behind[ ._-]the[ ._-]scenes|deleted[ ._-]scenes|bloopers?|making[ ._-]of|trailer|interview|sample)(?:$|[\s._\-\]\)])`)
	reExtraBefore  = regexp.MustCompile(`(?i)(?:^|[\s._-])(?:featurettes?|extras?|behind[ ._-]the[ ._-]scenes|deleted[ ._-]scenes|bloopers?|making[ ._-]of|trailer|interviews?|samples?)$`)
	reSampleDir    = regexp.MustCompile(`(?i)^samples?$`)
	reSampleName   = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(])samples?(?:$|[\s._\-\]\)])`)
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

// SanitizeMovieName turns a title into a safe filename component, keeping Unicode
// letters so media servers can read the title from the stub filename (NFC required).
func SanitizeMovieName(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range norm.NFC.String(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	clean := strings.Trim(reUnderscores.ReplaceAllString(b.String(), "_"), "_")
	if len(clean) <= maxMovieTitleBytes {
		return clean
	}
	cut := maxMovieTitleBytes
	for cut > 0 && !utf8.RuneStart(clean[cut]) {
		cut--
	}
	return strings.TrimRight(clean[:cut], "_")
}

// legacySanitizeMovieName is the old ASCII-only rule. It is kept for looking up
// stubs written before accents were preserved.
func legacySanitizeMovieName(s string) string {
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
// name carries neither. A resolution or codec pair such as 1920x1080 or AAC2.0x264 is not an episode.
func ParseSeasonEpisode(filename string) (int, int) {
	if m := reEpSxxExx.FindStringSubmatch(filename); len(m) >= 3 {
		season, _ := strconv.Atoi(m[1])
		episode, _ := strconv.Atoi(m[2])
		return season, episode
	}
	for _, m := range reEpNxN.FindAllStringSubmatch(filename, -1) {
		if len(m) < 3 {
			continue
		}
		season, _ := strconv.Atoi(m[1])
		episode, _ := strconv.Atoi(m[2])
		if validNxN(season, episode) {
			return season, episode
		}
	}
	return 0, 0
}

// validNxN rejects resolution and codec spellings: 1920x1080 has a season-like first number
// far past any real season, and AAC2.0x264 carries the codec as 0x264. Season 0 is the
// specials numbering ("0x07") and stays valid.
func validNxN(season, episode int) bool {
	if season == 0 {
		return episode >= 1 && episode <= 99
	}
	return season >= 1 && season <= 99 && episode >= 1 && episode <= 999
}

func isWordByte(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// parseExplicitEpisodes reads SxxEyy (including double episodes S01E05E06 / S01E05-E06)
// and the 1x05 form. It returns the offset just past the first episode tag so a
// trailing "sample" can be checked without looking at the show's title.
func parseExplicitEpisodes(stem string) (season int, episodes []int, matchEnd int, found bool) {
	if loc := reEpSxxExx.FindStringSubmatchIndex(stem); loc != nil {
		season, _ = strconv.Atoi(stem[loc[2]:loc[3]])
		first, _ := strconv.Atoi(stem[loc[4]:loc[5]])
		if first <= 0 {
			return 0, nil, loc[1], true
		}
		episodes = append(episodes, first)
		rest := stem[loc[1]:]
		for {
			m := reEpCont.FindStringSubmatchIndex(rest)
			if m == nil || m[0] != 0 {
				break
			}
			after := rest[m[1]:]
			if after != "" && isWordByte(after[0]) {
				break // "S01E05-1080p": 1080 is a resolution, not an episode
			}
			n, _ := strconv.Atoi(rest[m[2]:m[3]])
			last := episodes[len(episodes)-1]
			if n <= 0 || n <= last {
				break
			}
			// A range ("S01E01-E04") covers every number in between; a double
			// episode ("S01E05E06", "S01E05-E06") adds just the next one.
			if n-last > 50 {
				episodes = append(episodes, n)
			} else {
				for ep := last + 1; ep <= n; ep++ {
					episodes = append(episodes, ep)
				}
			}
			rest = after
		}
		return season, episodes, loc[1], true
	}
	for _, loc := range reEpNxN.FindAllStringSubmatchIndex(stem, -1) {
		season, _ = strconv.Atoi(stem[loc[2]:loc[3]])
		episode, _ := strconv.Atoi(stem[loc[4]:loc[5]])
		if validNxN(season, episode) {
			return season, []int{episode}, loc[1], true
		}
	}
	return 0, nil, 0, false
}

func pathParts(path string) (dirs []string, base string) {
	parts := strings.Split(filepath.ToSlash(path), "/")
	return parts[:len(parts)-1], parts[len(parts)-1]
}

// dirIsShowRoot reports whether a first directory with a name like "Extras" is
// really the show's own folder, as in "Extras/S01/Extras.S01E02.mkv". A folder
// carrying a year or season suffix ("Interview with the Vampire (2022)") still
// matches the episode file name.
func dirIsShowRoot(dir, stem string) bool {
	d := reNonWord.ReplaceAllString(strings.ToLower(strings.TrimSpace(dir)), "")
	s := reNonWord.ReplaceAllString(strings.ToLower(stem), "")
	if d == "" || s == "" {
		return false
	}
	if strings.HasPrefix(s, d) || strings.HasPrefix(d, s) {
		return true
	}
	common := 0
	for common < len(d) && common < len(s) && d[common] == s[common] {
		common++
	}
	return common >= 4 && common >= len(d)-6
}

func hasSampleDir(dirs []string, stem string) bool {
	for i, dir := range dirs {
		if !reSampleDir.MatchString(strings.TrimSpace(dir)) {
			continue
		}
		if i == 0 && dirIsShowRoot(dir, stem) {
			continue
		}
		return true
	}
	return false
}

func hasExtraDir(dirs []string, stem string) bool {
	for i, dir := range dirs {
		if !reExtraDir.MatchString(strings.TrimSpace(dir)) {
			continue
		}
		if i == 0 && dirIsShowRoot(dir, stem) {
			continue
		}
		return true
	}
	return false
}

// isBareExtraName matches names that are themselves an extra clip ("Featurette",
// "Behind the Scenes"), not a show called "Trailer Park Boys" or "Extras".
func isBareExtraName(stem string) bool {
	loc := reExtraName.FindStringIndex(stem)
	if loc == nil || loc[0] != 0 {
		return false
	}
	rest := strings.TrimLeft(stem[loc[1]:], " ._-")
	if rest == "" {
		return true
	}
	return reReleaseTrail.MatchString(rest)
}

// extraBeforeNumber reports whether an extras word is immediately before the
// dash that introduces an episode number: "Show - Trailer - 05" is an extra,
// while "Trailer Park Boys - 05" names a show and an episode.
func extraBeforeNumber(stem string, loc []int) bool {
	segment := stem[loc[0]:loc[2]]
	dashRel := strings.LastIndex(segment, "-")
	if dashRel < 0 {
		return false
	}
	before := strings.TrimRight(stem[:loc[0]+dashRel], " ._-")
	return reExtraBefore.MatchString(before)
}

// animeTitleIsExtra checks for extras around an episode marker in names
// without SxxEyy: the show name itself may start with Extras or Trailer.
func animeTitleIsExtra(stem string) bool {
	if m := reEpWord.FindStringIndex(stem); m != nil {
		return reExtraName.MatchString(stem[m[1]:])
	}
	if locs := reEpDash.FindAllStringSubmatchIndex(stem, -1); len(locs) > 0 {
		for _, loc := range locs {
			if extraBeforeNumber(stem, loc) || reExtraName.MatchString(stem[loc[1]:]) {
				return true
			}
		}
		return false
	}
	return isBareExtraName(stem)
}

// isExtraPath reports whether a path without an explicit SxxEyy sits in an extras
// folder or names an extra in its filename. Manual adds must not file a
// behind-the-scenes clip as an episode.
func isExtraPath(path string) bool {
	dirs, base := pathParts(path)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if hasSampleDir(dirs, stem) || hasExtraDir(dirs, stem) {
		return true
	}
	return animeTitleIsExtra(stem)
}

// explicitIsExtra checks only what may exclude a file with a valid SxxEyy: an
// extras or sample folder (unless the first folder is the show's own name), or
// a sample in the release tags. Ordinary titles like Trailer Park Boys or an
// episode named Interview are legitimate episodes.
func explicitIsExtra(path, stem string, matchEnd int) bool {
	dirs, _ := pathParts(path)
	if hasSampleDir(dirs, stem) || hasExtraDir(dirs, stem) {
		return true
	}
	return reSampleName.MatchString(stem[matchEnd:])
}

// seasonFromFolders returns the season named by the innermost "Season N",
// "Show S01" or "Show Season 1" directory.
func seasonFromFolders(path string) (int, bool) {
	dirs, _ := pathParts(path)
	season, found := 0, false
	for _, dir := range dirs {
		if m := reSeasonFolder.FindStringSubmatch(strings.TrimSpace(dir)); len(m) >= 2 {
			if n, err := strconv.Atoi(m[1]); err == nil && n >= 0 {
				season, found = n, true
			}
		}
	}
	return season, found
}

// seasonFromName reads "Show S2 - 05" / "Show Season 2 - 05" season markers from
// the file name itself.
func seasonFromName(stem string) (int, bool) {
	if m := reSeasonInName.FindStringSubmatch(stem); len(m) >= 2 {
		if n, err := strconv.Atoi(m[1]); err == nil && n >= 0 {
			return n, true
		}
	}
	return 0, false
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
	// A second " - " introduces the episode title: "Show - 05 - The Title".
	trimmed := strings.TrimLeft(rem, " ")
	if strings.HasPrefix(trimmed, "-") && len(trimmed) > 1 && (trimmed[1] == ' ' || trimmed[1] == '\t') {
		return strings.TrimSpace(trimmed[2:]) != ""
	}
	rem = strings.TrimLeft(rem, " ._-")
	if rem == "" || rem[0] == '[' || rem[0] == '(' {
		return true
	}
	return reReleaseTrail.MatchString(rem)
}

var reDateTail = regexp.MustCompile(`^[-._]\d{1,2}[-._]\d{1,2}(?:$|[^0-9])`)

func resolutionTail(tail string) bool {
	if tail == "" {
		return false
	}
	if tail[0] == 'p' || tail[0] == 'i' {
		rest := tail[1:]
		if rest == "" || !isWordByte(rest[0]) {
			return true
		}
		// Frame-rate suffixes such as 1080p60 are still resolutions.
		i := 0
		for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
			i++
		}
		return i == 2 && (i == len(rest) || !isWordByte(rest[i]))
	}
	if tail[0] == 'x' || tail[0] == 'X' {
		i := 1
		for i < len(tail) && tail[i] >= '0' && tail[i] <= '9' {
			i++
		}
		return i > 1 && (i == len(tail) || !isWordByte(tail[i]))
	}
	return false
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
		end := loc[1]
		// A decimal episode ("12.5") is refused rather than truncated to 12.
		if len(loc) >= 6 && loc[4] >= 0 && loc[5] > loc[4] {
			return 0, true, false
		}
		n, err := strconv.Atoi(stem[loc[2]:loc[3]])
		if err != nil || n <= 0 {
			continue
		}
		tail := stem[end:]
		// Resolutions and dates are not episode markers: ignore them without
		// blocking the unnamed fallback.
		if resolutionTail(tail) || (len(stem[loc[2]:loc[3]]) == 4 && reDateTail.MatchString(tail)) {
			continue
		}
		found = true
		if !dashTrailerOK(tail) {
			continue
		}
		picked = append(picked, n)
		break // a later dash belongs to the episode title, e.g. "Show - 05 - 24 Hours"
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

// parseManualEpisodes is the shared implementation of the manual add path.
// episodes carries every number a double-episode file covers. episodeLike says
// the filename named an episode even when the value was refused (extra,
// ambiguous number, OVA, past the season count).
func parseManualEpisodes(path string, seasonHint int, seasonCounts map[int]int) (season int, episodes []int, explicit, episodeLike, ok bool) {
	_, base := pathParts(path)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if s, eps, matchEnd, found := parseExplicitEpisodes(stem); found {
		if explicitIsExtra(path, stem, matchEnd) {
			return 0, nil, true, true, false
		}
		if s < 0 || (s == 0 && !reSpecial.MatchString(stem)) {
			return 0, nil, true, true, false
		}
		return s, eps, true, true, true
	}
	if isExtraPath(path) {
		return 0, nil, false, true, false
	}
	if isSpecial(path) || reEpSpecial.MatchString(stem) {
		return 0, nil, false, true, false
	}
	ep, found, animeOK := parseAnimeEpisode(stem)
	if !animeOK {
		return 0, nil, false, found, false
	}
	folderSeason, foldersHaveSeason := seasonFromFolders(path)
	nameSeason, nameHasSeason := seasonFromName(stem)
	switch {
	case foldersHaveSeason:
		season = folderSeason
	case nameHasSeason:
		season = nameSeason
	default:
		season = seasonHint
	}
	known := foldersHaveSeason || nameHasSeason
	if seasonHint > 0 && known && season != seasonHint {
		return 0, nil, false, true, false
	}
	if max := seasonEpisodeCap(seasonCounts, season); max > 0 && ep > max {
		return 0, nil, false, true, false
	}
	return season, []int{ep}, false, true, true
}

// ParseManualEpisode reads an episode from a torrent file path for the manual add
// path (Library API / MCP). It knows S01E05 and 1x05 first (with an explicit S00
// kept as a special, and double tags S01E05E06 matching either number), then
// anime-style names without a season ("Episode 05", "Show - 01", "Show - 01v2").
// A season folder or marker ("Season 2", "Show S01", "Show S2 - 05") sets the
// season and must agree with seasonHint; otherwise seasonHint applies. Extras,
// OVA/NCOP/NCED markers, fractional numbers and season-less numbers past the
// season's episode count in seasonCounts are refused rather than guessed.
func ParseManualEpisode(path string, seasonHint int, seasonCounts map[int]int) (int, int) {
	season, episodes, _, _, ok := parseManualEpisodes(path, seasonHint, seasonCounts)
	if !ok || len(episodes) == 0 {
		return 0, 0
	}
	return season, episodes[0]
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
