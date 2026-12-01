package subagent

import (
	"fmt"

	"kagari/internal/personal/sandboxartifact"
	"kagari/internal/textpage"
)

func (s *Session) CommittedSummary() CommittedSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.committedSummaryLocked()
}

func (s *Session) committedSummaryLocked() CommittedSummary {
	summary := CommittedSummary{RunID: s.config.RunID, TaskID: s.config.TaskID, Revision: s.config.Revision}
	for _, batch := range s.batches {
		for _, job := range batch.jobs {
			if job.review == nil || job.review.Decision.Action != ReviewAccept || job.outcome == nil || job.result == nil {
				continue
			}
			result := s.results[job.result.ID]
			if result == nil || !result.valid || !result.accepted {
				continue
			}
			summary.Results = append(summary.Results, CommittedResult{
				BatchID:  batch.id,
				JobKey:   job.job.Key,
				Summary:  job.outcome.Summary,
				Result:   *job.result,
				Evidence: cloneEvidence(job.outcome.Evidence),
				Gaps:     append([]string(nil), job.outcome.Gaps...),
			})
		}
	}
	return summary
}

func (s *Session) Archive() Archive {
	s.mu.Lock()
	defer s.mu.Unlock()
	archive := Archive{RunID: s.config.RunID, TaskID: s.config.TaskID, Revision: s.config.Revision, AttemptCount: s.started}
	archive.Batches = cloneBatchArchives(s.history)
	for _, batch := range s.batches {
		item := BatchArchive{ID: batch.id, Ordinal: batch.ordinal, Status: s.snapshotLocked(batch).Status, Jobs: make([]JobArchive, len(batch.jobs))}
		for i, job := range batch.jobs {
			item.Jobs[i] = s.jobArchiveLocked(job)
		}
		archive.Batches = append(archive.Batches, item)
	}
	return archive
}

// AllJobsAccepted allows a file-only stage to finish without a narrative
// model turn. Discarded or invalidated results still need a parent report.
func (s *Session) AllJobsAccepted() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.persistErr != nil {
		return false, s.persistErr
	}
	for _, batch := range s.batches {
		for _, job := range batch.jobs {
			if job.result == nil {
				return false, nil
			}
			result := s.results[job.result.ID]
			if result == nil || !result.accepted || !result.valid {
				return false, nil
			}
		}
	}
	return len(s.batches) != 0, nil
}

func (s *Session) ValidateCompletion() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.persistErr != nil {
		return s.persistErr
	}
	for _, batch := range s.batches {
		if !batchComplete(batch) {
			return fmt.Errorf("delegation batch %s is still running", batch.id)
		}
		for _, job := range batch.jobs {
			if job.review == nil {
				return fmt.Errorf("delegation job %s/%s has not been reviewed", batch.id, job.job.Key)
			}
			if job.review.Decision.Action == ReviewAccept && job.result != nil {
				if result := s.results[job.result.ID]; result != nil && !result.valid {
					return fmt.Errorf("delegation job %s/%s has an invalidated result that needs a new review", batch.id, job.job.Key)
				}
			}
			if job.review.Decision.Action == ReviewRework {
				replaced := false
				for _, later := range s.batches {
					if later.ordinal <= batch.ordinal {
						continue
					}
					for _, retry := range later.jobs {
						if retry.job.Replaces != nil && retry.job.Replaces.BatchID == batch.id && retry.job.Replaces.JobKey == job.job.Key {
							replaced = true
							break
						}
					}
					if replaced {
						break
					}
				}
				if !replaced {
					return fmt.Errorf("delegation job %s/%s is marked for rework but has no replacement", batch.id, job.job.Key)
				}
			}
		}
	}
	return nil
}

func (s *Session) Close() {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		s.cancel()
		s.cancelQueuedLocked("session closed")
	}
	s.mu.Unlock()
	s.waitGroup.Wait()
}

