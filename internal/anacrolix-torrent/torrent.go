package torrent

import (
	"bytes"
	"container/heap"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/netip"
	"net/url"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"text/tabwriter"
	"time"
	"unsafe"

	"github.com/RoaringBitmap/roaring"
	"github.com/anacrolix/chansync"
	"github.com/anacrolix/chansync/events"
	"github.com/anacrolix/dht/v2"
	. "github.com/anacrolix/generics"
	g "github.com/anacrolix/generics"
	"github.com/anacrolix/log"
	"github.com/anacrolix/missinggo/slices"
	"github.com/anacrolix/missinggo/v2"
	"github.com/anacrolix/missinggo/v2/bitmap"
	"github.com/anacrolix/missinggo/v2/pubsub"
	"github.com/anacrolix/multiless"
	"github.com/anacrolix/sync"
	"github.com/pion/datachannel"
	"golang.org/x/exp/maps"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/internal/check"
	"github.com/anacrolix/torrent/internal/nestedmaps"
	"github.com/anacrolix/torrent/metainfo"
	pp "github.com/anacrolix/torrent/peer_protocol"
	utHolepunch "github.com/anacrolix/torrent/peer_protocol/ut-holepunch"
	request_strategy "github.com/anacrolix/torrent/request-strategy"
	"github.com/anacrolix/torrent/storage"
	"github.com/anacrolix/torrent/tracker"
	typedRoaring "github.com/anacrolix/torrent/typed-roaring"
	"github.com/anacrolix/torrent/webseed"
	"github.com/anacrolix/torrent/webtorrent"
)

// Maintains state of torrent within a Client. Many methods should not be called before the info is
// available, see .Info and .GotInfo.
type Torrent struct {
	// Torrent-level aggregate statistics. First in struct to ensure 64-bit
	// alignment. See #262.
	stats  ConnStats
	cl     *Client
	logger log.Logger

	networkingEnabled      chansync.Flag
	dataDownloadDisallowed chansync.Flag
	dataUploadDisallowed   bool
	userOnWriteChunkErr    func(error)

	closed chansync.SetOnce
	// A background Context cancelled when the Torrent is closed. Shared by tracker scrapers to
	// avoid spawning an extra per-tracker goroutine just to bridge me.t.Closed() into a local
	// context (backported from anacrolix/torrent upstream, commit 6e3fd9a9e5).
	closedCtx       context.Context
	closedCtxCancel func()
	onClose         []func()
	infoHash        metainfo.Hash
	pieces          []Piece

	// warmupActive is set externally by the GoStorm layer (which owns DiskWarmup state) to
	// signal whether this torrent currently has an in-flight warmup fetch, gating aggressive
	// PEX churn (see AggressivePeerManagement in ClientConfig).
	warmupActive atomic.Bool
	// warmupFileID identifies which file (GoStorm's per-torrent file index) is being warmed, so
	// churnIfUselessForWarmup/checkAndFireHedges can scope themselves to that file's real piece
	// range (via File.BeginPieceIndex/EndPieceIndex) instead of assuming the warmed file is
	// always file index 0 starting at piece 0 - wrong for multi-file torrents (season packs,
	// releases with nfo/sample files before the main video).
	warmupFileID atomic.Int64

	// playbackPressureActive is set externally by the GoStream/Tiramisu pump loop when its lead
	// over the player's read offset has worn thin (see nativePumpChunk's diff/budget check) -
	// the same "buffer running low" signal already used to throttle the pump, reused here to
	// extend tail-hedging beyond the initial warmup window into steady-state playback.
	// playbackPressureOffset is the pump's current byte offset at the moment pressure was
	// signaled, used to anchor the hedge piece window at the position actually being fetched
	// right now instead of the file start. -1 means "no offset set" (pressure not active).
	playbackPressureActive atomic.Bool
	playbackPressureOffset atomic.Int64

	// churnCooldown tracks IPs recently dropped by churnIfUselessForWarmup (lacked warmup-region
	// pieces), keyed by IP (not IP:port - the same peer often reconnects from a new port), so a
	// peer that just proved useless isn't immediately re-probed on reconnect. Not a ban (unlike
	// AdaptiveShield's corruption-based bans) - lacking a piece is normal, legitimate behavior,
	// just wasteful to re-probe every few seconds during an active warmup. Guarded by t.cl's lock
	// (already held by every caller that touches this), not a separate mutex.
	// churnCooldownEntry.probed distinguishes a fresh cooldown (peer gets one more full probe on
	// its next reconnect, in case the first drop was just a slow bitfield) from one that has
	// already used that second chance and failed again (further reconnects during the same
	// window drop immediately, preserving the original point of the cooldown).
	churnCooldown map[string]churnCooldownEntry

	// warmupLatencySamples tracks rolling response-time samples per chunk size, used to compute
	// a p95 threshold for tail-hedging warmup pieces (see warmupP95/recordWarmupLatency). Simple
	// fixed-size ring buffer per size, not a full histogram library - only the small, bounded set
	// of chunk sizes seen during warmup needs tracking.
	warmupLatencyMu      sync.Mutex
	warmupLatencySamples map[int64][]time.Duration

	// hedgedRequests tracks which in-flight RequestIndexes have already been hedged once, so the
	// watchdog (which ticks every 250ms) doesn't keep re-hedging the same still-pending request
	// on every tick - "fire a duplicate, first response wins" means one hedge per request, not a
	// repeated one. Entries are removed when the original request completes/cancels (see
	// Peer.deleteRequest) so a request can be hedged again on a future, unrelated cold start.
	hedgedRequests map[RequestIndex]struct{}

	// hedgeTriggerCount is the total number of tail-hedge duplicate requests fired, for /metrics.
	hedgeTriggerCount atomic.Int64
	// hedgeCircuitOpen is true while hedging is paused because most recent hedges arrived after
	// the original (see hedgeAllowed), for /metrics.
	hedgeCircuitOpen atomic.Bool
	// Outcomes of the last resolved hedges (true: the duplicate arrived first) and the next probe
	// allowed while paused. Client lock.
	hedgeOutcomes    [hedgeOutcomeWindow]bool
	hedgeOutcomeN    int
	hedgeOutcomeNext int
	hedgeProbeAt     time.Time
	// hedgeWatchdogRunning guards against spawning more than one hedgeWatchdog goroutine per
	// warmup-active cycle - SetWarmupActive(true) is called repeatedly (once per WriteChunk).
	hedgeWatchdogRunning atomic.Bool

	// Peer EWMA pacing (see samplePeerEwma), guarded by t.cl's lock. peerEjectCount counts the
	// connections replaced to make room for a new one (addPeerConn), atomic for /metrics.
	lastPeerEwmaSampleAt time.Time
	peerEjectCount       atomic.Int64
	// Per-transport breakdown of the replacements above and of the warmup churn drops. The *UTP
	// counters are subsets of their totals, so tcp = total - utp.
	peerEjectCountUTP atomic.Int64
	peerChurnCount    atomic.Int64
	peerChurnCountUTP atomic.Int64

	// pieceDeadlines holds the playout deadline per piece as Unix milliseconds (0 = none), the
	// input to the deadline-first piece ordering in request-strategy. Guarded by t.cl's lock.
	pieceDeadlines map[int]int64

	// streamCursors are read positions of consumers without a Reader (SetStreamCursors), by
	// piece, merged into readerCursors. Guarded by t.cl's lock.
	streamCursors map[pieceIndex]RequestIndex

	// peerSampleRunning guards against spawning more than one peerSampleWatchdog per torrent.
	peerSampleRunning atomic.Bool

	// The order pieces are requested if there's no stronger reason like availability or priority.
	pieceRequestOrder []int
	// Values are the piece indices that changed.
	pieceStateChanges pubsub.PubSub[PieceStateChange]
	// The size of chunks to request from peers over the wire. This is
	// normally 16KiB by convention these days.
	chunkSize pp.Integer
	chunkPool sync.Pool
	// Total length of the torrent in bytes. Stored because it's not O(1) to
	// get this from the info dict.
	_length Option[int64]

	// The storage to open when the info dict becomes available.
	storageOpener *storage.Client
	// Storage for torrent data.
	storage *storage.Torrent
	// Read-locked for using storage, and write-locked for Closing.
	storageLock sync.RWMutex

	// TODO: Only announce stuff is used?
	metainfo metainfo.MetaInfo

	// The info dict. nil if we don't have it (yet).
	info  *metainfo.Info
	files *[]*File

	_chunksPerRegularPiece chunkIndexType

	webSeeds map[string]*Peer
	// Active peer connections, running message stream loops. TODO: Make this
	// open (not-closed) connections only.
	conns               map[*PeerConn]struct{}
	friendLinks         int                   // conns that are proven friends or hold a candidate slot
	friendsOnly         bool                  // serves proven friends only; set at creation
	noRequestFrom       map[[20]byte]struct{} // friend peer IDs we never download from (a help's watcher)
	maxEstablishedConns int
	// Set of addrs to which we're attempting to connect. Connections are
	// half-open until all handshakes are completed.
	halfOpen map[string]map[outgoingConnAttemptKey]*PeerInfo

	// Reserve of peers to connect to. A peer can be both here and in the
	// active connections if were told about the peer after connecting with
	// them. That encourages us to reconnect to peers that are well known in
	// the swarm.
	peers prioritizedPeers
	// Whether we want to know more peers.
	wantPeersEvent missinggo.Event
	// An announcer for each tracker URL.
	trackerAnnouncers map[string]torrentTrackerAnnouncer
	// How many times we've initiated a DHT announce. TODO: Move into stats.
	numDHTAnnounces int

	// Name used if the info name isn't available. Should be cleared when the
	// Info does become available.
	nameMu      sync.RWMutex
	displayName string

	// The bencoded bytes of the info dict. This is actively manipulated if
	// the info bytes aren't initially available, and we try to fetch them
	// from peers.
	metadataBytes []byte
	// Each element corresponds to the 16KiB metadata pieces. If true, we have
	// received that piece.
	metadataCompletedChunks []bool
	metadataChanged         sync.Cond

	// Closed when .Info is obtained.
	gotMetainfoC chan struct{}

	readers                map[*reader]struct{}
	_readerNowPieces       bitmap.Bitmap
	_readerReadaheadPieces bitmap.Bitmap

	// A cache of pieces we need to get. Calculated from various piece and
	// file priorities and completion states elsewhere.
	_pendingPieces roaring.Bitmap
	// A cache of completed piece indices.
	_completedPieces roaring.Bitmap
	// Pieces that need to be hashed.
	piecesQueuedForHash       bitmap.Bitmap
	activePieceHashes         int
	initialPieceCheckDisabled bool

	connsWithAllPieces map[*Peer]struct{}

	requestState map[RequestIndex]requestState
	// Chunks we've written to since the corresponding piece was last checked.
	dirtyChunks typedRoaring.Bitmap[RequestIndex]

	pex pexState

	// Is On when all pieces are complete.
	Complete chansync.Flag

	// Torrent sources in use keyed by the source string.
	activeSources sync.Map
	sourcesLogger log.Logger

	smartBanCache smartBanCache
	// Pieces with an exclusion set, so bans can release them without scanning every piece.
	excludedPieces map[pieceIndex]struct{}

	// Large allocations reused between request state updates.
	requestPieceStates []request_strategy.PieceRequestOrderState
	requestIndexes     []RequestIndex

	disableTriggers bool
}

type outgoingConnAttemptKey = *PeerInfo

func (t *Torrent) length() int64 {
	return t._length.Value
}

func (t *Torrent) selectivePieceAvailabilityFromPeers(i pieceIndex) (count int) {
	// This could be done with roaring.BitSliceIndexing.
	t.iterPeers(func(peer *Peer) {
		if _, ok := t.connsWithAllPieces[peer]; ok {
			return
		}
		// Only the pieces actually claimed, as decPeerPieceAvailability takes back: before the info trims
		// claims past the end, peerHasPiece may report all of them.
		if peer.peerPieces().ContainsInt(i) {
			count++
		}
	})
	return
}

func (t *Torrent) decPieceAvailability(i pieceIndex) {
	if !t.haveInfo() {
		return
	}
	p := t.piece(i)
	if p.relativeAvailability <= 0 {
		panic(p.relativeAvailability)
	}
	p.relativeAvailability--
	t.updatePieceRequestOrderPiece(i)
}

func (t *Torrent) incPieceAvailability(i pieceIndex) {
	// If we don't the info, this should be reconciled when we do.
	if t.haveInfo() {
		p := t.piece(i)
		p.relativeAvailability++
		t.updatePieceRequestOrderPiece(i)
	}
}

func (t *Torrent) readerNowPieces() bitmap.Bitmap {
	return t._readerNowPieces
}

func (t *Torrent) readerReadaheadPieces() bitmap.Bitmap {
	return t._readerReadaheadPieces
}

func (t *Torrent) ignorePieceForRequests(i pieceIndex) bool {
	return !t.wantPieceIndex(i)
}

// Returns a channel that is closed when the Torrent is closed.
func (t *Torrent) Closed() events.Done {
	return t.closed.Done()
}

// KnownSwarm returns the known subset of the peers in the Torrent's swarm, including active,
// pending, and half-open peers.
func (t *Torrent) KnownSwarm() (ks []PeerInfo) {
	// Add pending peers to the list
	t.peers.Each(func(peer PeerInfo) {
		ks = append(ks, peer)
	})

	// Add half-open peers to the list
	for _, attempts := range t.halfOpen {
		for _, peer := range attempts {
			ks = append(ks, *peer)
		}
	}

	// Add active peers to the list
	t.cl.rLock()
	defer t.cl.rUnlock()
	for conn := range t.conns {
		ks = append(ks, PeerInfo{
			Id:     conn.PeerID,
			Addr:   conn.RemoteAddr,
			Source: conn.Discovery,
			// > If the connection is encrypted, that's certainly enough to set SupportsEncryption.
			// > But if we're not connected to them with an encrypted connection, I couldn't say
			// > what's appropriate. We can carry forward the SupportsEncryption value as we
			// > received it from trackers/DHT/PEX, or just use the encryption state for the
			// > connection. It's probably easiest to do the latter for now.
			// https://github.com/anacrolix/torrent/pull/188
			SupportsEncryption: conn.headerEncrypted,
		})
	}

	return
}

func (t *Torrent) setChunkSize(size pp.Integer) {
	t.chunkSize = size
	t.chunkPool = sync.Pool{
		New: func() interface{} {
			b := make([]byte, size)
			return &b
		},
	}
}

// Get a chunk buffer from the pool. It should be returned when it's no longer in use.
// Backported from anacrolix/torrent upstream (commit 4f0e00d).
func (t *Torrent) getChunkBuffer() []byte {
	b := *t.chunkPool.Get().(*[]byte)
	b = b[:t.chunkSize.Int()]
	return b
}

func (t *Torrent) putChunkBuffer(b []byte) {
	// chunkSize is fixed when the Torrent is created (setChunkSize) and never changes while a hash
	// is in flight, so the capacity of a buffer taken by getChunkBuffer still matches here.
	if cap(b) != t.chunkSize.Int() {
		panic("chunk buffer returned with unexpected capacity")
	}
	t.chunkPool.Put(&b)
}

func (t *Torrent) pieceComplete(piece pieceIndex) bool {
	return t._completedPieces.Contains(bitmap.BitIndex(piece))
}

func (t *Torrent) pieceCompleteUncached(piece pieceIndex) storage.Completion {
	if t.storage == nil {
		return storage.Completion{Complete: false, Ok: true}
	}
	return t.pieces[piece].Storage().Completion()
}

func (t *Torrent) appendUnclosedConns(ret []*PeerConn) []*PeerConn {
	return t.appendConns(ret, func(conn *PeerConn) bool {
		return !conn.closed.IsSet()
	})
}

func (t *Torrent) appendConns(ret []*PeerConn, f func(*PeerConn) bool) []*PeerConn {
	for c := range t.conns {
		if f(c) {
			ret = append(ret, c)
		}
	}
	return ret
}

func (t *Torrent) addPeer(p PeerInfo) (added bool) {
	cl := t.cl
	torrent.Add(fmt.Sprintf("peers added by source %q", p.Source), 1)
	if t.closed.IsSet() {
		return false
	}
	if ipAddr, ok := tryIpPortFromNetAddr(p.Addr); ok {
		if cl.badPeerIPPort(ipAddr.IP, ipAddr.Port) {
			torrent.Add("peers not added because of bad addr", 1)
			// cl.logger.Printf("peers not added because of bad addr: %v", p)
			return false
		}
	}
	if replaced, ok := t.peers.AddReturningReplacedPeer(p); ok {
		torrent.Add("peers replaced", 1)
		if !replaced.equal(p) {
			t.logger.WithDefaultLevel(log.Debug).Printf("added %v replacing %v", p, replaced)
			added = true
		}
	} else {
		added = true
	}
	t.openNewConns()
	for t.peers.Len() > cl.config.TorrentPeersHighWater {
		_, ok := t.peers.DeleteMin()
		if ok {
			torrent.Add("excess reserve peers discarded", 1)
		}
	}
	return
}

func (t *Torrent) invalidateMetadata() {
	for i := 0; i < len(t.metadataCompletedChunks); i++ {
		t.metadataCompletedChunks[i] = false
	}
	t.nameMu.Lock()
	// gotMetainfoC stays: it is still open here, and a new one would strand whoever waits on it.
	t.info = nil
	t.nameMu.Unlock()
}

