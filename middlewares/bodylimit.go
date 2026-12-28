package middlewares

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urfave/negroni/v3"
	"golang.org/x/sync/semaphore"

	"github.com/prest/prest/v2/config"
	"github.com/prest/prest/v2/requestbudget"
)

const (
	bodyLimitAlign       = 4 << 10
	bodyLimitSegmentSize = 64 << 10
	bodyLimitSegmentHead = 24
	bodyLimitFirstList   = 4
	bodyLimitPageLimit   = 32 << 10
	bodyLimitPageSize    = 8 << 10
	bodyLimitMallocHead  = 8
	bodyLimitWritePiece  = 32 << 10
	bodyLimitBudgetWait  = time.Second
)

var errBodyAfterHandler = errors.New("request body read after the handler returned")

type bodyLimit struct {
	maxBody     int64
	maxInflight int64
	stall       time.Duration
	minRate     float64
	wait        time.Duration
	sem         *semaphore.Weighted
	inflight    atomic.Int64
	onWait      func()
	setDeadline func(*http.ResponseController, time.Time) error
}

type bodyRefusal struct {
	status  int
	message string
	err     error
}

type bodyState struct {
	limit    *bodyLimit
	src      io.ReadCloser
	ctx      context.Context
	hint     int64
	readMu   sync.Mutex
	reader   segmentReader
	loaded   bool
	probe    [1]byte
	slots    [bodyLimitFirstList][]byte
	markMu   sync.Mutex
	mark     int64
	stackMu  sync.Mutex
	stack    int64
	mu       sync.Mutex
	charge   int64
	waited   time.Duration
	ever     bool
	ref      *bodyRefusal
	done     bool
	filled   bool
	pending  int64
	reserved int64
	capped   bool
	keepCap  int64
}

type lazyBody struct {
	st *bodyState
}

type segmentReader struct {
	segs [][]byte
	left int
}

type segmentFill struct {
	segs  [][]byte
	cur   []byte
	total int64
}

type bodyLimitWriter struct {
	negroni.ResponseWriter
	st      *bodyState
	rc      *http.ResponseController
	before  http.Header
	http1   bool
	active  time.Duration
	written int64
	failed  error
}

func BodyLimit(maxBody, maxInflight int64, stall time.Duration) negroni.Handler {
	return newBodyLimit(maxBody, maxInflight, stall)
}

func newBodyLimit(maxBody, maxInflight int64, stall time.Duration) *bodyLimit {
	if maxBody <= 0 {
		maxBody = config.DefaultHTTPMaxBodyBytes
	}
	if maxInflight <= 0 {
		maxInflight = config.DefaultHTTPMaxInflightBodyBytes
	}
	if stall <= 0 {
		stall = time.Duration(config.DefaultHTTPReadTimeout) * time.Second
	}
	maxInflight = max(maxInflight, maxBody+fillOverhead(maxBody))
	return &bodyLimit{
		maxBody:     maxBody,
		maxInflight: maxInflight,
		stall:       stall,
		minRate:     float64(maxBody) / stall.Seconds(),
		wait:        bodyLimitBudgetWait,
		sem:         semaphore.NewWeighted(maxInflight),
		setDeadline: (*http.ResponseController).SetWriteDeadline,
	}
}

func (b *bodyLimit) ServeHTTP(rw http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
	http1 := r.ProtoMajor == 1
	if http1 {
		_ = http.NewResponseController(rw).SetWriteDeadline(time.Time{})
	}
	if r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0 {
		next(rw, r)
		return
	}
	nrw, ok := rw.(negroni.ResponseWriter)
	if !ok {
		nrw = negroni.NewResponseWriter(rw)
	}
	if r.ContentLength > b.maxBody {
		writeBodyRefusal(nrw, nil, b.tooLarge(), http1)
		_ = b.setDeadline(http.NewResponseController(nrw), time.Now().Add(b.stall))
		return
	}
	st := &bodyState{limit: b, src: r.Body, ctx: r.Context(), hint: r.ContentLength}
	w := &bodyLimitWriter{
		ResponseWriter: nrw,
		st:             st,
		rc:             http.NewResponseController(nrw),
		before:         nrw.Header().Clone(),
		http1:          http1,
	}
	r = r.WithContext(requestbudget.With(r.Context(), st))
	r.Body = &lazyBody{st: st}
	defer w.finish()
	next(w, r)
	w.refuse()
}

func (b *bodyLimit) tooLarge() *bodyRefusal {
	return &bodyRefusal{
		status:  http.StatusRequestEntityTooLarge,
		message: fmt.Sprintf("request body exceeds the limit of %d bytes", b.maxBody),
		err:     &http.MaxBytesError{Limit: b.maxBody},
	}
}

