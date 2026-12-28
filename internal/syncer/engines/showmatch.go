package engines

import (
	"context"
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"
)

// reShowMarker finds where the show name ends and the season/episode part begins.
// Scene naming always puts the show first, so everything before the marker is the
// name the release claims to be.
var reShowMarker = regexp.MustCompile(`(?i)[\s._\-\[]s\d{1,2}\s*e?\d{0,3}\b|\bs\d{1,2}e\d{1,3}\b|\b\d{1,2}x\d{2}\b|\be\d{2,3}\b`)

var reShowYear = regexp.MustCompile(`\b(19|20)\d{2}\b`)

// reEpisodeTitle matches filenames that start with an episode number instead of
// the show name, e.g. "Episode 05 - Tryouts.mkv" in an anime pack.
var reEpisodeTitle = regexp.MustCompile(`(?i)^(?:episode|ep)\.?\s*\d+\b`)

// normalizeShowTitle folds a title down to what two spellings of the same show
// have in common: accents, punctuation and separators all disappear. Apostrophes
// are dropped rather than turned into separators, since TMDB writes "It's All Good"
// where a release writes "Its All Good"; splitting the word made them disagree.
func normalizeShowTitle(s string) string {
	t := transform.Chain(norm.NFKD, runes.Remove(runes.In(unicode.Mn)), norm.NFC)
	if folded, _, err := transform.String(t, s); err == nil {
		s = folded
	}
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		case isApostrophe(r):
			// dropped, not separated
		default:
			b.WriteRune(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func isApostrophe(r rune) bool {
	switch r {
	case '\'', '\u2019', '\u02bc', '`', '\u00b4':
		return true
	}
	return false
}

// stripLeadingTags drops anime-style release-group tags at the start of a file
// name, e.g. "[Feibanyama] Black Clover S02E11 …" or "(Group) Show - 11 …".
// The tag names the release group, not the show, and leaving it in made the
// prefix "feibanyama black clover", which matched no title and rejected a
// perfectly good release as not belonging to the show.
func stripLeadingTags(filename string) string {
	for {
		filename = strings.TrimLeft(filename, " ")
		if filename == "" || (filename[0] != '[' && filename[0] != '(' && filename[0] != '{') {
			return filename
		}
		closer := byte('}')
		switch filename[0] {
		case '[':
			closer = ']'
		case '(':
			closer = ')'
		}
		i := strings.IndexByte(filename, closer)
		if i < 0 {
			return filename
		}
		filename = filename[i+1:]
	}
}

// showPrefixFromName extracts the normalized show prefix from one spelling of a
// file name. Leading "Episode NN" / "Ep. NN" names carry the episode title, not
// the show's, so they have no usable prefix.
func showPrefixFromName(name string) string {
	name = strings.TrimLeft(name, " ")
	if reEpisodeTitle.MatchString(name) {
		return ""
	}
	if m := reShowMarker.FindStringIndex(name); m != nil {
		name = name[:m[0]]
	}
	name = reShowYear.ReplaceAllString(name, " ")
	return normalizeShowTitle(name)
}

// titleAfterTags reports whether stripping leading tags leaves a show title.
// "[Oshi no Ko] - 05 [1080p]" leaves only "- 05 [1080p]", so the bracketed name
// is the title, not a release-group tag.
func titleAfterTags(stripped string) bool {
	s := strings.TrimLeft(stripped, " ._-")
	if s == "" || reEpisodeTitle.MatchString(s) {
		return false
	}
	// A season/episode marker or a bare episode number at the start is not a title.
	if reLeadingNumber.MatchString(s) {
		return false
	}
	return showPrefixFromName(s) != ""
}

var reLeadingNumber = regexp.MustCompile(`^\d{1,4}(?:\.\d+)?(?:v\d+)?\b`)

// showPrefixesFromFilename returns every show prefix a filename can claim: the
// unstripped reading (so a bracketed title still matches and a bracketed wrong
// show is still rejected) and the reading with release-group tags stripped when
// a real title is left after them.
func showPrefixesFromFilename(filename string) []string {
	if i := strings.LastIndexByte(filename, '/'); i >= 0 {
		filename = filename[i+1:]
	}
	var out []string
	add := func(p string) {
		if p == "" {
			return
		}
		for _, q := range out {
			if q == p {
				return
			}
		}
		out = append(out, p)
	}

	stripped := stripLeadingTags(filename)
	// "[Group] Episode 05 - Tryouts": the episode title names no show at all.
	if stripped != filename && reEpisodeTitle.MatchString(strings.TrimLeft(stripped, " ")) {
		return nil
	}
	raw := showPrefixFromName(filename)
	if stripped != filename && titleAfterTags(stripped) {
		add(showPrefixFromName(stripped))
	}
	add(raw)
	return out
}

// showPrefixFromFilename returns the show name a file claims to belong to, or ""
// when the name carries no usable prefix (a bare "E01.mkv" inside a pack).
func showPrefixFromFilename(filename string) string {
	prefixes := showPrefixesFromFilename(filename)
	if len(prefixes) == 0 {
		return ""
	}
	// Prefer the stripped reading when there is one; filesMatchShow checks all.
	if i := strings.LastIndexByte(filename, '/'); i >= 0 {
		filename = filename[i+1:]
	}
	if stripped := stripLeadingTags(filename); stripped != filename && titleAfterTags(stripped) {
		if p := showPrefixFromName(stripped); p != "" {
			return p
		}
	}
	return prefixes[len(prefixes)-1]
}

// titlesMatch accepts a prefix that equals a known title or extends it with more
// words: "lucky 2026 extended" still names Lucky, "one day" does not name Day One.
// Word boundaries also disagree across an elision ("L'importante" vs "L.importante"),
// so equality is additionally checked with every space removed — equality only, since
// prefix rules on a squashed string would let "the bear" match "the bears".
func titlesMatch(prefix, known string) bool {
	if prefix == "" || known == "" {
		return false
	}
	if prefix == known ||
		strings.HasPrefix(prefix, known+" ") ||
		strings.HasPrefix(known, prefix+" ") {
		return true
	}
	return squashSpaces(prefix) == squashSpaces(known)
}

func squashSpaces(s string) string { return strings.ReplaceAll(s, " ", "") }

// filesMatchShow reports whether a torrent's real contents belong to the show we
// asked for. Release titles are written by whoever uploaded them; the files
// inside are what ends up in the library, so those are what we check.
// Files with no usable prefix cannot disagree, so a torrent made only of those
// is accepted rather than rejected on absent evidence.
func filesMatchShow(filenames []string, knownTitles []string) (matched, decidable bool) {
	var normKnown []string
	for _, k := range knownTitles {
		if n := normalizeShowTitle(k); n != "" {
			normKnown = append(normKnown, n)
		}
	}
	if len(normKnown) == 0 {
		return true, false
	}

	for _, f := range filenames {
		prefixes := showPrefixesFromFilename(f)
		if len(prefixes) == 0 {
			continue
		}
		decidable = true
		for _, prefix := range prefixes {
			for _, k := range normKnown {
				if titlesMatch(prefix, k) {
					return true, true
				}
			}
		}
	}
	return !decidable, decidable
}

// releaseTitleNamesShow reports whether a release title may be the show's: one of the known
// titles is among its words, or the title does not say which show it is.
func releaseTitleNamesShow(title string, knownTitles []string) bool {
	cut := releaseNameEnd(title)
	if cut < 0 {
		return true
	}
	// "&" and "and" are the same word here, which normalizeShowTitle does not know.
	norm := func(s string) string { return normalizeShowTitle(strings.ReplaceAll(s, "&", " and ")) }
	raw := firstLine(title)[:cut]
	name := norm(raw) // with its year: some shows are named after one
	bare := norm(reShowYear.ReplaceAllString(raw, " "))
	if bare == "" {
		return true
	}
	named := false
	for _, k := range knownTitles {
		known := norm(k)
		if known == "" {
			continue
		}
		named = true
		if titlesMatch(bare, known) || titlesMatch(name, known) || hasWordRun(bare, known) || hasWordRun(name, known) {
			return true
		}
	}
	return !named
}

// hasWordRun reports consecutive words of name that spell known, whatever the spaces:
// "group dandadan" holds "dan da dan", "the bears" does not hold "the bear".
func hasWordRun(name, known string) bool {
	words, want := strings.Fields(name), squashSpaces(known)
	for i := range words {
		run := ""
		for _, w := range words[i:] {
			if run += w; len(run) >= len(want) {
				break
			}
		}
		if run == want {
			return true
		}
	}
	return false
}

// releaseBelongsToShow is the sync's check on a torrent: its file names decide, and when
// they carry no show ("S01E09 Title.mkv") the release title does.
func (e *TVGoEngine) releaseBelongsToShow(ctx context.Context, files []FileStat, knownTitles []string, showName, releaseTitle string) bool {
	names := make([]string, 0, len(files))
	for _, f := range files {
		names = append(names, f.Path)
	}
	if _, decidable := filesMatchShow(names, knownTitles); !decidable && !releaseTitleNamesShow(releaseTitle, knownTitles) {
		e.logger.Printf("    [ShowMatch] %s: files name no show and the release is another's — %s",
			showName, firstLine(releaseTitle))
		return !tvShowMatchEnforce
	}
	return e.contentsBelongToShow(ctx, files, knownTitles, showName, releaseTitle)
}