func (t *Torrent) saveMetadataPiece(index int, data []byte) {
	if t.haveInfo() {
		return
	}
	if index < 0 || index >= len(t.metadataCompletedChunks) {
		t.logger.Printf("%s: ignoring metadata piece %d", t, index)
		return
	}
	copy(t.metadataBytes[(1<<14)*index:], data)
	t.metadataCompletedChunks[index] = true
}

func (t *Torrent) metadataPieceCount() int {
	return (len(t.metadataBytes) + (1 << 14) - 1) / (1 << 14)
}

func (t *Torrent) haveMetadataPiece(piece int) bool {
	if piece < 0 {
		return false
	}
	if t.haveInfo() {
		// The piece count, not index*16KiB: a peer-supplied index can overflow the product.
		return piece < t.metadataPieceCount()
	} else {
		return piece < len(t.metadataCompletedChunks) && t.metadataCompletedChunks[piece]
	}
}

func (t *Torrent) metadataSize() int {
	return len(t.metadataBytes)
}

func infoPieceHashes(info *metainfo.Info) (ret [][]byte) {
	for i := 0; i < len(info.Pieces); i += sha1.Size {
		ret = append(ret, info.Pieces[i:i+sha1.Size])
	}
	return
}

func (t *Torrent) makePieces() {
	hashes := infoPieceHashes(t.info)
	t.pieces = make([]Piece, len(hashes))
	// Piece offsets only grow, so each file search resumes where the previous piece's ended: from
	// file 0 every time it was O(pieces*files) under the client lock, seconds on a big discography
	// on the Pi (upstream 58ab7c4d).
	firstFrom, endFrom := 0, 0
	for i, hash := range hashes {
		piece := &t.pieces[i]
		piece.t = t
		piece.index = pieceIndex(i)
		piece.noPendingWrites.L = &piece.pendingWritesMutex
		piece.hash = (*metainfo.Hash)(unsafe.Pointer(&hash[0]))
		files := *t.files
		beginFile := pieceFirstFileIndexFrom(piece.torrentBeginOffset(), files, firstFrom)
		endFile := pieceEndFileIndexFrom(piece.torrentEndOffset(), files, endFrom)
		firstFrom = beginFile
		if endFile > 0 {
			endFrom = endFile - 1
		}
		piece.files = files[beginFile:endFile]
		// V255: Cache storage.Piece to avoid per-call allocations in hot path.
		if t.storage != nil {
			piece.cachedStorage = t.storage.Piece(piece.Info())
		}
	}
}

// Returns the index of the first file containing the piece. files must be
// ordered by offset.
func pieceFirstFileIndex(pieceOffset int64, files []*File) int {
	return pieceFirstFileIndexFrom(pieceOffset, files, 0)
}

// pieceFirstFileIndexFrom is pieceFirstFileIndex skipping files before from, which must all end
// at or before pieceOffset.
func pieceFirstFileIndexFrom(pieceOffset int64, files []*File, from int) int {
	for i := from; i < len(files); i++ {
		if f := files[i]; f.offset+f.length > pieceOffset {
			return i
		}
	}
	return 0
}

// Returns the index after the last file containing the piece. files must be
// ordered by offset.
func pieceEndFileIndex(pieceEndOffset int64, files []*File) int {
	return pieceEndFileIndexFrom(pieceEndOffset, files, 0)
}

// pieceEndFileIndexFrom is pieceEndFileIndex skipping files before from, which must all end
// before pieceEndOffset.
func pieceEndFileIndexFrom(pieceEndOffset int64, files []*File, from int) int {
	for i := from; i < len(files); i++ {
		if f := files[i]; f.offset+f.length >= pieceEndOffset {
			return i + 1
		}
	}
	return 0
}

func (t *Torrent) cacheLength() {
	var l int64
	for _, f := range t.info.UpvertedFiles() {
		l += f.Length
	}
	t._length = Some(l)
}

// TODO: This shouldn't fail for storage reasons. Instead we should handle storage failure
// separately.
func (t *Torrent) setInfo(info *metainfo.Info) error {
	if err := validateInfo(info); err != nil {
		return fmt.Errorf("bad info: %s", err)
	}
	if t.storageOpener != nil {
		var err error
		t.storage, err = t.storageOpener.OpenTorrent(info, t.infoHash)
		if err != nil {
			return fmt.Errorf("error opening torrent storage: %s", err)
		}
	}
	t.nameMu.Lock()
	t.info = info
	t.nameMu.Unlock()
	t._chunksPerRegularPiece = chunkIndexType((pp.Integer(t.usualPieceSize()) + t.chunkSize - 1) / t.chunkSize)
	t.updateComplete()
	t.displayName = "" // Save a few bytes lol.
	t.initFiles()
	t.cacheLength()
	t.makePieces()
	return nil
}

func (t *Torrent) pieceRequestOrderKey(i int) request_strategy.PieceRequestOrderKey {
	return request_strategy.PieceRequestOrderKey{
		InfoHash: t.infoHash,
		Index:    i,
	}
}

// This seems to be all the follow-up tasks after info is set, that can't fail.
func (t *Torrent) onSetInfo() {
	t.pieceRequestOrder = rand.Perm(t.numPieces())
	t.initPieceRequestOrder()
	MakeSliceWithLength(&t.requestPieceStates, t.numPieces())
	for i := range t.pieces {
		p := &t.pieces[i]
		// Need to add relativeAvailability before updating piece completion, as that may result in conns
		// being dropped.
		if p.relativeAvailability != 0 {
			panic(p.relativeAvailability)
		}
		p.relativeAvailability = t.selectivePieceAvailabilityFromPeers(i)
		t.addRequestOrderPiece(i)
		t.updatePieceCompletion(i)
		if !t.initialPieceCheckDisabled && !p.storageCompletionOk {
			// t.logger.Printf("piece %s completion unknown, queueing check", p)
			t.queuePieceCheck(i)
		}
	}
	t.cl.event.Broadcast()
	close(t.gotMetainfoC)
	t.updateWantPeersEvent()
	t.requestState = make(map[RequestIndex]requestState)
	t.tryCreateMorePieceHashers()
	t.iterPeers(func(p *Peer) {
		p.onGotInfo(t.info)
		p.updateRequests("onSetInfo")
	})
}

// Called when metadata for a torrent becomes available.
func (t *Torrent) setInfoBytesLocked(b []byte) error {
	if metainfo.HashBytes(b) != t.infoHash {
		return errors.New("info bytes have wrong hash")
	}
	var info metainfo.Info
	if err := bencode.Unmarshal(b, &info); err != nil {
		return fmt.Errorf("error unmarshalling info bytes: %s", err)
	}
	t.metadataBytes = b
	t.metadataCompletedChunks = nil
	if t.info != nil {
		return nil
	}
	if err := t.setInfo(&info); err != nil {
		return err
	}
	t.onSetInfo()
	return nil
}

func (t *Torrent) haveAllMetadataPieces() bool {
	if t.haveInfo() {
		return true
	}
	if t.metadataCompletedChunks == nil {
		return false
	}
	for _, have := range t.metadataCompletedChunks {
		if !have {
			return false
		}
	}
	return true
}

// TODO: Propagate errors to disconnect peer.
func (t *Torrent) setMetadataSize(size int) (err error) {
	if t.haveInfo() {
		// We already know the correct metadata size.
		return
	}
	if size < 0 || int64(size) > int64(maxMetadataSize) {
		return log.WithLevel(log.Warning, errors.New("bad size"))
	}
	if len(t.metadataBytes) == size {
		return
	}
	t.metadataBytes = make([]byte, size)
	t.metadataCompletedChunks = make([]bool, (size+(1<<14)-1)/(1<<14))
	t.metadataChanged.Broadcast()
	for c := range t.conns {
		c.requestPendingMetadata()
	}
	return
}

// The current working name for the torrent. Either the name in the info dict,
// or a display name given such as by the dn value in a magnet link, or "".
func (t *Torrent) name() string {
	t.nameMu.RLock()
	defer t.nameMu.RUnlock()
	if t.haveInfo() {
		return t.info.BestName()
	}
	if t.displayName != "" {
		return t.displayName
	}
	return "infohash:" + t.infoHash.HexString()
}

func (t *Torrent) pieceState(index pieceIndex) (ret PieceState) {
	p := &t.pieces[index]
	ret.Priority = t.piecePriority(index)
	ret.Completion = p.completion()
	ret.QueuedForHash = p.queuedForHash()
	ret.Hashing = p.hashing
	ret.Checking = ret.QueuedForHash || ret.Hashing
	ret.Marking = p.marking
	if !ret.Complete && t.piecePartiallyDownloaded(index) {
		ret.Partial = true
	}
	return
}

func (t *Torrent) metadataPieceSize(piece int) int {
	return metadataPieceSize(len(t.metadataBytes), piece)
}

func (t *Torrent) newMetadataExtensionMessage(c *PeerConn, msgType pp.ExtendedMetadataRequestMsgType, piece int, data []byte) pp.Message {
	return pp.Message{
		Type:       pp.Extended,
		ExtendedID: c.PeerExtensionIDs[pp.ExtensionNameMetadata],
		ExtendedPayload: append(bencode.MustMarshal(pp.ExtendedMetadataRequestMsg{
			Piece:     piece,
			TotalSize: len(t.metadataBytes),
			Type:      msgType,
		}), data...),
	}
}

type pieceAvailabilityRun struct {
	Count        pieceIndex
	Availability int
}

func (me pieceAvailabilityRun) String() string {
	return fmt.Sprintf("%v(%v)", me.Count, me.Availability)
}

func (t *Torrent) pieceAvailabilityRuns() (ret []pieceAvailabilityRun) {
	rle := missinggo.NewRunLengthEncoder(func(el interface{}, count uint64) {
		ret = append(ret, pieceAvailabilityRun{Availability: el.(int), Count: int(count)})
	})
	for i := range t.pieces {
		rle.Append(t.pieces[i].availability(), 1)
	}
	rle.Flush()
	return
}

func (t *Torrent) pieceAvailabilityFrequencies() (freqs []int) {
	freqs = make([]int, t.numActivePeers()+1)
	for i := range t.pieces {
		freqs[t.piece(i).availability()]++
	}
	return
}

func (t *Torrent) pieceStateRuns() (ret PieceStateRuns) {
	rle := missinggo.NewRunLengthEncoder(func(el interface{}, count uint64) {
		ret = append(ret, PieceStateRun{
			PieceState: el.(PieceState),
			Length:     int(count),
		})
	})
	for index := range t.pieces {
		rle.Append(t.pieceState(pieceIndex(index)), 1)
	}
	rle.Flush()
	return
}

// Produces a small string representing a PieceStateRun.
func (psr PieceStateRun) String() (ret string) {
	ret = fmt.Sprintf("%d", psr.Length)
	ret += func() string {
		switch psr.Priority {
		case PiecePriorityNext:
			return "N"
		case PiecePriorityNormal:
			return "."
		case PiecePriorityReadahead:
			return "R"
		case PiecePriorityNow:
			return "!"
		case PiecePriorityHigh:
			return "H"
		default:
			return ""
		}
	}()
	if psr.Hashing {
		ret += "H"
	}
	if psr.QueuedForHash {
		ret += "Q"
	}
	if psr.Marking {
		ret += "M"
	}
	if psr.Partial {
		ret += "P"
	}
	if psr.Complete {
		ret += "C"
	}
	if !psr.Ok {
		ret += "?"
	}
	return
}

func (t *Torrent) writeStatus(w io.Writer) {
	fmt.Fprintf(w, "Infohash: %s\n", t.infoHash.HexString())
	fmt.Fprintf(w, "Metadata length: %d\n", t.metadataSize())
	if !t.haveInfo() {
		fmt.Fprintf(w, "Metadata have: ")
		for _, h := range t.metadataCompletedChunks {
			fmt.Fprintf(w, "%c", func() rune {
				if h {
					return 'H'
				} else {
					return '.'
				}
			}())
		}
		fmt.Fprintln(w)
	}
	fmt.Fprintf(w, "Piece length: %s\n",
		func() string {
			if t.haveInfo() {
				return fmt.Sprintf("%v (%v chunks)",
					t.usualPieceSize(),
					float64(t.usualPieceSize())/float64(t.chunkSize))
			} else {
				return "no info"
			}
		}(),
	)
	if t.info != nil {
		fmt.Fprintf(w, "Num Pieces: %d (%d completed)\n", t.numPieces(), t.numPiecesCompleted())
		fmt.Fprintf(w, "Piece States: %s\n", t.pieceStateRuns())
		// Generates a huge, unhelpful listing when piece availability is very scattered. Prefer
		// availability frequencies instead.
		if false {
			fmt.Fprintf(w, "Piece availability: %v\n", strings.Join(func() (ret []string) {
				for _, run := range t.pieceAvailabilityRuns() {
					ret = append(ret, run.String())
				}
				return
			}(), " "))
		}
		fmt.Fprintf(w, "Piece availability frequency: %v\n", strings.Join(
			func() (ret []string) {
				for avail, freq := range t.pieceAvailabilityFrequencies() {
					if freq == 0 {
						continue
					}
					ret = append(ret, fmt.Sprintf("%v: %v", avail, freq))
				}
				return
			}(),
			", "))
	}
	fmt.Fprintf(w, "Reader Pieces:")
	t.forReaderOffsetPieces(func(begin, end pieceIndex) (again bool) {
		fmt.Fprintf(w, " %d:%d", begin, end)
		return true
	})
	fmt.Fprintln(w)

	fmt.Fprintf(w, "Enabled trackers:\n")
	func() {
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintf(tw, "    URL\tExtra\n")
		for _, ta := range slices.Sort(slices.FromMapElems(t.trackerAnnouncers), func(l, r torrentTrackerAnnouncer) bool {
			lu := l.URL()
			ru := r.URL()
			var luns, runs url.URL = *lu, *ru
			luns.Scheme = ""
			runs.Scheme = ""
			var ml missinggo.MultiLess
			ml.StrictNext(luns.String() == runs.String(), luns.String() < runs.String())
			ml.StrictNext(lu.String() == ru.String(), lu.String() < ru.String())
			return ml.Less()
		}).([]torrentTrackerAnnouncer) {
			fmt.Fprintf(tw, "    %q\t%v\n", ta.URL(), ta.statusLine())
		}
		tw.Flush()
	}()

	fmt.Fprintf(w, "DHT Announces: %d\n", t.numDHTAnnounces)

	dumpStats(w, t.statsLocked())

	fmt.Fprintf(w, "webseeds:\n")
	t.writePeerStatuses(w, maps.Values(t.webSeeds))

	peerConns := maps.Keys(t.conns)
	// Peers without priorities first, then those with. I'm undecided about how to order peers
	// without priorities.
	sort.Slice(peerConns, func(li, ri int) bool {
		l := peerConns[li]
		r := peerConns[ri]
		ml := multiless.New()
		lpp := g.ResultFromTuple(l.peerPriority()).ToOption()
		rpp := g.ResultFromTuple(r.peerPriority()).ToOption()
		ml = ml.Bool(lpp.Ok, rpp.Ok)
		ml = ml.Uint32(rpp.Value, lpp.Value)
		return ml.Less()
	})

	fmt.Fprintf(w, "%v peer conns:\n", len(peerConns))
	t.writePeerStatuses(w, g.SliceMap(peerConns, func(pc *PeerConn) *Peer {
		return &pc.Peer
	}))
}

func (t *Torrent) writePeerStatuses(w io.Writer, peers []*Peer) {
	var buf bytes.Buffer
	for _, c := range peers {
		fmt.Fprintf(w, "- ")
		buf.Reset()
		c.writeStatus(&buf)
		w.Write(bytes.TrimRight(
			bytes.ReplaceAll(buf.Bytes(), []byte("\n"), []byte("\n  ")),
			" "))
	}
}

// isPrivate reports a torrent whose metainfo is flagged private (BEP 27): no DHT, no PEX.
func (t *Torrent) isPrivate() bool {
	return t.info != nil && t.info.Private != nil && *t.info.Private
}

func (t *Torrent) haveInfo() bool {
	return t.info != nil
}

// Returns a run-time generated MetaInfo that includes the info bytes and
// announce-list as currently known to the client.
func (t *Torrent) newMetaInfo() metainfo.MetaInfo {
	return metainfo.MetaInfo{
		CreationDate: time.Now().Unix(),
		Comment:      "dynamic metainfo from client",
		CreatedBy:    "go.torrent",
		AnnounceList: t.metainfo.UpvertedAnnounceList().Clone(),
		InfoBytes: func() []byte {
			if t.haveInfo() {
				return t.metadataBytes
			} else {
				return nil
			}
		}(),
		UrlList: func() []string {
			ret := make([]string, 0, len(t.webSeeds))
			for url := range t.webSeeds {
				ret = append(ret, url)
			}
			return ret
		}(),
	}
}

// Returns a count of bytes that are not complete in storage, and not pending being written to
// storage. This value is from the perspective of the download manager, and may not agree with the
// actual state in storage. If you want read data synchronously you should use a Reader. See
// https://github.com/anacrolix/torrent/issues/828.
func (t *Torrent) BytesMissing() (n int64) {
	t.cl.rLock()
	n = t.bytesMissingLocked()
	t.cl.rUnlock()
	return
}

func (t *Torrent) bytesMissingLocked() int64 {
	return t.bytesLeft()
}

