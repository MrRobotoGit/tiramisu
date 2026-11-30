package autoremove

import (
	"fmt"
	"io"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"tiramisu/internal/metadb"
)

const blHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func testRemover(t *testing.T) (*Remover, *metadb.DB) {
	t.Helper()
	db, err := metadb.New(filepath.Join(t.TempDir(), "tiramisu.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &Remover{logger: log.New(io.Discard, "", 0), deps: Deps{Blacklist: db}}, db
}

// The hash is stored lowercased and the title squeezed the way the readers match it.
func TestAddToBlacklistStoresWhatReadersMatch(t *testing.T) {
	tr, db := testRemover(t)
	if err := tr.AddToBlacklist(strings.ToUpper(blHash), "Grey's_Anatomy (2005)"); err != nil {
		t.Fatal(err)
	}
	if err := tr.AddToBlacklist(blHash, "Grey's_Anatomy (2005)"); err != nil {
		t.Fatal(err)
	}
	hashes, titles, err := db.Blacklist()
	if err != nil {
		t.Fatal(err)
	}
	if len(hashes) != 1 || hashes[blHash] != "Grey's_Anatomy (2005)" {
		t.Fatalf("hashes = %v", hashes)
	}
	if len(titles) != 1 || titles[0] != "greysanatomy" {
		t.Fatalf("titles = %v", titles)
	}
}

// A hash alone (Replace release) keeps the title out of the list.
func TestBlacklistHashKeepsTheTitleOut(t *testing.T) {
	tr, db := testRemover(t)
	if err := tr.BlacklistHash(blHash); err != nil {
		t.Fatal(err)
	}
	hashes, titles, _ := db.Blacklist()
	if _, ok := hashes[blHash]; !ok || len(titles) != 0 {
		t.Fatalf("hashes=%v titles=%v", hashes, titles)
	}
}

// Removals at once all land.
func TestAddToBlacklistConcurrentWritersKeepEveryHash(t *testing.T) {
	tr, db := testRemover(t)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := tr.AddToBlacklist(fmt.Sprintf("%040x", i+1), fmt.Sprintf("Film %d", i)); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	hashes, _, _ := db.Blacklist()
	if len(hashes) != 20 {
		t.Fatalf("%d hashes, want 20", len(hashes))
	}
}
