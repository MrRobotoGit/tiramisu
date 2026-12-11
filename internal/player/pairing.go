package player

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	pairTTL     = 10 * time.Minute
	maxPending  = 8
	tokenSuffix = " (Apple TV)"
	// Token names are at most 64 runes and carry the suffix.
	maxNameRunes = 64 - len(tokenSuffix)
)

type pairing struct {
	id, name, code, ip string
	created, expires   time.Time
	approved           bool // the token is minted when the device collects it
}

// pairings are the pending requests of players without a token, in memory only.
type pairings struct {
	mu  sync.Mutex
	now func() time.Time
	m   map[string]*pairing
}

func newPairings(now func() time.Time) *pairings {
	return &pairings{now: now, m: map[string]*pairing{}}
}

// prune drops expired pairings; the caller holds mu.
func (p *pairings) prune() {
	now := p.now()
	for id, x := range p.m {
		if !now.Before(x.expires) {
			delete(p.m, id)
		}
	}
}

func (p *pairings) add(name, ip string) *pairing {
	now := p.now()
	x := &pairing{id: randomID(), name: name, code: randomCode(), ip: ip, created: now, expires: now.Add(pairTTL)}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.prune()
	for p.pendingLocked() >= maxPending {
		var oldest *pairing
		for _, y := range p.m {
			if !y.approved && (oldest == nil || y.created.Before(oldest.created)) {
				oldest = y
			}
		}
		delete(p.m, oldest.id)
	}
	p.m[x.id] = x
	return x
}

func (p *pairings) pendingLocked() int {
	n := 0
	for _, x := range p.m {
		if !x.approved {
			n++
		}
	}
	return n
}

// pendingByID returns a pairing still waiting for a decision; the caller holds mu.
func (p *pairings) pendingByID(id string) *pairing {
	p.prune()
	if x := p.m[id]; x != nil && !x.approved {
		return x
	}
	return nil
}

func randomID() string {
	var b [16]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func randomCode() string {
	var b [8]byte
	rand.Read(b[:])
	n := binary.BigEndian.Uint64(b[:]) % 1_000_000 // bias below 1e-13
	return fmt.Sprintf("%03d %03d", n/1000, n%1000)
}

func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func validName(s string) bool {
	if s == "" || utf8.RuneCountInString(s) > maxNameRunes {
		return false
	}
	for _, c := range s {
		if unicode.IsControl(c) || unicode.Is(unicode.Cf, c) { // Cf: bidi overrides could disguise the name
			return false
		}
	}
	return true
}

func (h *handler) pairStart(w http.ResponseWriter, r *http.Request) {
	ip := remoteIP(r)
	if h.d.ClientIP != nil {
		ip = h.d.ClientIP(r)
	}
	if !h.startLim.allow(ip) {
		writeError(w, http.StatusTooManyRequests, "too many pairing requests, retry in a minute")
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "bad json")
		return
	}
	name := strings.TrimSpace(body.Name)
	if !validName(name) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("name must be 1-%d characters, no control characters", maxNameRunes))
		return
	}
	x := h.pairs.add(name, ip)
	writeJSON(w, http.StatusCreated, map[string]any{"id": x.id, "code": x.code, "expires_in": int(pairTTL.Seconds())})
}

func (h *handler) pairPoll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet { // the GET pattern also matches HEAD, which must not collect
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p := h.pairs
	p.mu.Lock()
	defer p.mu.Unlock() // held across the mint, so the token is handed out once
	p.prune()
	x := p.m[r.PathValue("id")]
	switch {
	case x == nil:
		writeError(w, http.StatusNotFound, "unknown or expired pairing")
	case !x.approved:
		writeJSON(w, http.StatusAccepted, map[string]string{"state": "pending"})
	default:
		_, tok, err := h.d.Auth.CreatePlayerToken(x.name + tokenSuffix)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "could not create the token, retry")
			return
		}
		delete(p.m, x.id)
		writeJSON(w, http.StatusOK, map[string]string{"state": "approved", "token": tok,
			"tmdb_key": call(h.d.TMDBKey), "mdblist_key": call(h.d.MDBListKey)})
	}
}

