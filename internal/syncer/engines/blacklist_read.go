package engines

import (
	"log"
)

// BlacklistStore is where the blacklist lives: the state DB.
type BlacklistStore interface {
	Blacklist() (map[string]string, []string, error)
}

// readBlacklist reads the blacklist for a run. ok is false when the list in memory should be
// kept: the store cannot be read. No store is an empty list.
func readBlacklist(store BlacklistStore, logger *log.Logger) (BlacklistData, bool) {
	if store == nil {
		return BlacklistData{Hashes: make(map[string]string), Titles: []string{}}, true
	}
	hashes, titles, err := store.Blacklist()
	if err != nil {
		logger.Printf("WARNING: cannot read the blacklist, keeping the one loaded before: %v", err)
		return BlacklistData{}, false
	}
	if hashes == nil {
		hashes = make(map[string]string)
	}
	if titles == nil {
		titles = []string{}
	}
	return BlacklistData{Hashes: hashes, Titles: titles}, true
}

// loadBlacklist is the list a new engine starts from: empty when the store cannot be read.
func loadBlacklist(store BlacklistStore, logger *log.Logger) BlacklistData {
	if bl, ok := readBlacklist(store, logger); ok {
		return bl
	}
	return BlacklistData{Hashes: make(map[string]string), Titles: []string{}}
}