func (s *Session) restoreHistorical(archives []Archive) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, archive := range archives {
		if archive.TaskID != s.config.TaskID || archive.Revision != s.config.Revision {
			continue
		}
		s.history = append(s.history, cloneBatchArchives(archive.Batches)...)
		for _, batch := range archive.Batches {
			for _, archivedJob := range batch.Jobs {
				if archivedJob.Result == nil || archivedJob.Outcome == nil {
					continue
				}
				ref := *archivedJob.Result
				if ref.ID == "" || ref.Version != textpage.Version(archivedJob.Outcome.Body) {
					return fmt.Errorf("subagent: invalid archived result %q", ref.ID)
				}
				if _, exists := s.results[ref.ID]; exists {
					return fmt.Errorf("subagent: duplicate archived result %q", ref.ID)
				}
				lineage := make(map[string]bool)
				if archivedJob.Job.IndependentGroup != "" {
					lineage[archivedJob.Job.IndependentGroup] = true
				}
				copyJob := cloneJobs([]Job{archivedJob.Job})[0]
				outcome := cloneOutcome(*archivedJob.Outcome)
				copyArchive := cloneJobArchive(archivedJob)
				valid := archivedJob.ResultValid || (archivedJob.Review != nil && archivedJob.Review.Decision.Action == ReviewAccept && len(archivedJob.InvalidatedBy) == 0)
				accepted := archivedJob.Review != nil && archivedJob.Review.Decision.Action == ReviewAccept && valid
				result := &storedResult{
					ref:           ref,
					job:           copyJob,
					outcome:       outcome,
					accepted:      accepted,
					valid:         valid,
					dependencies:  resultInputIDs(archivedJob.Inputs),
					invalidatedBy: append([]ResultRef(nil), archivedJob.InvalidatedBy...),
					archive:       &copyArchive,
					lineage:       lineage,
				}
				s.results[ref.ID] = result
			}
		}
	}
	// Results may be archived in caller-selected display order; rebuild blind lineage
	// from exact bound result refs until no source group can be added.
	for changed := true; changed; {
		changed = false
		for _, result := range s.results {
			if result.archive == nil {
				continue
			}
			for _, input := range result.archive.Inputs {
				var upstream *storedResult
				if input.Result != nil {
					upstream = s.results[input.Result.ID]
				} else if input.Artifact != nil {
					upstream = s.resultForArtifactLocked(*input.Artifact)
				}
				if upstream == nil {
					continue
				}
				for group := range upstream.lineage {
					if !result.lineage[group] {
						result.lineage[group] = true
						changed = true
					}
				}
			}
		}
	}
	return nil
}

func (s *Session) resultForArtifactLocked(ref sandboxartifact.Ref) *storedResult {
	for _, result := range s.results {
		if result.ref.BatchID != ref.Producer.Batch || result.ref.JobKey != ref.Producer.Key {
			continue
		}
		for _, artifact := range result.outcome.Artifacts {
			if artifact == ref {
				return result
			}
		}
	}
	return nil
}

func (s *Session) jobArchiveLocked(job *jobRun) JobArchive {
	item := JobArchive{
		Job:        cloneJobs([]Job{job.job})[0],
		State:      job.state,
		Inputs:     cloneResolvedInputs(job.inputs),
		Error:      job.errText,
		ReadyAt:    job.readyAt,
		StartedAt:  job.startedAt,
		FinishedAt: job.finishedAt,
	}
	if job.outcome != nil {
		outcome := cloneOutcome(*job.outcome)
		item.Outcome = &outcome
	}
	if job.result != nil {
		ref := *job.result
		item.Result = &ref
		if result := s.results[ref.ID]; result != nil {
			item.ResultValid = result.valid
			item.InvalidatedBy = append([]ResultRef(nil), result.invalidatedBy...)
		}
	}
	item.ReviewHistory = cloneReviews(job.reviewHistory)
	if job.review != nil {
		review := cloneReview(*job.review)
		item.Review = &review
	}
	return item
}