func iterFlipped(b *roaring.Bitmap, end uint64, cb func(uint32) bool) {
	roaring.Flip(b, 0, end).Iterate(cb)
}

func (t *Torrent) bytesLeft() (left int64) {
	iterFlipped(&t._completedPieces, uint64(t.numPieces()), func(x uint32) bool {
		p := t.piece(pieceIndex(x))
		left += int64(p.length() - p.numDirtyBytes())
		return true
	})
	return
}

// Bytes left to give in tracker announces.
func (t *Torrent) bytesLeftAnnounce() int64 {
	if t.haveInfo() {
		return t.bytesLeft()
	} else {
		return -1
	}
}

func (t *Torrent) piecePartiallyDownloaded(piece pieceIndex) bool {
	if t.pieceComplete(piece) {
		return false
	}
	if t.pieceAllDirty(piece) {
		return false
	}
	return t.pieces[piece].hasDirtyChunks()
}

func (t *Torrent) usualPieceSize() int {
	return int(t.info.PieceLength)
}

func (t *Torrent) numPieces() pieceIndex {
	return t.info.NumPieces()
}

func (t *Torrent) numPiecesCompleted() (num pieceIndex) {
	return pieceIndex(t._completedPieces.GetCardinality())
}

// SetWarmupActive is called by the GoStorm layer (which owns DiskWarmup state) to signal
// whether this torrent currently has an in-flight warmup fetch, gating aggressive PEX churn.
// fileIndex is the 0-based index into Files() (offset order), not GoStorm's sorted file ID.
func (t *Torrent) SetWarmupActive(active bool, fileIndex int) {
	t.warmupFileID.Store(int64(fileIndex))
	t.warmupActive.Store(active)
	// SetWarmupActive(true) is called repeatedly (once per WriteChunk) while warmup is in
	// flight - only spawn one watchdog per cycle. CompareAndSwap ensures a second call while one
	// is already running is a no-op; the running watchdog resets this to false itself on exit.
	if active && t.hedgeWatchdogRunning.CompareAndSwap(false, true) {
		go t.hedgeWatchdog()
	}
}

// churnCooldownEntry is the value type of Torrent.churnCooldown - see that field's doc comment.
type churnCooldownEntry struct {
	until  time.Time
	probed bool
}

// churnCooldownKey returns the key used to index Torrent.churnCooldown for a peer address:
// the host part when addr splits cleanly (so a peer reconnecting from a new port still hits
// its own cooldown entry), or the address's full string otherwise - hosts that don't split
// (malformed/atypical RemoteAddr) would otherwise never land in churnCooldown at all, letting
// them dodge the cooldown and get re-probed every time (see churnIfUselessForWarmup).
func churnCooldownKey(addr PeerRemoteAddr) string {
	if host, _, err := net.SplitHostPort(addr.String()); err == nil && host != "" {
		return host
	}
	return addr.String()
}

// warmupPieceRange returns the [begin, end) piece index range for the file currently being
// warmed (per warmupFileID), scoped to at most maxPieces from the start of that file - not the
// whole torrent. Returns ok=false if the file index is out of range or metadata isn't resolved
// yet (caller should treat that as "don't restrict, or skip" as appropriate).
func (t *Torrent) warmupPieceRange(maxPieces int) (begin, end pieceIndex, ok bool) {
	if !t.haveInfo() {
		return 0, 0, false
	}
	files := t.Files()
	fileID := int(t.warmupFileID.Load())
	if fileID < 0 || fileID >= len(files) {
		return 0, 0, false
	}
	f := files[fileID]
	begin = pieceIndex(f.BeginPieceIndex())
	end = pieceIndex(f.EndPieceIndex())
	if cap := begin + pieceIndex(maxPieces); cap < end {
		end = cap
	}
	return begin, end, true
}

// SetPlaybackPressure is called by the GoStream/Tiramisu pump loop when its lead over the
// player's read offset has worn thin (see nativePumpChunk), to extend tail-hedging into
// steady-state playback instead of only the initial warmup window. offset is the pump's current
// byte position when active is true; ignored when active is false.
func (t *Torrent) SetPlaybackPressure(active bool, offset int64) {
	if active {
		t.playbackPressureOffset.Store(offset)
	} else {
		t.playbackPressureOffset.Store(-1)
	}
	t.playbackPressureActive.Store(active)
	// Shares hedgeWatchdogRunning with SetWarmupActive: whichever of the two signals first, only
	// one watchdog goroutine runs at a time, and it keeps going as long as either is active (see
	// hedgeWatchdog's exit condition).
	if active && t.hedgeWatchdogRunning.CompareAndSwap(false, true) {
		go t.hedgeWatchdog()
	}
}

// playbackPressureRange returns the [begin, end) piece range anchored at the pump's current
// offset (set via SetPlaybackPressure), bounded to hedgeWarmupPieceWindow pieces - the same
// window size used for warmup, since both cover "the next chunk of data the player needs soon".
// Unlike warmupPieceRange, which is anchored at the start of the warmed file, this follows the
// pump as it advances through the file during normal playback.
func (t *Torrent) playbackPressureRange() (begin, end pieceIndex, ok bool) {
	if !t.haveInfo() {
		return 0, 0, false
	}
	offset := t.playbackPressureOffset.Load()
	if offset < 0 || t.info.PieceLength <= 0 {
		return 0, 0, false
	}
	numPieces := t.numPieces()
	begin = pieceIndex(offset / t.info.PieceLength)
	if begin >= numPieces {
		return 0, 0, false
	}
	end = begin + hedgeWarmupPieceWindow
	if end > numPieces {
		end = numPieces
	}
	return begin, end, true
}

// HedgeTriggerCount returns the total number of tail-hedge duplicate requests fired for this
// torrent, for /metrics.
func (t *Torrent) HedgeTriggerCount() int64 {
	return t.hedgeTriggerCount.Load()
}

// HedgeCircuitOpen reports whether hedging is currently paused because hedges stopped arriving
// first, for /metrics.
func (t *Torrent) HedgeCircuitOpen() bool {
	return t.hedgeCircuitOpen.Load()
}

// PeerEjectCount returns how many connections of this torrent were replaced by a new one when
// the pool was full (addPeerConn), for /metrics.
func (t *Torrent) PeerEjectCount() int64 {
	return t.peerEjectCount.Load()
}

// countChurnDrop records a warmup-probe churn drop, split by transport.
func (t *Torrent) countChurnDrop(pc *PeerConn) {
	t.peerChurnCount.Add(1)
	if pc.utp() {
		t.peerChurnCountUTP.Add(1)
	}
}

// PeerEjectCountUTP returns the uTP subset of PeerEjectCount, for /metrics.
func (t *Torrent) PeerEjectCountUTP() int64 {
	return t.peerEjectCountUTP.Load()
}

// PeerChurnCounts returns the total and uTP-only count of warmup-probe churn drops
// (see churnIfUselessForWarmup), for /metrics.
func (t *Torrent) PeerChurnCounts() (total, utp int64) {
	return t.peerChurnCount.Load(), t.peerChurnCountUTP.Load()
}

// SetStreamDeadlines declares the playout schedule for a contiguous run of pieces: piece
// firstPiece is needed at first, and each subsequent piece one pieceInterval later. Pieces
// outside the run keep whatever deadline they had, so a caller that walks the playhead forward
// must pass the whole window it cares about each time. Deadlines outrank piece priority when the
// request order is built, which is what makes a late piece beat a merely-next one.
//
// Passing an empty run clears every deadline (see ClearStreamDeadlines).
func (t *Torrent) SetStreamDeadlines(firstPiece, numPieces int, first time.Time, pieceInterval time.Duration) {
	if numPieces <= 0 || pieceInterval <= 0 {
		return
	}
	t.cl.lock()
	defer t.cl.unlock()
	if t.pieceDeadlines == nil {
		t.pieceDeadlines = make(map[int]int64, numPieces)
	}
	total := t.numPieces()
	for n := 0; n < numPieces; n++ {
		i := firstPiece + n
		if i < 0 || i >= total {
			continue
		}
		ms := first.Add(time.Duration(n) * pieceInterval).UnixMilli()
		if t.pieceDeadlines[i] == ms {
			continue // no reorder needed - the btree key would be identical
		}
		t.pieceDeadlines[i] = ms
		t.updatePieceRequestOrderPiece(i)
	}
}

// ClearStreamDeadlines drops every piece deadline, returning the torrent to pure priority
// ordering.
func (t *Torrent) ClearStreamDeadlines() {
	t.ClearStreamDeadlinesRange(0, t.numPieces())
}

// ClearStreamDeadlinesRange drops deadlines for pieces in [firstPiece, firstPiece+numPieces).
// Callers that own one file of a multi-file torrent pass their own range: a season pack can have
// a reader per episode, and clearing the whole map on one reader's seek would strip the schedule
// from an episode still playing.
func (t *Torrent) ClearStreamDeadlinesRange(firstPiece, numPieces int) {
	t.cl.lock()
	defer t.cl.unlock()
	if len(t.pieceDeadlines) == 0 || numPieces <= 0 {
		return
	}
	end := firstPiece + numPieces
	stale := make([]int, 0, len(t.pieceDeadlines))
	for i := range t.pieceDeadlines {
		if i >= firstPiece && i < end {
			stale = append(stale, i)
		}
	}
	for _, i := range stale {
		delete(t.pieceDeadlines, i)
	}
	if len(t.pieceDeadlines) == 0 {
		t.pieceDeadlines = nil
	}
	for _, i := range stale {
		t.updatePieceRequestOrderPiece(i)
	}
}

// PieceDeadlineCount reports how many pieces currently carry a playout deadline, for /metrics.
func (t *Torrent) PieceDeadlineCount() int {
	t.cl.rLock()
	defer t.cl.rUnlock()
	return len(t.pieceDeadlines)
}

// PeerTransportSnapshot is a point-in-time view of the connected swarm split by transport,
// for /metrics. Rates are the per-connection throughput EWMAs maintained by samplePeerEwma,
// so they are only populated while the hedge watchdog is running (warmup or playback pressure).
type PeerTransportSnapshot struct {
	ConnsTCP, ConnsUTP int
	RatedTCP, RatedUTP int // connections with a seeded EWMA, i.e. counted in the rates below
	UsefulBpsTCP       float64
	UsefulBpsUTP       float64
}

// PeerTransportStats snapshots the current connections grouped by transport.
func (t *Torrent) PeerTransportStats() (s PeerTransportSnapshot) {
	t.cl.rLock()
	defer t.cl.rUnlock()
	for c := range t.conns {
		if c.utp() {
			s.ConnsUTP++
			if c.ewmaSeeded {
				s.RatedUTP++
				s.UsefulBpsUTP += c.ewmaRate
			}
			continue
		}
		s.ConnsTCP++
		if c.ewmaSeeded {
			s.RatedTCP++
			s.UsefulBpsTCP += c.ewmaRate
		}
	}
	return
}

const (
	hedgeWatchdogInterval = 250 * time.Millisecond
	// Hedging pauses while fewer than half of the last hedgeOutcomeWindow resolved hedges arrived
	// before the original: a duplicate that loses only costs bandwidth. While paused, one probe
	// hedge per hedgeProbeInterval keeps the estimate current.
	hedgeOutcomeWindow = 20
	hedgeOutcomeMin    = 10
	hedgeProbeInterval = 5 * time.Second
	// hedgeNoBaselineCeiling: stateless fallback threshold used when warmupP95 has too few
	// samples to be trusted (ok=false) - covers cold starts on dead swarms (zero responses
	// ever) AND playback-pressure on resumed torrents, where warmupActive is never set and
	// no latency samples are ever recorded. Anchored at 2x the fork's own streaming
	// targetLatency (2.0s, peer.go nominalMaxRequests): a chunk pending >4s while warmup or
	// playback-pressure is active is unambiguously on the freeze critical path (TTFF target
	// 2-4s cold start). First reasonable value derived theoretically, NOT production-
	// validated - calibrate from /metrics + [TailHedge] 'exceeded ceiling' logs, same method
	// used for the hedge rate limit it replaced (validated on real data 2026-07-03).
	hedgeNoBaselineCeiling = 4 * time.Second
)

// hedgeThreshold is how long a request may stay unanswered before it is hedged: the measured p95
// when there is one, even above the ceiling (spec §3 decision 1), otherwise the stateless ceiling.
func hedgeThreshold(p95 time.Duration, ok bool) (time.Duration, string) {
	if ok {
		return p95, "p95"
	}
	return hedgeNoBaselineCeiling, "ceiling"
}

// hedgeWatchdog periodically scans in-flight requests within whichever region is currently
// active (warmup, or playback pressure - see SetWarmupActive/SetPlaybackPressure) and fires a
// duplicate request to a next-best peer for any exceeding the observed p95 for its size (or the
// fixed hedgeNoBaselineCeiling when no baseline exists). Spawned
// once from either signal; exits on its own once both end or the torrent closes, resetting
// hedgeWatchdogRunning so a future cycle can spawn a fresh one.
func (t *Torrent) hedgeWatchdog() {
	defer t.hedgeWatchdogRunning.Store(false)
	for {
		time.Sleep(hedgeWatchdogInterval)
		t.cl.lock()
		if t.closed.IsSet() || (!t.warmupActive.Load() && !t.playbackPressureActive.Load()) {
			t.cl.unlock()
			return
		}
		if !t.cl.config.AggressivePeerManagement {
			t.cl.unlock()
			continue
		}
		t.checkAndFireHedges()
		t.cl.unlock()
	}
}

// peerSampleWatchdog keeps every connection's throughput EWMA fresh for the whole life of the
// swarm, instead of only while hedgeWatchdog happens to be running (which needs warmup or
// playback pressure). Pure observation: it feeds /metrics and nothing else.
func (t *Torrent) peerSampleWatchdog() {
	defer t.peerSampleRunning.Store(false)
	for {
		// Ticks at half the sample interval so samplePeerEwma's own pacing gate is reliably
		// met rather than skipped by a few milliseconds of jitter into the next round.
		time.Sleep(peerEwmaSampleInterval / 2)
		t.cl.lock()
		if t.closed.IsSet() || len(t.conns) == 0 {
			t.cl.unlock()
			return
		}
		t.samplePeerEwma(time.Now())
		t.cl.unlock()
	}
}

// checkAndFireHedges scans currently in-flight requests and hedges any warmup-region request
// that has exceeded the observed p95 latency for its size - or, when no trustworthy latency
// baseline exists, the fixed hedgeNoBaselineCeiling. Client lock must be held.
// hedgeWarmupPieceWindow bounds hedging to the first N pieces of the file being warmed - wider
// than Task 3's 3-piece connection probe (which only needs a cheap "does this peer look useful"
// signal), since hedging should cover the actual in-flight warmup fetch range. The fork doesn't
// have direct access to warmup.FileSize (a Tiramisu-level constant, unreachable across the
// module boundary), so this is a generous fixed approximation - 32 pieces safely covers a 64MB
// warmup window for typical piece sizes (2-8MB) without requiring exact byte-range knowledge.
const hedgeWarmupPieceWindow = 32

func (t *Torrent) checkAndFireHedges() {
	// Warmup takes priority when both are active (rare, only at the warmup/playback boundary):
	// its range is already anchored where the initial fetch is actually happening, and the two
	// regions usually overlap early in the file anyway.
	var begin, end pieceIndex
	var ok bool
	if t.warmupActive.Load() {
		begin, end, ok = t.warmupPieceRange(hedgeWarmupPieceWindow)
	} else {
		begin, end, ok = t.playbackPressureRange()
	}
	if !ok {
		return // metadata not resolved yet, file index out of range, or no pressure offset set
	}
	now := time.Now()
	for r, rs := range t.requestState {
		if _, alreadyHedged := t.hedgedRequests[r]; alreadyHedged {
			continue // one hedge per request - don't re-hedge an already-hedged still-pending request
		}
		req := t.requestIndexToRequest(r)
		pieceIdx := pieceIndex(req.Index)
		if pieceIdx < begin || pieceIdx >= end {
			continue // outside the warmed file's piece range - not a warmup-region request
		}
		p95, ok := t.warmupP95(int64(req.Length))
		threshold, trigger := hedgeThreshold(p95, ok)
		if now.Sub(rs.when) < threshold {
			continue
		}
		if !t.fireHedge(r, req, rs.peer, trigger, now) {
			return // paused: the rest of this scan would be refused too
		}
	}
}

// hedgeAllowed reports whether a hedge may be sent now. Client lock must be held.
func (t *Torrent) hedgeAllowed(now time.Time) bool {
	if t.hedgeOutcomeN < hedgeOutcomeMin {
		return true
	}
	won := 0
	for _, w := range t.hedgeOutcomes[:t.hedgeOutcomeN] {
		if w {
			won++
		}
	}
	if 2*won >= t.hedgeOutcomeN {
		if t.hedgeCircuitOpen.CompareAndSwap(true, false) {
			t.logger.WithDefaultLevel(log.Warning).Printf("[TailHedge] hash=%s resuming hedges: %d of the last %d arrived before the original", t.infoHash.HexString(), won, t.hedgeOutcomeN)
		}
		return true
	}
	if t.hedgeCircuitOpen.CompareAndSwap(false, true) {
		t.logger.WithDefaultLevel(log.Warning).Printf("[TailHedge] hash=%s pausing hedges: only %d of the last %d arrived before the original", t.infoHash.HexString(), won, t.hedgeOutcomeN)
	}
	if now.Before(t.hedgeProbeAt) {
		return false
	}
	t.hedgeProbeAt = now.Add(hedgeProbeInterval)
	return true
}

