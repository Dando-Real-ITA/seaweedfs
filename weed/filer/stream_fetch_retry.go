package filer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/glog"
	"github.com/seaweedfs/seaweedfs/weed/util"
	util_http "github.com/seaweedfs/seaweedfs/weed/util/http"
)

// Tests shorten these.
var streamHedgeAnswerDelay, streamHedgeStallDelay = util_http.ChunkReadHedgeDelays()

// errAttemptDropped stops a request whose bytes are no longer wanted.
var errAttemptDropped = errors.New("chunk request dropped")

// errAttemptDiffers stops a request whose data differs from what the stream got.
var errAttemptDiffers = errors.New("chunk request has other data")

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// disputedPatience is how many stall delays the last request of a pass in which
// a location had other data is waited for while it is quiet, as no location is
// left to ask instead.
const disputedPatience = 10

// fetchChunkDataWithRetry streams a chunk into writer, retrying upstream
// failures across replicas and, with backoff, the same volume. It refreshes
// locations at most once per call, and picks jwt for every request, so a
// token minted for the first one has not expired by a retry.
//
// Every byte reaches writer once and in order, whichever request delivered
// it. A request that fails after writer got part of the chunk is therefore
// resumed instead of failing the read: a plain range asks the next location
// for the rest of it, while a whole chunk is read again with the part already
// written skipped. A volume server sends a whole chunk before it knows whether
// its checksum is right, and breaks off ahead of the last bytes when it is
// not, so what came from it may be wrong; the next location's copy must have
// the same data up to there (compared by CRC32C) or it fails, rather than
// mixing a damaged copy with a good one. Such a copy is asked last for a
// while. A range is checked before any of it is sent, so its rest is enough.
// A *bytes.Buffer has published nothing yet, so it is cut back instead and
// every request into it starts over: it ends up holding one whole response.
// Like RetriedFetchChunkData, a location that goes quiet is hedged on the
// shared budget: the next location (or, once every one was asked, the stuck
// one again) is asked for the same remaining bytes, and the first request to
// deliver them continues the stream while the other is dropped.
func fetchChunkDataWithRetry(ctx context.Context, writer io.Writer, urlStrings []string, jwt func() string, cipherKey []byte, isGzipped bool, isFullChunk bool, offset int64, size int, refreshUrls util_http.RefreshUrlsFunc) (written int64, err error) {
	f := &chunkFetch{
		writer: writer, jwt: jwt, cipherKey: cipherKey, isGzipped: isGzipped,
		isFullChunk: isFullChunk, offset: offset, size: size,
		rangeable: cipherKey == nil && !isGzipped && size > 0 && !isFullChunk,
	}
	if buffer, ok := writer.(*bytes.Buffer); ok {
		f.buffer, f.bufferStart = buffer, buffer.Len()
	}
	util_http.EarnChunkReadHedge()

	var refreshed bool
	backoff := util.NewRetryBackoff()
	for backoff.Retrying() {
		select {
		case <-ctx.Done():
			return f.written, ctx.Err()
		default:
		}
		if len(urlStrings) == 0 {
			return f.written, fmt.Errorf("no locations for chunk")
		}

		pass := f.pass(ctx, util_http.ReachableFirst(urlStrings))
		err = pass.err
		if f.writeErr != nil {
			return f.written, &chunkWriteError{f.writeErr}
		}
		if err == nil {
			if pass.failed && refreshUrls != nil && !refreshed {
				refreshUrls()
			}
			return f.written, nil
		}
		if ctx.Err() != nil {
			return f.written, ctx.Err()
		}
		if !pass.retryable {
			return f.written, err
		}
		if refreshUrls != nil && !refreshed {
			refreshed = true
			if fresh := refreshUrls(); len(fresh) > 0 && !util_http.SameUrls(urlStrings, fresh) {
				urlStrings = fresh
				continue
			}
		}
		// Exhausting the replica list is not exhaustion of the retry budget:
		// transient failures must also retry when there is only one volume.
		// A missing chunk can exist on another location, but repeatedly
		// asking an unchanged 404 source is not transient I/O.
		if !pass.retrySameVolume {
			return f.written, err
		}
		// Under a mount's -retryTimeLimit the wait honors the server's
		// Retry-After; without one, give up before a wait no attempt follows.
		waitTime, ok := backoff.Next(err)
		if !ok || !backoff.Retrying() {
			return f.written, err
		}
		glog.V(0).InfofCtx(ctx, "retry reading in %v", waitTime)
		timer := time.NewTimer(waitTime)
		select {
		case <-ctx.Done():
			timer.Stop()
			return f.written, ctx.Err()
		case <-timer.C:
		}
	}
	return f.written, err
}