func (b *bodyLimit) release(n int64) {
	if n > 0 {
		b.inflight.Add(-n)
		b.sem.Release(n)
	}
}

func readRefusal(err error) *bodyRefusal {
	var ne net.Error
	if errors.Is(err, os.ErrDeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return &bodyRefusal{status: http.StatusRequestTimeout, message: "request body read timed out", err: err}
	}
	return &bodyRefusal{status: http.StatusBadRequest, message: "could not read request body", err: err}
}

func processRefusal() *bodyRefusal {
	return &bodyRefusal{
		status:  http.StatusRequestEntityTooLarge,
		message: "request body is too large to process",
		err:     errors.New("request body is too large to process"),
	}
}

func busyRefusal() *bodyRefusal {
	return &bodyRefusal{
		status:  http.StatusServiceUnavailable,
		message: "server is busy, retry later",
		err:     errors.New("request body budget exhausted"),
	}
}

func (l *lazyBody) Read(p []byte) (int, error) {
	st := l.st
	st.readMu.Lock()
	defer st.readMu.Unlock()
	if ref := st.refusal(); ref != nil {
		return 0, ref.err
	}
	if !st.loaded {
		if ref := st.fill(); ref != nil {
			return 0, ref.err
		}
	}
	return st.reader.Read(p)
}

func (l *lazyBody) Len() int {
	st := l.st
	st.readMu.Lock()
	defer st.readMu.Unlock()
	if st.refusal() != nil {
		return 0
	}
	if !st.loaded && st.fill() != nil {
		return 0
	}
	return st.reader.Len()
}

func (l *lazyBody) Close() error {
	return l.st.src.Close()
}

func (s *segmentReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if s.left == 0 {
		return 0, io.EOF
	}
	read := 0
	for read < len(p) && len(s.segs) > 0 {
		n := copy(p[read:], s.segs[0])
		read += n
		s.segs[0] = s.segs[0][n:]
		if len(s.segs[0]) == 0 {
			s.segs[0] = nil
			s.segs = s.segs[1:]
		}
	}
	s.left -= read
	return read, nil
}

func (s *segmentReader) Len() int {
	return s.left
}

func (st *bodyState) refusal() *bodyRefusal {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.ref
}

func (st *bodyState) charged() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.charge > 0
}

func (st *bodyState) fill() *bodyRefusal {
	f := &segmentFill{segs: st.slots[:0]}
	for {
		var n int
		var err error
		if len(f.cur) == cap(f.cur) {
			n, err = st.src.Read(st.probe[:])
			if n > 0 {
				if ref := st.nextSegment(f); ref != nil {
					return ref
				}
				f.cur = append(f.cur, st.probe[0])
			}
		} else {
			n, err = st.src.Read(f.cur[len(f.cur):cap(f.cur)])
			f.cur = f.cur[:len(f.cur)+n]
		}
		f.total += int64(n)
		if err == io.EOF {
			break
		}
		if err != nil {
			return st.refuse(readRefusal(err))
		}
	}
	if len(f.cur) > 0 {
		f.segs = append(f.segs, f.cur)
	}
	st.mu.Lock()
	st.filled = true
	pending := st.pending
	st.pending = 0
	st.mu.Unlock()
	if pending > 0 {
		if st.Charge(pending) != nil {
			return st.refusal()
		}
		st.addReserved(pending)
	}
	st.reader = segmentReader{segs: f.segs, left: int(f.total)}
	st.loaded = true
	return nil
}

func listAlloc(entries int) int64 {
	return segmentAlloc(int64(entries)*bodyLimitSegmentHead + bodyLimitMallocHead)
}

func fillOverhead(maxBody int64) int64 {
	var charged int64
	segments := 0
	for total := int64(0); total < maxBody; segments++ {
		size := min(bodyLimitSegmentSize, maxBody-total)
		charged += segmentAlloc(size)
		total += size
	}
	for entries := bodyLimitFirstList; entries < segments; {
		entries *= 2
		charged += listAlloc(entries)
	}
	return charged - maxBody
}

func segmentAlloc(size int64) int64 {
	switch {
	case size <= bodyLimitAlign:
		alloc := int64(16)
		for alloc < size {
			alloc *= 2
		}
		return alloc
	case size <= bodyLimitPageLimit:
		return (size + bodyLimitAlign - 1) / bodyLimitAlign * bodyLimitAlign
	default:
		return (size + bodyLimitPageSize - 1) / bodyLimitPageSize * bodyLimitPageSize
	}
}

