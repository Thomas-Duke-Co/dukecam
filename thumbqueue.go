package main

import (
	"context"
	"log"
	"os"
	"sync"
	"time"
)

// ─── Thumbnail Queue ─────────────────────────────────────────────

// Thumbnail rendering is the expensive half of an upload (decoding a 24 MP JPEG
// and a Lanczos fit), so it runs here, off the request path.
//
// Jobs carry file paths, not image bytes: the original is already on disk, and
// holding every queued upload in memory (up to 256 x 50 MB) is what used to make
// memory unbounded. When the queue is full a job is dropped rather than rendered
// on the request goroutine; the periodic backfill re-creates any thumbnail that
// is missing, including ones lost to a restart.

type thumbJob struct {
	src      string // original image on disk
	dst      string // thumbnail path
	rotation int    // user rotation, clockwise degrees
}

// ThumbQueue renders thumbnails on a small, bounded worker pool.
type ThumbQueue struct {
	jobs    chan thumbJob
	wg      sync.WaitGroup
	mu      sync.Mutex
	pending map[string]bool // dst paths queued or rendering (dedupes backfill vs upload)
	closed  bool
	ctx     context.Context
	cancel  context.CancelFunc
}

// NewThumbQueue starts workers goroutines draining a buffered queue.
func NewThumbQueue(workers, depth int) *ThumbQueue {
	if workers < 1 {
		workers = 1
	}
	if depth < 1 {
		depth = 1
	}
	ctx, cancel := context.WithCancel(context.Background())
	q := &ThumbQueue{jobs: make(chan thumbJob, depth), pending: map[string]bool{}, ctx: ctx, cancel: cancel}
	for i := 0; i < workers; i++ {
		q.wg.Add(1)
		go q.worker()
	}
	log.Printf("thumbnail queue started: workers=%d depth=%d", workers, depth)
	return q
}

func (q *ThumbQueue) worker() {
	defer q.wg.Done()
	for j := range q.jobs {
		q.render(j)
	}
}

func (q *ThumbQueue) render(j thumbJob) {
	defer func() {
		if r := recover(); r != nil { // a corrupt file must not kill the worker
			log.Printf("thumb render panic: src=%s: %v", j.src, r)
		}
		q.mu.Lock()
		delete(q.pending, j.dst)
		q.mu.Unlock()
	}()
	if _, err := os.Stat(j.src); err != nil {
		return // original gone (deleted, or its DB insert failed) — nothing to render
	}
	ctx, cancel := context.WithTimeout(q.ctx, 2*time.Minute)
	defer cancel()
	if err := renderThumbFile(ctx, j.src, j.dst, j.rotation); err != nil {
		log.Printf("thumb render error: src=%s err=%v", j.src, err)
	}
}

// Enqueue schedules a thumbnail render. It never blocks: if the queue is full
// the job is dropped and the backfill picks it up later.
func (q *ThumbQueue) Enqueue(src, dst string, rotation int) bool {
	if src == "" || dst == "" {
		return false
	}
	q.mu.Lock()
	if q.closed || q.pending[dst] {
		q.mu.Unlock()
		return false
	}
	q.pending[dst] = true
	q.mu.Unlock()

	select {
	case q.jobs <- thumbJob{src: src, dst: dst, rotation: rotation}:
		return true
	default:
		q.mu.Lock()
		delete(q.pending, dst)
		q.mu.Unlock()
		log.Printf("thumb queue full, deferring to backfill: %s", dst)
		return false
	}
}

// Shutdown stops accepting work and waits for queued renders until ctx ends.
// Anything not rendered by then is picked up by the next backfill.
func (q *ThumbQueue) Shutdown(ctx context.Context) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.closed = true
	close(q.jobs)
	q.mu.Unlock()

	done := make(chan struct{})
	go func() { q.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		q.cancel() // abort in-flight decodes waiting on the budget
		log.Printf("thumb queue: shutdown deadline reached, %d job(s) left for backfill", len(q.jobs))
	}
}
