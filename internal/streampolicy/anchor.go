package streampolicy

import "sync/atomic"

// ResumeAnchor tracks a pump start seeded from a saved position, which is only a guess: a player with
// its own cache saves how far it downloaded, not where the viewer is, and resumes behind it. The
// first read of the film proper confirms the guess or moves the pump.
type ResumeAnchor struct {
	guess atomic.Int64 // seeded position not yet checked against a read; 0 = none
	move  atomic.Int64 // where the pump must go; 0 = stay
}

// Seed records the position the pump starts at.
func (a *ResumeAnchor) Seed(off int64) { a.guess.Store(off) }

// Check takes the player's reads until one is not a probe (header or SSD tail) and reports whether
// the pump must leave the guess for it. Behind the pump's chunk nothing would fill the gap; more than
// a chunk ahead, the pump would spend the bandwidth on bytes nobody reads.
func (a *ResumeAnchor) Check(off, chunkSize int64, probe bool) bool {
	guess := a.guess.Load()
	if guess == 0 || probe || !a.guess.CompareAndSwap(guess, 0) {
		return false
	}
	if off >= guess/chunkSize*chunkSize && off <= guess+chunkSize {
		return false
	}
	a.move.Store(off)
	return true
}

// TakeMove returns the position the pump must move to, once; 0 = none.
func (a *ResumeAnchor) TakeMove() int64 { return a.move.Swap(0) }
