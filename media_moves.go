package main

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
)

const (
	maxActiveMediaMoves = 32
	recentMediaMoves    = 32

	moveQueued     = "queued"
	moveCopying    = "copying"
	moveFinalizing = "finalizing"
	moveComplete   = "complete"
	moveFailed     = "failed"
)

var errMediaQueueFull = errors.New("media move queue is full")

type mediaMove struct {
	ID          string `json:"id"`
	Source      string `json:"source"`
	Kind        string `json:"kind"`
	Destination string `json:"destination"`
	State       string `json:"state"`
	Size        int64  `json:"size"`
	Copied      int64  `json:"copied"`
	Error       string `json:"error,omitempty"`
}

func (m mediaMove) active() bool {
	return m.State != moveComplete && m.State != moveFailed
}

type mediaMoveJob struct {
	plan   mediaPlan
	status mediaMove
}

type mediaMoveQueue struct {
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	workers sync.WaitGroup
	running bool
	jobs    []*mediaMoveJob
}

type runMediaMove func(context.Context, mediaPlan, func(string, int64)) error

func (q *mediaMoveQueue) close() {
	if q.cancel == nil {
		return
	}
	q.mu.Lock()
	q.cancel()
	q.mu.Unlock()
	q.workers.Wait()
}

func (q *mediaMoveQueue) enqueue(plan mediaPlan, run runMediaMove, failure func(error) (int, string)) (mediaMove, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := q.ctx.Err(); err != nil {
		return mediaMove{}, err
	}
	active := 0
	for _, job := range q.jobs {
		// If a client retries a confirmation, return its existing receipt.
		if job.plan == plan && job.status.State != moveFailed {
			return job.status, nil
		}
		if job.status.active() {
			if job.plan.Source == plan.Source {
				return mediaMove{}, errMediaBusy
			}
			active++
		}
	}
	if active >= maxActiveMediaMoves {
		return mediaMove{}, errMediaQueueFull
	}
	id, err := uploadID()
	if err != nil {
		return mediaMove{}, err
	}
	job := &mediaMoveJob{
		plan: plan,
		status: mediaMove{
			ID: id, Source: plan.Source, Kind: plan.Kind, Destination: plan.Destination,
			State: moveQueued, Size: plan.Size,
		},
	}
	q.jobs = append(q.jobs, job)
	if !q.running {
		q.running = true
		q.workers.Go(func() { q.work(run, failure) })
	}
	return job.status, nil
}

func (q *mediaMoveQueue) work(run runMediaMove, failure func(error) (int, string)) {
	for {
		q.mu.Lock()
		index := slices.IndexFunc(q.jobs, func(job *mediaMoveJob) bool {
			return job.status.State == moveQueued
		})
		if index < 0 {
			q.running = false
			q.mu.Unlock()
			return
		}
		job := q.jobs[index]
		job.status.State = moveCopying
		q.mu.Unlock()

		err := run(q.ctx, job.plan, func(state string, copied int64) {
			q.mu.Lock()
			job.status.State = state
			job.status.Copied = copied
			q.mu.Unlock()
		})
		message := ""
		if err != nil {
			_, message = failure(err)
		}
		q.mu.Lock()
		if err == nil {
			job.status.State = moveComplete
		} else {
			job.status.State = moveFailed
			job.status.Error = message
		}
		q.prune()
		q.mu.Unlock()
	}
}

// Keep recent results without discarding queued or running moves.
func (q *mediaMoveQueue) prune() {
	recent := 0
	for i := len(q.jobs) - 1; i >= 0; i-- {
		if !q.jobs[i].status.active() {
			recent++
			if recent > recentMediaMoves {
				q.jobs = slices.Delete(q.jobs, i, i+1)
			}
		}
	}
}

func (q *mediaMoveQueue) sources() map[string]bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	sources := make(map[string]bool)
	for _, job := range q.jobs {
		if job.status.active() {
			sources[job.status.Source] = true
		}
	}
	return sources
}

func (q *mediaMoveQueue) list(user string) []mediaMove {
	q.mu.Lock()
	defer q.mu.Unlock()
	moves := make([]mediaMove, 0)
	for _, job := range slices.Backward(q.jobs) {
		if job.plan.User == user {
			moves = append(moves, job.status)
		}
	}
	return moves
}

func (a *app) listMediaMoves(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"moves": a.media.moves.list(r.Header.Get("Dumpster-User-Login")),
	})
}