func (st *bodyState) nextSegment(f *segmentFill) *bodyRefusal {
	maxBody := st.limit.maxBody
	if f.total >= maxBody {
		return st.refuse(st.limit.tooLarge())
	}
	size := min(bodyLimitSegmentSize, maxBody-f.total)
	if st.hint > f.total {
		size = min(size, st.hint-f.total)
	}
	list := 0
	if len(f.cur) > 0 && len(f.segs)+2 > cap(f.segs) {
		list = 2 * cap(f.segs)
	}
	alloc := segmentAlloc(size)
	charge := alloc
	if list > 0 {
		charge += listAlloc(list)
	}
	if ref := st.take(charge); ref != nil {
		return ref
	}
	if list > 0 {
		grown := make([][]byte, len(f.segs), list)
		copy(grown, f.segs)
		f.segs = grown
	}
	if len(f.cur) > 0 {
		f.segs = append(f.segs, f.cur)
	}
	f.cur = make([]byte, 0, alloc)[:0:size]
	return nil
}

func (st *bodyState) take(n int64) *bodyRefusal {
	b := st.limit
	if ref := st.refusal(); ref != nil {
		return ref
	}
	if !b.sem.TryAcquire(n) {
		if b.onWait != nil {
			b.onWait()
		}
		if err := st.acquire(n); err != nil {
			return st.refuse(busyRefusal())
		}
	}
	st.mu.Lock()
	if st.ref != nil {
		ref := st.ref
		st.mu.Unlock()
		b.sem.Release(n)
		return ref
	}
	if st.done {
		st.mu.Unlock()
		b.sem.Release(n)
		return st.refuse(readRefusal(errBodyAfterHandler))
	}
	b.inflight.Add(n)
	st.charge += n
	st.ever = true
	st.mu.Unlock()
	return nil
}

func (st *bodyState) Charge(n int64) error {
	if n <= 0 {
		return nil
	}
	st.mu.Lock()
	refused := st.ref != nil
	over := st.charge+n > st.limit.maxInflight
	st.mu.Unlock()
	if refused {
		return requestbudget.ErrExhausted
	}
	if over {
		st.refuse(processRefusal())
		return requestbudget.ErrExhausted
	}
	if st.take(n) != nil {
		return requestbudget.ErrExhausted
	}
	return nil
}

func (st *bodyState) ChargeTransient(n int64) error {
	st.markMu.Lock()
	defer st.markMu.Unlock()
	if st.refusal() != nil {
		return requestbudget.ErrExhausted
	}
	if n <= st.mark {
		return nil
	}
	if err := st.Charge(n - st.mark); err != nil {
		return err
	}
	st.mark = n
	return nil
}

func (st *bodyState) ChargeStack(n int64) error {
	st.stackMu.Lock()
	defer st.stackMu.Unlock()
	if st.refusal() != nil {
		return requestbudget.ErrExhausted
	}
	if n <= st.stack {
		return nil
	}
	if err := st.Charge(n - st.stack); err != nil {
		return err
	}
	st.stack = n
	return nil
}

func (st *bodyState) stackCharged() bool {
	st.stackMu.Lock()
	defer st.stackMu.Unlock()
	return st.stack > 0
}

func (st *bodyState) ReserveAfterBody(n int64) {
	if n <= 0 {
		return
	}
	st.mu.Lock()
	if st.ref != nil || st.done {
		st.mu.Unlock()
		return
	}
	if !st.filled {
		st.pending += n
		st.mu.Unlock()
		return
	}
	st.mu.Unlock()
	if st.Charge(n) == nil {
		st.addReserved(n)
	}
}

func (st *bodyState) addReserved(n int64) {
	st.mu.Lock()
	if st.ref != nil || st.done {
		st.mu.Unlock()
		return
	}
	st.reserved += n
	var excess int64
	if st.capped && st.reserved > st.keepCap {
		excess = st.reserved - st.keepCap
		st.reserved = st.keepCap
		st.charge -= excess
	}
	st.mu.Unlock()
	st.limit.release(excess)
}

func (st *bodyState) ReleaseReserve(keep int64) {
	keep = max(keep, 0)
	st.mu.Lock()
	if st.ref != nil || st.done {
		st.mu.Unlock()
		return
	}
	if !st.capped || keep < st.keepCap {
		st.capped = true
		st.keepCap = keep
	}
	st.pending = min(st.pending, st.keepCap)
	var d int64
	if st.reserved > st.keepCap {
		d = st.reserved - st.keepCap
		st.reserved = st.keepCap
		st.charge -= d
	}
	st.mu.Unlock()
	st.limit.release(d)
}