// keys lets a paired device pick up keys set after it paired.
func (h *handler) keys(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"tmdb_key": call(h.d.TMDBKey), "mdblist_key": call(h.d.MDBListKey)})
}

// signedIn gates the Control Panel side; a bearer token of any kind does not open it.
func (h *handler) signedIn(w http.ResponseWriter, r *http.Request) bool {
	if h.d.Session != nil && h.d.Session(r) {
		return true
	}
	writeError(w, http.StatusUnauthorized, "a Control Panel session is required")
	return false
}

func (h *handler) pairingsList(w http.ResponseWriter, r *http.Request) {
	if !h.signedIn(w, r) {
		return
	}
	fp := call(h.d.CAFingerprint)
	type item struct {
		ID            string `json:"id"`
		Name          string `json:"name"`
		Code          string `json:"code"`
		IP            string `json:"ip"`
		Created       int64  `json:"created"`
		CAFingerprint string `json:"ca_fingerprint"`
	}
	out := []item{}
	p := h.pairs
	p.mu.Lock()
	p.prune()
	for _, x := range p.m {
		if !x.approved {
			out = append(out, item{x.id, x.name, x.code, x.ip, x.created.Unix(), fp})
		}
	}
	p.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Created != out[j].Created {
			return out[i].Created < out[j].Created
		}
		return out[i].ID < out[j].ID
	})
	writeJSON(w, http.StatusOK, out)
}

func (h *handler) pairingApprove(w http.ResponseWriter, r *http.Request) {
	if !h.signedIn(w, r) {
		return
	}
	p := h.pairs
	p.mu.Lock()
	defer p.mu.Unlock()
	x := p.pendingByID(r.PathValue("id"))
	if x == nil {
		writeError(w, http.StatusNotFound, "unknown or expired pairing")
		return
	}
	x.approved = true
	x.expires = p.now().Add(pairTTL) // the device gets a full window to collect it
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) pairingDeny(w http.ResponseWriter, r *http.Request) {
	if !h.signedIn(w, r) {
		return
	}
	p := h.pairs
	p.mu.Lock()
	defer p.mu.Unlock()
	x := p.pendingByID(r.PathValue("id"))
	if x == nil {
		writeError(w, http.StatusNotFound, "unknown or expired pairing")
		return
	}
	delete(p.m, x.id)
	w.WriteHeader(http.StatusNoContent)
}

// limiter allows n events per window for each key.
type limiter struct {
	mu        sync.Mutex
	now       func() time.Time
	n         int
	window    time.Duration
	hits      map[string][]time.Time
	lastPrune time.Time
}

func newLimiter(now func() time.Time, n int, window time.Duration) *limiter {
	return &limiter{now: now, n: n, window: window, hits: map[string][]time.Time{}}
}

// recent drops the hits outside the window, compacting ts in place.
func (l *limiter) recent(ts []time.Time, now time.Time) []time.Time {
	kept := ts[:0]
	for _, t := range ts {
		if now.Sub(t) < l.window {
			kept = append(kept, t)
		}
	}
	return kept
}

func (l *limiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	// Bound the map against address churn, at most once per window.
	if len(l.hits) > 1024 && now.Sub(l.lastPrune) >= l.window {
		l.lastPrune = now
		for k, ts := range l.hits {
			if kept := l.recent(ts, now); len(kept) == 0 {
				delete(l.hits, k)
			} else {
				l.hits[k] = kept
			}
		}
	}
	ts := l.recent(l.hits[key], now)
	if len(ts) >= l.n {
		l.hits[key] = ts
		return false
	}
	l.hits[key] = append(ts, now)
	return true
}
