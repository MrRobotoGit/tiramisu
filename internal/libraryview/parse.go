package libraryview

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"tiramisu/internal/library"
)

var (
	reTitleYear = regexp.MustCompile(`^(.*) \(((?:19|20)\d\d)\)$`)
	reShowYear  = regexp.MustCompile(`^(.*?)\s*\(((?:19|20)\d\d)\)$`)
	reAlbumYear = regexp.MustCompile(`\(((?:19|20)\d\d)\)|\b((?:19|20)\d\d)\b`)
	reHiRes     = regexp.MustCompile(`(?i)\b(24)[-/ ](44[.,]1|48|88[.,]2|96|176[.,]4|192)\b`)
	reSeasonDir = regexp.MustCompile(`(?i)^season[ ._]?(\d+)$`)
)

// filmName splits a movie stub name into title, year and the video tags worth showing.
func filmName(file string) (title, year string, tags []string) {
	t, res := library.DisplayTitle(file)
	title = t
	if m := reTitleYear.FindStringSubmatch(t); m != nil {
		title, year = strings.TrimSpace(m[1]), m[2]
	}
	if res != "" {
		tags = append(tags, res)
	}
	return title, year, append(tags, videoTags(file)...)
}

// videoTags reads the dynamic range and source tags out of a release name, in a fixed order.
func videoTags(name string) []string {
	tok := map[string]bool{}
	for _, f := range strings.FieldsFunc(strings.ToUpper(strings.TrimSuffix(name, filepath.Ext(name))), func(r rune) bool {
		return r == '_' || r == '.' || r == ' ' || r == '-' || r == '[' || r == ']' || r == '(' || r == ')'
	}) {
		tok[f] = true
	}
	var out []string
	if tok["DV"] || tok["DOVI"] || (tok["DOLBY"] && tok["VISION"]) {
		out = append(out, "DV")
	}
	switch {
	case tok["HDR10+"] || tok["HDR10PLUS"]:
		out = append(out, "HDR10+")
	case tok["HDR"] || tok["HDR10"]:
		out = append(out, "HDR")
	case tok["SDR"]:
		out = append(out, "SDR")
	}
	if tok["REMUX"] {
		out = append(out, "REMUX")
	}
	return out
}

// audioTags reads the audio format out of a release name.
func audioTags(name string) []string {
	u := strings.ToUpper(name)
	var out []string
	switch {
	case strings.Contains(u, "ATMOS"):
		out = append(out, "Atmos")
	case strings.Contains(u, "TRUEHD"):
		out = append(out, "TrueHD")
	case strings.Contains(u, "DTS-HD") || strings.Contains(u, "DTS.HD"):
		out = append(out, "DTS-HD")
	}
	switch {
	case strings.Contains(u, "7.1"):
		out = append(out, "7.1")
	case strings.Contains(u, "5.1"):
		out = append(out, "5.1")
	}
	return out
}

// showFromFuse reads show, year and season out of tv/<Show (year)>/Season.NN/<file>.
func showFromFuse(fusePath string) (key, name, year string) {
	parts := strings.Split(filepath.ToSlash(fusePath), "/")
	if len(parts) < 2 {
		return "", "", ""
	}
	key = parts[1]
	name = strings.TrimSpace(strings.ReplaceAll(key, "_", " "))
	if m := reShowYear.FindStringSubmatch(name); m != nil {
		name, year = strings.TrimSpace(m[1]), m[2]
	}
	return key, name, year
}

// seasonOf falls back to the Season.NN folder when the file name carries no SxxEyy.
func seasonOf(fusePath string, season int) int {
	if season > 0 {
		return season
	}
	parts := strings.Split(filepath.ToSlash(fusePath), "/")
	if len(parts) >= 3 {
		if m := reSeasonDir.FindStringSubmatch(parts[2]); m != nil {
			n, _ := strconv.Atoi(m[1])
			return n
		}
	}
	return 0
}

// albumMeta reads artist and album from the projection path, year and format from the
// torrent folder name the release came in.
func albumMeta(path, sourcePath string) (artist, album, year, format string) {
	parts := strings.Split(filepath.ToSlash(path), "/")
	if len(parts) >= 2 {
		artist, album = parts[0], parts[1]
	}
	src := strings.Split(filepath.ToSlash(sourcePath), "/")[0]
	if m := reAlbumYear.FindStringSubmatch(src); m != nil {
		year = m[1] + m[2]
	}
	ext := strings.ToUpper(strings.TrimPrefix(filepath.Ext(path), "."))
	switch ext {
	case "FLAC", "MP3", "M4A", "ALAC", "OGG", "OPUS", "WAV", "APE", "WV", "DSF":
		format = ext
	}
	if m := reHiRes.FindStringSubmatch(src); m != nil && format != "" {
		format += " 24/" + strings.ReplaceAll(m[2], ",", ".")
	}
	return artist, album, year, format
}
