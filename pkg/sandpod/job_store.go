// Copyright 2026 SandrPod Contributors
// Job Store - in-memory job storage

package sandpod

import (
	crand "crypto/rand"
	"fmt"
	"log"
	"sync"
	"time"
)

// JobStore is the in-memory job store.
type JobStore struct {
	mu         sync.RWMutex
	jobs       map[string]*Job
	queue      []*Job        // job queue ordered by creation time
	jobTimeout time.Duration // job timeout duration, default 5 minutes
}

// NewJobStore creates a new JobStore.
func NewJobStore() *JobStore {
	return &JobStore{
		jobs:       make(map[string]*Job),
		queue:      make([]*Job, 0),
		jobTimeout: 5 * time.Minute, // default 5-minute timeout
	}
}

// SetJobTimeout sets the job timeout duration.
func (s *JobStore) SetJobTimeout(timeout time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobTimeout = timeout
}

// AddJob adds a job to the store.
func (s *JobStore) AddJob(job *Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.jobs[job.ID]; exists {
		return fmt.Errorf("job %s already exists", job.ID)
	}

	s.jobs[job.ID] = job
	s.queue = append(s.queue, job)
	s.sortQueue()

	return nil
}

// GetJob retrieves a job by ID.
func (s *JobStore) GetJob(id string) (*Job, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	job, ok := s.jobs[id]
	return job, ok
}

// UpdateJob applies an update function to a job.
func (s *JobStore) UpdateJob(id string, updateFn func(*Job)) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	job, ok := s.jobs[id]
	if !ok {
		return fmt.Errorf("job %s not found", id)
	}

	// Copy-on-write: readers (ListJobs/GetJob) hold the old pointer and inspect it
	// without the lock, so mutating the live object raced with them.
	next := *job
	updateFn(&next)
	next.UpdatedAt = time.Now()
	s.replaceLocked(&next)
	return nil
}

// replaceLocked installs a new copy of a job in both the map and the queue.
// The queue holds the same pointers PollJobs and PruneJobs walk; replacing only
// the map left them reading the pre-update object, so a completed job stayed
// PENDING in the queue (and was re-delivered) and PruneJobs never removed it.
func (s *JobStore) replaceLocked(next *Job) {
	s.jobs[next.ID] = next
	for i, queued := range s.queue {
		if queued.ID == next.ID {
			s.queue[i] = next
			return
		}
	}
}

// ClaimJob moves updated_at only if it still equals expected — the in-memory
// counterpart of the SQL compare-and-swap. Done under one lock: the previous
// GetJob-then-UpdateJob pair let two claimants both pass the check.
func (s *JobStore) ClaimJob(id string, expected, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	job, ok := s.jobs[id]
	if !ok {
		return false, nil
	}
	if !job.UpdatedAt.Equal(expected) {
		return false, nil
	}
	next := *job
	next.UpdatedAt = now
	s.replaceLocked(&next)
	return true, nil
}

// PollJobs returns pending jobs (long-poll style).
func (s *JobStore) PollJobs(timeout time.Duration, limit int) ([]*Job, error) {
	s.mu.Lock()

	// First, reset any IN_PROGRESS jobs that have timed out back to PENDING.
	// Copy-on-write, like UpdateJob: GetJob/ListJobs hand out pointers that
	// readers inspect without the lock.
	var timedOut []string
	for id, job := range s.jobs {
		if job.Status == JobStatusInProgress && time.Since(job.UpdatedAt) > s.jobTimeout {
			timedOut = append(timedOut, id)
		}
	}
	for _, id := range timedOut {
		next := *s.jobs[id]
		next.Status = JobStatusPending
		next.UpdatedAt = time.Now()
		s.replaceLocked(&next)
		log.Printf("Job %s timed out, resetting to PENDING", id)
	}

	// Collect all PENDING jobs up to the requested limit.
	ids := make([]string, 0)
	for _, job := range s.queue {
		if job.Status == JobStatusPending {
			ids = append(ids, job.ID)
			if len(ids) >= limit {
				break
			}
		}
	}

	// Mark the collected jobs as IN_PROGRESS, replacing both the map and the
	// queue entry so the next pass sees them.
	pending := make([]*Job, 0, len(ids))
	for _, id := range ids {
		next := *s.jobs[id]
		next.Status = JobStatusInProgress
		next.UpdatedAt = time.Now()
		s.replaceLocked(&next)
		pending = append(pending, &next)
	}

	s.mu.Unlock()

	return pending, nil
}

// ListJobs returns all jobs in the store.
func (s *JobStore) ListJobs() []*Job {
	s.mu.RLock()
	defer s.mu.RUnlock()

	jobs := make([]*Job, 0, len(s.jobs))
	for _, job := range s.jobs {
		jobs = append(jobs, job)
	}
	return jobs
}

// sortQueue sorts the queue by creation time.
func (s *JobStore) sortQueue() {
	// Simple insertion sort.
	for i := 1; i < len(s.queue); i++ {
		for j := i; j > 0 && s.queue[j].CreatedAt.Before(s.queue[j-1].CreatedAt); j-- {
			s.queue[j], s.queue[j-1] = s.queue[j-1], s.queue[j]
		}
	}
}

// GenerateJobID generates a unique job ID.
func GenerateJobID() string {
	return fmt.Sprintf("job-%d-%s", time.Now().UnixNano(), randomString(8))
}

// randomString generates a random alphanumeric string of length n.
//
// crypto/rand, not a clock: the previous implementation sampled
// time.Now().UnixNano() once per character with a nanosecond sleep, which on a
// clock with coarse resolution (a VM, a container with a virtualised TSC)
// repeats the same value — and a job id that is not random is a job id that
// collides.
func randomString(n int) string {
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	b := make([]byte, n)
	if _, err := crand.Read(b); err != nil {
		// crypto/rand failing is not something to paper over with a timestamp:
		// fall back to it, but the id is still unique enough for a process.
		for i := range b {
			b[i] = letters[time.Now().UnixNano()%int64(len(letters))]
		}
		return string(b)
	}
	for i := range b {
		b[i] = letters[int(b[i])%len(letters)]
	}
	return string(b)
}

// PruneJobs removes terminal jobs older than before. Optional interface used by
// the server's background pruner; pending/in-progress jobs are never removed.
func (s *JobStore) PruneJobs(before time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var removed int64
	kept := s.queue[:0]
	for _, job := range s.queue {
		if (job.Status == JobStatusCompleted || job.Status == JobStatusFailed) && job.UpdatedAt.Before(before) {
			delete(s.jobs, job.ID)
			removed++
			continue
		}
		kept = append(kept, job)
	}
	s.queue = kept
	// A job can be in the map but not the queue (e.g. loaded from a snapshot).
	for id, job := range s.jobs {
		if (job.Status == JobStatusCompleted || job.Status == JobStatusFailed) && job.UpdatedAt.Before(before) {
			delete(s.jobs, id)
			removed++
		}
	}
	return removed, nil
}
