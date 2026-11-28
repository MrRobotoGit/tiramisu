package warmup

import (
	"os"
	"time"
)

// Peek reports a file's warm state for read-only observers (the Library page): head coverage,
// whether Open would treat the head as warm, and whether the tail is complete. Unlike
// GetAvailableRange it leaves every cache alone: no negative entry, no size entry, and an
// oversized head is reported cold rather than removed (Open does that).
func (d *DiskWarmupCache) Peek(hash string, fileID int) (head int64, headReady, tailReady bool) {
	if d == nil {
		return 0, false, false
	}
	path := d.filePath(hash, fileID)
	if val, ok := d.sizeCache.Load(path); ok && time.Since(val.(sizeEntry).updatedAt) < 10*time.Second {
		head = val.(sizeEntry).size
	} else if fi, err := os.Stat(path); err == nil {
		head = fi.Size()
	}
	if head > d.headCap()+(16*1024*1024) {
		head = 0
	}
	if v, ok := d.floors.Load(path); ok {
		head = min(head, v.(int64))
	}
	return head, head >= headReadyFloor, d.TailReady(hash, fileID)
}

// PeekHead reads the start of the head file without refreshing its access time, which the
// eviction order is built on, and without caching a handle.
func (d *DiskWarmupCache) PeekHead(hash string, fileID int, buf []byte) (int, error) {
	if d == nil {
		return 0, os.ErrNotExist
	}
	head, _, _ := d.Peek(hash, fileID)
	if head <= 0 {
		return 0, os.ErrNotExist
	}
	f, err := os.Open(d.filePath(hash, fileID))
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return f.ReadAt(buf[:min(int64(len(buf)), head)], 0)
}
