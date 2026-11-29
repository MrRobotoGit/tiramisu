package musicimport

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
)

// A torrent may hold several albums, one folder each (a discography). An add files only
// the album it was asked for; everything else in the torrent stays out.

var (
	reDiscFolder = regexp.MustCompile(`(?i)^(?:cd|disc|disk|dvd)\s*[-_. ]?\s*\d+`)
	reDirYear    = regexp.MustCompile(`^[(\[]?(?:19|20)\d{2}[)\]]?\s*(?:[-–—.:]\s*)?`)
	reYearToken  = regexp.MustCompile(`(?:^|[^0-9])(?:19|20)\d{2}(?:[^0-9]|$)`)
	// A trailing bracket that only describes the files or the year: "(1996)", "[FLAC]",
	// "[24-96]", "(EP)". A bracket naming a work, "(Taylor's Version)", stays.
	reDirFormat  = regexp.MustCompile(`(?i)\s*[(\[][^)\]]*\b(?:(?:19|20)\d{2}|flac|mp3|alac|wav|ape|web|cd|vinyl|lossless|hi-?res|\d+\s*-?\s*bit|\d+(?:\.\d+)?\s*khz|kbps|24|16|ep|lp)\b[^)\]]*[)\]]\s*$`)
	reDirTrailYr = regexp.MustCompile(`\s*[-–—]\s*(?:19|20)\d{2}$`)
	reAnyBracket = regexp.MustCompile(`\s*(?:[(\[][^)\]]*[)\]]\s*)+$`)
)

// packAlbum is one album folder of a torrent and the lossless files under it.
type packAlbum struct {
	Dir   string // with a trailing slash
	Title string // the folder's name without year, artist or format notes
	Files []SourceFile
}

// albumDirOf is the folder an audio file's album is: its own, or its parent for a disc
// folder ("Album/CD2/01.flac" belongs to "Album/").
func albumDirOf(sourcePath string) string {
	dir := path.Dir(sourcePath)
	if dir == "." {
		return ""
	}
	if reDiscFolder.MatchString(path.Base(dir)) {
		dir = path.Dir(dir)
		if dir == "." {
			return ""
		}
	}
	return dir + "/"
}

// stripYear drops a leading year unless nothing would be left: "1984 - 1984" is "1984".
func stripYear(name string) string {
	if s := strings.TrimSpace(reDirYear.ReplaceAllString(name, "")); s != "" {
		return s
	}
	return name
}

// dirTitle reads an album title out of a folder name: "1984 - ...and No One Else Wanted to
// Play", "SNFU - FYULABA (1996) [FLAC]" -> "FYULABA" (with artist "SNFU").
func dirTitle(dir, artist string) string {
	base := strings.TrimSpace(path.Base(strings.TrimSuffix(dir, "/")))
	name := stripYear(base)
	if pre := strings.TrimSpace(artist) + " - "; artist != "" && len(name) > len(pre) && strings.EqualFold(name[:len(pre)], pre) {
		name = name[len(pre):]
	}
	for {
		clean := strings.TrimSpace(reDirFormat.ReplaceAllString(name, ""))
		if clean == name || clean == "" {
			break
		}
		name = clean
	}
	if clean := strings.TrimSpace(reDirTrailYr.ReplaceAllString(name, "")); clean != "" {
		name = clean
	}
	if name = stripYear(name); name == "" {
		return base
	}
	return name
}

// packAlbums groups the lossless files by album folder, and reports a pack only when it
// looks like a discography: two or more sibling album folders, each named with a year
// ("1984 - A", "B (1986)"). Disc, side or format folders ("Disc One", "Side A",
// "FLAC 24-96") carry no year, so an album split that way stays one album.
func packAlbums(files []SourceFile, artist string) []packAlbum {
	byDir := map[string]*packAlbum{}
	var order []string
	for _, f := range files {
		if !strings.HasSuffix(strings.ToLower(f.SourcePath), ".flac") {
			continue
		}
		d := albumDirOf(f.SourcePath)
		a, ok := byDir[d]
		if !ok {
			a = &packAlbum{Dir: d, Title: dirTitle(d, artist)}
			byDir[d] = a
			order = append(order, d)
		}
		a.Files = append(a.Files, f)
	}
	dated := map[string]int{}
	for _, d := range order {
		if d != "" && reYearToken.MatchString(path.Base(strings.TrimSuffix(d, "/"))) {
			dated[path.Dir(strings.TrimSuffix(d, "/"))]++
		}
	}
	multi := false
	for _, n := range dated {
		if n > 1 {
			multi = true
		}
	}
	if !multi {
		return nil
	}
	// A folder nested in another album folder (a bonus disc) belongs to it; loose files
	// at the torrent's root belong to no album of the pack.
	sort.Strings(order)
	var out []packAlbum
	for _, d := range order {
		if d == "" {
			continue
		}
		if n := len(out); n > 0 && strings.HasPrefix(d, out[n-1].Dir) {
			out[n-1].Files = append(out[n-1].Files, byDir[d].Files...)
			continue
		}
		out = append(out, *byDir[d])
	}
	return out
}

// matchAlbum finds the pack's folder for title: the exact title first, so "Red" and
// "Red (Taylor's Version)" stay apart, then with every trailing bracket dropped on both
// sides, accepted only when a single folder matches.
func matchAlbum(albums []packAlbum, title string) (packAlbum, bool) {
	want := nameKey(CleanAlbumTitle(title))
	for _, a := range albums {
		if k := nameKey(CleanAlbumTitle(a.Title)); k != "" && k == want {
			return a, true
		}
	}
	loose := func(s string) string {
		return nameKey(strings.TrimSpace(reAnyBracket.ReplaceAllString(CleanAlbumTitle(s), "")))
	}
	want = loose(title)
	var found []packAlbum
	for _, a := range albums {
		if k := loose(a.Title); k != "" && k == want {
			found = append(found, a)
		}
	}
	if len(found) == 1 {
		return found[0], true
	}
	return packAlbum{}, false
}

// selectAlbum narrows a torrent's files to the album asked for. root is the album
// folder, "" when the torrent holds a single album (every file is kept). A discography
// none of whose albums is the one asked for is an error: filing all of it under one
// album's name is how a discography ended up as one album.
func selectAlbum(files []SourceFile, artist, title string) (kept []SourceFile, root string, err error) {
	albums := packAlbums(files, artist)
	if len(albums) == 0 {
		return files, "", nil
	}
	if a, ok := matchAlbum(albums, title); ok {
		return a.Files, a.Dir, nil
	}
	var names []string
	for _, a := range albums {
		names = append(names, a.Title)
	}
	return nil, "", fmt.Errorf("the release holds %d albums (%s) and none is %q: choose a release of that album alone", len(albums), strings.Join(names, ", "), title)
}

// underRoot rewrites a source path so VirtualPath, which drops the torrent's top folder,
// files it straight under the album: "Pack/1984 - A/CD1/01.flac" with root "Pack/1984 - A/"
// becomes "_/CD1/01.flac".
func underRoot(sourcePath, root string) string {
	if root == "" {
		return sourcePath
	}
	return "_/" + strings.TrimPrefix(sourcePath, root)
}
