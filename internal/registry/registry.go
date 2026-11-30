package registry

import (
	"log"
	"os"
	"path/filepath"
	"sync"

	"tiramisu/internal/metadb"
)

var logger = log.New(os.Stdout, "[Registry] ", log.LstdFlags)

var registryMutex sync.Mutex
var registryDB *metadb.DB

// SetRegistryDB wires the episode registry (tv_episodes) the removals below update.
func SetRegistryDB(db *metadb.DB) {
	registryMutex.Lock()
	defer registryMutex.Unlock()
	registryDB = db
}

// RemoveFromRegistry drops the episodes filed at filePath, after their stub is deleted.
func RemoveFromRegistry(filePath string) {
	registryMutex.Lock()
	defer registryMutex.Unlock()
	if registryDB == nil {
		return
	}
	entries, err := registryDB.EpisodesByFilePath(filePath)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if err := registryDB.DeleteEpisode(entry.EpisodeKey); err != nil {
			logger.Printf("[Registry] ERROR: failed to delete episode %s: %v", entry.EpisodeKey, err)
		} else {
			logger.Printf("[Registry] Real-time (StateDB): Removed deleted file from registry: %s", filepath.Base(filePath))
		}
	}
}
