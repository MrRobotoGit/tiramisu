package racache

import (
	"fmt"
	"testing"

	"tiramisu/internal/config"
)

// A short chunk must not keep a whole buffer alive: the budget counts the bytes in it.
func TestBudgetBoundsMemoryWithShortChunks(t *testing.T) {
	const mb = int64(1 << 20)
	for _, size := range []int64{1, 64 << 10, mb / 2, mb} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			c := newTest(&config.Config{ReadAheadBudget: 8 * mb, ReadAheadBase: mb}, nil)
			const p = "/film.mkv"
			c.SwitchContext(p)
			for i := int64(0); i < 64; i++ {
				c.Put(p, i*mb, i*mb+size-1, make([]byte, size))
			}
			held, bytes := int64(0), int64(0)
			for _, s := range c.shards {
				s.mu.RLock()
				for _, b := range s.buffers {
					held += int64(cap(b.data))
					bytes += int64(len(b.data))
				}
				s.mu.RUnlock()
			}
			if held > 2*bytes || held > 16*mb {
				t.Fatalf("%d bytes held for %d cached, budget %d", held, bytes, 8*mb)
			}
			if total, _, _ := c.Stats(); total != bytes {
				t.Fatalf("counted %d, cached %d", total, bytes)
			}
			// Nothing is left counted once every chunk is gone.
			c.Drop(p, 0, 64*mb)
			if total, _, n := c.Stats(); total != 0 || n != 0 {
				t.Fatalf("after the drop: %d bytes, %d entries", total, n)
			}
		})
	}
}

// Full chunks of a non-power-of-two piece length stay poolable (SetPieceLen keeps them above half
// the base), and the budget keeps holding budget bytes of them: the pump's lead relies on it.
func TestBudgetAdaptiveChunksStayPooled(t *testing.T) {
	const mb = int64(1 << 20)
	c := newTest(&config.Config{ReadAheadBudget: 64 * mb, ReadAheadBase: 16 * mb}, nil)
	const p = "/film.mkv"
	c.SetPieceLen(p, 9*mb)
	for i := int64(0); i < 7; i++ {
		c.Put(p, i*9*mb, (i+1)*9*mb-1, make([]byte, 9*mb))
	}
	if total, _, n := c.Stats(); n != 7 || total != 63*mb {
		t.Fatalf("%d bytes, %d entries", total, n)
	}
	c.Drop(p, 0, 63*mb)
	if len(c.pool) != 7 {
		t.Fatalf("%d buffers recycled", len(c.pool))
	}
}

// An overwrite with a longer chunk does not drift the count.
func TestBudgetOverwriteKeepsCount(t *testing.T) {
	const mb = int64(1 << 20)
	c := newTest(&config.Config{ReadAheadBudget: 8 * mb, ReadAheadBase: mb}, nil)
	c.Put("/a", 0, 99, make([]byte, 100))
	c.Put("/a", 0, mb-1, make([]byte, mb))
	if total, _, n := c.Stats(); total != mb || n != 1 {
		t.Fatalf("%d bytes, %d entries", total, n)
	}
}
