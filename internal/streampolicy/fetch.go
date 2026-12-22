package streampolicy

import "sync/atomic"

// PumpFetch is the block the pump is waiting for. The pump follows the player only between blocks:
// on a cold swarm one can take over 10s, spent downloading bytes a resuming player has left behind.
type PumpFetch struct{ at atomic.Int64 } // block offset + 1; 0 = not reading

// Begin and End bracket the blocking read of the block at off.
func (f *PumpFetch) Begin(off int64) { f.at.Store(off + 1) }
func (f *PumpFetch) End()            { f.at.Store(0) }

// LeftBehind reports whether a player reading at off makes the block useless: past the budget the
// pump jumps to the player as soon as the block returns.
func (f *PumpFetch) LeftBehind(off, budget int64) bool {
	at := f.at.Load()
	return at > 0 && off > at-1+budget
}

// PumpLeadLimit caps the pump's lead so the player stays inside the raCache window. The cache
// holds the last `budget` bytes the pump wrote, i.e. [pumpOff-budget, pumpOff]; the pump stops
// only once diff EXCEEDS the limit, so its settled lead is limit+chunkSize. With limit == budget
// the player sits a whole chunk below the window and every read on that edge misses (Lucky
// S01E04, 2026-08-22: pump-off pinned at 272MB against a 256MB cache, 40 consecutive stalls).
// Reserving three chunks leaves two of margin after the overshoot. Budget and chunkSize are both
// user-configurable, so the margin is derived, never hardcoded; a budget too small to hold it
// keeps the old behaviour rather than starving the lead.
func PumpLeadLimit(budget, chunkSize int64) int64 {
	if budget <= 0 || chunkSize <= 0 {
		return budget
	}
	slack := 3 * chunkSize
	if slack > budget/2 {
		slack = budget / 2
	}
	lead := budget - slack
	if lead < chunkSize {
		lead = chunkSize
	}
	if lead > budget {
		lead = budget
	}
	return lead
}