func (st *bodyState) acquire(n int64) error {
	st.mu.Lock()
	remaining := st.limit.wait - st.waited
	st.mu.Unlock()
	if remaining <= 0 {
		return context.DeadlineExceeded
	}
	ctx, cancel := context.WithTimeout(st.ctx, remaining)
	defer cancel()
	start := time.Now()
	err := st.limit.sem.Acquire(ctx, n)
	st.mu.Lock()
	st.waited += time.Since(start)
	st.mu.Unlock()
	return err
}

func (st *bodyState) refuse(ref *bodyRefusal) *bodyRefusal {
	st.mu.Lock()
	if st.ref == nil {
		st.ref = ref
	}
	ref = st.ref
	held := st.charge
	st.charge = 0
	st.mu.Unlock()
	st.limit.release(held)
	return ref
}

func (w *bodyLimitWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *bodyLimitWriter) refuse() *bodyRefusal {
	ref := w.st.refusal()
	if ref != nil && !w.ResponseWriter.Written() {
		writeBodyRefusal(w.ResponseWriter, w.before, ref, w.http1)
	}
	return ref
}

func (w *bodyLimitWriter) closeIfStacked() {
	if w.http1 && !w.ResponseWriter.Written() && w.st.stackCharged() {
		w.ResponseWriter.Header().Set("Connection", "close")
	}
}

func (w *bodyLimitWriter) WriteHeader(code int) {
	if w.refuse() != nil {
		return
	}
	w.closeIfStacked()
	w.ResponseWriter.WriteHeader(code)
}

func (w *bodyLimitWriter) Write(p []byte) (int, error) {
	if ref := w.refuse(); ref != nil {
		return 0, ref.err
	}
	if w.failed != nil {
		return 0, w.failed
	}
	w.closeIfStacked()
	if !w.st.charged() {
		return w.ResponseWriter.Write(p)
	}
	written := 0
	for len(p) > 0 {
		piece := p[:min(len(p), bodyLimitWritePiece)]
		n, err := w.timed(len(piece), func() (int, error) { return w.ResponseWriter.Write(piece) })
		written += n
		if err != nil {
			return written, err
		}
		p = p[n:]
	}
	return written, nil
}

func (w *bodyLimitWriter) Flush() {
	if w.refuse() != nil || w.failed != nil {
		return
	}
	w.closeIfStacked()
	if !w.st.charged() {
		_ = w.rc.Flush()
		return
	}
	_, _ = w.timed(0, func() (int, error) { return 0, w.rc.Flush() })
}

func (w *bodyLimitWriter) timed(size int, op func() (int, error)) (int, error) {
	b := w.st.limit
	allow := b.stall.Seconds() + float64(w.written+int64(size))/b.minRate - w.active.Seconds()
	if allow <= 0 {
		return 0, w.fail()
	}
	limit := b.stall
	if allow < b.stall.Seconds() {
		limit = time.Duration(allow * float64(time.Second))
	}
	start := time.Now()
	_ = b.setDeadline(w.rc, start.Add(limit))
	n, err := op()
	w.disarm()
	w.active += time.Since(start)
	w.written += int64(n)
	return n, err
}

func (w *bodyLimitWriter) fail() error {
	w.failed = os.ErrDeadlineExceeded
	_ = w.st.limit.setDeadline(w.rc, time.Unix(1, 0))
	return w.failed
}

func (w *bodyLimitWriter) disarm() {
	_ = w.st.limit.setDeadline(w.rc, time.Time{})
}

func (w *bodyLimitWriter) finish() {
	st := w.st
	st.mu.Lock()
	tail := st.ever || st.ref != nil
	st.mu.Unlock()
	w.closeIfStacked()
	if tail && w.failed == nil {
		if w.ResponseWriter.Written() {
			_, _ = w.timed(0, func() (int, error) { return 0, w.rc.Flush() })
		}
		if w.failed == nil {
			_ = st.limit.setDeadline(w.rc, time.Now().Add(st.limit.stall))
		}
	}
	st.mu.Lock()
	st.done = true
	held := st.charge
	st.charge = 0
	st.mu.Unlock()
	st.limit.release(held)
}

func writeBodyRefusal(w negroni.ResponseWriter, before http.Header, ref *bodyRefusal, http1 bool) {
	h := w.Header()
	if before != nil {
		clear(h)
		maps.Copy(h, before)
	}
	if http1 {
		h.Set("Connection", "close")
	}
	if ref.status == http.StatusServiceUnavailable {
		h.Set("Retry-After", "1")
	}
	encoded, _ := json.Marshal(ref.message)
	http.Error(w, fmt.Sprintf(`{"error":%s}`, encoded), ref.status)
}
