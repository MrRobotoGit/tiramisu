package engines

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
)

// readBlacklist reads blacklist.json for a run. ok is false when the list in memory should be
// kept: the file exists but cannot be read or parsed. A missing file is an empty list.
func readBlacklist(path string, logger *log.Logger) (BlacklistData, bool) {
	empty := BlacklistData{Hashes: make(map[string]string), Titles: []string{}}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return empty, true
	}
	if err != nil {
		logger.Printf("WARNING: cannot read the blacklist, keeping the one loaded before: %v", err)
		return BlacklistData{}, false
	}
	var bl BlacklistData
	if err := json.Unmarshal(data, &bl); err != nil {
		logger.Printf("WARNING: the blacklist does not parse, keeping the one loaded before: %v", err)
		return BlacklistData{}, false
	}
	if bl.Hashes == nil {
		bl.Hashes = make(map[string]string)
	}
	if bl.Titles == nil {
		bl.Titles = []string{}
	}
	return bl, true
}
