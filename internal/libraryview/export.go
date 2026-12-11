package libraryview

import (
	"strconv"

	"tiramisu/internal/metadb"
)

// FilmYear is the year a movie stub's name carries, 0 without one.
func FilmYear(file string) int {
	_, year, _ := filmName(file)
	n, _ := strconv.Atoi(year)
	return n
}

// ShowOf reads the show's folder, name and year (0 without one) out of tv/<Show (year)>/….
func ShowOf(fusePath string) (key, name string, year int) {
	key, name, y := showFromFuse(fusePath)
	year, _ = strconv.Atoi(y)
	return key, name, year
}

// SeasonOf is an episode's season, from its Season.NN folder when the name has none.
func SeasonOf(fusePath string, season int) int { return seasonOf(fusePath, season) }

// IsDead is the reaper's no-peers verdict, the Library page's "dead".
func IsDead(f metadb.MetadataFailure) bool { return isDead(f) }

// MtimeNS is a stub's modification time, the Library page's added time; 0 when unreadable.
func MtimeNS(path string) int64 { return mtimeNS(path) }
