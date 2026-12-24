package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/stubbedev/xilo/internal/api"
	"github.com/stubbedev/xilo/internal/narinfo"
	"github.com/stubbedev/xilo/internal/pgzip"
	"github.com/stubbedev/xilo/internal/storage"
	"github.com/stubbedev/xilo/internal/store"
)

type cachePolicy struct{ public, private string }

var (
	cacheForever = cachePolicy{public: "public, max-age=31536000, immutable", private: "private, max-age=31536000, immutable"}
	cacheMiss    = cachePolicy{public: "public, max-age=30", private: "private, max-age=30"}
)

// set marks a private cache's answer private: "public" on a response to an
// Authorization header is what lets a shared proxy replay it to anyone.
func (p cachePolicy) set(w http.ResponseWriter, c *store.Cache) {
	v := p.private
	if c.Public {
		v = p.public
	}
	w.Header().Set(api.HeaderCacheControl, v)
}

func (s *Server) handleCacheInfo(w http.ResponseWriter, r *http.Request) {
	c, ok := s.cache(w, r)
	if !ok {
		return
	}
	if !s.requirePull(w, r, c) {
		return
	}
	w.Header().Set(api.HeaderContentType, api.MediaCacheInfo)
	fmt.Fprintf(w, "StoreDir: %s\nWantMassQuery: 1\nPriority: %d\n", narinfo.StoreDir, c.Priority)
}