// chunkFetch is one chunk read, possibly spread over several requests.
type chunkFetch struct {
	writer      io.Writer
	jwt         func() string
	cipherKey   []byte
	isGzipped   bool
	isFullChunk bool
	offset      int64
	size        int // expected bytes, or 0 when unknown
	// rangeable reads resume with a range request for what is missing; the
	// others are read again from the start and checked against what was written.
	rangeable bool
	hedges    int
	// buffer, when writer is one, restarts with every request
	buffer      *bytes.Buffer
	bufferStart int

	mu       sync.Mutex // serializes writes and the fields below
	written  int64
	crc      uint32 // of the written bytes
	lastURL  string // the location the last written bytes came from
	writeErr error
	writing  atomic.Bool
	requests []*chunkRequest
}

// chunkRequest is one request of a chunkFetch.
type chunkRequest struct {
	url       string
	hedge     bool
	started   time.Time
	progress  util_http.ChunkProgress
	lastWrite atomic.Int64 // unix nanoseconds the last write ended
	cancel    context.CancelFunc
	// guarded by chunkFetch.mu
	from      int64  // bytes of the chunk read this request started at
	pos       int64  // bytes of the chunk read this request has delivered up to
	crc       uint32 // of its data before pos, when it started at 0
	delivered bool   // it moved the stream forward
	differs   bool   // its data before what the stream had is not the same
	dropped   bool
	finished  bool
}

// quietSince is when the request last showed life; time spent waiting on the
// writer is not the location's fault.
func (r *chunkRequest) quietSince() time.Time {
	t := r.started
	if a := r.progress.LastArrival(); a.After(t) {
		t = a
	}
	if w := time.Unix(0, r.lastWrite.Load()); w.After(t) {
		t = w
	}
	return t
}

// deliver writes the part of data, at pos of the chunk read, that the stream
// has not had yet.
func (f *chunkFetch) deliver(r *chunkRequest, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	// a request behind a restarted buffer has lost its place
	if r.dropped || r.differs || f.writeErr != nil || r.pos > f.written {
		return errAttemptDropped
	}
	if r.from == 0 {
		// the data the stream already had must be the same
		if again := min(f.written-r.pos, int64(len(data))); again > 0 {
			r.crc = crc32.Update(r.crc, castagnoli, data[:again])
			r.pos += again
			data = data[again:]
			if r.pos == f.written && r.crc != f.crc {
				r.differs = true
				r.cancel()
				return errAttemptDiffers
			}
		}
	}
	end := r.pos + int64(len(data))
	if end > f.written {
		if !r.delivered {
			r.delivered = true
			// another request that delivered before this one took over is
			// the one that went quiet
			for _, other := range f.requests {
				if other != r && other.delivered && !other.dropped {
					other.dropped = true
					other.cancel()
				}
			}
		}
		missing := data[f.written-r.pos:]
		f.writing.Store(true)
		n, err := f.writer.Write(missing)
		f.writing.Store(false)
		r.lastWrite.Store(time.Now().UnixNano())
		f.written += int64(n)
		f.crc = crc32.Update(f.crc, castagnoli, missing[:n])
		f.lastURL = r.url
		if r.from == 0 {
			r.crc = f.crc
		}
		if err == nil && n != len(missing) {
			err = io.ErrShortWrite
		}
		if err != nil {
			f.writeErr = err
			return err
		}
	}
	r.pos = end
	return nil
}

