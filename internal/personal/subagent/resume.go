package subagent

import (
	"context"
	"fmt"

	"kagari/internal/personal/sandboxartifact"
	"kagari/internal/textpage"
)

// Resume restores all previous batches before starting any of their remaining
// jobs. A result computed from an export of an interrupted producer must be
// recomputed too: the next attempt may publish different bytes.
func (s *Session) Resume(ctx context.Context, checkpoints []BatchArchive) error {
	if err := s.guard(ctx); err != nil {
		return err
	}
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.batches) > 0 {
		return fmt.Errorf("subagent: can only resume a fresh session")
	}
	for i, saved := range checkpoints {
		if saved.Ordinal != i+1 || saved.ID == "" || s.batchByID[saved.ID] != nil {
			return fmt.Errorf("subagent: invalid saved batch %q", saved.ID)
		}
		specs := make([]Job, len(saved.Jobs))
		b := &batchRun{id: saved.ID, ordinal: saved.Ordinal}
		prior := make(map[string]JobArchive, len(saved.Jobs))
		for i, item := range saved.Jobs {
			specs[i] = item.Job
			prior[item.Job.Key] = item
			b.jobs = append(b.jobs, &jobRun{job: item.Job, state: JobQueued, candidateByName: make(map[string]sandboxartifact.Ref)})
		}
		if err := ValidateJobs(specs); err != nil {
			return err
		}
		byKey := make(map[string]*jobRun, len(b.jobs))
		for _, job := range b.jobs {
			byKey[job.job.Key] = job
		}
		for _, job := range topologicalJobs(b) {
			item := prior[job.job.Key]
			if item.State == "" {
				s.reserved++
				continue
			}
			// A rejected/failed job with a decision remains reviewable and
			// replaceable by the parent, even when it produced no result.
			if item.Result != nil && !s.reusableInputs(item.Inputs, byKey) {
				if item.Review != nil {
					return fmt.Errorf("subagent: saved review %s/%s has unavailable inputs", b.id, job.job.Key)
				}
				s.reserved++
				continue
			}
			job.state, job.inputs, job.outcome, job.result, job.errText = item.State, item.Inputs, item.Outcome, item.Result, item.Error
			job.review, job.reviewHistory = item.Review, item.ReviewHistory
			job.readyAt, job.startedAt, job.finishedAt = item.ReadyAt, item.StartedAt, item.FinishedAt
			for _, ref := range item.Published {
				s.publishCandidateLocked(job, ref)
			}
			if job.result == nil {
				continue
			}
			ref := *job.result
			if job.outcome == nil || ref.BatchID != b.id || ref.JobKey != job.job.Key || ref.ID == "" || ref.Version != textpage.Version(job.outcome.Body) || s.results[ref.ID] != nil {
				return fmt.Errorf("subagent: invalid checkpoint result for %s/%s", b.id, job.job.Key)
			}
			job.lineage = map[string]bool{}
			if group := job.job.IndependentGroup; group != "" {
				job.lineage[group] = true
			}
			for _, in := range item.Inputs {
				var upstream *storedResult
				if in.Result != nil {
					upstream = s.results[in.Result.ID]
				} else if in.Artifact != nil {
					upstream = s.resultForArtifactLocked(*in.Artifact)
				}
				if upstream != nil {
					for group := range upstream.lineage {
						job.lineage[group] = true
					}
				}
			}
			s.results[ref.ID] = &storedResult{ref: ref, job: job.job, outcome: *job.outcome, runtime: job, valid: true, accepted: job.review != nil && job.review.Decision.Action == ReviewAccept, dependencies: resultInputIDs(job.inputs), lineage: job.lineage}
		}
		s.batches = append(s.batches, b)
		s.batchByID[b.id] = b
	}
	// Reapply supersessions after all descendants have been reconstructed.
	for _, b := range s.batches {
		for _, j := range b.jobs {
			if j.review != nil && j.review.Supersedes && j.result != nil {
				s.invalidateResultLocked(j.result.ID)
			}
		}
	}
	if s.reserved > MaxJobsPerAttempt {
		return ErrAttemptLimit
	}
	s.scheduleLocked()
	return nil
}

func (s *Session) reusableInputs(inputs []ResolvedInput, byKey map[string]*jobRun) bool {
	for _, in := range inputs {
		if in.Result != nil {
			r := s.results[in.Result.ID]
			if r == nil || r.ref != *in.Result {
				return false
			}
		}
		if in.Artifact != nil {
			producer := byKey[in.Artifact.Producer.Key]
			if producer == nil || producer.outcome == nil || !hasArtifact(producer.outcome.Artifacts, *in.Artifact) {
				return false
			}
		}
	}
	return true
}
