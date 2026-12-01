package subagent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"kagari/internal/personal/sandboxartifact"
	"kagari/internal/textpage"
)

func (s *Session) signalLocked() {
	close(s.notify)
	s.notify = make(chan struct{})
}

func (s *Session) cancelQueuedLocked(reason string) {
	for _, batch := range s.batches {
		for _, job := range batch.jobs {
			if job.state != JobQueued {
				continue
			}
			job.state = JobCancelled
			job.errText = reason
			job.finishedAt = time.Now()
			s.reserved--
		}
	}
	s.signalLocked()
}

func (s *Session) guard(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.ctx.Err() != nil {
		s.mu.Lock()
		cause := s.persistErr
		s.mu.Unlock()
		if cause != nil {
			return cause
		}
		return s.ctx.Err()
	}
	if s.config.Guard != nil {
		if err := s.config.Guard(ctx); err != nil {
			s.invalidate(err)
			return err
		}
	}
	return nil
}

func (s *Session) invalidate(err error) {
	s.mu.Lock()
	if !s.closed && s.ctx.Err() == nil {
		s.cancel()
		s.cancelQueuedLocked(err.Error())
	}
	s.mu.Unlock()
}

func (s *Session) RequestPreview(request PreviewRequest) error {
	if request.ID == "" {
		return errors.New("subagent: preview request id is required")
	}
	if request.RunID == 0 {
		request.RunID = s.config.RunID
	}
	if request.TaskID == 0 {
		request.TaskID = s.config.TaskID
	}
	if request.Revision == 0 {
		request.Revision = s.config.Revision
	}
	if request.RunID != s.config.RunID || request.TaskID != s.config.TaskID || request.Revision != s.config.Revision {
		return errors.New("subagent: preview request belongs to a different run revision")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return ErrSessionClosed
	}
	s.enqueuePreviewLocked(request)
	s.signalLocked()
	return nil
}

func (s *Session) enqueuePreviewLocked(request PreviewRequest) {
	if s.seenPreviews[request.ID] {
		return
	}
	if _, exists := s.previewByID[request.ID]; exists {
		return
	}
	s.previewByID[request.ID] = request
	s.pendingPreviews = append(s.pendingPreviews, request)
}

