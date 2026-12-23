package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/stubbedev/xilo/internal/api"
	"github.com/stubbedev/xilo/internal/chunk"
	"github.com/stubbedev/xilo/internal/narinfo"
	"github.com/stubbedev/xilo/internal/storage"
	"github.com/stubbedev/xilo/internal/store"
)

// maxJSONBody caps hash-list request bodies (get-missing-*, put-path) to guard
// against memory-exhaustion; a hash is ~64 bytes so this holds ~150k of them.
const maxJSONBody = 16 << 20

func timeNow() int64 { return time.Now().Unix() }

// validChunkHashes refuses a list the database would be searched for in vain,
// a batch at a time.
func validChunkHashes(w http.ResponseWriter, hashes []string) bool {
	for _, h := range hashes {
		if !chunk.ValidHash(h) {
			http.Error(w, "invalid chunk hash", http.StatusBadRequest)
			return false
		}
	}
	return true
}

// maxReferences is far above any real store path's; every one of them is kept in
// the narinfo and its caches.
const maxReferences = 10_000

// putRefused ends an upload the store did not take.
func putRefused(w http.ResponseWriter, r *http.Request, err error) {
	var quota *store.QuotaError
	switch {
	case errors.As(err, &quota):
		http.Error(w, quotaMsg(r.Context(), quota.Usage), http.StatusForbidden)
	case errors.Is(err, store.ErrNotFound):
		http.Error(w, "no such cache", http.StatusNotFound)
	default:
		cacheInternal(w, r, err)
	}
}

// maxChunkBody is the per-upload cap for a single chunk. Derived from the
// server's configured chunking bounds so raising max_size/nar_threshold above
// the old hardcoded 4 MiB doesn't silently truncate uploads.
func (s *Server) maxChunkBody() int64 {
	n := max(s.cfg.Chunking.NarThreshold, s.cfg.Chunking.MaxSize)
	return int64(n) + (1 << 20) // slack
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	c, ok := s.cache(w, r)
	if !ok {
		return
	}
	// Private caches: don't leak existence/pubkey to anonymous callers. A push
	// OR pull token suffices (push clients need config too).
	if !c.Public {
		if t, ok := s.liveToken(r, timeNow()); !ok || !t.Allows(store.PermPull, c.Account, c.Name) && !t.Allows(store.PermPush, c.Account, c.Name) {
			unauthorized(w)
			s.metrics.authFailures.Add(1)
			return
		}
	}
	writeJSON(w, api.ConfigResp{
		MinSize:      s.cfg.Chunking.MinSize,
		AvgSize:      s.cfg.Chunking.AvgSize,
		MaxSize:      s.cfg.Chunking.MaxSize,
		NarThreshold: s.cfg.Chunking.NarThreshold,
		Parallelism:  s.cfg.Parallelism,
		UpstreamKeys: s.cfg.UpstreamKeys,
		PublicKey:    c.PubKey,
		Public:       c.Public,
		AcceptZstd:   true,
		ChunkFilter:  true,
	})
}

// pushRequest decodes a push request and resolves its cache. The token is checked
// before the body, which may be large, and again after it: the body takes as
// long as its sender likes, and the token or the account may be gone by then.
func (s *Server) pushRequest(w http.ResponseWriter, r *http.Request, v any) (*store.Cache, bool) {
	c, ok := s.cache(w, r)
	if !ok || !s.requirePush(w, r, c) {
		return nil, false
	}
	decoded := false
	if err := readWithin(w, uploadBodyTimeout, func() error { decoded = decodeJSON(w, r, v); return nil }); err != nil {
		cacheInternal(w, r, err)
		return nil, false
	}
	if !decoded {
		return nil, false
	}
	c, ok = s.cache(w, r)
	return c, ok && s.requirePush(w, r, c)
}

func (s *Server) handleMissingPaths(w http.ResponseWriter, r *http.Request) {
	var req api.MissingReq
	c, ok := s.pushRequest(w, r, &req)
	if !ok {
		return
	}
	usage, err := s.db.StorageUsage(r.Context(), c.AccountID)
	if err != nil {
		cacheInternal(w, r, err)
		return
	}
	if usage != nil && usage.Used >= usage.Max {
		http.Error(w, quotaMsg(r.Context(), *usage), http.StatusForbidden)
		return
	}
	missing, err := s.db.MissingPaths(c.ID, req.Hashes)
	if err != nil {
		cacheInternal(w, r, err)
		return
	}
	writeJSON(w, api.MissingResp{Missing: s.adopt(r, c, missing, req.Paths)})
}

