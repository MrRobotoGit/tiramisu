package library

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"tiramisu/internal/metadb"
)

var (
	// ErrInLibrary refuses a MissingOnly add of a film the library has.
	ErrInLibrary = errors.New("already in the library")
	// ErrOtherShow: the episode is registered to another show of the same name, and the
	// registry has one row for both.
	ErrOtherShow = errors.New("the library has another show of the same name")
)

var reFolderYear = regexp.MustCompile(`\((\d{4})\)$`)

// HasMovie reports whether a movie stub carries imdb; one without an id is matched by the
// title and year its name starts with.
func (m *Manager) HasMovie(imdb, title string, year int) (bool, error) {
	items, err := m.List("movie")
	if err != nil {
		return false, err
	}
	prefix := strings.ToLower(fmt.Sprintf("%s_%d_", SanitizeMovieName(title), year))
	legacyPrefix := strings.ToLower(fmt.Sprintf("%s_%d_", legacySanitizeMovieName(title), year))
	for _, it := range items {
		if it.IMDB != "" {
			if it.IMDB == imdb {
				return true, nil
			}
			continue
		}
		name := strings.ToLower(filepath.Base(it.Path))
		if strings.HasPrefix(name, prefix) || (legacyPrefix != prefix && strings.HasPrefix(name, legacyPrefix)) {
			return true, nil
		}
	}
	return false, nil
}

// HasEpisode reports whether the library holds the episode, under any release. The error is
// ErrOtherShow when it belongs to another show of the same name.
func (m *Manager) HasEpisode(show, firstAirDate, showIMDB string, season, episode int) (bool, error) {
	path, err := m.episodeStub(show, firstAirDate, showIMDB, season, episode)
	return path != "", err
}

// episodeStub is the stub serving the episode, "" when there is none: the registered one, or
// one in the show's folder the registry does not know yet.
func (m *Manager) episodeStub(show, firstAirDate, showIMDB string, season, episode int) (string, error) {
	if m.cfg.Registry != nil {
		key := EpisodeKey(show, season, episode)
		row, ok, err := m.cfg.Registry.GetEpisode(key)
		if err != nil {
			return "", errf(http.StatusServiceUnavailable, "cannot read the registry entry for %s: %v", key, err)
		}
		if ok && row != nil && otherShow(row, show, firstAirDate, showIMDB) {
			return "", &Error{Status: http.StatusConflict, Message: fmt.Sprintf("%s: %v", key, ErrOtherShow), Err: ErrOtherShow}
		}
		if ok && row != nil && row.FilePath != "" {
			if _, err := os.Stat(row.FilePath); err == nil {
				return row.FilePath, nil
			}
		}
	}
	dir := filepath.Join(m.cfg.TVDir, ShowFolderName(show, firstAirDate), fmt.Sprintf("Season.%02d", season))
	files, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return "", errf(http.StatusInternalServerError, "cannot read %s: %v", dir, err)
	}
	for _, f := range files {
		if f.IsDir() || !strings.HasSuffix(strings.ToLower(f.Name()), ".mkv") {
			continue
		}
		if s, e := ParseSeasonEpisode(f.Name()); s == season && e == episode {
			return filepath.Join(dir, f.Name()), nil
		}
	}
	return "", nil
}

// otherShow tells by the stored show id, or by the year of the show's folder without one. The
// show's own folder settles it first: TMDB may have changed the id since.
func otherShow(row *metadb.EpisodeEntry, show, firstAirDate, showIMDB string) bool {
	folder := filepath.Base(filepath.Dir(filepath.Dir(row.FilePath)))
	if len(firstAirDate) >= 4 && folder == ShowFolderName(show, firstAirDate) {
		return false
	}
	if row.ShowIMDB != "" && showIMDB != "" {
		return row.ShowIMDB != showIMDB
	}
	m := reFolderYear.FindStringSubmatch(folder)
	return m != nil && len(firstAirDate) >= 4 && m[1] != firstAirDate[:4]
}
