package player

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxChanges bounds the log; past it every older cursor gets a reset.
const maxChanges = 20000

// TitleChange is one path of the list that changed after a cursor: its title now, or removed.
type TitleChange struct {
	Path    string `json:"path"`
	Removed bool   `json:"removed,omitempty"`
	Title   *Title `json:"title,omitempty"`
}

// changeLog numbers every difference between the title lists the API served, in memory.
// A cursor is "<epoch>.<seq>": the epoch is new at every start, so a restart is a reset.
type changeLog struct {
	mu      sync.Mutex
	epoch   string
	seq     int64
	floor   int64 // cursors below it lost changes
	started bool
	last    []Title   // the list last observed, to skip an unchanged snapshot
	built   time.Time // its build time: an older list is never observed
	byPath  map[string]Title
	changed map[string]int64 // path -> seq of its last change
}

func newChangeLog() *changeLog {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return &changeLog{epoch: hex.EncodeToString(b), byPath: map[string]Title{}, changed: map[string]int64{}}
}

func (l *changeLog) cursor() string { return l.epoch + "." + strconv.FormatInt(l.seq, 10) }

// observe records all, built at built (zero: unknown), and returns the list to serve with its cursor.
// A list older than the one recorded (a request that read the catalog before a rebuild) is not recorded:
// the recorded one is served instead, so the log never steps back.
func (l *changeLog) observe(all []Title, built time.Time) ([]Title, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.observeLocked(all, built)
}

func (l *changeLog) observeLocked(all []Title, built time.Time) ([]Title, string) {
	if l.started && !built.IsZero() && built.Before(l.built) {
		return l.last, l.cursor()
	}
	if l.started && len(all) == len(l.last) && (len(all) == 0 || &all[0] == &l.last[0]) {
		return all, l.cursor() // the same snapshot
	}
	next := make(map[string]Title, len(all))
	for _, t := range all {
		next[t.Path] = t
	}
	if l.started {
		var paths []string
		for p, t := range next {
			if old, ok := l.byPath[p]; !ok || old != t {
				paths = append(paths, p)
			}
		}
		for p := range l.byPath {
			if _, ok := next[p]; !ok {
				paths = append(paths, p)
			}
		}
		sort.Strings(paths) // a stable order within one observation
		for _, p := range paths {
			l.seq++
			l.changed[p] = l.seq
		}
		if len(l.changed) > maxChanges {
			l.floor, l.changed = l.seq, map[string]int64{}
		}
	}
	l.started, l.last, l.byPath = true, all, next
	if built.After(l.built) {
		l.built = built
	}
	return all, l.cursor()
}

// observeSince observes all and answers since(cursor) under one lock.
func (l *changeLog) observeSince(all []Title, built time.Time, cursor string) ([]TitleChange, string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.observeLocked(all, built)
	return l.sinceLocked(cursor)
}

// since returns the changes after cursor in order and the cursor they lead to;
// reset when cursor is from another start, too old or unknown.
func (l *changeLog) since(cursor string) (changes []TitleChange, next string, reset bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sinceLocked(cursor)
}

func (l *changeLog) sinceLocked(cursor string) (changes []TitleChange, next string, reset bool) {
	epoch, s, ok := strings.Cut(cursor, ".")
	n, err := strconv.ParseInt(s, 10, 64)
	if !ok || err != nil || epoch != l.epoch || n < l.floor || n > l.seq {
		return []TitleChange{}, l.cursor(), true
	}
	type entry struct {
		path string
		seq  int64
	}
	var es []entry
	for p, q := range l.changed {
		if q > n {
			es = append(es, entry{p, q})
		}
	}
	sort.Slice(es, func(i, j int) bool { return es[i].seq < es[j].seq })
	changes = make([]TitleChange, 0, len(es))
	for _, e := range es {
		if t, ok := l.byPath[e.path]; ok {
			changes = append(changes, TitleChange{Path: e.path, Title: &t})
		} else {
			changes = append(changes, TitleChange{Path: e.path, Removed: true})
		}
	}
	return changes, l.cursor(), false
}

// titlesAt is the catalog's list with its build time (zero when the catalog does not tell it);
// fresh waits for a list no older than the catalog's TTL.
func titlesAt(c Catalog, fresh bool) ([]Title, time.Time) {
	if b, ok := c.(interface {
		titlesAt(fresh bool) ([]Title, time.Time)
	}); ok {
		return b.titlesAt(fresh)
	}
	return c.Titles(), time.Time{}
}

func (h *handler) titleChanges(w http.ResponseWriter, r *http.Request) {
	cur := r.URL.Query().Get("cursor")
	if cur == "" {
		writeError(w, http.StatusBadRequest, "cursor missing")
		return
	}
	var all []Title
	var built time.Time
	if h.d.Library != nil {
		all, built = titlesAt(h.d.Library, true)
	}
	if all == nil {
		writeError(w, http.StatusServiceUnavailable, "library unavailable")
		return
	}
	changes, next, reset := h.changes.observeSince(all, built, cur)
	writeJSON(w, http.StatusOK, struct {
		Cursor  string        `json:"cursor"`
		Reset   bool          `json:"reset"`
		Changes []TitleChange `json:"changes"`
	}{next, reset, changes})
}