// recordHedgeOutcome stores whether a hedge response was the first copy of its chunk. Client lock.
func (t *Torrent) recordHedgeOutcome(won bool) {
	t.hedgeOutcomes[t.hedgeOutcomeNext] = won
	t.hedgeOutcomeNext = (t.hedgeOutcomeNext + 1) % hedgeOutcomeWindow
	if t.hedgeOutcomeN < hedgeOutcomeWindow {
		t.hedgeOutcomeN++
	}
}

// fireHedge sends a duplicate request for req to a next-best available peer (one that isn't
// already holding the request, reports having the piece and is not choking us, preferring the
// shortest hedgeEta; recency breaks ties among peers not yet measured). The duplicate is sent as a raw wire request
// via peerImpl._request, bypassing t.requestState bookkeeping entirely (which enforces one peer
// per request index) - the existing "redundant chunk" handling in receiveChunk already discards
// whichever response arrives second, so this needs no new reconciliation logic. Gated by
// hedgeAllowed; returns false when the gate refused it. Client lock must be held.
//
// trigger labels which threshold fired ("p95" or "ceiling") and is used only in the log
// line - it exists so production calibration can distinguish baseline-driven hedges from
// no-baseline ceiling hedges (see hedgeNoBaselineCeiling).
func (t *Torrent) fireHedge(r RequestIndex, req Request, currentPeer *Peer, trigger string, now time.Time) bool {
	// Pick the candidate before consulting the gate: with no alternative peer nothing is sent,
	// so there is nothing to gate (common in the low-peer-count swarms this feature targets).
	pieceIdx := pieceIndex(req.Index)
	var candidate *Peer
	var candidateEta time.Duration
	candidateKnown := false
	t.iterPeers(func(p *Peer) {
		if p == currentPeer || !p.peerHasPiece(pieceIdx) || p.peerChoking {
			return
		}
		eta, known := hedgeEta(p, int64(req.Length))
		switch {
		case candidate == nil:
		case known != candidateKnown:
			if !known {
				return // a measured peer beats an unmeasured one
			}
		case known:
			if eta >= candidateEta {
				return
			}
		default:
			if !p.lastUsefulChunkReceived.After(candidate.lastUsefulChunkReceived) {
				return
			}
		}
		candidate, candidateEta, candidateKnown = p, eta, known
	})
	if candidate == nil {
		return true // no alternative peer available right now - don't mark as hedged, retry next tick
	}
	if !ownerStalled(currentPeer, candidateEta, candidateKnown, now) {
		return true // the owner is still delivering: the duplicate would arrive second
	}
	if !t.hedgeAllowed(now) {
		return false
	}
	if t.hedgedRequests == nil {
		t.hedgedRequests = make(map[RequestIndex]struct{})
	}
	t.hedgedRequests[r] = struct{}{}
	// Mark the request as expected on the candidate's own per-connection bookkeeping (mirrors
	// what Peer.request does) WITHOUT touching t.requestState[r] or candidate.requestState.Requests
	// - those still point at currentPeer, preserving the one-peer-per-request invariant elsewhere
	// in this file. Without this, receiveChunk would reject the hedge response as "unexpected
	// chunk" (an error) instead of gracefully treating it as redundant/discardable.
	if candidate.validReceiveChunks == nil {
		candidate.validReceiveChunks = make(map[RequestIndex]int)
	}
	candidate.validReceiveChunks[r]++
	if candidate.hedgesPending == nil {
		candidate.hedgesPending = make(map[RequestIndex]struct{})
	}
	candidate.hedgesPending[r] = struct{}{}
	candidate.peerImpl._request(req)
	t.hedgeTriggerCount.Add(1)
	t.logger.WithDefaultLevel(log.Warning).Printf("[TailHedge] hash=%s Hedging piece=%d begin=%d to %v (original request exceeded %s)", t.infoHash.HexString(), req.Index, req.Begin, candidate.RemoteAddr, trigger)
	return true
}

// ownerStalled reports whether the peer holding a late request has been silent for longer than
// the candidate would take to deliver it: a late request queued behind others at a peer that is
// still delivering arrives before any duplicate could.
func ownerStalled(owner *Peer, candidateEta time.Duration, known bool, now time.Time) bool {
	if !known || owner.lastUsefulChunkReceived.IsZero() {
		return true
	}
	return now.Sub(owner.lastUsefulChunkReceived) >= candidateEta
}

// hedgeEta is how long a new request of n bytes would wait at p: its queue, hedges it has not
// answered yet included, drained at its measured rate. false when the peer has delivered nothing yet.
func hedgeEta(p *Peer, n int64) (time.Duration, bool) {
	if !p.ewmaSeeded || p.ewmaRate <= 0 {
		return 0, false
	}
	queued := float64(p.requestState.Requests.GetCardinality()+uint64(len(p.hedgesPending))+1) * float64(n)
	return time.Duration(queued / p.ewmaRate * float64(time.Second)), true
}

// maxWarmupLatencySamples caps the ring buffer per chunk size - only enough recent samples to
// compute a meaningful p95, not an unbounded history.
const maxWarmupLatencySamples = 50

// minWarmupLatencySamplesForP95 is the minimum sample count before warmupP95 trusts its result -
// below this, there isn't enough data to hedge confidently yet.
const minWarmupLatencySamplesForP95 = 10

// recordWarmupLatency appends a response-time sample for a warmup-region chunk of the given size,
// dropping the oldest sample once the ring buffer for that size is full.
func (t *Torrent) recordWarmupLatency(size int64, d time.Duration) {
	t.warmupLatencyMu.Lock()
	defer t.warmupLatencyMu.Unlock()
	if t.warmupLatencySamples == nil {
		t.warmupLatencySamples = make(map[int64][]time.Duration)
	}
	samples := t.warmupLatencySamples[size]
	if len(samples) >= maxWarmupLatencySamples {
		samples = samples[1:]
	}
	t.warmupLatencySamples[size] = append(samples, d)
}

// warmupP95 returns the 95th percentile response time observed for warmup-region chunks of the
// given size. ok is false if fewer than minWarmupLatencySamplesForP95 samples have been recorded
// yet - not enough data to hedge against confidently.
func (t *Torrent) warmupP95(size int64) (p95 time.Duration, ok bool) {
	t.warmupLatencyMu.Lock()
	samples := t.warmupLatencySamples[size]
	if len(samples) < minWarmupLatencySamplesForP95 {
		t.warmupLatencyMu.Unlock()
		return 0, false
	}
	sorted := make([]time.Duration, len(samples))
	copy(sorted, samples)
	t.warmupLatencyMu.Unlock()

	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	idx := int(float64(len(sorted)) * 0.95)
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx], true
}

const (
	peerEwmaSampleInterval = 5 * time.Second
	peerEwmaAlpha          = 0.3
)

// samplePeerEwma updates each connected peer's throughput EWMA. Called from peerSampleWatchdog
// tick; self-paces to peerEwmaSampleInterval. Client lock must be held.
func (t *Torrent) samplePeerEwma(now time.Time) {
	if now.Sub(t.lastPeerEwmaSampleAt) < peerEwmaSampleInterval {
		return
	}
	t.lastPeerEwmaSampleAt = now
	for c := range t.conns {
		useful := c._stats.BytesReadUsefulData.Int64()
		if c.ewmaLastSampleAt.IsZero() {
			c.ewmaLastBytes = useful
			c.ewmaLastSampleAt = now
			continue
		}
		dt := now.Sub(c.ewmaLastSampleAt).Seconds()
		if dt <= 0 {
			continue
		}
		inst := float64(useful-c.ewmaLastBytes) / dt
		c.ewmaLastBytes = useful
		c.ewmaLastSampleAt = now
		if !c.ewmaSeeded {
			c.ewmaRate = inst
			c.ewmaSeeded = true
		} else {
			c.ewmaRate = peerEwmaAlpha*inst + (1-peerEwmaAlpha)*c.ewmaRate
		}
	}
}

func (t *Torrent) close(wg *sync.WaitGroup) (err error) {
	if !t.closed.Set() {
		err = errors.New("already closed")
		return
	}
	t.closedCtxCancel()
	for _, f := range t.onClose {
		f()
	}
	if t.storage != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t.storageLock.Lock()
			defer t.storageLock.Unlock()
			if f := t.storage.Close; f != nil {
				err1 := f()
				if err1 != nil {
					t.logger.WithDefaultLevel(log.Warning).Printf("error closing storage: %v", err1)
				}
			}
		}()
	}
	t.iterPeers(func(p *Peer) {
		p.close()
	})
	if t.storage != nil {
		t.deletePieceRequestOrder()
	}
	t.assertAllPiecesRelativeAvailabilityZero()
	t.pex.Reset()
	t.cl.event.Broadcast()
	t.pieceStateChanges.Close()
	t.updateWantPeersEvent()
	return
}

func (t *Torrent) assertAllPiecesRelativeAvailabilityZero() {
	for i := range t.pieces {
		p := t.piece(i)
		if p.relativeAvailability != 0 {
			panic(fmt.Sprintf("piece %v has relative availability %v", i, p.relativeAvailability))
		}
	}
}

func (t *Torrent) requestOffset(r Request) int64 {
	return torrentRequestOffset(t.length(), int64(t.usualPieceSize()), r)
}

// Return the request that would include the given offset into the torrent data. Returns !ok if
// there is no such request.
func (t *Torrent) offsetRequest(off int64) (req Request, ok bool) {
	return torrentOffsetRequest(t.length(), t.info.PieceLength, int64(t.chunkSize), off)
}

func (t *Torrent) writeChunk(piece int, begin int64, data []byte) (err error) {
	//defer perf.ScopeTimerErr(&err)()
	n, err := t.pieces[piece].Storage().WriteAt(data, begin)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	return err
}

func (t *Torrent) bitfield() (bf []bool) {
	bf = make([]bool, t.numPieces())
	t._completedPieces.Iterate(func(piece uint32) (again bool) {
		bf[piece] = true
		return true
	})
	return
}

func (t *Torrent) pieceNumChunks(piece pieceIndex) chunkIndexType {
	return chunkIndexType((t.pieceLength(piece) + t.chunkSize - 1) / t.chunkSize)
}

func (t *Torrent) chunksPerRegularPiece() chunkIndexType {
	return t._chunksPerRegularPiece
}

func (t *Torrent) pendAllChunkSpecs(pieceIndex pieceIndex) {
	t.dirtyChunks.RemoveRange(
		uint64(t.pieceRequestIndexOffset(pieceIndex)),
		uint64(t.pieceRequestIndexOffset(pieceIndex+1)))
}

func (t *Torrent) pieceLength(piece pieceIndex) pp.Integer {
	if t.info.PieceLength == 0 {
		// There will be no variance amongst pieces. Only pain.
		return 0
	}
	if piece == t.numPieces()-1 {
		ret := pp.Integer(t.length() % t.info.PieceLength)
		if ret != 0 {
			return ret
		}
	}
	return pp.Integer(t.info.PieceLength)
}

func (t *Torrent) smartBanBlockCheckingWriter(piece pieceIndex) *blockCheckingWriter {
	return &blockCheckingWriter{
		cache:        &t.smartBanCache,
		requestIndex: t.pieceRequestIndexOffset(piece),
		chunkBuffer:  t.getChunkBuffer(),
	}
}

func (t *Torrent) hashPiece(piece pieceIndex) (
	ret metainfo.Hash,
	// These are peers that sent us blocks that differ from what we hash here.
	differingPeers map[bannableAddr]struct{},
	err error,
) {
	p := t.piece(piece)
	p.waitNoPendingWrites()
	storagePiece := t.pieces[piece].Storage()

	// Does the backend want to do its own hashing?
	if i, ok := storagePiece.PieceImpl.(storage.SelfHashing); ok {
		var sum metainfo.Hash
		// log.Printf("A piece decided to self-hash: %d", piece)
		sum, err = i.SelfHash()
		missinggo.CopyExact(&ret, sum)
		return
	}

	hash := pieceHash.New()
	const logPieceContents = false
	smartBanWriter := t.smartBanBlockCheckingWriter(piece)
	defer func() {
		t.putChunkBuffer(smartBanWriter.chunkBuffer)
		smartBanWriter.chunkBuffer = nil
	}()
	writers := []io.Writer{hash, smartBanWriter}
	var examineBuf bytes.Buffer
	if logPieceContents {
		writers = append(writers, &examineBuf)
	}
	_, err = storagePiece.WriteTo(io.MultiWriter(writers...))
	if logPieceContents {
		t.logger.WithDefaultLevel(log.Debug).Printf("hashed %q with copy err %v", examineBuf.Bytes(), err)
	}
	smartBanWriter.Flush()
	differingPeers = smartBanWriter.badPeers
	missinggo.CopyExact(&ret, hash.Sum(nil))
	return
}

func (t *Torrent) haveAnyPieces() bool {
	return !t._completedPieces.IsEmpty()
}

func (t *Torrent) haveAllPieces() bool {
	if !t.haveInfo() {
		return false
	}
	return t._completedPieces.GetCardinality() == bitmap.BitRange(t.numPieces())
}

func (t *Torrent) havePiece(index pieceIndex) bool {
	return t.haveInfo() && t.pieceComplete(index)
}

func (t *Torrent) maybeDropMutuallyCompletePeer(
	// I'm not sure about taking peer here, not all peer implementations actually drop. Maybe that's
	// okay?
	p *PeerConn,
) {
	// An unproven candidate can go here when both sides are complete before the proof: accepted.
	if !t.cl.config.DropMutuallyCompletePeers || p.friend {
		return
	}
	if !t.haveAllPieces() {
		return
	}
	if all, known := p.peerHasAllPieces(); !(known && all) {
		return
	}
	if p.useful() {
		return
	}
	p.logger.Levelf(log.Debug, "is mutually complete; dropping")
	p.drop()
}

func (t *Torrent) haveChunk(r Request) (ret bool) {
	// defer func() {
	// 	log.Println("have chunk", r, ret)
	// }()
	if !t.haveInfo() {
		return false
	}
	if t.pieceComplete(pieceIndex(r.Index)) {
		return true
	}
	p := &t.pieces[r.Index]
	return !p.pendingChunk(r.ChunkSpec, t.chunkSize)
}

// AvailableRange returns the number of contiguous bytes available from offset up to max.
// Optimized for ResponsiveMode using Roaring Bitmap range scanning.
func (t *Torrent) AvailableRange(off, max int64, responsive bool) (avail int64) {
	if !t.haveInfo() {
		return 0
	}

	for max > 0 {
		req, ok := t.offsetRequest(off)
		if !ok {
			break
		}

		pieceIdx := pieceIndex(req.Index)
		pieceOffset := int64(pieceIdx) * t.info.PieceLength
		pieceLen := int64(t.pieceLength(pieceIdx))

		// If piece is complete, we can serve the rest of it (or up to max)
		if t.pieceComplete(pieceIdx) {
			canServe := pieceLen - (off - pieceOffset)
			if canServe > max {
				canServe = max
			}
			avail += canServe
			off += canServe
			max -= canServe
			continue
		}

		// If not responsive, we stop here because piece is NOT complete
		if !responsive {
			break
		}

		// Responsive path: check chunks within this piece
		p := &t.pieces[pieceIdx]
		startChunk := chunkIndexFromChunkSpec(req.ChunkSpec, t.chunkSize)
		absStartBit := p.requestIndexOffset() + startChunk
		pieceEndBit := t.pieceRequestIndexOffset(pieceIdx + 1)

		// V1.4.0-Fix: Use linear iterator instead of repeated b-search Contains()
		it := t.dirtyChunks.IteratorType()
		it.Initialize(&t.dirtyChunks)
		it.AdvanceIfNeeded(absStartBit)

		currBit := absStartBit
		for it.HasNext() {
			nextPresent := it.Next()
			if nextPresent != currBit || currBit >= pieceEndBit {
				break
			}
			currBit++
		}

		readyChunks := currBit - absStartBit
		if readyChunks <= 0 {
			break // No chunks ready in this piece
		}

		// Convert ready chunks to bytes
		canServe := (int64(readyChunks) * int64(t.chunkSize)) - (off - t.requestOffset(req))
		// Ensure we don't over-read the piece or the request
		if canServe > (pieceLen - (off - pieceOffset)) {
			canServe = pieceLen - (off - pieceOffset)
		}
		if canServe > max {
			canServe = max
		}

		avail += canServe
		off += canServe
		max -= canServe

		// If we didn't fill the whole request from this piece,
		// we must stop or continue to next piece if this one was actually "effectively complete"
		if currBit < pieceEndBit {
			break // Piece has a gap
		}
	}
	return
}

func chunkIndexFromChunkSpec(cs ChunkSpec, chunkSize pp.Integer) chunkIndexType {
	return chunkIndexType(cs.Begin / chunkSize)
}

func (t *Torrent) wantPieceIndex(index pieceIndex) bool {
	return !t._pendingPieces.IsEmpty() && t._pendingPieces.Contains(uint32(index))
}

// A pool of []*PeerConn, to reduce allocations in functions that need to index or sort Torrent
// conns (which is a map).
var peerConnSlices sync.Pool

