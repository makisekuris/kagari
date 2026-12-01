package subagent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"kagari/internal/personal/sandboxartifact"
)

func (s *Session) Review(ctx context.Context, batchID string, decisions []ReviewDecision) (ReviewResult, error) {
	if ctx == nil {
		return ReviewResult{}, errors.New("subagent: review context is required")
	}
	if err := s.guard(ctx); err != nil {
		return ReviewResult{}, err
	}
	s.reviewMu.Lock()
	defer s.reviewMu.Unlock()

	s.mu.Lock()
	batch := s.batchByID[batchID]
	if batch == nil {
		s.mu.Unlock()
		return ReviewResult{}, fmt.Errorf("%w: %q", ErrBatchNotFound, batchID)
	}
	decisionByKey := make(map[string]ReviewDecision, len(decisions))
	for _, decision := range decisions {
		if decision.JobKey == "" || decisionByKey[decision.JobKey].JobKey != "" {
			s.mu.Unlock()
			return ReviewResult{}, fmt.Errorf("%w: review job keys must be unique and nonempty", ErrInvalidBatch)
		}
		decisionByKey[decision.JobKey] = decision
	}
	if len(decisionByKey) == 0 {
		s.mu.Unlock()
		return ReviewResult{}, fmt.Errorf("%w: review decisions must not be empty", ErrInvalidBatch)
	}
	jobByKey := make(map[string]*jobRun, len(batch.jobs))
	for _, job := range batch.jobs {
		jobByKey[job.job.Key] = job
	}
	for key := range decisionByKey {
		if jobByKey[key] == nil {
			s.mu.Unlock()
			return ReviewResult{}, fmt.Errorf("%w: unknown job %q in batch %s", ErrInvalidBatch, key, batchID)
		}
	}

	ordered := topologicalJobs(batch)
	acceptedInCall := make(map[string]bool, len(decisions))
	records := make([]ReviewRecord, 0, len(decisions))
	for _, job := range ordered {
		decision, provided := decisionByKey[job.job.Key]
		if !provided {
			continue
		}
		supersedes := job.review != nil
		if supersedes && (job.review.Decision.Action != ReviewAccept || (decision.Action != ReviewRework && decision.Action != ReviewDiscard)) {
			s.mu.Unlock()
			return ReviewResult{}, fmt.Errorf("%w: job %s/%s cannot replace its current review", ErrInvalidBatch, batchID, job.job.Key)
		}
		if !isTerminal(job.state) || strings.TrimSpace(decision.Checked) == "" {
			s.mu.Unlock()
			return ReviewResult{}, fmt.Errorf("%w: job %q must be complete and include checked details", ErrInvalidBatch, job.job.Key)
		}
		switch decision.Action {
		case ReviewAccept:
			if job.state != JobSucceeded || job.outcome == nil || job.outcome.NeedsInput || job.result == nil {
				s.mu.Unlock()
				return ReviewResult{}, fmt.Errorf("%w: job %q has no complete result to accept", ErrReviewConflict, job.job.Key)
			}
			for inputIndex, input := range job.job.Inputs {
				if input.Kind == InputResult {
					if upstream := jobByKey[input.ID]; upstream != nil {
						if updated, hasDecision := decisionByKey[input.ID]; hasDecision && updated.Action != ReviewAccept {
							s.mu.Unlock()
							return ReviewResult{}, fmt.Errorf("%w: job %q uses upstream %q marked for %s", ErrReviewConflict, job.job.Key, input.ID, updated.Action)
						}
						if acceptedInCall[input.ID] {
							continue
						}
						if upstream.review == nil || upstream.review.Decision.Action != ReviewAccept || upstream.result == nil || s.results[upstream.result.ID] == nil || !s.results[upstream.result.ID].valid {
							s.mu.Unlock()
							return ReviewResult{}, fmt.Errorf("%w: job %q uses unaccepted upstream %q", ErrReviewConflict, job.job.Key, input.ID)
						}
						continue
					}
					upstream := s.results[input.ID]
					if upstream == nil || !upstream.accepted || !upstream.valid {
						s.mu.Unlock()
						return ReviewResult{}, fmt.Errorf("%w: job %q uses unaccepted result %q", ErrReviewConflict, job.job.Key, input.ID)
					}
					continue
				}
				if input.Kind == InputArtifact {
					upstream := jobByKey[input.ID]
					var artifact *sandboxartifact.Ref
					if inputIndex < len(job.inputs) {
						artifact = job.inputs[inputIndex].Artifact
					}
					if artifact == nil || upstream == nil || upstream.state != JobSucceeded || upstream.outcome == nil || upstream.result == nil || !hasArtifact(upstream.outcome.Artifacts, *artifact) {
						s.mu.Unlock()
						return ReviewResult{}, fmt.Errorf("%w: job %q uses an artifact whose producer %q did not succeed", ErrReviewConflict, job.job.Key, input.ID)
					}
					if updated, hasDecision := decisionByKey[input.ID]; hasDecision && updated.Action != ReviewAccept {
						s.mu.Unlock()
						return ReviewResult{}, fmt.Errorf("%w: job %q uses artifact from producer %q marked for %s", ErrReviewConflict, job.job.Key, input.ID, updated.Action)
					}
					if acceptedInCall[input.ID] {
						continue
					}
					upstreamResult := s.results[upstream.result.ID]
					if upstream.review == nil || upstream.review.Decision.Action != ReviewAccept || !reviewHasArtifact(upstream.review, *artifact) || upstreamResult == nil || !upstreamResult.accepted || !upstreamResult.valid {
						s.mu.Unlock()
						return ReviewResult{}, fmt.Errorf("%w: job %q uses unaccepted artifact from producer %q", ErrReviewConflict, job.job.Key, input.ID)
					}
					continue
				}
			}
			acceptedInCall[job.job.Key] = true
		case ReviewRework:
			if strings.TrimSpace(decision.RetryInstruction) == "" {
				s.mu.Unlock()
				return ReviewResult{}, fmt.Errorf("%w: rework for %q requires a retry instruction", ErrInvalidBatch, job.job.Key)
			}
		case ReviewDiscard:
			if strings.TrimSpace(decision.Basis) == "" {
				s.mu.Unlock()
				return ReviewResult{}, fmt.Errorf("%w: discard for %q requires a reason", ErrInvalidBatch, job.job.Key)
			}
		default:
			s.mu.Unlock()
			return ReviewResult{}, fmt.Errorf("%w: unknown review action %q", ErrInvalidBatch, decision.Action)
		}
		// A dependency can block a job before it enters the runner. Persist
		// that terminal state before committing the first review of it.
		if job.review == nil && job.result == nil && s.config.SaveOutcome != nil {
			if err := s.config.SaveOutcome(ctx, batchID, s.jobArchiveLocked(job)); err != nil {
				s.mu.Unlock()
				return ReviewResult{}, err
			}
		}
		record := ReviewRecord{
			RunID:      s.config.RunID,
			TaskID:     s.config.TaskID,
			Revision:   s.config.Revision,
			BatchID:    batchID,
			JobKey:     job.job.Key,
			Decision:   cloneReview(ReviewRecord{Decision: decision}).Decision,
			ReviewedAt: time.Now(),
			Supersedes: supersedes,
		}
		if job.result != nil {
			ref := *job.result
			record.Result = &ref
		}
		if job.outcome != nil {
			record.Artifacts = append([]sandboxartifact.Ref(nil), job.outcome.Artifacts...)
		}
		records = append(records, record)
	}
	if len(records) != len(decisions) {
		s.mu.Unlock()
		return ReviewResult{}, fmt.Errorf("%w: could not order every decision", ErrInvalidBatch)
	}
	s.mu.Unlock()

	if s.config.PersistReviews != nil {
		if err := s.config.PersistReviews(ctx, cloneReviews(records)); err != nil {
			return ReviewResult{}, fmt.Errorf("subagent: persist review decisions: %w", err)
		}
	}
	if err := s.guard(ctx); err != nil {
		return ReviewResult{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, record := range records {
		batch := s.batchByID[record.BatchID]
		if batch == nil {
			return ReviewResult{}, fmt.Errorf("delegation batch %s disappeared during review", record.BatchID)
		}
		index := indexJob(batch, record.JobKey)
		if index < 0 {
			return ReviewResult{}, fmt.Errorf("delegation job %s/%s disappeared during review", record.BatchID, record.JobKey)
		}
		current := batch.jobs[index].review
		if record.Supersedes && (current == nil || current.Decision.Action != ReviewAccept) {
			return ReviewResult{}, fmt.Errorf("job %s/%s changed during review", record.BatchID, record.JobKey)
		}
		if !record.Supersedes && current != nil {
			return ReviewResult{}, fmt.Errorf("job %s/%s was reviewed concurrently", record.BatchID, record.JobKey)
		}
	}
	for _, record := range records {
		batch := s.batchByID[record.BatchID]
		job := batch.jobs[indexJob(batch, record.JobKey)]
		review := cloneReview(record)
		previouslyAccepted := job.review != nil && job.review.Decision.Action == ReviewAccept
		job.reviewHistory = append(job.reviewHistory, review)
		job.review = &review
		if record.Decision.Action == ReviewAccept && job.result != nil {
			if result := s.results[job.result.ID]; result != nil && result.valid {
				result.accepted = true
			}
		}
		if previouslyAccepted && record.Decision.Action != ReviewAccept && job.result != nil {
			s.invalidateResultLocked(job.result.ID)
		}
	}
	s.signalLocked()
	return ReviewResult{BatchID: batchID, Reviewed: len(records)}, nil
}

func (s *Session) invalidateResultLocked(resultID string) {
	root := s.results[resultID]
	if root == nil || !root.valid {
		return
	}
	root.valid = false
	root.accepted = false
	queue := []ResultRef{root.ref}
	for len(queue) > 0 {
		upstream := queue[0]
		queue = queue[1:]
		dependencyIDs := []string{upstream.ID}
		if result := s.results[upstream.ID]; result != nil {
			for _, artifact := range result.outcome.Artifacts {
				dependencyIDs = append(dependencyIDs, artifact.ID)
			}
		}
		for _, downstream := range s.results {
			dependsOnUpstream := false
			for _, dependencyID := range dependencyIDs {
				if containsString(downstream.dependencies, dependencyID) {
					dependsOnUpstream = true
					break
				}
			}
			if !downstream.valid || !dependsOnUpstream {
				continue
			}
			downstream.valid = false
			downstream.accepted = false
			downstream.invalidatedBy = appendUniqueResultRef(downstream.invalidatedBy, upstream)
			queue = append(queue, downstream.ref)
		}
	}
}

func containsString(items []string, value string) bool {
	for _, item := range items {
		if item == value {
			return true
		}
	}
	return false
}

func hasArtifact(artifacts []sandboxartifact.Ref, target sandboxartifact.Ref) bool {
	for _, artifact := range artifacts {
		if artifact == target {
			return true
		}
	}
	return false
}

func reviewHasArtifact(review *ReviewRecord, target sandboxartifact.Ref) bool {
	return review != nil && hasArtifact(review.Artifacts, target)
}

func appendUniqueResultRef(items []ResultRef, value ResultRef) []ResultRef {
	for _, item := range items {
		if item.ID == value.ID {
			return items
		}
	}
	return append(items, value)
}

func topologicalJobs(batch *batchRun) []*jobRun {
	byKey := make(map[string]*jobRun, len(batch.jobs))
	indegree := make(map[string]int, len(batch.jobs))
	adjacency := make(map[string][]string, len(batch.jobs))
	for _, job := range batch.jobs {
		byKey[job.job.Key] = job
		indegree[job.job.Key] = 0
	}
	edges := make(map[[2]string]bool)
	add := func(from, to string) {
		if _, ok := byKey[from]; !ok {
			return
		}
		if _, ok := byKey[to]; !ok {
			return
		}
		key := [2]string{from, to}
		if edges[key] {
			return
		}
		edges[key] = true
		adjacency[from] = append(adjacency[from], to)
		indegree[to]++
	}
	for _, job := range batch.jobs {
		for _, dependency := range job.job.DependsOn {
			add(dependency, job.job.Key)
		}
		for _, input := range job.job.Inputs {
			if input.Kind == InputResult || input.Kind == InputArtifact {
				add(input.ID, job.job.Key)
			}
		}
	}
	ordered := make([]*jobRun, 0, len(batch.jobs))
	used := make(map[string]bool)
	for len(ordered) < len(batch.jobs) {
		var next *jobRun
		for _, job := range batch.jobs {
			if !used[job.job.Key] && indegree[job.job.Key] == 0 {
				next = job
				break
			}
		}
		if next == nil {
			return batch.jobs
		}
		used[next.job.Key] = true
		ordered = append(ordered, next)
		for _, dependent := range adjacency[next.job.Key] {
			indegree[dependent]--
		}
	}
	return ordered
}

func indexJob(batch *batchRun, key string) int {
	for i, job := range batch.jobs {
		if job.job.Key == key {
			return i
		}
	}
	return -1
}

func cloneReviews(records []ReviewRecord) []ReviewRecord {
	out := make([]ReviewRecord, len(records))
	for i, record := range records {
		out[i] = cloneReview(record)
	}
	return out
}

func (s *Session) CommitPreview(ctx context.Context, commit PreviewCommit) error {
	if ctx == nil {
		return errors.New("subagent: preview commit context is required")
	}
	if err := s.guard(ctx); err != nil {
		return err
	}
	s.commitMu.Lock()
	defer s.commitMu.Unlock()
	if commit.RequestID == "" || strings.TrimSpace(commit.Text) == "" || len(commit.Results) == 0 {
		return fmt.Errorf("%w: preview commit requires request id, text, and accepted results", ErrInvalidBatch)
	}
	commit.RunID = s.config.RunID
	commit.TaskID = s.config.TaskID
	commit.Revision = s.config.Revision
	commit.Results = append([]ResultRef(nil), commit.Results...)
	commit.Attachments = append([]string(nil), commit.Attachments...)
	commit.ArtifactIDs = append([]string(nil), commit.ArtifactIDs...)
	if len(commit.Artifacts) > 0 {
		return fmt.Errorf("%w: preview artifacts must be selected by artifact id", ErrInvalidBatch)
	}

	s.mu.Lock()
	if _, ok := s.previewByID[commit.RequestID]; !ok && !s.seenPreviews[commit.RequestID] {
		s.mu.Unlock()
		return ErrPreviewNotFound
	}
	if previous, ok := s.committedPreviews[commit.RequestID]; ok {
		s.mu.Unlock()
		if samePreviewCommitRequest(previous, commit) {
			return nil
		}
		return fmt.Errorf("preview request %q was already committed with different content", commit.RequestID)
	}
	for i := range commit.Results {
		for j := i + 1; j < len(commit.Results); j++ {
			if commit.Results[i].ID == commit.Results[j].ID {
				s.mu.Unlock()
				return fmt.Errorf("%w: duplicate preview result %q", ErrInvalidBatch, commit.Results[i].ID)
			}
		}
	}
	for _, ref := range commit.Results {
		result := s.results[ref.ID]
		if result == nil || result.ref != ref || !s.acceptedChainLocked(result, make(map[string]bool), make(map[string]bool)) {
			s.mu.Unlock()
			return fmt.Errorf("%w: preview result %q has an unaccepted dependency chain", ErrReviewConflict, ref.ID)
		}
	}
	for i, artifactID := range commit.ArtifactIDs {
		if artifactID == "" {
			s.mu.Unlock()
			return fmt.Errorf("%w: preview artifact ids must be nonempty", ErrInvalidBatch)
		}
		for j := 0; j < i; j++ {
			if commit.ArtifactIDs[j] == artifactID {
				s.mu.Unlock()
				return fmt.Errorf("%w: duplicate preview artifact %q", ErrInvalidBatch, artifactID)
			}
		}
	}
	evidence, err := s.buildEvidenceLocked(commit.Results)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	commit.Artifacts, err = s.resolvePreviewArtifactsLocked(commit.Results, commit.ArtifactIDs)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	commit.Evidence = evidence
	s.mu.Unlock()

	if s.config.CommitPreview == nil {
		return errors.New("subagent: preview commit hook is required")
	}
	if err := s.config.CommitPreview(ctx, commit); err != nil {
		return fmt.Errorf("subagent: persist preview commit: %w", err)
	}
	if err := s.guard(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	s.committedPreviews[commit.RequestID] = clonePreviewCommit(commit)
	s.mu.Unlock()
	return nil
}

func samePreviewCommit(a, b PreviewCommit) bool {
	if !samePreviewCommitRequest(a, b) || len(a.Artifacts) != len(b.Artifacts) {
		return false
	}
	for i := range a.Artifacts {
		if a.Artifacts[i] != b.Artifacts[i] {
			return false
		}
	}
	return true
}

func samePreviewCommitRequest(a, b PreviewCommit) bool {
	if a.RequestID != b.RequestID || a.Text != b.Text || len(a.Results) != len(b.Results) || len(a.Attachments) != len(b.Attachments) || len(a.ArtifactIDs) != len(b.ArtifactIDs) {
		return false
	}
	for i := range a.Results {
		if a.Results[i] != b.Results[i] {
			return false
		}
	}
	for i := range a.Attachments {
		if a.Attachments[i] != b.Attachments[i] {
			return false
		}
	}
	for i := range a.ArtifactIDs {
		if a.ArtifactIDs[i] != b.ArtifactIDs[i] {
			return false
		}
	}
	return true
}

func (s *Session) resolvePreviewArtifactsLocked(results []ResultRef, artifactIDs []string) ([]sandboxartifact.Ref, error) {
	resolved := make([]sandboxartifact.Ref, 0, len(artifactIDs))
	for _, artifactID := range artifactIDs {
		var match *sandboxartifact.Ref
		for _, resultRef := range results {
			result := s.results[resultRef.ID]
			if result == nil || result.ref != resultRef || !result.accepted || !result.valid || resultReview(result) == nil || resultReview(result).Decision.Action != ReviewAccept || !s.acceptedChainLocked(result, make(map[string]bool), make(map[string]bool)) {
				continue
			}
			for _, artifact := range result.outcome.Artifacts {
				if artifact.ID != artifactID || !reviewHasArtifact(resultReview(result), artifact) {
					continue
				}
				if match != nil && *match != artifact {
					return nil, fmt.Errorf("%w: preview artifact id %q is ambiguous", ErrResultNotFound, artifactID)
				}
				copyRef := artifact
				match = &copyRef
			}
		}
		if !selectedResultContainsArtifact(results, artifactID, s.results) || match == nil {
			return nil, fmt.Errorf("%w: preview artifact %q is not from a selected accepted result", ErrResultNotFound, artifactID)
		}
		resolved = append(resolved, *match)
	}
	return resolved, nil
}

func selectedResultContainsArtifact(results []ResultRef, artifactID string, stored map[string]*storedResult) bool {
	for _, ref := range results {
		result := stored[ref.ID]
		if result == nil || result.ref != ref {
			continue
		}
		for _, artifact := range result.outcome.Artifacts {
			if artifact.ID == artifactID {
				return true
			}
		}
	}
	return false
}

func resultReview(result *storedResult) *ReviewRecord {
	if result.runtime != nil {
		return result.runtime.review
	}
	if result.archive != nil {
		return result.archive.Review
	}
	return nil
}

func (s *Session) acceptedChainLocked(result *storedResult, visiting, checked map[string]bool) bool {
	if result == nil || !result.accepted || !result.valid {
		return false
	}
	if checked[result.ref.ID] {
		return true
	}
	if visiting[result.ref.ID] {
		return false
	}
	review := resultReview(result)
	if review == nil || review.Decision.Action != ReviewAccept {
		return false
	}
	visiting[result.ref.ID] = true
	defer delete(visiting, result.ref.ID)
	var inputs []ResolvedInput
	if result.runtime != nil {
		inputs = result.runtime.inputs
	} else if result.archive != nil {
		inputs = result.archive.Inputs
	}
	for _, input := range inputs {
		if input.Result != nil {
			upstream := s.results[input.Result.ID]
			if upstream == nil || upstream.ref != *input.Result || !s.acceptedChainLocked(upstream, visiting, checked) {
				return false
			}
		}
		if input.Artifact != nil {
			upstream := s.resultForArtifactLocked(*input.Artifact)
			if upstream == nil || !hasArtifact(upstream.outcome.Artifacts, *input.Artifact) || !reviewHasArtifact(resultReview(upstream), *input.Artifact) || !s.acceptedChainLocked(upstream, visiting, checked) {
				return false
			}
		}
	}
	checked[result.ref.ID] = true
	return true
}

func clonePreviewCommit(commit PreviewCommit) PreviewCommit {
	commit.Results = append([]ResultRef(nil), commit.Results...)
	commit.Attachments = append([]string(nil), commit.Attachments...)
	commit.ArtifactIDs = append([]string(nil), commit.ArtifactIDs...)
	commit.Artifacts = append([]sandboxartifact.Ref(nil), commit.Artifacts...)
	commit.Evidence = cloneJobArchives(commit.Evidence)
	return commit
}

func cloneJobArchives(jobs []JobArchive) []JobArchive {
	out := make([]JobArchive, len(jobs))
	for i, job := range jobs {
		out[i] = cloneJobArchive(job)
	}
	return out
}