// adopt copies, for each still-missing path the client offered a fingerprint
// for, the identical path another cache on the same storage backend already holds.
// The chunks are already stored there (dedup is per-backend), so this turns a
// full dump + chunk + upload into one row insert. Returns the paths still
// missing.
//
// Two things keep it safe. The fingerprint must equal the stored row's, and it
// covers everything this cache is about to sign: store path, NAR hash, size and
// references. The NAR hash alone would leave the references to whoever pushed
// the source row, who may be another tenant. The deriver is outside it, so it is
// not copied. And the caller must already be able to read the source cache —
// it's public, the token may pull it, or the token is an admin token. Without
// that check adoption would be a read primitive: knowing a store path and its
// fingerprint would import another tenant's bytes, a far lower bar than put-path's
// proof of possession (which needs the exact chunk list, derivable only from
// the real NAR). Tokens are scoped to a single cache, so in practice this
// fires for public source caches and for admin-token pushes.
//
// Best-effort throughout: any failure just leaves the path in the missing list
// and the client pushes it the normal way.
func (s *Server) adopt(r *http.Request, c *store.Cache, missing []string, refs []api.PathRef) []string {
	if len(missing) == 0 || len(refs) == 0 {
		return missing
	}
	stillMissing := make(map[string]bool, len(missing))
	for _, h := range missing {
		stillMissing[h] = true
	}
	want := make(map[string]string, len(refs)) // store hash -> fingerprint digest
	for _, ref := range refs {
		if stillMissing[ref.Hash] && ref.Fingerprint != "" {
			want[ref.Hash] = ref.Fingerprint
		}
	}
	if len(want) == 0 {
		return missing
	}
	hashes := make([]string, 0, len(want))
	for h := range want {
		hashes = append(hashes, h)
	}
	cands, err := s.db.AdoptCandidates(c.Storage, c.ID, hashes)
	if err != nil {
		return missing
	}
	now := timeNow()
	token, authed := s.liveToken(r, now)
	readable := func(cd store.AdoptCandidate) bool {
		return cd.Public || authed && (slices.Contains(token.Perms, store.PermAdmin) || token.Allows(store.PermPull, cd.Account, cd.Cache))
	}
	adopted := 0
	for _, cd := range cands {
		if !stillMissing[cd.StoreHash] ||
			want[cd.StoreHash] != narinfo.FingerprintDigest(cd.Path.StorePath, cd.Path.NarHash, cd.Path.NarSize, cd.Path.Refs) {
			continue
		}
		if !readable(cd) {
			continue
		}
		// Stamp before checking, like put-path: a chunk the sweeper takes in
		// between then reads as missing and we decline to adopt, rather than
		// registering a dangling path.
		if err := s.db.TouchChunks(c.Storage, cd.Path.Chunks, now); err != nil {
			continue
		}
		if miss, err := s.db.MissingChunks(r.Context(), c.Storage, cd.Path.Chunks); err != nil || len(miss) > 0 {
			continue
		}
		cd.Path.Deriver = ""
		if err := s.db.PutPath(c.ID, cd.StoreHash, &cd.Path); err != nil {
			continue
		}
		stillMissing[cd.StoreHash] = false
		adopted++
		s.metrics.pathsAdopted.Add(1)
	}
	if adopted == 0 {
		return missing
	}
	out := make([]string, 0, len(missing)-adopted)
	for _, h := range missing {
		if stillMissing[h] {
			out = append(out, h)
		}
	}
	return out
}