func getPeerConnSlice(cap int) []*PeerConn {
	getInterface := peerConnSlices.Get()
	if getInterface == nil {
		return make([]*PeerConn, 0, cap)
	} else {
		return getInterface.([]*PeerConn)[:0]
	}
}

// Calls the given function with a slice of unclosed conns. It uses a pool to reduce allocations as
// this is a frequent occurrence.
func (t *Torrent) withUnclosedConns(f func([]*PeerConn)) {
	sl := t.appendUnclosedConns(getPeerConnSlice(len(t.conns)))
	f(sl)
	// Don't let the pooled backing array keep conns alive until the pool drains. The full capacity
	// is cleared, not just the length, because a longer earlier use can have left conns beyond the
	// current length. Backported from anacrolix/torrent upstream.
	clear(sl[:cap(sl)])
	peerConnSlices.Put(sl)
}

func (t *Torrent) worstBadConnFromSlice(opts worseConnLensOpts, sl []*PeerConn, now time.Time) *PeerConn {
	// Friends, and candidates admitted above the limit while they may prove, are never evicted.
	n := 0
	for _, c := range sl {
		if !c.outsideLimitAt(now) {
			sl[n] = c
			n++
		}
	}
	wcs := worseConnSlice{conns: sl[:n]}
	wcs.initKeys(opts)
	heap.Init(&wcs)
	for wcs.Len() != 0 {
		c := heap.Pop(&wcs).(*PeerConn)
		if peerOverdueHook != nil && peerOverdueHook(c, now) {
			return c
		}
		if opts.incomingIsBad && !c.outgoing {
			return c
		}
		if opts.outgoingIsBad && c.outgoing {
			return c
		}
		if c._stats.ChunksReadWasted.Int64() >= 6 && c._stats.ChunksReadWasted.Int64() > c._stats.ChunksReadUseful.Int64() {
			return c
		}
		// If the connection is in the worst half of the established
		// connection quota and is older than a minute.
		if wcs.Len() >= (t.maxEstablishedConns+1)/2 {
			// Give connections 30 seconds to prove themselves (V266: was 1 minute)
			if now.Sub(c.completedHandshake) > 30*time.Second {
				return c
			}
		}
	}
	return nil
}

// The worst connection is one that hasn't been sent, or sent anything useful for the longest. A bad
// connection is one that usually sends us unwanted pieces, or has been in the worse half of the
// established connections for more than a minute. This is O(n log n). If there was a way to not
// consider the position of a conn relative to the total number, it could be reduced to O(n).
func (t *Torrent) worstBadConn(opts worseConnLensOpts, now time.Time) (ret *PeerConn) {
	t.withUnclosedConns(func(ucs []*PeerConn) {
		ret = t.worstBadConnFromSlice(opts, ucs, now)
	})
	return
}

type PieceStateChange struct {
	Index int
	PieceState
}

func (t *Torrent) publishPieceStateChange(piece pieceIndex) {
	t.cl._mu.Defer(func() {
		cur := t.pieceState(piece)
		p := &t.pieces[piece]
		if cur != p.publicPieceState {
			p.publicPieceState = cur
			t.pieceStateChanges.Publish(PieceStateChange{
				int(piece),
				cur,
			})
		}
	})
}

func (t *Torrent) pieceAllDirty(piece pieceIndex) bool {
	return t.pieces[piece].allChunksDirty()
}

func (t *Torrent) readersChanged() {
	t.updateReaderPieces()
	t.updateAllPiecePriorities("Torrent.readersChanged")
}

func (t *Torrent) updateReaderPieces() {
	t._readerNowPieces, t._readerReadaheadPieces = t.readerPiecePriorities()
}

func (t *Torrent) readerPosChanged(from, to pieceRange) {
	if from == to {
		return
	}
	t.updateReaderPieces()
	// Order the ranges, high and low.
	l, h := from, to
	if l.begin > h.begin {
		l, h = h, l
	}
	if l.end < h.begin {
		// Two distinct ranges.
		t.updatePiecePriorities(l.begin, l.end, "Torrent.readerPosChanged")
		t.updatePiecePriorities(h.begin, h.end, "Torrent.readerPosChanged")
	} else {
		// Ranges overlap.
		end := l.end
		if h.end > end {
			end = h.end
		}
		t.updatePiecePriorities(l.begin, end, "Torrent.readerPosChanged")
	}
}

func (t *Torrent) maybeNewConns() {
	// Tickle the accept routine.
	t.cl.event.Broadcast()
	t.openNewConns()
}

func (t *Torrent) onPiecePendingTriggers(piece pieceIndex, reason string) {
	if t._pendingPieces.Contains(uint32(piece)) {
		t.iterPeers(func(c *Peer) {
			// if c.requestState.Interested {
			// 	return
			// }
			if !c.isLowOnRequests() {
				return
			}
			if !c.peerHasPiece(piece) {
				return
			}
			if c.requestState.Interested && c.peerChoking && !c.peerAllowedFast.Contains(piece) {
				return
			}
			c.updateRequests(reason)
		})
	}
	t.maybeNewConns()
	t.publishPieceStateChange(piece)
}

func (t *Torrent) updatePiecePriorityNoTriggers(piece pieceIndex) (pendingChanged bool) {
	// V255: Removed redundant updatePieceRequestOrderPiece call.
	// updatePiecePriority (our only caller) calls it again at line 1276 AFTER
	// the priority change takes effect, making this pre-change call a guaranteed
	// no-op (the B-tree state hasn't changed yet, so Add() short-circuits).
	p := &t.pieces[piece]
	newPrio := p.uncachedPriority()
	// t.logger.Printf("torrent %p: piece %d: uncached priority: %v", t, piece, newPrio)
	if newPrio == PiecePriorityNone {
		return t._pendingPieces.CheckedRemove(uint32(piece))
	} else {
		return t._pendingPieces.CheckedAdd(uint32(piece))
	}
}

func (t *Torrent) updatePiecePriority(piece pieceIndex, reason string) {
	changed := t.updatePiecePriorityNoTriggers(piece)
	if changed && !t._pendingPieces.Contains(uint32(piece)) {
		// Nothing wants the piece any more (the reader moved away): its outstanding requests only
		// fill the peers' pipelines, delaying the pieces now wanted by a whole queue drain.
		t.cancelRequestsForPiece(piece)
	}
	if changed && !t.disableTriggers {
		t.onPiecePendingTriggers(piece, reason)
	}
	t.updatePieceRequestOrderPiece(piece)
}

func (t *Torrent) updateAllPiecePriorities(reason string) {
	t.updatePiecePriorities(0, t.numPieces(), reason)
}

// Update all piece priorities in one hit. This function should have the same
// output as updatePiecePriority, but across all pieces.
func (t *Torrent) updatePiecePriorities(begin, end pieceIndex, reason string) {
	for i := begin; i < end; i++ {
		t.updatePiecePriority(i, reason)
	}
}

// Returns the range of pieces [begin, end) that contains the extent of bytes.
func (t *Torrent) byteRegionPieces(off, size int64) (begin, end pieceIndex) {
	if off >= t.length() {
		return
	}
	if off < 0 {
		size += off
		off = 0
	}
	if size <= 0 {
		return
	}
	begin = pieceIndex(off / t.info.PieceLength)
	end = pieceIndex((off + size + t.info.PieceLength - 1) / t.info.PieceLength)
	if end > pieceIndex(t.info.NumPieces()) {
		end = pieceIndex(t.info.NumPieces())
	}
	return
}

// Returns true if all iterations complete without breaking. Returns the read regions for all
// readers. The reader regions should not be merged as some callers depend on this method to
// enumerate readers.
func (t *Torrent) forReaderOffsetPieces(f func(begin, end pieceIndex) (more bool)) (all bool) {
	for r := range t.readers {
		p := r.pieces
		if p.begin >= p.end {
			continue
		}
		if !f(p.begin, p.end) {
			return false
		}
	}
	return true
}

func (t *Torrent) piecePriority(piece pieceIndex) piecePriority {
	return t.piece(piece).uncachedPriority()
}

func (t *Torrent) pendRequest(req RequestIndex) {
	t.piece(t.pieceIndexOfRequestIndex(req)).pendChunkIndex(req % t.chunksPerRegularPiece())
}

func (t *Torrent) pieceCompletionChanged(piece pieceIndex, reason string) {
	t.cl.event.Broadcast()
	if t.pieceComplete(piece) {
		t.onPieceCompleted(piece)
	} else {
		t.onIncompletePiece(piece)
	}
	t.updatePiecePriority(piece, reason)
}

func (t *Torrent) numReceivedConns() (ret int) {
	for c := range t.conns {
		if c.Discovery == PeerSourceIncoming {
			ret++
		}
	}
	return
}

func (t *Torrent) numOutgoingConns() (ret int) {
	for c := range t.conns {
		if c.outgoing {
			ret++
		}
	}
	return
}

func (t *Torrent) maxHalfOpen() int {
	// Note that if we somehow exceed the maximum established conns, we want
	// the negative value to have an effect.
	establishedHeadroom := int64(t.maxEstablishedConns - len(t.conns))
	extraIncoming := int64(t.numReceivedConns() - t.maxEstablishedConns/2)
	// We want to allow some experimentation with new peers, and to try to
	// upset an oversupply of received connections.
	return int(min(
		max(5, extraIncoming)+establishedHeadroom,
		int64(t.cl.config.HalfOpenConnsPerTorrent),
	))
}

func (t *Torrent) openNewConns() (initiated int) {
	defer t.updateWantPeersEvent()
	for t.peers.Len() != 0 {
		if !t.wantOutgoingConns() {
			return
		}
		if len(t.halfOpen) >= t.maxHalfOpen() {
			return
		}
		if len(t.cl.dialers) == 0 {
			return
		}
		if t.cl.numHalfOpen >= t.cl.config.TotalHalfOpenConns {
			return
		}
		p := t.peers.PopMax()
		// Skip IPs churned recently - avoid immediately re-filling a freed slot.
		if t.cl.config.AggressivePeerManagement && len(t.churnCooldown) > 0 {
			if entry, ok := t.churnCooldown[churnCooldownKey(p.Addr)]; ok && time.Now().Before(entry.until) {
				continue
			}
		}
		opts := outgoingConnOpts{
			peerInfo:                 p,
			t:                        t,
			requireRendezvous:        false,
			skipHolepunchRendezvous:  false,
			receivedHolepunchConnect: false,
			HeaderObfuscationPolicy:  t.cl.config.HeaderObfuscationPolicy,
		}
		initiateConn(opts, false)
		initiated++
	}
	return
}

func (t *Torrent) updatePieceCompletion(piece pieceIndex) bool {
	p := t.piece(piece)
	uncached := t.pieceCompleteUncached(piece)
	cached := p.completion()
	changed := cached != uncached
	complete := uncached.Complete
	p.storageCompletionOk = uncached.Ok
	x := uint32(piece)
	if complete {
		t._completedPieces.Add(x)
		t.openNewConns()
	} else {
		t._completedPieces.Remove(x)
	}
	p.t.updatePieceRequestOrderPiece(piece)
	t.updateComplete()
	if complete && len(p.dirtiers) != 0 {
		t.logger.Printf("marked piece %v complete but still has dirtiers", piece)
	}
	if changed {
		//slog.Debug(
		//	"piece completion changed",
		//	slog.Int("piece", piece),
		//	slog.Any("from", cached),
		//	slog.Any("to", uncached))
		t.pieceCompletionChanged(piece, "Torrent.updatePieceCompletion")
	}
	return changed
}

// Non-blocking read. Client lock is not required.
func (t *Torrent) readAt(b []byte, off int64) (n int, err error) {
	for len(b) != 0 {
		p := &t.pieces[off/t.info.PieceLength]
		p.waitNoPendingWrites()
		var n1 int
		n1, err = p.Storage().ReadAt(b, off-p.Info().Offset())
		if n1 == 0 {
			break
		}
		off += int64(n1)
		n += n1
		b = b[n1:]
	}
	return
}

// Returns an error if the metadata was completed, but couldn't be set for some reason. Blame it on
// the last peer to contribute. TODO: Actually we shouldn't blame peers for failure to open storage
// etc. Also we should probably cached metadata pieces per-Peer, to isolate failure appropriately.
func (t *Torrent) maybeCompleteMetadata() error {
	if t.haveInfo() {
		// Nothing to do.
		return nil
	}
	if !t.haveAllMetadataPieces() {
		// Don't have enough metadata pieces.
		return nil
	}
	err := t.setInfoBytesLocked(t.metadataBytes)
	if err != nil {
		t.invalidateMetadata()
		return fmt.Errorf("error setting info bytes: %s", err)
	}
	if t.cl.config.Debug {
		t.logger.Printf("%s: got metadata from peers", t)
	}
	return nil
}

func (t *Torrent) readerPiecePriorities() (now, readahead bitmap.Bitmap) {
	t.forReaderOffsetPieces(func(begin, end pieceIndex) bool {
		if end > begin {
			now.Add(bitmap.BitIndex(begin))
			readahead.AddRange(bitmap.BitRange(begin)+1, bitmap.BitRange(end))
		}
		return true
	})
	return
}

func (t *Torrent) needData() bool {
	if t.closed.IsSet() {
		return false
	}
	if !t.haveInfo() {
		return true
	}
	return !t._pendingPieces.IsEmpty()
}

func appendMissingStrings(old, new []string) (ret []string) {
	ret = old
new:
	for _, n := range new {
		// Compare against ret, not old: this skips URLs repeated within new too.
		// Backported from anacrolix/torrent upstream (#1099).
		for _, o := range ret {
			if o == n {
				continue new
			}
		}
		ret = append(ret, n)
	}
	return
}

func appendMissingTrackerTiers(existing [][]string, minNumTiers int) (ret [][]string) {
	ret = existing
	for minNumTiers > len(ret) {
		ret = append(ret, nil)
	}
	return
}

func (t *Torrent) addTrackers(announceList [][]string) {
	if t.closed.IsSet() {
		// A closed torrent may have skipped registering announce states, so don't alter it.
		// Backported from anacrolix/torrent upstream (commit 77e010b).
		return
	}
	fullAnnounceList := &t.metainfo.AnnounceList
	t.metainfo.AnnounceList = appendMissingTrackerTiers(*fullAnnounceList, len(announceList))
	for tierIndex, trackerURLs := range announceList {
		(*fullAnnounceList)[tierIndex] = appendMissingStrings((*fullAnnounceList)[tierIndex], trackerURLs)
	}
	t.startMissingTrackerScrapers()
	t.updateWantPeersEvent()
}

// Don't call this before the info is available.
func (t *Torrent) bytesCompleted() int64 {
	if !t.haveInfo() {
		return 0
	}
	return t.length() - t.bytesLeft()
}

func (t *Torrent) SetInfoBytes(b []byte) (err error) {
	t.cl.lock()
	defer t.cl.unlock()
	return t.setInfoBytesLocked(b)
}

// Returns true if connection is removed from torrent.Conns.
func (t *Torrent) deletePeerConn(c *PeerConn) (ret bool) {
	if !c.closed.IsSet() {
		panic("connection is not closed")
		// There are behaviours prevented by the closed state that will fail
		// if the connection has been deleted.
	}
	_, ret = t.conns[c]
	delete(t.conns, c)
	if ret && (c.friend || c.friendSlot) {
		t.friendLinks--
	}
	if ret && t.friendsOnly && len(t.conns) == 0 {
		go t.dropIfIdle()
	}
	// Avoid adding a drop event more than once. Probably we should track whether we've generated
	// the drop event against the PexConnState instead.
	if ret {
		if !t.cl.config.DisablePEX {
			t.pex.Drop(c)
		}
	}
	torrent.Add("deleted connections", 1)
	c.deleteAllRequests("Torrent.deletePeerConn")
	t.assertPendingRequests()
	if t.numActivePeers() == 0 && len(t.connsWithAllPieces) != 0 {
		panic(t.connsWithAllPieces)
	}
	return
}

func (t *Torrent) decPeerPieceAvailability(p *Peer) {
	if t.deleteConnWithAllPieces(p) {
		return
	}
	if !t.haveInfo() {
		return
	}
	p.peerPieces().Iterate(func(i uint32) bool {
		p.t.decPieceAvailability(pieceIndex(i))
		return true
	})
}

func (t *Torrent) assertPendingRequests() {
	if !check.Enabled {
		return
	}
	// var actual pendingRequests
	// if t.haveInfo() {
	// 	actual.m = make([]int, t.numChunks())
	// }
	// t.iterPeers(func(p *Peer) {
	// 	p.requestState.Requests.Iterate(func(x uint32) bool {
	// 		actual.Inc(x)
	// 		return true
	// 	})
	// })
	// diff := cmp.Diff(actual.m, t.pendingRequests.m)
	// if diff != "" {
	// 	panic(diff)
	// }
}

func (t *Torrent) dropConnection(c *PeerConn) {
	t.cl.event.Broadcast()
	c.close()
	if t.deletePeerConn(c) {
		t.openNewConns()
	}
}

// Peers as in contact information for dialing out.
func (t *Torrent) wantPeers() bool {
	if t.closed.IsSet() {
		return false
	}
	if t.peers.Len() > t.cl.config.TorrentPeersLowWater {
		return false
	}
	return t.wantOutgoingConns()
}

func (t *Torrent) updateWantPeersEvent() {
	if t.wantPeers() {
		t.wantPeersEvent.Set()
	} else {
		t.wantPeersEvent.Clear()
	}
}