func (f *chunkFetch) start(ctx context.Context, url string, hedge bool, results chan<- chunkResult) *chunkRequest {
	reqCtx, cancel := context.WithCancel(ctx)
	r := &chunkRequest{url: url, hedge: hedge, started: time.Now(), cancel: cancel}
	f.mu.Lock()
	from := f.written
	if f.buffer != nil {
		f.buffer.Truncate(f.bufferStart)
		f.written, f.crc, from = 0, 0, 0
	} else if !f.rangeable {
		from = 0
	}
	r.from, r.pos = from, from
	f.requests = append(f.requests, r)
	f.mu.Unlock()

	offset, size, isFullChunk := f.offset, f.size, f.isFullChunk
	if from > 0 {
		offset, size, isFullChunk = offset+from, size-int(from), false
	}
	go func() {
		defer cancel()
		retryable, err := util_http.ReadUrlAsStreamWithProgress(reqCtx, util_http.AppendQueryParameter(url, "readDeleted", "true"), f.jwt(),
			f.cipherKey, f.isGzipped, isFullChunk, offset, size, func(data []byte) error { return f.deliver(r, data) }, &r.progress)
		results <- chunkResult{request: r, retryable: retryable, err: err}
	}()
	return r
}

type chunkResult struct {
	request   *chunkRequest
	retryable bool
	err       error
}

type chunkPass struct {
	failed          bool // a location failed, so the location list may be stale
	retryable       bool
	retrySameVolume bool
	err             error
}

