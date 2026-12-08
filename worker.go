package main

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

const defaultWorkerIdleTimeout = 2 * time.Second

// workerPool reuses worker goroutines across requests to avoid per-request
// goroutine creation/teardown overhead.
//
// When maxWorkers > 0, concurrency is strictly bounded to maxWorkers and Submit
// applies backpressure until a worker becomes idle or ctx is canceled.
// When maxWorkers == 0, the pool grows elastically during bursts and reaps idle
// workers after idleTimeout so memory stays bounded.
type workerPool struct {
	maxWorkers  int
	idleTimeout time.Duration
	work        func(record bool)
	tasks       chan bool
	sem         chan struct{}
	stop        chan struct{}
	stopOnce    sync.Once
	wg          sync.WaitGroup // live worker goroutines
	taskWg      sync.WaitGroup // submitted tasks in flight
	spawned     atomic.Int64   // total workers spawned (diagnostics/tests)
}

func newWorkerPool(maxWorkers int, work func(record bool)) *workerPool {
	return newWorkerPoolWithIdle(maxWorkers, defaultWorkerIdleTimeout, work)
}

func newWorkerPoolWithIdle(maxWorkers int, idleTimeout time.Duration, work func(record bool)) *workerPool {
	if idleTimeout <= 0 {
		idleTimeout = defaultWorkerIdleTimeout
	}
	wp := &workerPool{
		maxWorkers:  maxWorkers,
		idleTimeout: idleTimeout,
		work:        work,
		tasks:       make(chan bool),
		stop:        make(chan struct{}),
	}
	if maxWorkers > 0 {
		wp.sem = make(chan struct{}, maxWorkers)
	}
	return wp
}

// Submit dispatches one task to an idle worker, spawning a new worker if
// needed and allowed by maxWorkers. Returns false if ctx is canceled before
// a bounded worker slot is available.
func (p *workerPool) Submit(ctx context.Context, record bool) bool {
	if ctx.Err() != nil {
		return false
	}
	p.taskWg.Add(1)

	// Fast path: hand off directly to an already-idle worker (0 goroutine churn).
	select {
	case p.tasks <- record:
		return true
	default:
	}

	if p.maxWorkers <= 0 {
		p.wg.Add(1)
		p.spawned.Add(1)
		go p.runElasticWorker(record)
		return true
	}

	// Bounded pool: spawn up to maxWorkers lazily.
	select {
	case p.sem <- struct{}{}:
		p.wg.Add(1)
		p.spawned.Add(1)
		go p.runBoundedWorker(record)
		return true
	default:
	}

	// All maxWorkers are busy: block until one frees up or ctx/pool stops.
	select {
	case p.tasks <- record:
		return true
	case <-ctx.Done():
		p.taskWg.Done()
		return false
	case <-p.stop:
		p.taskWg.Done()
		return false
	}
}

func (p *workerPool) runOne(record bool) {
	defer p.taskWg.Done()
	p.work(record)
}

func (p *workerPool) runBoundedWorker(first bool) {
	defer p.wg.Done()
	defer func() { <-p.sem }()
	p.runOne(first)
	for {
		select {
		case rec := <-p.tasks:
			p.runOne(rec)
		case <-p.stop:
			return
		}
	}
}

func (p *workerPool) runElasticWorker(first bool) {
	defer p.wg.Done()
	p.runOne(first)

	timer := time.NewTimer(p.idleTimeout)
	defer timer.Stop()
	for {
		select {
		case rec := <-p.tasks:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			p.runOne(rec)
			timer.Reset(p.idleTimeout)
		case <-timer.C:
			return
		case <-p.stop:
			return
		}
	}
}

// WaitTasks waits for all currently submitted tasks to finish.
func (p *workerPool) WaitTasks() {
	p.taskWg.Wait()
}

// Close signals all idle workers to exit and waits for every worker goroutine
// to terminate cleanly. Must be called after no further Submit calls will occur.
func (p *workerPool) Close() {
	p.stopOnce.Do(func() {
		close(p.stop)
	})
	p.wg.Wait()
}