// Returns whether the client should make effort to seed the torrent.
func (t *Torrent) seeding() bool {
	cl := t.cl
	if t.closed.IsSet() {
		return false
	}
	if t.dataUploadDisallowed {
		return false
	}
	if cl.config.NoUpload {
		return false
	}
	if !cl.config.Seed {
		return false
	}
	if cl.config.DisableAggressiveUpload && t.needData() {
		return false
	}
	return true
}

func (t *Torrent) onWebRtcConn(
	c datachannel.ReadWriteCloser,
	dcc webtorrent.DataChannelContext,
) {
	defer c.Close()
	netConn := webrtcNetConn{
		ReadWriteCloser:    c,
		DataChannelContext: dcc,
	}
	peerRemoteAddr := netConn.RemoteAddr()
	//t.logger.Levelf(log.Critical, "onWebRtcConn remote addr: %v", peerRemoteAddr)
	if t.cl.badPeerAddr(peerRemoteAddr) {
		return
	}
	localAddrIpPort := missinggo.IpPortFromNetAddr(netConn.LocalAddr())
	pc, err := t.cl.initiateProtocolHandshakes(
		context.Background(),
		netConn,
		t,
		false,
		newConnectionOpts{
			outgoing:        dcc.LocalOffered,
			remoteAddr:      peerRemoteAddr,
			localPublicAddr: localAddrIpPort,
			network:         webrtcNetwork,
			connString:      fmt.Sprintf("webrtc offer_id %x: %v", dcc.OfferId, regularNetConnPeerConnConnString(netConn)),
		},
	)
	if err != nil {
		t.logger.WithDefaultLevel(log.Error).Printf("error in handshaking webrtc connection: %v", err)
		return
	}
	if dcc.LocalOffered {
		pc.Discovery = PeerSourceTracker
	} else {
		pc.Discovery = PeerSourceIncoming
	}
	pc.conn.SetWriteDeadline(time.Time{})
	t.cl.lock()
	defer t.cl.unlock()
	err = t.runHandshookConn(pc)
	if err != nil {
		t.logger.WithDefaultLevel(log.Debug).Printf("error running handshook webrtc conn: %v", err)
	}
}

func (t *Torrent) logRunHandshookConn(pc *PeerConn, logAll bool, level log.Level) {
	err := t.runHandshookConn(pc)
	if err != nil || logAll {
		t.logger.WithDefaultLevel(level).Levelf(log.ErrorLevel(err), "error running handshook conn: %v", err)
	}
}

func (t *Torrent) runHandshookConnLoggingErr(pc *PeerConn) {
	t.logRunHandshookConn(pc, false, log.Debug)
}

func (t *Torrent) startWebsocketAnnouncer(u url.URL) torrentTrackerAnnouncer {
	wtc, release := t.cl.websocketTrackers.Get(u.String(), t.infoHash)
	// This needs to run before the Torrent is dropped from the Client, to prevent a new webtorrent.TrackerClient for
	// the same info hash before the old one is cleaned up.
	t.onClose = append(t.onClose, release)
	wst := websocketTrackerStatus{u, wtc}
	go func() {
		err := wtc.Announce(tracker.Started, t.infoHash)
		if err != nil {
			t.logger.WithDefaultLevel(log.Warning).Printf(
				"error in initial announce to %q: %v",
				u.String(), err,
			)
		}
	}()
	return wst
}

func (t *Torrent) startScrapingTracker(_url string) {
	if _url == "" {
		return
	}
	u, err := url.Parse(_url)
	if err != nil {
		// URLs with a leading '*' appear to be a uTorrent convention to disable trackers.
		if _url[0] != '*' {
			t.logger.Levelf(log.Warning, "error parsing tracker url: %v", err)
		}
		return
	}
	if u.Scheme == "udp" {
		for _, scheme := range udpTrackerSchemes(u.Hostname()) {
			u.Scheme = scheme
			t.startScrapingTracker(u.String())
		}
		return
	}
	if _, ok := t.trackerAnnouncers[_url]; ok {
		return
	}
	sl := func() torrentTrackerAnnouncer {
		switch u.Scheme {
		case "ws", "wss":
			if t.cl.config.DisableWebtorrent {
				return nil
			}
			return t.startWebsocketAnnouncer(*u)
		case "udp4":
			if t.cl.config.DisableIPv4Peers || t.cl.config.DisableIPv4 {
				return nil
			}
		case "udp6":
			if t.cl.config.DisableIPv6 {
				return nil
			}
		}
		newAnnouncer := &trackerScraper{
			u:               *u,
			t:               t,
			lookupTrackerIp: t.cl.config.LookupTrackerIp,
		}
		go newAnnouncer.Run()
		return newAnnouncer
	}()
	if sl == nil {
		return
	}
	if t.trackerAnnouncers == nil {
		t.trackerAnnouncers = make(map[string]torrentTrackerAnnouncer)
	}
	t.trackerAnnouncers[_url] = sl
}

// udpTrackerSchemes lists the address families a udp tracker is announced over. A host name
// may resolve to either family, so it gets both; an IP literal belongs to one, and an announcer
// for the other would fail on every attempt with "no acceptable ips".
func udpTrackerSchemes(host string) []string {
	ip := net.ParseIP(host)
	switch {
	case ip == nil:
		return []string{"udp4", "udp6"}
	case ip.To4() != nil:
		return []string{"udp4"}
	default:
		return []string{"udp6"}
	}
}

// Adds and starts tracker scrapers for tracker URLs that aren't already
// running.
func (t *Torrent) startMissingTrackerScrapers() {
	if t.cl.config.DisableTrackers {
		return
	}
	t.startScrapingTracker(t.metainfo.Announce)
	for _, tier := range t.metainfo.AnnounceList {
		for _, url := range tier {
			t.startScrapingTracker(url)
		}
	}
}

// Returns an AnnounceRequest with fields filled out to defaults and current
// values.
func (t *Torrent) announceRequest(event tracker.AnnounceEvent) tracker.AnnounceRequest {
	// Note that IPAddress is not set. It's set for UDP inside the tracker code, since it's
	// dependent on the network in use.
	return tracker.AnnounceRequest{
		Event: event,
		NumWant: func() int32 {
			if t.wantPeers() && len(t.cl.dialers) > 0 {
				return 200 // Win has UDP packet limit. See: https://github.com/anacrolix/torrent/issues/764
			} else {
				return 0
			}
		}(),
		Port:     uint16(t.cl.incomingPeerPort()),
		PeerId:   t.cl.peerID,
		InfoHash: t.infoHash,
		Key:      t.cl.announceKey(),

		// The following are vaguely described in BEP 3.

		Left:     t.bytesLeftAnnounce(),
		Uploaded: t.stats.BytesWrittenData.Int64(),
		// There's no mention of wasted or unwanted download in the BEP.
		Downloaded: t.stats.BytesReadUsefulData.Int64(),
	}
}

// Adds peers revealed in an announce until the announce ends, or we have
// enough peers.
func (t *Torrent) consumeDhtAnnouncePeers(pvs <-chan dht.PeersValues) {
	cl := t.cl
	for v := range pvs {
		cl.lock()
		added := 0
		for _, cp := range v.Peers {
			if cp.Port == 0 {
				// Can't do anything with this.
				continue
			}
			if t.addPeer(PeerInfo{
				Addr:   ipPortAddr{cp.IP, cp.Port},
				Source: PeerSourceDhtGetPeers,
			}) {
				added++
			}
		}
		cl.unlock()
		// if added != 0 {
		// 	log.Printf("added %v peers from dht for %v", added, t.InfoHash().HexString())
		// }
	}
}

// Announce using the provided DHT server. Peers are consumed automatically. done is closed when the
// announce ends. stop will force the announce to end.
func (t *Torrent) AnnounceToDht(s DhtServer) (done <-chan struct{}, stop func(), err error) {
	ps, err := s.Announce(t.infoHash, t.cl.incomingPeerPort(), true)
	if err != nil {
		return
	}
	_done := make(chan struct{})
	done = _done
	stop = ps.Close
	go func() {
		t.consumeDhtAnnouncePeers(ps.Peers())
		close(_done)
	}()
	return
}

func (t *Torrent) timeboxedAnnounceToDht(s DhtServer) error {
	_, stop, err := t.AnnounceToDht(s)
	if err != nil {
		return err
	}
	select {
	case <-t.closed.Done():
	case <-time.After(5 * time.Minute):
	}
	stop()
	return nil
}

func (t *Torrent) dhtAnnouncer(s DhtServer) {
	cl := t.cl
	cl.lock()
	defer cl.unlock()
	for {
		for {
			if t.closed.IsSet() {
				return
			}
			// We're also announcing ourselves as a listener, so we don't just want peer addresses.
			// TODO: We can include the announce_peer step depending on whether we can receive
			// inbound connections. We should probably only announce once every 15 mins too.
			if t.isPrivate() || !t.wantAnyConns() {
				goto wait
			}
			// TODO: Determine if there's a listener on the port we're announcing.
			if len(cl.dialers) == 0 && len(cl.listeners) == 0 {
				goto wait
			}
			break
		wait:
			cl.event.Wait()
		}
		func() {
			t.numDHTAnnounces++
			cl.unlock()
			defer cl.lock()
			err := t.timeboxedAnnounceToDht(s)
			if err != nil {
				t.logger.WithDefaultLevel(log.Warning).Printf("error announcing %q to DHT: %s", t, err)
			}
		}()
	}
}

func (t *Torrent) addPeers(peers []PeerInfo) (added int) {
	for _, p := range peers {
		if t.addPeer(p) {
			added++
		}
	}
	return
}

// The returned TorrentStats may require alignment in memory. See
// https://github.com/anacrolix/torrent/issues/383.
func (t *Torrent) Stats() TorrentStats {
	t.cl.rLock()
	defer t.cl.rUnlock()
	return t.statsLocked()
}

func (t *Torrent) statsLocked() (ret TorrentStats) {
	ret.ActivePeers = len(t.conns)
	ret.HalfOpenPeers = len(t.halfOpen)
	ret.PendingPeers = t.peers.Len()
	ret.TotalPeers = t.numTotalPeers()
	ret.ConnectedSeeders = 0
	for c := range t.conns {
		if all, ok := c.peerHasAllPieces(); all && ok {
			ret.ConnectedSeeders++
		}
	}
	ret.ConnStats = t.stats.Copy()
	ret.PiecesComplete = t.numPiecesCompleted()
	return
}

// The total number of peers in the torrent.
func (t *Torrent) numTotalPeers() int {
	peers := make(map[string]struct{})
	for conn := range t.conns {
		ra := conn.conn.RemoteAddr()
		if ra == nil {
			// It's been closed and doesn't support RemoteAddr.
			continue
		}
		peers[ra.String()] = struct{}{}
	}
	for addr := range t.halfOpen {
		peers[addr] = struct{}{}
	}
	t.peers.Each(func(peer PeerInfo) {
		peers[peer.Addr.String()] = struct{}{}
	})
	return len(peers)
}

// Reconcile bytes transferred before connection was associated with a
// torrent.
func (t *Torrent) reconcileHandshakeStats(c *Peer) {
	if c._stats != (ConnStats{
		// Handshakes should only increment these fields:
		BytesWritten: c._stats.BytesWritten,
		BytesRead:    c._stats.BytesRead,
	}) {
		panic("bad stats")
	}
	c.postHandshakeStats(func(cs *ConnStats) {
		cs.BytesRead.Add(c._stats.BytesRead.Int64())
		cs.BytesWritten.Add(c._stats.BytesWritten.Int64())
	})
	c.reconciledHandshakeStats = true
}

// Returns true if the connection is added.
func (t *Torrent) addPeerConn(c *PeerConn) (err error) {
	defer func() {
		if err == nil {
			torrent.Add("added connections", 1)
		}
	}()
	if t.closed.IsSet() {
		return errors.New("torrent closed")
	}
	if t.friendsOnly && !c.friend && !c.friendCandidate {
		return errors.New("friends-only torrent")
	}
	for c0 := range t.conns {
		if c.PeerID != c0.PeerID {
			continue
		}
		// Friend links resolve duplicates at proof time (friendProven), never on a bare ID.
		if c.friendCandidate || c0.friendCandidate || c.friend || c0.friend {
			continue
		}
		if !t.cl.config.DropDuplicatePeerIds {
			continue
		}
		if c.hasPreferredNetworkOver(c0) {
			c0.close()
			t.deletePeerConn(c0)
		} else {
			return errors.New("existing connection preferred")
		}
	}
	// One instant for every proof-window check, so a candidate cannot expire midway.
	now := time.Now()
	if !c.friend && t.countedConnsAt(now) >= t.maxEstablishedConns && !t.admitFriendCandidate(c, now) {
		// A loop: candidates whose proof window ran out count again and can leave us over.
		for t.countedConnsAt(now) >= t.maxEstablishedConns {
			numOutgoing := t.numOutgoingConns()
			numIncoming := len(t.conns) - numOutgoing
			c := t.worstBadConn(worseConnLensOpts{
				// We've already established that we have too many connections at this point, so we just
				// need to match what kind we have too many of vs. what we're trying to add now.
				incomingIsBad: (numIncoming-numOutgoing > 1) && c.outgoing,
				outgoingIsBad: (numOutgoing-numIncoming > 1) && !c.outgoing,
			}, now)
			if c == nil {
				return errors.New("don't want conn")
			}
			t.peerEjectCount.Add(1)
			if peerEvictedHook != nil {
				peerEvictedHook(c, now)
			}
			if c.utp() {
				t.peerEjectCountUTP.Add(1)
			}
			c.close()
			t.deletePeerConn(c)
		}
	}
	if !c.outsideLimitAt(now) && t.countedConnsAt(now) >= t.maxEstablishedConns {
		return errors.New("connection limit reached")
	}
	t.conns[c] = struct{}{}
	if c.friend || c.friendSlot {
		t.friendLinks++
	}
	t.cl.event.Broadcast()
	// We'll never receive the "p" extended handshake parameter.
	if !t.cl.config.DisablePEX && !t.friendsOnly && !t.isPrivate() && !c.PeerExtensionBytes.SupportsExtended() {
		t.pex.Add(c)
	}
	if t.friendsOnly && !c.friend {
		t.dropUnprovenLater(c)
	}
	return nil
}

func (t *Torrent) newConnsAllowed() bool {
	if !t.networkingEnabled.Bool() {
		return false
	}
	if t.closed.IsSet() {
		return false
	}
	if !t.needData() && (!t.seeding() || !t.haveAnyPieces()) {
		return false
	}
	return true
}

func (t *Torrent) wantAnyConns() bool {
	if t.friendsOnly {
		return false
	}
	if !t.networkingEnabled.Bool() {
		return false
	}
	if t.closed.IsSet() {
		return false
	}
	if !t.needData() && (!t.seeding() || !t.haveAnyPieces()) {
		return false
	}
	return t.countedConns() < t.maxEstablishedConns
}

// countedConns is the established connections that count against the limit: friends, and
// candidates admitted above it while they may prove, sit outside it.
func (t *Torrent) countedConns() int {
	if t.friendLinks == 0 { // no time read for torrents without friend links
		return len(t.conns)
	}
	return t.countedConnsAt(time.Now())
}

func (t *Torrent) countedConnsAt(now time.Time) (n int) {
	if t.friendLinks == 0 {
		return len(t.conns)
	}
	for c := range t.conns {
		if !c.outsideLimitAt(now) {
			n++
		}
	}
	return
}

func (t *Torrent) wantOutgoingConns() bool {
	if t.friendsOnly || !t.newConnsAllowed() {
		return false
	}
	if t.countedConns() < t.maxEstablishedConns {
		return true
	}
	numIncomingConns := len(t.conns) - t.numOutgoingConns()
	return t.worstBadConn(worseConnLensOpts{
		incomingIsBad: numIncomingConns-t.numOutgoingConns() > 1,
		outgoingIsBad: false,
	}, time.Now()) != nil
}

func (t *Torrent) wantIncomingConns() bool {
	if !t.newConnsAllowed() {
		return false
	}
	if t.countedConns() < t.maxEstablishedConns {
		return true
	}
	numIncomingConns := len(t.conns) - t.numOutgoingConns()
	return t.worstBadConn(worseConnLensOpts{
		incomingIsBad: false,
		outgoingIsBad: t.numOutgoingConns()-numIncomingConns > 1,
	}, time.Now()) != nil
}

func (t *Torrent) SetMaxEstablishedConns(max int) (oldMax int) {
	t.cl.lock()
	defer t.cl.unlock()
	oldMax = t.maxEstablishedConns
	t.maxEstablishedConns = max
	now := time.Now()
	wcs := worseConnSlice{
		conns: t.appendConns(nil, func(c *PeerConn) bool {
			return !c.outsideLimitAt(now)
		}),
	}
	wcs.initKeys(worseConnLensOpts{})
	heap.Init(&wcs)
	for t.countedConnsAt(now) > t.maxEstablishedConns && wcs.Len() > 0 {
		t.dropConnection(heap.Pop(&wcs).(*PeerConn))
	}
	t.openNewConns()
	return oldMax
}

func (t *Torrent) MaxEstablishedConns() int {
	t.cl.lock()
	defer t.cl.unlock()
	return t.maxEstablishedConns
}