func (s *Session) pollPreviewRequests(ctx context.Context) error {
	if s.config.PreviewRequests == nil {
		return nil
	}
	requests, err := s.config.PreviewRequests(ctx, s.config.RunID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	added := false
	for _, request := range requests {
		if request.RunID == 0 {
			request.RunID = s.config.RunID
		}
		if request.TaskID == 0 {
			request.TaskID = s.config.TaskID
		}
		if request.Revision == 0 {
			request.Revision = s.config.Revision
		}
		if request.ID == "" || request.RunID != s.config.RunID || request.TaskID != s.config.TaskID || request.Revision != s.config.Revision {
			continue
		}
		if _, exists := s.previewByID[request.ID]; exists || s.seenPreviews[request.ID] {
			continue
		}
		s.enqueuePreviewLocked(request)
		if request.CheckedEmpty {
			s.emptyPreviewMarked[request.ID] = true
		}
		added = true
	}
	if added {
		s.signalLocked()
	}
	return nil
}

func (s *Session) Wait(ctx context.Context, batchID string) (WaitResult, error) {
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	if ctx == nil {
		return WaitResult{}, errors.New("subagent: wait context is required")
	}
	for {
		if err := s.guard(ctx); err != nil {
			return WaitResult{}, err
		}
		if err := s.pollPreviewRequests(ctx); err != nil {
			return WaitResult{}, fmt.Errorf("subagent: load preview requests: %w", err)
		}

		s.mu.Lock()
		batch := s.batchByID[batchID]
		if batch == nil {
			s.mu.Unlock()
			return WaitResult{}, fmt.Errorf("%w: %q", ErrBatchNotFound, batchID)
		}
		complete := batchComplete(batch)
		if len(s.pendingPreviews) > 0 {
			request := s.pendingPreviews[0]
			committed := s.committedSummaryLocked()
			// The owner requests results for the Run, even when the executor
			// happens to be waiting for a different batch.
			var otherReady []ResultRef
			runComplete := true
			ready := len(committed.Results) > 0
			for _, other := range s.batches {
				if !batchComplete(other) {
					runComplete = false
				}
				for _, job := range other.jobs {
					if job.state != JobSucceeded || job.review != nil || job.result == nil {
						continue
					}
					if result := s.results[job.result.ID]; result == nil || !result.valid {
						continue
					}
					ready = true
					if other != batch {
						otherReady = append(otherReady, *job.result)
					}
				}
			}
			if ready || runComplete {
				previewEmpty := !ready
				markEmpty := previewEmpty && !request.CheckedEmpty && !s.emptyPreviewMarked[request.ID]
				snapshot := s.snapshotLocked(batch)
				s.mu.Unlock()
				if s.config.MarkPreviewSeen != nil {
					if err := s.config.MarkPreviewSeen(ctx, request.ID); err != nil {
						return WaitResult{}, fmt.Errorf("subagent: mark preview request seen: %w", err)
					}
				}
				if markEmpty && s.config.MarkPreviewEmpty != nil {
					if err := s.config.MarkPreviewEmpty(ctx, request.ID); err != nil {
						return WaitResult{}, fmt.Errorf("subagent: mark empty preview candidate: %w", err)
					}
				}
				s.mu.Lock()
				if len(s.pendingPreviews) > 0 && s.pendingPreviews[0].ID == request.ID {
					s.pendingPreviews = s.pendingPreviews[1:]
				}
				s.seenPreviews[request.ID] = true
				if markEmpty || request.CheckedEmpty {
					s.emptyPreviewMarked[request.ID] = true
				}
				delete(s.previewByID, request.ID)
				committed = s.committedSummaryLocked()
				s.mu.Unlock()
				return WaitResult{BatchID: batchID, BatchComplete: complete, PreviewEmpty: previewEmpty, PreviewRequest: &request, Snapshot: snapshot, OtherReady: otherReady, Committed: committed}, nil
			}

			if complete {
				snapshot := s.snapshotLocked(batch)
				s.mu.Unlock()
				return WaitResult{BatchID: batchID, BatchComplete: true, Snapshot: snapshot}, nil
			}

			markEmpty := !request.CheckedEmpty && !s.emptyPreviewMarked[request.ID]
			wake := s.notify
			s.mu.Unlock()
			if markEmpty && s.config.MarkPreviewEmpty != nil {
				if err := s.config.MarkPreviewEmpty(ctx, request.ID); err != nil {
					return WaitResult{}, fmt.Errorf("subagent: mark empty preview candidate: %w", err)
				}
			}
			if markEmpty || request.CheckedEmpty {
				s.mu.Lock()
				s.emptyPreviewMarked[request.ID] = true
				request.CheckedEmpty = true
				if len(s.pendingPreviews) > 0 && s.pendingPreviews[0].ID == request.ID {
					s.pendingPreviews[0].CheckedEmpty = true
				}
				s.previewByID[request.ID] = request
				s.mu.Unlock()
			}
			if err := waitForChange(ctx, s.ctx, wake, s.pollInterval, s.config.PreviewRequests != nil); err != nil {
				return WaitResult{}, err
			}
			continue
		}

		var required []ResultRef
		if s.config.ReviewAsReady {
			for _, other := range s.batches {
				for _, job := range other.jobs {
					if job.state == JobSucceeded && job.result != nil && job.review == nil && reviewInputsReady(other, job) {
						required = append(required, *job.result)
					}
				}
			}
		}
		if complete || len(required) > 0 {
			snapshot := s.snapshotLocked(batch)
			committed := s.committedSummaryLocked()
			s.mu.Unlock()
			return WaitResult{BatchID: batchID, BatchComplete: complete, Snapshot: snapshot, Committed: committed, ReviewRequired: required}, nil
		}
		wake := s.notify
		s.mu.Unlock()

		if err := waitForChange(ctx, s.ctx, wake, s.pollInterval, s.config.PreviewRequests != nil); err != nil {
			return WaitResult{}, err
		}
	}
}

// An exported file may be consumed before the producer returns. Waiting must
// still be possible while its result cannot yet be reviewed.
func reviewInputsReady(batch *batchRun, job *jobRun) bool {
	for _, input := range job.job.Inputs {
		if input.Kind != InputArtifact && input.Kind != InputResult {
			continue
		}
		if i := indexJob(batch, input.ID); i >= 0 && batch.jobs[i].review == nil {
			return false
		}
	}
	return true
}

func (s *Session) snapshotLocked(batch *batchRun) BatchSnapshot {
	snapshot := BatchSnapshot{ID: batch.id, Status: BatchRunning, Jobs: make([]JobSnapshot, len(batch.jobs))}
	if batchComplete(batch) {
		snapshot.Status = BatchCompleted
		for _, job := range batch.jobs {
			if job.state == JobCancelled {
				snapshot.Status = BatchCancelled
				break
			}
		}
	}
	for i, job := range batch.jobs {
		item := JobSnapshot{Key: job.job.Key, Definition: job.job.Definition, State: job.state, Error: clipRunes(job.errText, 400)}
		if job.outcome != nil {
			item.Summary = clipRunes(job.outcome.Summary, 500)
			item.Evidence, item.EvidenceOmitted = boundedEvidence(job.outcome.Evidence, 3, 200)
			item.Gaps, item.GapsOmitted = boundedStrings(job.outcome.Gaps, 3, 240)
			if job.state == JobSucceeded {
				item.Artifacts = append([]sandboxartifact.Ref(nil), job.outcome.Artifacts...)
			}
		}
		if job.result != nil {
			ref := *job.result
			item.Result = &ref
		}
		if job.review != nil {
			review := boundedReview(*job.review)
			item.Review = &review
		}
		snapshot.Jobs[i] = item
	}
	return snapshot
}

func batchComplete(batch *batchRun) bool {
	for _, job := range batch.jobs {
		if !isTerminal(job.state) {
			return false
		}
	}
	return true
}

func isTerminal(state JobState) bool {
	switch state {
	case JobSucceeded, JobNeedsInput, JobFailed, JobBlocked, JobCancelled:
		return true
	default:
		return false
	}
}

func (s *Session) ReadResult(ctx context.Context, ref ResultRef, request textpage.Request) (ResultPage, error) {
	if err := s.guard(ctx); err != nil {
		return ResultPage{}, err
	}
	s.mu.Lock()
	result := s.results[ref.ID]
	if result == nil || result.ref != ref {
		s.mu.Unlock()
		return ResultPage{}, ErrResultNotFound
	}
	outcome := cloneOutcome(result.outcome)
	resultRef := result.ref
	s.mu.Unlock()
	page, err := textpage.Read(outcome.Body, request, false)
	if err != nil {
		return ResultPage{}, err
	}
	evidence, evidenceOmitted := boundedEvidence(outcome.Evidence, 4, 240)
	gaps, gapsOmitted := boundedStrings(outcome.Gaps, 4, 240)
	return ResultPage{Ref: resultRef, Summary: clipRunes(outcome.Summary, 500), Evidence: evidence, EvidenceOmitted: evidenceOmitted, Gaps: gaps, GapsOmitted: gapsOmitted, Body: page}, nil
}

func waitForChange(ctx, sessionCtx context.Context, wake <-chan struct{}, interval time.Duration, poll bool) error {
	if poll {
		timer := time.NewTimer(interval)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-sessionCtx.Done():
			return sessionCtx.Err()
		case <-wake:
			return nil
		case <-timer.C:
			return nil
		}
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-sessionCtx.Done():
		return sessionCtx.Err()
	case <-wake:
		return nil
	}
}