func (s *Server) handleNarinfo(w http.ResponseWriter, r *http.Request) {
	file := r.PathValue(api.ParamFile)
	if !strings.HasSuffix(file, narinfo.NarinfoSuffix) {
		// Also catches stray browser URLs like /admin/typo (cache="admin").
		s.notFoundNegotiated(w, r)
		return
	}
	c, ok := s.cache(w, r)
	if !ok {
		return
	}
	if !s.requirePull(w, r, c) {
		return
	}
	storeHash := strings.TrimSuffix(file, narinfo.NarinfoSuffix)
	if !narinfo.ValidStoreHash(storeHash) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	ent, err := s.signedNarinfo(r.Context(), c, storeHash)
	if errors.Is(err, store.ErrNotFound) {
		s.metrics.narinfoMiss.Add(1)
		// Short negative cache so a CDN doesn't hammer us for absent paths.
		cacheMiss.set(w, c)
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err != nil {
		cacheInternal(w, r, err)
		return
	}
	s.metrics.narinfoHit.Add(1)
	s.touches.touch(c.ID, storeHash, timeNow())

	w.Header().Set(api.HeaderContentType, api.MediaNarinfo)
	// Cache hard, but key validators on CONTENT, not the store hash: a re-push
	// can upsert different bytes under the same store hash, and the signature
	// changes on key rotation — a CDN holding the old narinfo against a new
	// NAR would hand clients a permanent hash mismatch.
	cacheForever.set(w, c)
	w.Header().Set(api.HeaderETag, ent.etag)
	io.WriteString(w, ent.body)
}

func (s *Server) signedNarinfo(ctx context.Context, c *store.Cache, storeHash string) (narinfoEnt, error) {
	ref := pathRef{cacheID: c.ID, storeHash: storeHash}
	version, versioned := s.db.Version()
	if versioned {
		if ent, ok := s.narinfos.get(version, ref); ok {
			return ent, nil
		}
		if _, ok := s.absent.get(version, ref); ok {
			return narinfoEnt{}, store.ErrNotFound
		}
	}
	p, err := s.db.GetPathMeta(ctx, c.ID, storeHash)
	if versioned && errors.Is(err, store.ErrNotFound) {
		s.absent.put(version, ref, struct{}{}, 1)
	}
	if err != nil {
		return narinfoEnt{}, err
	}
	ent := s.renderNarinfo(c, storeHash, p)
	if versioned {
		s.narinfos.put(version, ref, ent, ent.weight())
	}
	return ent, nil
}

func (s *Server) renderNarinfo(c *store.Cache, storeHash string, p *store.PathMeta) narinfoEnt {
	key := narinfoKey{cacheID: c.ID, storeHash: storeHash, narHash: p.NarHash, pubKey: c.PubKey}
	if ent, cached := s.niCache.get(key); cached {
		return ent
	}
	refBases := make([]string, len(p.Refs))
	for i, ref := range p.Refs {
		refBases[i] = narinfo.BaseName(ref)
	}
	ni := &narinfo.NarInfo{
		StorePath:   p.StorePath,
		URL:         "nar/" + storeHash + narinfo.NarSuffix,
		Compression: narinfo.CompressionNone,
		FileHash:    p.NarHash,
		FileSize:    p.NarSize,
		NarHash:     p.NarHash,
		NarSize:     p.NarSize,
		References:  refBases,
		Deriver:     p.Deriver,
	}
	fp := narinfo.Fingerprint(p.StorePath, p.NarHash, p.NarSize, p.Refs)
	ni.Sig = []string{narinfo.Sign(c.KeyName(), c.PrivKey, fp)}
	ent := narinfoEnt{body: ni.String(), etag: contentETag(p.NarHash, c.PubKey)}
	s.niCache.put(key, ent)
	return ent
}

// errIncompletePath marks a registered path whose chunk data is gone. It is a
// miss (404), not a server error: the client rebuilds the path, where a 200
// that dies mid-stream fails it with no way back.
var errIncompletePath = errors.New("chunk data missing for")

func (s *Server) sendFrames(w io.Writer, files storage.FileOpener, refs []store.ChunkRef) error {
	for _, ref := range refs {
		if err := s.sendFrame(w, files, ref); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) sendFrame(w io.Writer, files storage.FileOpener, ref store.ChunkRef) error {
	f, err := files.Open(ref.Key)
	if err != nil {
		return fmt.Errorf("open chunk %s: %w", ref.Hash, err)
	}
	defer f.Close()
	s.metrics.narBytes.Add(ref.Size)
	if _, err := io.Copy(w, f); err != nil {
		return fmt.Errorf("send chunk %s: %w", ref.Hash, err)
	}
	return nil
}

type cacheRef struct{ account, name string }

type pathRef struct {
	cacheID   int64
	storeHash string
}

type narPlan struct {
	narHash string
	narSize uint64
	chunks  []store.ChunkRef
}

func (p *narPlan) weight() int64 { return int64(len(p.chunks)) + 1 }

func (s *Server) narPlan(ctx context.Context, c *store.Cache, storeHash string) (*narPlan, error) {
	ref := pathRef{cacheID: c.ID, storeHash: storeHash}
	return s.narPlans.through(s.db, ref, (*narPlan).weight, func() (*narPlan, error) {
		p, err := s.db.GetPath(ctx, c.ID, storeHash)
		if err != nil {
			return nil, err
		}
		chunks, err := s.db.ChunkKeys(ctx, c.Storage, p.Chunks)
		if err != nil {
			return nil, fmt.Errorf("chunks of %s: %w", p.StorePath, err)
		}
		// The status line is written before the first byte, so the bytes have
		// to be confirmed here: a path whose chunk data is gone is a miss the
		// client rebuilds, never a 200 with the full Content-Length that stops
		// mid-stream, which poisons every proxy in front of the cache for a
		// year. A failed probe caches nothing, so a broken path re-probes until
		// it is repaired or dropped.
		gone, err := s.blobsMissing(ctx, chunks)
		if err != nil {
			return nil, fmt.Errorf("check chunk data of %s: %w", p.StorePath, err)
		}
		if len(gone) > 0 {
			return nil, fmt.Errorf("%w: %d chunks of %s: %v", errIncompletePath, len(gone), p.StorePath, gone[:min(len(gone), 8)])
		}
		return &narPlan{narHash: p.NarHash, narSize: p.NarSize, chunks: chunks}, nil
	})
}

func (s *Server) handleNar(w http.ResponseWriter, r *http.Request) {
	c, ok := s.cache(w, r)
	if !ok {
		return
	}
	if !s.requirePull(w, r, c) {
		return
	}
	storeHash := strings.TrimSuffix(r.PathValue(api.ParamID), narinfo.NarSuffix)
	if !narinfo.ValidStoreHash(storeHash) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	p, err := s.narPlan(r.Context(), c, storeHash)
	if errors.Is(err, errIncompletePath) {
		// Nothing can serve this path any more, so stop advertising it: the
		// narinfo reads as a miss on the next request and the client rebuilds
		// or substitutes the path, instead of being promised a NAR that 404s
		// after the narinfo said it was here.
		s.dropPath(c.ID, storeHash, err)
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err != nil {
		cacheInternal(w, r, err)
		return
	}
	refs := p.chunks

	// LRU by last pull: a download starting now must not be the next eviction
	// victim (same bump as narinfo — nix fetches nar right after).
	s.touches.touch(c.ID, storeHash, timeNow())

	// The narinfo advertises Compression: none (FileHash == NarHash). We may
	// still compress the HTTP transfer via Content-Encoding, which Nix's curl
	// transparently decodes — saves bandwidth without touching the NAR hash.
	w.Header().Set(api.HeaderContentType, api.MediaNar)
	cacheForever.set(w, c)
	w.Header().Set(api.HeaderETag, contentETag(p.narHash, "")) // NAR bytes ⇔ NarHash

	// Existence probes are not downloads: don't read a single chunk (net/http
	// would discard the body) and don't count them as served NARs/bytes.
	if r.Method == http.MethodHead {
		w.Header().Set(api.HeaderContentLength, strconv.FormatUint(p.narSize, 10))
		return
	}
	s.metrics.narServed.Add(1)
	// Egress metering: the logical NAR size is what leaves regardless of
	// transfer encoding; counting it here (not per-write) keeps the hot loop
	// allocation-free. Flushed to the DB by the status sampler.
	s.addEgress(c.AccountID, int64(p.narSize))

	// zstd clients get the stored frames verbatim: chunks are complete zstd
	// frames and a concatenation of frames is a valid stream (RFC 8878), so
	// the whole transfer costs zero compression CPU and has an exact
	// Content-Length. Identity/gzip clients pay the decompress (+ gzip).
	acc := parseAcceptEncoding(r.Header.Get(api.HeaderAcceptEncoding))
	body := &narBody{ResponseWriter: w, conn: http.NewResponseController(w), timeout: narWriteTimeout}
	if err := s.streamNar(r.Context(), body, c, refs, p.narSize, acc); err != nil {
		body.fail(r, err)
	}
}

func (s *Server) streamNar(ctx context.Context, w *narBody, c *store.Cache, refs []store.ChunkRef, narSize uint64, acc acceptEncodings) error {
	if acc.allows(api.EncodingZstd) {
		var clen int64
		for _, ref := range refs {
			clen += ref.CSize
		}
		w.Header().Set(api.HeaderContentEncoding, api.EncodingZstd)
		w.Header().Set(api.HeaderContentLength, strconv.FormatInt(clen, 10))
		st := s.stOf(c.Storage)
		if files, ok := st.(storage.FileOpener); ok && !st.LatencyBound() {
			return s.sendFrames(w, files, refs)
		}
		// Count the chunk's UNCOMPRESSED size (frames are delivered strictly in
		// order, so an index walk matches refs to frames): narBytes must mean
		// the same thing on every encoding path, and the identity/gzip path
		// below counts uncompressed bytes.
		i := 0
		return s.eachChunkOrderedRaw(ctx, refs, s.readAhead(c.Storage), func(frame []byte) error {
			s.metrics.narBytes.Add(refs[i].Size)
			i++
			_, werr := w.Write(frame)
			return werr
		})
	}
	if !acc.allows(api.EncodingGzip) || !s.startGzip() {
		w.Header().Set(api.HeaderContentLength, strconv.FormatUint(narSize, 10))
		return s.eachChunkOrdered(ctx, refs, s.readAhead(c.Storage), func(raw []byte) error {
			s.metrics.narBytes.Add(int64(len(raw)))
			_, werr := w.Write(raw)
			return werr
		})
	}
	defer func() { <-s.gzipSem }()
	w.Header().Set(api.HeaderContentEncoding, api.EncodingGzip)
	gz := pgzip.NewWriter(w)
	if err := s.eachChunkOrdered(ctx, refs, s.readAhead(c.Storage), func(raw []byte) error {
		s.metrics.narBytes.Add(int64(len(raw)))
		_, werr := gz.Write(raw)
		return werr
	}); err != nil {
		return err
	}
	return gz.Close()
}

// startGzip takes a gzip slot if one is free. Compressing holds megabytes per
// stream and a core, so past the limit a client gets the plain bytes instead.
func (s *Server) startGzip() bool {
	select {
	case s.gzipSem <- struct{}{}:
		return true
	default:
		return false
	}
}

// narWriteTimeout is how long a client may take over one chunk of a NAR. A
// download may last hours, but one that stopped reading would hold its buffers
// for as long as it likes.
const narWriteTimeout = 5 * time.Minute

type narBody struct {
	http.ResponseWriter
	conn    *http.ResponseController
	timeout time.Duration
	started bool
}

func (b *narBody) extend() error {
	if err := b.conn.SetWriteDeadline(time.Now().Add(b.timeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return fmt.Errorf("extend the write deadline: %w", err)
	}
	return nil
}

func (b *narBody) Write(p []byte) (int, error) {
	if err := b.extend(); err != nil {
		return 0, err
	}
	b.started = true
	return b.ResponseWriter.Write(p)
}

func (b *narBody) ReadFrom(r io.Reader) (int64, error) {
	if err := b.extend(); err != nil {
		return 0, err
	}
	b.started = true
	return io.Copy(b.ResponseWriter, r)
}

func (b *narBody) fail(r *http.Request, err error) {
	if r.Context().Err() == nil {
		log.Printf("nar %s: %v", r.URL.Path, err)
	}
	if b.started {
		panic(http.ErrAbortHandler)
	}
	h := b.Header()
	for _, k := range []string{"Content-Encoding", "Content-Length", "ETag", "Cache-Control"} {
		h.Del(k)
	}
	http.Error(b, "nar unavailable", http.StatusInternalServerError)
}

// dropPath removes a path row the store can no longer serve, so its narinfo
// stops advertising bytes that are gone.
func (s *Server) dropPath(cacheID int64, storeHash string, cause error) {
	log.Printf("nar %s: %v; dropping the path so it reads as a miss", storeHash, cause)
	if err := s.db.DeletePath(cacheID, storeHash); err != nil {
		log.Printf("drop path %s: %v", storeHash, err)
	}
}

// addEgress accumulates served bytes for an account in memory. Load before
// LoadOrStore: the accounting entry exists after the first NAR of the
// process lifetime, and LoadOrStore would allocate a fresh counter on every
// call just to throw it away.
func (s *Server) addEgress(accountID, n int64) {
	if v, ok := s.egress.Load(accountID); ok {
		v.(*atomic.Int64).Add(n)
		return
	}
	v, _ := s.egress.LoadOrStore(accountID, new(atomic.Int64))
	v.(*atomic.Int64).Add(n)
}

// flushEgress persists and resets the in-memory egress counters (called from
// the status sampler tick). Monthly rollups keyed YYYY-MM.
func (s *Server) flushEgress() {
	month := store.EgressMonth(time.Now())
	s.egress.Range(func(k, v any) bool {
		n := v.(*atomic.Int64).Swap(0)
		if n > 0 {
			if err := s.db.AddEgress(k.(int64), month, n); err != nil {
				v.(*atomic.Int64).Add(n) // retry next tick
				log.Printf("status: persist egress of account %d: %v", k.(int64), err)
			}
		}
		return true
	})
}

// contentETag derives an ETag from what the response actually contains: the
// NAR hash, plus the signing pubkey for narinfo (whose body embeds the
// signature). "sha256:<b32>" → a short quoted tag.
func contentETag(narHash, pubKey string) string {
	tag := strings.TrimPrefix(narHash, narinfo.HashPrefix)
	if pubKey != "" {
		sum := sha256.Sum256([]byte(narHash + "|" + pubKey))
		tag = hex.EncodeToString(sum[:16])
	}
	return `"` + tag + `"`
}

// negotiateEncoding prefers zstd, then gzip, honoring q=0 (explicit refusal).
func negotiateEncoding(accept string) string {
	acc := parseAcceptEncoding(accept)
	if acc.allows(api.EncodingZstd) {
		return api.EncodingZstd
	}
	if acc.allows(api.EncodingGzip) {
		return api.EncodingGzip
	}
	return ""
}

// acceptEncodings is the parsed Accept-Encoding header: the encodings named
// with q>0. A fixed array because this parses on every NAR request, and the
// set is queried exactly twice — a map would allocate a bucket chain to
// answer two membership questions about a 30-byte header. Real clients name a
// handful; the cap only truncates the tail past anything this server serves.
type acceptEncodings struct {
	names [16]string
	n     int
}

func (a acceptEncodings) allows(name string) bool {
	for i := range a.n {
		if a.names[i] == name {
			return true
		}
	}
	return false
}

// parseAcceptEncoding returns the encodings the client accepts (q>0),
// allocation-free: every value it keeps is a substring of the header.
func parseAcceptEncoding(accept string) acceptEncodings {
	var out acceptEncodings
	for part := range strings.SplitSeq(accept, ",") {
		name := strings.TrimSpace(part)
		q := 1.0
		if i := strings.IndexByte(name, ';'); i >= 0 {
			params := name[i+1:]
			name = strings.TrimSpace(name[:i])
			for p := range strings.SplitSeq(params, ";") {
				if v, ok := strings.CutPrefix(strings.TrimSpace(p), "q="); ok {
					if f, err := strconv.ParseFloat(v, 64); err == nil {
						q = f
					}
				}
			}
		}
		if name != "" && q > 0 && out.n < len(out.names) {
			out.names[out.n] = name
			out.n++
		}
	}
	return out
}