func (t *Torrent) pieceHashed(piece pieceIndex, passed bool, hashIoErr error) {
	t.logger.LazyLog(log.Debug, func() log.Msg {
		return log.Fstr("hashed piece %d (passed=%t)", piece, passed)
	})
	p := t.piece(piece)
	p.numVerifies++
	t.cl.event.Broadcast()
	if t.closed.IsSet() {
		return
	}

	// Don't score the first time a piece is hashed, it could be an initial check.
	if p.storageCompletionOk {
		if passed {
			pieceHashedCorrect.Add(1)
		} else {
			log.Fmsg(
				"piece %d failed hash: %d connections contributed", piece, len(p.dirtiers),
			).AddValues(t, p).LogLevel(

				log.Debug, t.logger)

			pieceHashedNotCorrect.Add(1)
		}
	}

	p.marking = true
	t.publishPieceStateChange(piece)
	defer func() {
		p.marking = false
		t.publishPieceStateChange(piece)
	}()

	if passed {
		if len(p.dirtiers) != 0 {
			// Don't increment stats above connection-level for every involved connection.
			t.allStats((*ConnStats).incrementPiecesDirtiedGood)
		}
		for c := range p.dirtiers {
			c._stats.incrementPiecesDirtiedGood()
		}
		t.clearPieceTouchers(piece)
		t.clearExclusion(piece)
		hasDirty := p.hasDirtyChunks()
		t.cl.unlock()
		if hasDirty {
			p.Flush() // You can be synchronous here!
		}
		err := p.Storage().MarkComplete()
		if err != nil {
			t.logger.Levelf(log.Warning, "%T: error marking piece complete %d: %s", t.storage, piece, err)
		}
		t.cl.lock()

		if t.closed.IsSet() {
			return
		}
		t.pendAllChunkSpecs(piece)
	} else {
		if len(p.dirtiers) != 0 && p.allChunksDirty() && hashIoErr == nil {
			// Peers contributed to all the data for this piece hash failure, and the failure was
			// not due to errors in the storage (such as data being dropped in a cache).

			// Increment Torrent and above stats, and then specific connections.
			t.allStats((*ConnStats).incrementPiecesDirtiedBad)
			for c := range p.dirtiers {
				// Y u do dis peer?!
				c.stats().incrementPiecesDirtiedBad()
			}

			t.excludeDirtiers(piece)

			bannableTouchers := make([]*Peer, 0, len(p.dirtiers))
			for c := range p.dirtiers {
				if !c.trusted {
					bannableTouchers = append(bannableTouchers, c)
				}
			}
			t.clearPieceTouchers(piece)
			slices.Sort(bannableTouchers, connLessTrusted)

			if t.cl.config.Debug {
				t.logger.Printf(
					"bannable conns by trust for piece %d: %v",
					piece,
					func() (ret []connectionTrust) {
						for _, c := range bannableTouchers {
							ret = append(ret, c.trust())
						}
						return
					}(),
				)
			}

			if len(bannableTouchers) >= 1 {
				c := bannableTouchers[0]
				if len(bannableTouchers) != 1 {
					t.logger.Levelf(log.Debug, "would have banned %v for touching piece %v after failed piece check", c.remoteIp(), piece)
				} else {
					// Turns out it's still useful to ban peers like this because if there's only a
					// single peer for a piece, and we never progress that piece to completion, we
					// will never smart-ban them. Discovered in
					// https://github.com/anacrolix/torrent/issues/715.
					t.logger.Levelf(log.Warning, "banning %v for being sole dirtier of piece %v after failed piece check", c, piece)
					c.ban()
					// V304: sole-dirtier attribution is certain (no other peer touched this piece),
					// so persist immediately instead of waiting for badPeerThreshold like the
					// multi-dirtier path below - there's no ambiguity here to average out. Without
					// this, the highest-confidence corruption case had the weakest ban durability:
					// c.ban() alone only writes to badPeerIPs (in-memory, process-lifetime), so a
					// sole dirtier was fully rehabilitated on every restart while lower-confidence
					// multi-dirtier bans persisted 30 days.
					if ip := c.remoteIp(); ip != nil {
						ipStr := ip.String()
						if _, alreadyBanned := v304BannedIPs.LoadOrStore(ipStr, struct{}{}); !alreadyBanned {
							t.logger.Levelf(log.Warning,
								"[AdaptiveShield] evicting peer %v: sole dirtier of piece %v — ban applied",
								ipStr, piece)
							if v304OnBan != nil {
								go v304OnBan(ipStr) // goroutine: no IO under cl lock
							}
						}
					}
				}
			}

			// V304: Threshold-based eviction — ban any peer whose IP accumulates >= 3 bad
			// pieces, counted per IP (not per connection) so reconnects don't reset the tally.
			// LoadOrStore ensures each IP is banned and logged only once. Only a sole dirtier is
			// charged: a shared failure does not say who corrupted it (#39).
			const badPeerThreshold int64 = 3
			if len(bannableTouchers) == 1 {
				c := bannableTouchers[0]
				if ip := c.remoteIp(); ip != nil {
					ipStr := ip.String()
					if n := v304AddCorrupt(ipStr); n >= badPeerThreshold {
						if _, alreadyBanned := v304BannedIPs.LoadOrStore(ipStr, struct{}{}); !alreadyBanned {
							t.logger.Levelf(log.Warning,
								"[AdaptiveShield] evicting peer %v: %d corrupt pieces (threshold %d) — ban applied",
								ipStr, n, badPeerThreshold)
							c.ban()
							if v304OnBan != nil {
								go v304OnBan(ipStr) // goroutine: no IO under cl lock
							}
						}
					}
				}
			}
		}
		t.onIncompletePiece(piece)
		p.Storage().MarkNotComplete()
	}
	t.updatePieceCompletion(piece)
}

func (t *Torrent) cancelRequestsForPiece(piece pieceIndex) {
	start := t.pieceRequestIndexOffset(piece)
	end := start + t.pieceNumChunks(piece)
	for ri := start; ri < end; ri++ {
		t.cancelRequest(ri)
	}
}

func (t *Torrent) onPieceCompleted(piece pieceIndex) {
	t.pendAllChunkSpecs(piece)
	t.cancelRequestsForPiece(piece)
	t.piece(piece).readerCond.Broadcast()
	for conn := range t.conns {
		conn.have(piece)
		t.maybeDropMutuallyCompletePeer(conn)
	}
}

// Called when a piece is found to be not complete.
func (t *Torrent) onIncompletePiece(piece pieceIndex) {
	if t.pieceAllDirty(piece) {
		t.pendAllChunkSpecs(piece)
	}
	if !t.wantPieceIndex(piece) {
		// t.logger.Printf("piece %d incomplete and unwanted", piece)
		return
	}
	// We could drop any connections that we told we have a piece that we
	// don't here. But there's a test failure, and it seems clients don't care
	// if you request pieces that you already claim to have. Pruning bad
	// connections might just remove any connections that aren't treating us
	// favourably anyway.

	// for c := range t.conns {
	// 	if c.sentHave(piece) {
	// 		c.drop()
	// 	}
	// }
	t.iterPeers(func(conn *Peer) {
		if conn.peerHasPiece(piece) {
			conn.updateRequests("piece incomplete")
		}
	})
}

func (t *Torrent) tryCreateMorePieceHashers() {
	for !t.closed.IsSet() && t.activePieceHashes < t.cl.config.PieceHashersPerTorrent && t.tryCreatePieceHasher() {
	}
}

func (t *Torrent) tryCreatePieceHasher() bool {
	if t.storage == nil {
		return false
	}
	if t.cl.activePieceHashers >= runtime.NumCPU() {
		return false
	}
	pi, ok := t.getPieceToHash()
	if !ok {
		return false
	}
	t.startHash(pi)
	go t.pieceHasher(pi)
	return true
}

// startHash marks a piece as actively hashing and reserves a hasher slot (storage RLock,
// activePieceHashes/activePieceHashers counters). Caller must hold the client lock.
func (t *Torrent) startHash(pi pieceIndex) {
	p := t.piece(pi)
	t.piecesQueuedForHash.Remove(bitmap.BitIndex(pi))
	p.hashing = true
	t.publishPieceStateChange(pi)
	t.updatePiecePriority(pi, "Torrent.startHash")
	t.storageLock.RLock()
	t.activePieceHashes++
	t.cl.activePieceHashers++
}

func (t *Torrent) getPieceToHash() (ret pieceIndex, ok bool) {
	t.piecesQueuedForHash.IterTyped(func(i pieceIndex) bool {
		p := t.piece(i)
		if p.hashing || p.marking {
			return true
		}
		ret = i
		ok = true
		return false
	})
	return
}

func (t *Torrent) dropBannedPeers() {
	t.iterPeers(func(p *Peer) {
		remoteIp := p.remoteIp()
		if remoteIp == nil {
			if p.bannableAddr.Ok {
				t.logger.WithDefaultLevel(log.Debug).Printf("can't get remote ip for peer %v", p)
			}
			return
		}
		netipAddr := netip.MustParseAddr(remoteIp.String())
		if Some(netipAddr) != p.bannableAddr {
			t.logger.WithDefaultLevel(log.Debug).Printf(
				"peer remote ip does not match its bannable addr [peer=%v, remote ip=%v, bannable addr=%v]",
				p, remoteIp, p.bannableAddr)
		}
		if _, ok := t.cl.badPeerIPs[netipAddr]; ok {
			// Should this be a close?
			p.drop()
			t.logger.WithDefaultLevel(log.Debug).Printf("dropped %v for banned remote IP %v", p, netipAddr)
		}
	})
}

// pieceHasher hashes the initial piece, then keeps consuming further queued pieces on the same
// goroutine instead of spawning a new one per piece (backported from anacrolix/torrent upstream,
// "Rearrange hashing so goroutines are reused" — avoids goroutine churn during large verify
// bursts, e.g. right after adding a torrent or during a rehydration batch, and keeps the storage
// backend "hot" between successive pieces of the same torrent). Respects the same per-torrent and
// per-client concurrency caps as tryCreatePieceHasher. Deliberately keeps calling our own
// getPieceToHash (with its p.marking check) rather than adopting upstream's rewritten version,
// which dropped that check — see getPieceToHash for the race it guards against.
func (t *Torrent) pieceHasher(initial pieceIndex) {
	t.finishHash(initial)
	for !t.closed.IsSet() &&
		t.activePieceHashes < t.cl.config.PieceHashersPerTorrent &&
		t.cl.activePieceHashers < runtime.NumCPU() {
		pi, ok := t.getPieceToHash()
		if !ok {
			break
		}
		t.startHash(pi)
		t.cl.unlock()
		t.finishHash(pi)
	}
	t.tryCreateMorePieceHashers()
	t.cl.unlock()
}

// finishHash hashes one piece's data and records the result. Called with the client lock
// released (so the potentially slow hashPiece read doesn't block other torrent activity);
// returns with the client lock held, mirroring the contract pieceHasher's loop depends on.
func (t *Torrent) finishHash(index pieceIndex) {
	p := t.piece(index)
	sum, failedPeers, copyErr := t.hashPiece(index)
	correct := sum == *p.hash
	switch copyErr {
	case nil, io.EOF:
	default:
		log.Fmsg("piece %v (%s) hash failure copy error: %v", p, p.hash.HexString(), copyErr).Log(t.logger)
	}
	t.storageLock.RUnlock()
	t.cl.lock()
	if correct {
		for peer := range failedPeers {
			t.cl.banPeerIP(peer.AsSlice())
			t.logger.WithDefaultLevel(log.Debug).Printf("smart banned %v for piece %v", peer, index)
		}
		t.dropBannedPeers()
		for ri := t.pieceRequestIndexOffset(index); ri < t.pieceRequestIndexOffset(index+1); ri++ {
			t.smartBanCache.ForgetBlock(ri)
		}
	}
	p.hashing = false
	t.pieceHashed(index, correct, copyErr)
	t.updatePiecePriority(index, "Torrent.finishHash")
	t.activePieceHashes--
	if t.activePieceHashes == 0 {
		t.updateComplete()
	}
	t.cl.activePieceHashers--
}

// Forget the connections that touched a piece, on both the piece and the peers.
func (t *Torrent) clearPieceTouchers(pi pieceIndex) {
	p := t.piece(pi)
	for c := range p.dirtiers {
		delete(c.peerTouchedPieces, pi)
	}
	// Release the map instead of just emptying it. Go maps never shrink, so an emptied map retains
	// its backing storage for the life of the Torrent; onDirtiedPiece remakes it on demand.
	// Backported from anacrolix/torrent upstream.
	p.dirtiers = nil
}

func (t *Torrent) queuePieceCheck(pieceIndex pieceIndex) {
	piece := t.piece(pieceIndex)
	if piece.queuedForHash() {
		return
	}
	t.piecesQueuedForHash.Add(bitmap.BitIndex(pieceIndex))
	t.publishPieceStateChange(pieceIndex)
	t.updatePiecePriority(pieceIndex, "Torrent.queuePieceCheck")
	t.tryCreateMorePieceHashers()
}

// Forces all the pieces to be re-hashed. See also Piece.VerifyData. This should not be called
// before the Info is available.
func (t *Torrent) VerifyData() {
	for i := pieceIndex(0); i < t.NumPieces(); i++ {
		t.Piece(i).VerifyData()
	}
}

func (t *Torrent) connectingToPeerAddr(addrStr string) bool {
	return len(t.halfOpen[addrStr]) != 0
}

func (t *Torrent) hasPeerConnForAddr(x PeerRemoteAddr) bool {
	addrStr := x.String()
	for c := range t.conns {
		ra := c.RemoteAddr
		if ra.String() == addrStr {
			return true
		}
	}
	return false
}

func (t *Torrent) getHalfOpenPath(
	addrStr string,
	attemptKey outgoingConnAttemptKey,
) nestedmaps.Path[*PeerInfo] {
	return nestedmaps.Next(nestedmaps.Next(nestedmaps.Begin(&t.halfOpen), addrStr), attemptKey)
}

func (t *Torrent) addHalfOpen(addrStr string, attemptKey *PeerInfo) {
	path := t.getHalfOpenPath(addrStr, attemptKey)
	if path.Exists() {
		panic("should be unique")
	}
	path.Set(attemptKey)
	t.cl.numHalfOpen++
}

// Start the process of connecting to the given peer for the given torrent if appropriate. I'm not
// sure all the PeerInfo fields are being used.
func initiateConn(
	opts outgoingConnOpts,
	ignoreLimits bool,
) {
	t := opts.t
	peer := opts.peerInfo
	if peer.Id == t.cl.peerID {
		return
	}
	if t.cl.badPeerAddr(peer.Addr) && !peer.Trusted {
		return
	}
	addr := peer.Addr
	addrStr := addr.String()
	if !ignoreLimits {
		if t.connectingToPeerAddr(addrStr) {
			return
		}
	}
	if t.hasPeerConnForAddr(addr) {
		return
	}
	// A friend dial must run MSE: the proof is bound to its shared secret.
	if h := t.cl.config.Friends; h != nil {
		if _, ok := h.OutgoingPeerID(t.infoHash, addr); ok {
			opts.HeaderObfuscationPolicy = HeaderObfuscationPolicy{Preferred: true, RequirePreferred: true}
		}
	}
	attemptKey := &peer
	t.addHalfOpen(addrStr, attemptKey)
	go t.cl.outgoingConnection(
		opts,
		attemptKey,
	)
}

// Adds a trusted, pending peer for each of the given Client's addresses. Typically used in tests to
// quickly make one Client visible to the Torrent of another Client.
func (t *Torrent) AddClientPeer(cl *Client) int {
	return t.AddPeers(func() (ps []PeerInfo) {
		for _, la := range cl.ListenAddrs() {
			ps = append(ps, PeerInfo{
				Addr:    la,
				Trusted: true,
			})
		}
		return
	}())
}

// All stats that include this Torrent. Useful when we want to increment ConnStats but not for every
// connection.
func (t *Torrent) allStats(f func(*ConnStats)) {
	f(&t.stats)
	f(&t.cl.connStats)
}

func (t *Torrent) hashingPiece(i pieceIndex) bool {
	return t.pieces[i].hashing
}

func (t *Torrent) pieceQueuedForHash(i pieceIndex) bool {
	return t.piecesQueuedForHash.Get(bitmap.BitIndex(i))
}

func (t *Torrent) dialTimeout() time.Duration {
	return reducedDialTimeout(t.cl.config.MinDialTimeout, t.cl.config.NominalDialTimeout, t.cl.config.HalfOpenConnsPerTorrent, t.peers.Len())
}

func (t *Torrent) piece(i int) *Piece {
	return &t.pieces[i]
}

// V305: SetPiecePriorities sets priorities for multiple pieces in a single lock acquisition.
// Avoids N separate lock/unlock cycles when updating piece priorities.
func (t *Torrent) SetPiecePriorities(priorities map[int]piecePriority) {
	t.cl.lock()
	defer t.cl.unlock()
	for i, prio := range priorities {
		if pp, ok := t.pieceOk(i); ok {
			pp.priority = prio
			t.updatePiecePriority(pieceIndex(i), "Torrent.SetPiecePriorities")
		}
	}
}

func (t *Torrent) pieceOk(i int) (*Piece, bool) {
	if i >= 0 && i < len(t.pieces) {
		return &t.pieces[i], true
	}
	return nil, false
}