func (s *Session) buildEvidenceLocked(refs []ResultRef) ([]JobArchive, error) {
	seen := make(map[string]bool)
	out := make([]JobArchive, 0, len(refs))
	var visit func(*storedResult) error
	visit = func(result *storedResult) error {
		if result == nil || seen[result.ref.ID] {
			return nil
		}
		seen[result.ref.ID] = true
		var archived JobArchive
		if result.archive != nil {
			archived = cloneJobArchive(*result.archive)
		} else if result.runtime != nil {
			archived = s.jobArchiveLocked(result.runtime)
		} else {
			return ErrResultNotFound
		}
		out = append(out, archived)
		for _, input := range archived.Inputs {
			if input.Result == nil && input.Artifact == nil {
				continue
			}
			var upstream *storedResult
			if input.Result != nil {
				upstream = s.results[input.Result.ID]
			} else if input.Artifact != nil {
				upstream = s.resultForArtifactLocked(*input.Artifact)
			}
			if upstream == nil {
				return fmt.Errorf("%w: upstream input for job %q", ErrResultNotFound, archived.Job.Key)
			}
			if err := visit(upstream); err != nil {
				return err
			}
		}
		return nil
	}
	for _, ref := range refs {
		result := s.results[ref.ID]
		if result == nil || result.ref != ref || !result.accepted || !result.valid {
			return nil, fmt.Errorf("%w: preview result %q is not accepted", ErrResultNotFound, ref.ID)
		}
		if err := visit(result); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func cloneEvidence(evidence []Evidence) []Evidence {
	return append([]Evidence(nil), evidence...)
}

func cloneOutcome(outcome Outcome) Outcome {
	outcome.Evidence = cloneEvidence(outcome.Evidence)
	outcome.Gaps = append([]string(nil), outcome.Gaps...)
	outcome.Artifacts = append([]sandboxartifact.Ref(nil), outcome.Artifacts...)
	return outcome
}

func cloneReview(review ReviewRecord) ReviewRecord {
	if review.Result != nil {
		ref := *review.Result
		review.Result = &ref
	}
	review.Decision.Gaps = append([]string(nil), review.Decision.Gaps...)
	review.Artifacts = append([]sandboxartifact.Ref(nil), review.Artifacts...)
	return review
}

func cloneResolvedInputs(inputs []ResolvedInput) []ResolvedInput {
	out := make([]ResolvedInput, len(inputs))
	for i, input := range inputs {
		out[i] = input
		if input.Result != nil {
			ref := *input.Result
			out[i].Result = &ref
		}
		if input.Artifact != nil {
			ref := *input.Artifact
			out[i].Artifact = &ref
		}
		out[i].Evidence = cloneEvidence(input.Evidence)
		out[i].Gaps = append([]string(nil), input.Gaps...)
	}
	return out
}

func cloneSet(input map[string]bool) map[string]bool {
	out := make(map[string]bool, len(input))
	for key, value := range input {
		out[key] = value
	}
	return out
}

func cloneBatchArchives(input []BatchArchive) []BatchArchive {
	out := make([]BatchArchive, len(input))
	for i, batch := range input {
		out[i] = batch
		out[i].Jobs = make([]JobArchive, len(batch.Jobs))
		for j, job := range batch.Jobs {
			out[i].Jobs[j] = cloneJobArchive(job)
		}
	}
	return out
}

func cloneJobArchive(job JobArchive) JobArchive {
	job.Job = cloneJobs([]Job{job.Job})[0]
	job.Inputs = cloneResolvedInputs(job.Inputs)
	if job.Outcome != nil {
		outcome := cloneOutcome(*job.Outcome)
		job.Outcome = &outcome
	}
	if job.Result != nil {
		ref := *job.Result
		job.Result = &ref
	}
	if job.Review != nil {
		review := cloneReview(*job.Review)
		job.Review = &review
	}
	job.ReviewHistory = cloneReviews(job.ReviewHistory)
	job.InvalidatedBy = append([]ResultRef(nil), job.InvalidatedBy...)
	return job
}