func (s *Server) handleMissingChunks(w http.ResponseWriter, r *http.Request) {
	var req api.MissingReq
	c, ok := s.pushRequest(w, r, &req)
	if !ok {
		return
	}
	if !validChunkHashes(w, req.Hashes) {
		return
	}
	missing, err := s.db.MissingChunks(r.Context(), c.Storage, req.Hashes)
	if err != nil {
		cacheInternal(w, r, err)
		return
	}
	// Everything we just promised as present will be skipped by the pusher —
	// re-stamp created so the GC grace window covers the rest of its push.
	if len(missing) < len(req.Hashes) {
		if err := s.db.TouchChunks(c.Storage, present(req.Hashes, missing), timeNow()); err != nil {
			cacheInternal(w, r, err)
			return
		}
	}
	writeJSON(w, api.MissingResp{Missing: missing})
}

// present returns hashes minus the missing subset.
func present(hashes, missing []string) []string {
	miss := make(map[string]bool, len(missing))
	for _, h := range missing {
		miss[h] = true
	}
	out := make([]string, 0, len(hashes)-len(missing))
	for _, h := range hashes {
		if !miss[h] {
			out = append(out, h)
		}
	}
	return out
}

// handlePutChunk stores one chunk. The body is the raw chunk, or — when the
// client sets Content-Encoding: zstd — a zstd frame the fat client compressed
// so the wire carries far fewer bytes. Either way the server verifies the
// content hash of the RAW chunk. A pre-compressed body is stored as-is (the
// server skips its own encode, saving CPU on small boxes); a raw body is
// compressed at rest as before. Idempotent.
func (s *Server) handlePutChunk(w http.ResponseWriter, r *http.Request) {
	c, ok := s.cache(w, r)
	if !ok {
		return
	}
	if !s.requirePush(w, r, c) {
		return
	}
	want := r.PathValue(api.ParamHash)
	enc := r.Header.Get(api.HeaderContentEncoding)
	if enc != "" && enc != api.EncodingZstd {
		http.Error(w, "unsupported Content-Encoding: "+enc, http.StatusBadRequest)
		return
	}

	// Only buffers that never leave this handler come from the pool: the one
	// handed to storage is the request body of an S3 PUT, which the transport
	// may still be reading after Put returns. readAllInto gets the declared
	// size up front, since io.ReadAll would grow-and-copy its way to a chunk
	// from 512 bytes on every upload.
	hint := max(min(r.ContentLength, s.maxChunkBody()), 0) + 1
	var buf []byte
	if enc == "" {
		buf = getChunkBuf(hint)
	} else {
		buf = make([]byte, 0, hint)
	}
	body := buf
	err := readWithin(w, uploadBodyTimeout, func() (err error) {
		body, err = readAllInto(buf, io.LimitReader(r.Body, s.maxChunkBody()))
		return err
	})
	if enc == "" {
		defer putChunkBuf(body)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// raw is what we hash; compressed (if non-nil) is the blob to store as-is.
	var raw, compressed []byte
	if enc == "" {
		raw = body
	} else {
		// s.dec is capped via WithDecoderMaxMemory, so a bomb can't blow the
		// heap; the explicit length check backstops it. Endpoint is push-authed.
		compressed = body
		raw, err = s.dec.DecodeAll(body, getChunkBuf(decodedSizeHint(body, s.maxChunkBody())))
		defer func() { putChunkBuf(raw) }()
		if err != nil {
			http.Error(w, "zstd decode: "+err.Error(), http.StatusBadRequest)
			return
		}
		if int64(len(raw)) > s.maxChunkBody() {
			http.Error(w, "chunk too large", http.StatusBadRequest)
			return
		}
		if err := chunk.CheckFrame(compressed, len(raw)); err != nil {
			http.Error(w, "zstd frame: "+err.Error(), http.StatusBadRequest)
			return
		}
	}
	sum := sha256.Sum256(raw)
	got := hex.EncodeToString(sum[:])
	if got != want {
		http.Error(w, fmt.Sprintf("chunk hash mismatch: want %s got %s", want, got), http.StatusBadRequest)
		return
	}

	defer s.db.UploadingChunk(c.Storage, want)()

	// Skip a chunk already recorded — idempotent, saves the compress+write.
	// Re-stamp created: this client will rely on the chunk staying. The blob is
	// confirmed too, because a row whose bytes are gone (a sweep that raced it,
	// disk damage, an operator) would otherwise answer "have it" forever and
	// the chunk would never be uploaded again.
	if s.db.HasChunk(c.Storage, want) {
		if intact, err := s.stOf(c.Storage).Has(r.Context(), storage.ChunkKey(want)); err == nil && intact {
			_ = s.db.TouchChunks(c.Storage, []string{want}, timeNow())
			s.metrics.chunksDedup.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
	}

	if err := s.allowances.take(r.Context(), c.AccountID, int64(len(raw))); err != nil {
		putRefused(w, r, err)
		return
	}

	// Bound concurrent encode+store to cap memory — acquired AFTER the body
	// read so a slow uploader link can't starve fast pushers of slots.
	s.uploadSem <- struct{}{}
	defer func() { <-s.uploadSem }()

	key := storage.ChunkKey(want)
	if compressed == nil { // raw upload: compress at rest ourselves
		compressed = chunk.Compress(s.enc, raw)
	}
	if err := s.stOf(c.Storage).Put(r.Context(), key, bytes.NewReader(compressed)); err != nil {
		storeFailed(w, "store chunk "+want+" on "+c.Storage, err)
		return
	}
	if err := s.db.PutChunk(c.Storage, want, int64(len(raw)), int64(len(compressed)), key, timeNow()); err != nil {
		storeFailed(w, "record chunk "+want, err)
		return
	}
	s.metrics.chunksRecv.Add(1)
	w.WriteHeader(http.StatusOK)
}

// handlePutPath registers a store path after its chunks are uploaded.
func (s *Server) handlePutPath(w http.ResponseWriter, r *http.Request) {
	var req api.PathReq
	c, ok := s.pushRequest(w, r, &req)
	if !ok {
		return
	}
	// A NarSize past MaxInt64 wraps negative when summed for quota accounting
	// (stored as int64), so an over-quota push could slip through. Reject it
	// here unconditionally — the reassembly check below is skippable, this is
	// not. No real NAR approaches 2^63 bytes.
	if req.NarSize > math.MaxInt64 {
		http.Error(w, "narSize too large", http.StatusBadRequest)
		return
	}

	narHash, err := narinfo.NarHash(req.NarHash)
	if err != nil {
		http.Error(w, "bad narHash: "+err.Error(), http.StatusBadRequest)
		return
	}

	// The narinfo format is newline-delimited; reject any store path/reference/
	// deriver that isn't well-formed so a push can't inject extra header lines
	// (e.g. a second Sig or a bogus URL) into every served narinfo for this path.
	if !narinfo.ValidStorePath(req.StorePath) {
		http.Error(w, "invalid storePath", http.StatusBadRequest)
		return
	}
	if len(req.References) > maxReferences {
		http.Error(w, "too many references", http.StatusBadRequest)
		return
	}
	for _, ref := range req.References {
		if !narinfo.ValidStorePath(ref) {
			http.Error(w, "invalid reference", http.StatusBadRequest)
			return
		}
	}
	if req.Deriver != "" && !narinfo.ValidStoreName(narinfo.BaseName(req.Deriver)) {
		http.Error(w, "invalid deriver", http.StatusBadRequest)
		return
	}
	if !validChunkHashes(w, req.Chunks) {
		return
	}

	// Re-stamp all referenced chunks BEFORE checking presence: from here to the
	// PutPath commit the GC grace window must cover them, and the stamp-then-
	// check order means a chunk the sweeper deletes in between is reported
	// missing (client re-uploads) instead of registered dangling.
	if err := s.db.TouchChunks(c.Storage, req.Chunks, timeNow()); err != nil {
		cacheInternal(w, r, err)
		return
	}
	missing, err := s.db.MissingChunks(r.Context(), c.Storage, req.Chunks)
	if err != nil {
		cacheInternal(w, r, err)
		return
	}
	if len(missing) > 0 {
		// 409 + the actual hashes, so an optimistic pusher (one that skipped
		// asking, trusting the presence filter or a cached manifest) can tell
		// this apart from a real error and retry the path pessimistically.
		// Capped: a client only needs to know that it guessed wrong.
		writeJSONStatus(w, http.StatusConflict, api.MissingResp{Missing: missing[:min(len(missing), 1000)]})
		return
	}

	// Proof of possession: the chunk list must actually reassemble to the
	// claimed NarHash. A client without the real NAR cannot produce a chunk
	// list that hashes correctly, so it cannot claim someone else's path.
	//
	// The dedup pool is shared across tenants, so this check is the ONLY thing
	// stopping one tenant from registering a path that references another
	// tenant's chunk hashes and reading their private bytes. Never skip it on
	// an instance anyone can sign up to, regardless of SkipUploadVerify.
	if s.cfg.SelfService || !s.cfg.Security.SkipUploadVerify {
		// A chunk list already proven to hash to this NarHash on this backend
		// cannot stop hashing to it, so the re-read is skippable — but the
		// blobs behind it can still go missing, and the reassembly stream is
		// what would have noticed. Confirm the bytes are there instead, and
		// answer the push with what is not rather than a flat rejection.
		vk := verifyKey(c.Storage, narHash, req.NarSize, req.Chunks)
		if s.vfCache.has(vk) {
			lost, err := s.lostChunks(r.Context(), c.Storage, req.Chunks)
			switch {
			case err != nil:
				cacheInternal(w, r, err)
				return
			case len(lost) > 0:
				s.rejectLostChunks(w, r, c, req.StorePath, lost)
				return
			default:
				s.metrics.verifySkipped.Add(1)
			}
		} else if err := s.verifyReassembly(r, c.Storage, req.Chunks, narHash, req.NarSize); err != nil {
			// A reassembly failure that names lost chunks is not a bad request:
			// the bytes vanished under a row that told this client they were
			// here. Repairing that state is the only way its retry can succeed.
			lost, lerr := s.lostChunks(r.Context(), c.Storage, req.Chunks)
			switch {
			case lerr != nil:
				cacheInternal(w, r, lerr)
				return
			case len(lost) > 0:
				s.rejectLostChunks(w, r, c, req.StorePath, lost)
				return
			default:
				http.Error(w, "upload verification failed: "+err.Error(), http.StatusBadRequest)
				return
			}
		} else {
			s.vfCache.add(vk)
		}
	}

	p := &store.Path{
		StorePath: req.StorePath,
		NarHash:   narHash,
		NarSize:   req.NarSize,
		Deriver:   narinfo.BaseName(req.Deriver),
		Refs:      req.References,
		Chunks:    req.Chunks,
	}
	if err := s.db.PutPath(c.ID, narinfo.StoreHash(req.StorePath), p); err != nil {
		putRefused(w, r, err)
		return
	}
	s.allowances.registered(c.AccountID)
	s.metrics.pathsPushed.Add(1)
	w.WriteHeader(http.StatusOK)
}

// blobsMissing names the chunks whose bytes are no longer behind their row,
// without reading them: on S3 that is a HEAD per chunk instead of downloading
// the whole NAR again.
func (s *Server) blobsMissing(ctx context.Context, refs []store.ChunkRef) ([]string, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	// A NAR can reference the same chunk many times; probe each key once.
	keys := make([]string, 0, len(refs))
	hash := make(map[string]string, len(refs))
	for _, ref := range refs {
		if _, seen := hash[ref.Key]; !seen {
			hash[ref.Key] = ref.Hash
			keys = append(keys, ref.Key)
		}
	}
	storageName := refs[0].Storage
	st := s.stOf(storageName)
	sem := make(chan struct{}, max(s.readAhead(storageName).depth, minProbes))
	var wg sync.WaitGroup
	var mu sync.Mutex
	gone := make(map[string]bool, len(keys))
	var firstErr error
	for _, key := range keys {
		mu.Lock()
		stop := firstErr != nil
		mu.Unlock()
		if stop {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(key string) {
			defer wg.Done()
			defer func() { <-sem }()
			ok, err := st.Has(ctx, key)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil && firstErr == nil:
				firstErr = err
			case err == nil && !ok:
				gone[key] = true
			}
		}(key)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	out := make([]string, 0, len(gone))
	for _, key := range keys {
		if gone[key] {
			out = append(out, hash[key])
		}
	}
	return out, nil
}

// lostChunks returns the hashes the store can no longer serve: no chunk row, or
// a row whose blob is gone. Deduplicated, in the caller's order.
func (s *Server) lostChunks(ctx context.Context, storageName string, hashes []string) ([]string, error) {
	missing, err := s.db.MissingChunks(ctx, storageName, hashes)
	if err != nil {
		return nil, err
	}
	var gone []string
	if rest := present(hashes, missing); len(rest) > 0 {
		refs, err := s.db.ChunkKeys(ctx, storageName, rest)
		if err != nil {
			return nil, err
		}
		if gone, err = s.blobsMissing(ctx, refs); err != nil {
			return nil, err
		}
	}
	lost := make([]string, 0, len(missing)+len(gone))
	seen := make(map[string]bool, len(missing)+len(gone))
	for _, list := range [][]string{missing, gone} {
		for _, h := range list {
			if !seen[h] {
				seen[h] = true
				lost = append(lost, h)
			}
		}
	}
	return lost, nil
}

// rejectLostChunks answers a push that referenced chunk data the store has
// lost. The rows go with it, exactly as `xilo fsck --repair` drops them: left
// in place they tell every later pusher the chunk is here, so the broken state
// is never repaired. The path row goes too, so no narinfo outlives the bytes it
// advertises. 409 names the hashes to send again, which is the retry the push
// client already knows how to make.
func (s *Server) rejectLostChunks(w http.ResponseWriter, r *http.Request, c *store.Cache, storePath string, lost []string) {
	log.Printf("put path %s: %d referenced chunks have no bytes; dropping them so a re-push heals", storePath, len(lost))
	if err := s.db.DeleteChunkRows(c.Storage, lost); err != nil {
		cacheInternal(w, r, fmt.Errorf("drop lost chunks: %w", err))
		return
	}
	if err := s.db.DeletePath(c.ID, narinfo.StoreHash(storePath)); err != nil {
		cacheInternal(w, r, fmt.Errorf("drop broken path: %w", err))
		return
	}
	writeJSONStatus(w, http.StatusConflict, api.MissingResp{Missing: lost[:min(len(lost), 1000)]})
}

// verifyReassembly streams the referenced chunks through sha256 (fetched with
// bounded look-ahead) and checks the digest + total size against the claimed
// NarHash/NarSize.
func (s *Server) verifyReassembly(r *http.Request, storageName string, chunkHashes []string, narHash string, narSize uint64) error {
	refs, err := s.db.ChunkKeys(r.Context(), storageName, chunkHashes)
	if err != nil {
		return err
	}
	// The rows already know how long the chunks are, so a list that cannot add up
	// is refused without reading a byte of it.
	var stored uint64
	for _, ref := range refs {
		stored += uint64(ref.Size)
	}
	if stored != narSize {
		return fmt.Errorf("nar size mismatch: got %d want %d", stored, narSize)
	}
	select {
	case s.verifySem <- struct{}{}:
	case <-r.Context().Done():
		return r.Context().Err()
	}
	defer func() { <-s.verifySem }()
	h := sha256.New()
	var total uint64
	err = s.eachChunkOrdered(r.Context(), refs, s.readAhead(storageName), func(raw []byte) error {
		h.Write(raw)
		total += uint64(len(raw))
		return nil
	})
	if err != nil {
		return err
	}
	if total != narSize {
		return fmt.Errorf("nar size mismatch: got %d want %d", total, narSize)
	}
	got := narinfo.HashPrefix + narinfo.Base32Encode(h.Sum(nil))
	if got != narHash {
		return errors.New("nar hash mismatch")
	}
	return nil
}

// ---- helpers ----

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJSONBody)).Decode(v); err != nil {
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set(api.HeaderContentType, api.MediaJSON)
	json.NewEncoder(w).Encode(v)
}

// writeJSONStatus is writeJSON with an explicit status; the header has to be
// set before WriteHeader or it's dropped.
func writeJSONStatus(w http.ResponseWriter, code int, v any) {
	w.Header().Set(api.HeaderContentType, api.MediaJSON)
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// storeFailed ends a push request whose bytes or row could not be written.
// The detail (paths, driver text) goes to the log, never to the client; a
// full disk is 507 so a pusher can tell it from a bug.
func storeFailed(w http.ResponseWriter, what string, err error) {
	log.Printf("%s: %v", what, err)
	if errors.Is(err, syscall.ENOSPC) {
		http.Error(w, "insufficient storage: the server is out of disk space", http.StatusInsufficientStorage)
		return
	}
	http.Error(w, "internal error: could not store the chunk", http.StatusInternalServerError)
}