func (t *Torrent) onWriteChunkErr(err error) {
	if t.userOnWriteChunkErr != nil {
		go t.userOnWriteChunkErr(err)
		return
	}
	t.logger.WithDefaultLevel(log.Critical).Printf("default chunk write error handler: disabling data download")
	t.disallowDataDownloadLocked()
}

func (t *Torrent) DisallowDataDownload() {
	t.cl.lock()
	defer t.cl.unlock()
	t.disallowDataDownloadLocked()
}

func (t *Torrent) disallowDataDownloadLocked() {
	t.dataDownloadDisallowed.Set()
	t.iterPeers(func(p *Peer) {
		// Could check if peer request state is empty/not interested?
		p.updateRequests("disallow data download")
		p.cancelAllRequests()
	})
}

func (t *Torrent) AllowDataDownload() {
	t.cl.lock()
	defer t.cl.unlock()
	t.dataDownloadDisallowed.Clear()
	t.iterPeers(func(p *Peer) {
		p.updateRequests("allow data download")
	})
}

// Enables uploading data, if it was disabled.
func (t *Torrent) AllowDataUpload() {
	t.cl.lock()
	defer t.cl.unlock()
	t.dataUploadDisallowed = false
	t.iterPeers(func(p *Peer) {
		p.updateRequests("allow data upload")
	})
}

// Disables uploading data, if it was enabled.
func (t *Torrent) DisallowDataUpload() {
	t.cl.lock()
	defer t.cl.unlock()
	t.dataUploadDisallowed = true
	for c := range t.conns {
		c.updateRequests("disallow data upload")
		c.tickleWriter() // the writer chokes once upload is disallowed
	}
}

// Sets a handler that is called if there's an error writing a chunk to local storage. By default,
// or if nil, a critical message is logged, and data download is disabled.
func (t *Torrent) SetOnWriteChunkError(f func(error)) {
	t.cl.lock()
	defer t.cl.unlock()
	t.userOnWriteChunkErr = f
}

func (t *Torrent) iterPeers(f func(p *Peer)) {
	for pc := range t.conns {
		f(&pc.Peer)
	}
	for _, ws := range t.webSeeds {
		f(ws)
	}
}

func (t *Torrent) callbacks() *Callbacks {
	return &t.cl.config.Callbacks
}

type AddWebSeedsOpt func(*webseed.Client)

func (t *Torrent) AddWebSeeds(urls []string, opts ...AddWebSeedsOpt) {
	t.cl.lock()
	defer t.cl.unlock()
	for _, u := range urls {
		t.addWebSeed(u, opts...)
	}
}

func (t *Torrent) addWebSeed(url string, opts ...AddWebSeedsOpt) {
	if t.cl.config.DisableWebseeds {
		return
	}
	if _, ok := t.webSeeds[url]; ok {
		return
	}
	// I don't think Go http supports pipelining requests. However, we can have more ready to go
	// right away. This value should be some multiple of the number of connections to a host. I
	// would expect that double maxRequests plus a bit would be appropriate. This value is based on
	// downloading Sintel (08ada5a7a6183aae1e09d831df6748d566095a10) from
	// "https://webtorrent.io/torrents/".
	const maxRequests = 16
	ws := webseedPeer{
		peer: Peer{
			t:                        t,
			outgoing:                 true,
			Network:                  "http",
			reconciledHandshakeStats: true,
			// This should affect how often we have to recompute requests for this peer. Note that
			// because we can request more than 1 thing at a time over HTTP, we will hit the low
			// requests mark more often, so recomputation is probably sooner than with regular peer
			// conns. ~4x maxRequests would be about right.
			PeerMaxRequests: 128,
			// TODO: Set ban prefix?
			RemoteAddr: remoteAddrFromUrl(url),
			callbacks:  t.callbacks(),
		},
		client: webseed.Client{
			HttpClient: t.cl.httpClient,
			Url:        url,
			ResponseBodyWrapper: func(r io.Reader) io.Reader {
				return &rateLimitedReader{
					l: t.cl.config.DownloadRateLimiter,
					r: r,
				}
			},
		},
		activeRequests: make(map[Request]webseed.Request, maxRequests),
	}
	ws.peer.initClosedCtx()
	ws.peer.initRequestState()
	for _, opt := range opts {
		opt(&ws.client)
	}
	ws.peer.initUpdateRequestsTimer()
	ws.requesterCond.L = t.cl.locker()
	for i := 0; i < maxRequests; i += 1 {
		go ws.requester(i)
	}
	for _, f := range t.callbacks().NewPeer {
		f(&ws.peer)
	}
	ws.peer.logger = t.logger.WithContextValue(&ws)
	ws.peer.peerImpl = &ws
	if t.haveInfo() {
		ws.onGotInfo(t.info)
	}
	t.webSeeds[url] = &ws.peer
}

func (t *Torrent) peerIsActive(p *Peer) (active bool) {
	t.iterPeers(func(p1 *Peer) {
		if p1 == p {
			active = true
		}
	})
	return
}

func (t *Torrent) requestIndexToRequest(ri RequestIndex) Request {
	index := t.pieceIndexOfRequestIndex(ri)
	return Request{
		pp.Integer(index),
		t.piece(index).chunkIndexSpec(ri % t.chunksPerRegularPiece()),
	}
}

func (t *Torrent) requestIndexFromRequest(r Request) RequestIndex {
	return t.pieceRequestIndexOffset(pieceIndex(r.Index)) + RequestIndex(r.Begin/t.chunkSize)
}

func (t *Torrent) pieceRequestIndexOffset(piece pieceIndex) RequestIndex {
	return RequestIndex(piece) * t.chunksPerRegularPiece()
}

func (t *Torrent) updateComplete() {
	t.Complete.SetBool(t.isComplete())
}

func (t *Torrent) isComplete() bool {
	if t.activePieceHashes != 0 {
		return false
	}
	if !t.piecesQueuedForHash.IsEmpty() {
		return false
	}
	return t.haveAllPieces()
}

func (t *Torrent) cancelRequest(r RequestIndex) *Peer {
	p := t.requestingPeer(r)
	if p != nil {
		p.cancel(r)
	}
	// TODO: This is a check that an old invariant holds. It can be removed after some testing.
	//delete(t.pendingRequests, r)
	if _, ok := t.requestState[r]; ok {
		panic("expected request state to be gone")
	}
	return p
}

func (t *Torrent) requestingPeer(r RequestIndex) *Peer {
	state, ok := t.requestState[r]
	if !ok {
		return nil
	}
	return state.peer
}

func (t *Torrent) addConnWithAllPieces(p *Peer) {
	if t.connsWithAllPieces == nil {
		t.connsWithAllPieces = make(map[*Peer]struct{}, t.maxEstablishedConns)
	}
	t.connsWithAllPieces[p] = struct{}{}
}

func (t *Torrent) deleteConnWithAllPieces(p *Peer) bool {
	_, ok := t.connsWithAllPieces[p]
	delete(t.connsWithAllPieces, p)
	return ok
}

func (t *Torrent) numActivePeers() int {
	return len(t.conns) + len(t.webSeeds)
}

func (t *Torrent) hasStorageCap() bool {
	f := t.storage.Capacity
	if f == nil {
		return false
	}
	_, ok := (*f)()
	return ok
}

func (t *Torrent) pieceIndexOfRequestIndex(ri RequestIndex) pieceIndex {
	return pieceIndex(ri / t.chunksPerRegularPiece())
}

func (t *Torrent) iterUndirtiedRequestIndexesInPiece(
	reuseIter *typedRoaring.Iterator[RequestIndex],
	piece pieceIndex,
	f func(RequestIndex),
) {
	reuseIter.Initialize(&t.dirtyChunks)
	pieceRequestIndexOffset := t.pieceRequestIndexOffset(piece)
	iterBitmapUnsetInRange(
		reuseIter,
		pieceRequestIndexOffset, pieceRequestIndexOffset+t.pieceNumChunks(piece),
		f,
	)
}

type requestState struct {
	peer *Peer
	when time.Time
}

// Returns an error if a received chunk is out of bounds in someway.
func (t *Torrent) checkValidReceiveChunk(r Request) error {
	if !t.haveInfo() {
		return errors.New("torrent missing info")
	}
	if int(r.Index) >= t.numPieces() {
		return fmt.Errorf("chunk index %v, torrent num pieces %v", r.Index, t.numPieces())
	}
	pieceLength := t.pieceLength(pieceIndex(r.Index))
	if r.Begin >= pieceLength {
		return fmt.Errorf("chunk begins beyond end of piece (%v >= %v)", r.Begin, pieceLength)
	}
	// The chunk must be exactly the one we would request: a misaligned or oversized chunk would be
	// written past its chunk, or past the piece, which the storage layer panics on. Backported from
	// upstream 4b30f293 (#1171).
	if expected := t.requestIndexToRequest(t.requestIndexFromRequest(r)); r != expected {
		return fmt.Errorf("chunk %v doesn't match expected request %v", r, expected)
	}
	return nil
}

func (t *Torrent) peerConnsWithDialAddrPort(target netip.AddrPort) (ret []*PeerConn) {
	for pc := range t.conns {
		dialAddr, err := pc.remoteDialAddrPort()
		if err != nil {
			continue
		}
		if dialAddr != target {
			continue
		}
		ret = append(ret, pc)
	}
	return
}

func wrapUtHolepunchMsgForPeerConn(
	recipient *PeerConn,
	msg utHolepunch.Msg,
) pp.Message {
	extendedPayload, err := msg.MarshalBinary()
	if err != nil {
		panic(err)
	}
	return pp.Message{
		Type:            pp.Extended,
		ExtendedID:      MapMustGet(recipient.PeerExtensionIDs, utHolepunch.ExtensionName),
		ExtendedPayload: extendedPayload,
	}
}

func sendUtHolepunchMsg(
	pc *PeerConn,
	msgType utHolepunch.MsgType,
	addrPort netip.AddrPort,
	errCode utHolepunch.ErrCode,
) {
	// Incoming extended messages are routed by the ids we advertise: the sender may not have
	// advertised ut_holepunch itself, so there is no id to reply with (GHSA-c5j3-3rp9-c4rv).
	if !pc.supportsExtension(utHolepunch.ExtensionName) {
		return
	}
	holepunchMsg := utHolepunch.Msg{
		MsgType:  msgType,
		AddrPort: addrPort,
		ErrCode:  errCode,
	}
	incHolepunchMessagesSent(holepunchMsg)
	ppMsg := wrapUtHolepunchMsgForPeerConn(pc, holepunchMsg)
	pc.write(ppMsg)
}

func incHolepunchMessages(msg utHolepunch.Msg, verb string) {
	torrent.Add(
		fmt.Sprintf(
			"holepunch %v %v messages %v",
			msg.MsgType,
			addrPortProtocolStr(msg.AddrPort),
			verb,
		),
		1,
	)
}

func incHolepunchMessagesReceived(msg utHolepunch.Msg) {
	incHolepunchMessages(msg, "received")
}

func incHolepunchMessagesSent(msg utHolepunch.Msg) {
	incHolepunchMessages(msg, "sent")
}

func (t *Torrent) handleReceivedUtHolepunchMsg(msg utHolepunch.Msg, sender *PeerConn) error {
	incHolepunchMessagesReceived(msg)
	switch msg.MsgType {
	case utHolepunch.Rendezvous:
		t.logger.Printf("got holepunch rendezvous request for %v from %p", msg.AddrPort, sender)
		sendMsg := sendUtHolepunchMsg
		senderAddrPort, err := sender.remoteDialAddrPort()
		if err != nil {
			sender.logger.Levelf(
				log.Warning,
				"error getting ut_holepunch rendezvous sender's dial address: %v",
				err,
			)
			// There's no better error code. The sender's address itself is invalid. I don't see
			// this error message being appropriate anywhere else anyway.
			sendMsg(sender, utHolepunch.Error, msg.AddrPort, utHolepunch.NoSuchPeer)
			return nil
		}
		targets := t.peerConnsWithDialAddrPort(msg.AddrPort)
		if len(targets) == 0 {
			sendMsg(sender, utHolepunch.Error, msg.AddrPort, utHolepunch.NotConnected)
			return nil
		}
		for _, pc := range targets {
			if !pc.supportsExtension(utHolepunch.ExtensionName) {
				sendMsg(sender, utHolepunch.Error, msg.AddrPort, utHolepunch.NoSupport)
				continue
			}
			sendMsg(sender, utHolepunch.Connect, msg.AddrPort, 0)
			sendMsg(pc, utHolepunch.Connect, senderAddrPort, 0)
		}
		return nil
	case utHolepunch.Connect:
		holepunchAddr := msg.AddrPort
		t.logger.Printf("got holepunch connect request for %v from %p", holepunchAddr, sender)
		// Connects skip the dial rate limiter and any peer can send them for any address, repeatedly:
		// count attempts, not addresses.
		attempts := 0
		for _, forAddr := range t.halfOpen {
			attempts += len(forAddr)
		}
		if attempts >= t.cl.config.HalfOpenConnsPerTorrent ||
			t.cl.numHalfOpen >= t.cl.config.TotalHalfOpenConns {
			torrent.Add("holepunch connects dropped at half-open limit", 1)
			return nil
		}
		if g.MapContains(t.cl.undialableWithoutHolepunch, holepunchAddr) {
			setAdd(&t.cl.undialableWithoutHolepunchDialedAfterHolepunchConnect, holepunchAddr)
			if g.MapContains(t.cl.accepted, holepunchAddr) {
				setAdd(&t.cl.probablyOnlyConnectedDueToHolepunch, holepunchAddr)
			}
		}
		opts := outgoingConnOpts{
			peerInfo: PeerInfo{
				Addr:         msg.AddrPort,
				Source:       PeerSourceUtHolepunch,
				PexPeerFlags: sender.pex.remoteLiveConns[msg.AddrPort].UnwrapOrZeroValue(),
			},
			t: t,
			// Don't attempt to start our own rendezvous if we fail to connect.
			skipHolepunchRendezvous:  true,
			receivedHolepunchConnect: true,
			// Assume that the other end initiated the rendezvous, and will use our preferred
			// encryption. So we will act normally.
			HeaderObfuscationPolicy: t.cl.config.HeaderObfuscationPolicy,
		}
		initiateConn(opts, true)
		return nil
	case utHolepunch.Error:
		torrent.Add("holepunch error messages received", 1)
		t.logger.Levelf(log.Debug, "received ut_holepunch error message from %v: %v", sender, msg.ErrCode)
		return nil
	default:
		return fmt.Errorf("unhandled msg type %v", msg.MsgType)
	}
}

func addrPortProtocolStr(addrPort netip.AddrPort) string {
	addr := addrPort.Addr()
	switch {
	case addr.Is4():
		return "ipv4"
	case addr.Is6():
		return "ipv6"
	default:
		panic(addrPort)
	}
}

func (t *Torrent) trySendHolepunchRendezvous(addrPort netip.AddrPort) error {
	rzsSent := 0
	for pc := range t.conns {
		if !pc.supportsExtension(utHolepunch.ExtensionName) {
			continue
		}
		if pc.supportsExtension(pp.ExtensionNamePex) {
			if !g.MapContains(pc.pex.remoteLiveConns, addrPort) {
				continue
			}
		}
		t.logger.Levelf(log.Debug, "sent ut_holepunch rendezvous message to %v for %v", pc, addrPort)
		sendUtHolepunchMsg(pc, utHolepunch.Rendezvous, addrPort, 0)
		rzsSent++
	}
	if rzsSent == 0 {
		return errors.New("no eligible relays")
	}
	return nil
}

func (t *Torrent) getDialTimeoutUnlocked() time.Duration {
	cl := t.cl
	cl.rLock()
	defer cl.rUnlock()
	return t.dialTimeout()
}

// Announce forces a tracker announce for all trackers.
// Patch by Tsynik for TorrServer SprintMetadata.
// Fixed: lock only to copy scrapers, then release before calling announce()
// to avoid deadlock (announce → rLock while write lock held on same goroutine).
func (t *Torrent) Announce() {
	t.AnnounceTracked(nil)
}

// AnnounceTracked forces a tracker announce for all trackers and reports the aggregate
// result once every announce has returned: peers is the sum of the tracker responses, errs
// counts the announces that failed, total is the number of trackers announced to, and
// failures carries one "url: error" entry per failed announce. Trackers still backing off a
// failure are skipped and not counted. onDone runs on a separate goroutine and may be nil.
func (t *Torrent) AnnounceTracked(onDone func(peers, errs, total int, failures []string)) {
	t.cl.lock()
	now := time.Now()
	scrapers := make([]*trackerScraper, 0, len(t.trackerAnnouncers))
	for _, ta := range t.trackerAnnouncers {
		if ts, ok := ta.(*trackerScraper); ok && ts.retryDue(now) {
			scrapers = append(scrapers, ts)
		}
	}
	t.cl.unlock()

	go func() {
		type trackedResult struct {
			url string
			res trackerAnnounceResult
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		results := make(chan trackedResult, len(scrapers))
		for _, ts := range scrapers {
			go func(ts *trackerScraper) {
				results <- trackedResult{url: ts.u.String(), res: ts.announce(ctx, 0)}
			}(ts)
		}
		var peers, errs int
		var failures []string
		for range scrapers {
			r := <-results
			peers += r.res.NumPeers
			if r.res.Err != nil {
				errs++
				failures = append(failures, r.url+": "+r.res.Err.Error())
			}
		}
		if onDone != nil {
			onDone(peers, errs, len(scrapers), failures)
		}
	}()
}