// pass asks urls in order, moving on when one fails or, within the hedge
// budget, goes quiet, until a request completes the chunk or every location
// failed.
func (f *chunkFetch) pass(ctx context.Context, urls []string) (p chunkPass) {
	results := make(chan chunkResult, len(urls)+util_http.MaxChunkReadHedges)
	var (
		running    int
		next       int
		stopAsking bool
		noHedgeTil time.Time // no budget was left for a hedge, look again then
		finalErr   error
		otherErr   error // a location failed other than with a 404
		disputed   error // a location had other data than what was written
	)
	defer func() {
		f.mu.Lock()
		if p.err == nil {
			// The chunk is here. A location that has not even answered by now
			// is tried last for a while, like one that cannot be reached, and
			// the location list it came from may be stale. A request asked
			// again where the server answered is only waiting for a connection.
			answered := make(map[string]bool, len(f.requests))
			for _, r := range f.requests {
				if r.progress.Answered() {
					answered[r.url] = true
				}
			}
			for _, r := range f.requests {
				if !r.finished && !answered[r.url] && time.Since(r.started) >= streamHedgeAnswerDelay {
					util_http.RecordNoAnswer(r.url)
					p.failed = true
				}
			}
		}
		for _, r := range f.requests {
			if !r.finished {
				r.dropped = true
				r.cancel()
			}
		}
		f.requests = f.requests[:0]
		f.mu.Unlock()
	}()

	askNext := func() {
		if !stopAsking && next < len(urls) {
			f.start(ctx, urls[next], false, results)
			next++
			running++
		}
	}
	// hedgeAt is when every live request will have been quiet too long.
	hedgeAt := func() (at time.Time, stuck *chunkRequest) {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, r := range f.requests {
			if r.finished || r.dropped {
				continue
			}
			limit := streamHedgeAnswerDelay
			if r.progress.Answered() {
				limit = streamHedgeStallDelay
				if stuck == nil || r.quietSince().Before(stuck.quietSince()) {
					stuck = r
				}
			}
			if t := r.quietSince().Add(limit); t.After(at) {
				at = t
			}
		}
		return at, stuck
	}

	// leavesUnanswering reports whether the read has only asked servers that
	// did not answer other reads either, unlike the one at url. A read that
	// starts now asks url first (see ReachableFirst), so this one may as well,
	// on no budget: all the reads that wait for a server when it hangs are more
	// than a budget holds, and no other reads fill it once every reader waits.
	leavesUnanswering := func(url string) bool {
		if util_http.IsUnanswering(url) {
			return false
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, r := range f.requests {
			if !r.finished && !r.dropped && !util_http.IsUnanswering(r.url) {
				return false
			}
		}
		return true
	}

	askNext()
	timer := time.NewTimer(streamHedgeAnswerDelay)
	defer timer.Stop()
	for running > 0 {
		var hedge <-chan time.Time
		// No location is left that could settle which data is right, so the
		// last one is not waited for without end, nor asked again.
		lastWait := disputed != nil && next >= len(urls)
		if lastWait {
			if at, _ := hedgeAt(); !at.IsZero() {
				wait := time.Until(at.Add(disputedPatience * streamHedgeStallDelay))
				if wait < time.Millisecond {
					wait = time.Millisecond
				}
				timer.Reset(wait)
				hedge = timer.C
			}
		} else if !stopAsking && f.hedges < util_http.MaxChunkReadHedges {
			at, _ := hedgeAt()
			// a request that answers meanwhile may only be quiet for the
			// stall delay from then on: look again by then
			wait := time.Until(at)
			if wait > streamHedgeStallDelay {
				wait = streamHedgeStallDelay
			}
			if untilBudget := time.Until(noHedgeTil); wait < untilBudget {
				wait = untilBudget
			}
			if wait < time.Millisecond {
				wait = time.Millisecond
			}
			timer.Reset(wait)
			hedge = timer.C
		}
		select {
		case <-ctx.Done():
			p.err = ctx.Err()
			return p
		case <-hedge:
			at, stuck := hedgeAt()
			if lastWait {
				if f.writing.Load() || at.IsZero() || time.Now().Before(at.Add(disputedPatience*streamHedgeStallDelay)) {
					continue
				}
				f.mu.Lock()
				util_http.RecordDamaged(f.lastURL)
				f.mu.Unlock()
				p.failed = true
				p.err, p.retryable = disputed, true
				return p
			}
			if f.writing.Load() || time.Now().Before(at) {
				continue
			}
			var url string
			unasked := next < len(urls)
			if unasked {
				// other reads may have found out since which servers do not answer
				urls = append(urls[:next:next], util_http.ReachableFirst(urls[next:])...)
				url = urls[next]
			} else if stuck != nil {
				// that server answered: only its connection is stuck
				url = stuck.url
			} else {
				continue
			}
			if free := unasked && leavesUnanswering(url); !free && !util_http.SpendChunkReadHedge() {
				noHedgeTil = time.Now().Add(streamHedgeAnswerDelay)
				continue
			}
			if unasked {
				next++
			}
			f.hedges++
			glog.V(1).InfofCtx(ctx, "chunk read went quiet, asking %s as well", url)
			f.start(ctx, url, true, results)
			running++
		case res := <-results:
			running--
			f.mu.Lock()
			res.request.finished = true
			dropped, differs, written := res.request.dropped, res.request.differs, f.written
			writeErr := f.writeErr
			if res.err == nil && !dropped && !differs {
				if f.isFullChunk {
					// a range is right when its own blocks are
					util_http.ClearDamaged(res.request.url, res.request.started)
				}
				for _, r := range f.requests {
					if r.differs {
						util_http.RecordDamaged(r.url)
					}
				}
			}
			f.mu.Unlock()
			if writeErr != nil {
				p.err = writeErr
				return p
			}
			if dropped {
				continue
			}
			if differs {
				disputed = fmt.Errorf("%s has other data than the %d bytes that were passed on", res.request.url, written)
				otherErr = disputed
				p.failed = true
				p.err, p.retryable = disputed, true
				glog.V(0).InfofCtx(ctx, "read %s failed, err: %v", res.request.url, disputed)
				askNext()
				continue
			}
			if res.err == nil {
				return chunkPass{failed: p.failed}
			}
			if !res.retryable {
				if res.request.hedge && errors.Is(res.err, util_http.ErrTooManyRequests) {
					// that server is busy; another location may still serve it
					otherErr = res.err
					askNext()
					continue
				}
				if finalErr == nil {
					finalErr = res.err
				}
				stopAsking = true
				continue
			}
			p.failed = true
			p.err, p.retryable = res.err, true
			if !errors.Is(res.err, util_http.ErrNotFound) {
				otherErr = res.err
				p.retrySameVolume = true
			}
			glog.V(0).InfofCtx(ctx, "read %s failed, err: %v", res.request.url, res.err)
			askNext()
		}
	}
	if disputed != nil {
		f.mu.Lock()
		util_http.RecordDamaged(f.lastURL)
		f.mu.Unlock()
		// Asking the same copies again cannot settle which data is right.
		p.err, p.retrySameVolume = disputed, false
	}
	if finalErr != nil {
		p.err, p.retryable = finalErr, false
		return p
	}
	// a 404 from one location while another failed differently does not
	// mean the chunk is gone
	p.err = util_http.NotFoundEverywhere(p.err, otherErr)
	return p
}

// chunkWriteError distinguishes a broken destination from a retryable upstream
// failure. Re-reading a replica cannot repair a disconnected client or full disk.
type chunkWriteError struct{ error }

func (e *chunkWriteError) Unwrap() error { return e.error }

func isChunkWriteError(err error) bool {
	var writeErr *chunkWriteError
	return errors.As(err, &writeErr)
}
