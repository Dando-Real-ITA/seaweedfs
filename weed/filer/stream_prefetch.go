package filer

import (
	"context"
	"io"
	"sync"

	"github.com/seaweedfs/seaweedfs/weed/util/mem"
)

// StreamPrefetchAhead is how many chunk views a filer or S3 GET that reads the
// volume servers directly keeps in flight, the one being written included.
const StreamPrefetchAhead = 4

// streamPrefetchMaxBytesAhead caps what an early request waits behind: a view
// is asked for early only while the views before it, still to be written, are
// no larger than this, so 250 MiB chunks still keep StreamPrefetchAhead views
// in flight. A request waiting on its pipe holds no data but keeps its connection
// idle, and a volume server ends a connection idle for -idleTimeout (30s by
// default); the request then resumes with a range read. Tests lower it.
var streamPrefetchMaxBytesAhead int64 = 1024 << 20

// chunkFetchFunc binds the read of cv, as fetchChunkDataWithRetry does it, to
// what the stream knows of cv now; the read may then run on another goroutine.
type chunkFetchFunc func(cv *ChunkView) func(ctx context.Context, w io.Writer) (int64, error)

// chunkPrefetcher starts the reads of the views after the one being written,
// each streaming through an io.Pipe, so the volume servers' latency overlaps
// the writing of earlier views. A pipe holds no data: a read that gets ahead
// waits on its pipe, which fetchChunkDataWithRetry does not count as its
// location going quiet. Only the goroutine writing the stream may use it.
type chunkPrefetcher struct {
	ctx    context.Context
	cancel context.CancelFunc
	ahead  int
	fetch  chunkFetchFunc
	// eligible says whether a view may be read early; nil allows every view.
	eligible func(cv *ChunkView) bool
	pending  map[*ChunkView]*prefetchedChunk
	wg       sync.WaitGroup
}

type prefetchedChunk struct {
	reader  *io.PipeReader
	done    chan struct{}
	written int64
	err     error
}

// newChunkPrefetcher returns nil when ahead allows no early read.
func newChunkPrefetcher(ctx context.Context, ahead int, fetch chunkFetchFunc, eligible func(cv *ChunkView) bool) *chunkPrefetcher {
	if ahead <= 1 {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	return &chunkPrefetcher{ctx: ctx, cancel: cancel, ahead: ahead, fetch: fetch, eligible: eligible, pending: make(map[*ChunkView]*prefetchedChunk)}
}

// advance starts the reads of up to ahead-1 views after x, the view about to
// be written, within streamPrefetchMaxBytesAhead.
func (p *chunkPrefetcher) advance(x *Interval[*ChunkView]) {
	if p == nil || x == nil {
		return
	}
	bytesBefore := int64(x.Value.ViewSize)
	for y, n := x.Next, 1; y != nil && n < p.ahead; y, n = y.Next, n+1 {
		if bytesBefore > streamPrefetchMaxBytesAhead {
			return
		}
		cv := y.Value
		if p.pending[cv] == nil && (p.eligible == nil || p.eligible(cv)) {
			p.start(cv)
		}
		bytesBefore += int64(cv.ViewSize)
	}
}

func (p *chunkPrefetcher) start(cv *ChunkView) {
	read := p.fetch(cv)
	pr, pw := io.Pipe()
	c := &prefetchedChunk{reader: pr, done: make(chan struct{})}
	p.pending[cv] = c
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer close(c.done)
		c.written, c.err = read(p.ctx, pw)
		if c.err != nil {
			pw.CloseWithError(c.err)
		} else {
			pw.Close()
		}
	}()
}

// started reports whether cv is being read early.
func (p *chunkPrefetcher) started(cv *ChunkView) bool {
	return p != nil && p.pending[cv] != nil
}

// write writes cv to w from its early read if one was started, and reads it
// now otherwise.
func (p *chunkPrefetcher) write(ctx context.Context, w io.Writer, cv *ChunkView, fetch chunkFetchFunc) (int64, error) {
	var c *prefetchedChunk
	if p != nil {
		c = p.pending[cv]
		delete(p.pending, cv)
	}
	if c == nil {
		return fetch(cv)(ctx, w)
	}
	buf := mem.Allocate(256 * 1024)
	defer mem.Free(buf)
	cw := &cacheCopyWriter{Writer: w}
	n, err := io.CopyBuffer(cw, c.reader, buf)
	c.reader.Close()
	<-c.done
	if cw.err != nil {
		return n, &chunkWriteError{cw.err}
	}
	if err == nil {
		err = c.err
	}
	return n, err
}

// close stops the reads still pending and waits for them.
func (p *chunkPrefetcher) close() {
	if p == nil {
		return
	}
	p.cancel()
	for cv, c := range p.pending {
		c.reader.Close()
		delete(p.pending, cv)
	}
	p.wg.Wait()
}
