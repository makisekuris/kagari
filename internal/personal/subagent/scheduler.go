package subagent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"kagari/internal/personal/sandboxartifact"
	"kagari/internal/textpage"
)

func (s *Session) DelegateBatch(ctx context.Context, jobs []Job) (string, error) {
	if ctx == nil {
		return "", errors.New("subagent: delegation context is required")
	}
	if err := s.guard(ctx); err != nil {
		return "", err
	}
	s.submitMu.Lock()
	defer s.submitMu.Unlock()

	frozen, err := FreezeJobs(s.manager.Definitions(), jobs)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	ordinal := len(s.batches) + 1
	for _, batch := range s.batches {
		if batch.ordinal >= ordinal {
			ordinal = batch.ordinal + 1
		}
	}
	for _, batch := range s.history {
		if batch.Ordinal >= ordinal {
			ordinal = batch.Ordinal + 1
		}
	}
	available := MaxJobsPerAttempt - s.started - s.reserved
	s.mu.Unlock()
	if len(frozen) > available {
		return "", fmt.Errorf("%w: %d job slots remain", ErrAttemptLimit, max(0, available))
	}
	if err := s.validateReplacements(frozen, ordinal); err != nil {
		return "", err
	}
	if err := s.validateHistoricalInputs(frozen); err != nil {
		return "", err
	}

	if s.config.BindJobs != nil {
		bound, bindErr := s.config.BindJobs(ctx, ordinal, cloneJobs(frozen))
		if bindErr != nil {
			return "", fmt.Errorf("subagent: bind job definitions: %w", bindErr)
		}
		if len(bound) != len(frozen) {
			return "", fmt.Errorf("%w: binding returned %d jobs for %d specs", ErrInvalidBatch, len(bound), len(frozen))
		}
		for i := range frozen {
			if !sameJobSpec(frozen[i], bound[i]) || bound[i].Frozen == nil {
				return "", fmt.Errorf("%w: binding changed job %q or omitted its definition snapshot", ErrInvalidBatch, frozen[i].Key)
			}
			if bound[i].Frozen.Name != bound[i].Definition {
				return "", fmt.Errorf("%w: bound definition for %q does not match its name", ErrInvalidBatch, bound[i].Key)
			}
			definition := freezeDefinition(*bound[i].Frozen)
			bound[i].Frozen = &definition
		}
		frozen = cloneJobs(bound)
	}
	if err := ValidateJobs(frozen); err != nil {
		return "", err
	}
	if err := s.validateReplacements(frozen, ordinal); err != nil {
		return "", err
	}
	if err := s.validateHistoricalInputs(frozen); err != nil {
		return "", err
	}
	if err := s.guard(ctx); err != nil {
		return "", err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return "", ErrSessionClosed
	}
	available = MaxJobsPerAttempt - s.started - s.reserved
	if len(frozen) > available {
		return "", fmt.Errorf("%w: %d job slots remain", ErrAttemptLimit, max(0, available))
	}
	if err := s.validateHistoricalInputsLocked(frozen); err != nil {
		return "", err
	}
	if err := s.validateReplacementsLocked(frozen, ordinal); err != nil {
		return "", err
	}
	batch := &batchRun{id: uuid.NewString(), ordinal: ordinal, jobs: make([]*jobRun, len(frozen))}
	if s.config.SaveBatch != nil {
		if err := s.config.SaveBatch(ctx, batch.id, ordinal, frozen); err != nil {
			return "", err
		}
	}
	for i, job := range frozen {
		batch.jobs[i] = &jobRun{job: job, state: JobQueued, candidateByName: make(map[string]sandboxartifact.Ref)}
	}
	s.batches = append(s.batches, batch)
	s.batchByID[batch.id] = batch
	s.reserved += len(batch.jobs)
	s.scheduleLocked()
	return batch.id, nil
}

func (s *Session) validateReplacements(jobs []Job, ordinal int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.validateReplacementsLocked(jobs, ordinal)
}

func (s *Session) validateReplacementsLocked(jobs []Job, ordinal int) error {
	for _, job := range jobs {
		if job.Replaces == nil {
			continue
		}
		if strings.TrimSpace(job.Replaces.BatchID) == "" || strings.TrimSpace(job.Replaces.JobKey) == "" {
			return fmt.Errorf("%w: replacement for job %q requires batch and job keys", ErrInvalidBatch, job.Key)
		}
		if previous := s.batchByID[job.Replaces.BatchID]; previous != nil {
			if previous.ordinal >= ordinal {
				return fmt.Errorf("%w: replacement source must be from an earlier batch", ErrInvalidBatch)
			}
			index := indexJob(previous, job.Replaces.JobKey)
			if index < 0 || previous.jobs[index].review == nil || previous.jobs[index].review.Decision.Action != ReviewRework {
				return fmt.Errorf("%w: replacement source %s/%s is not marked for rework", ErrInvalidBatch, job.Replaces.BatchID, job.Replaces.JobKey)
			}
			continue
		}
		foundBatch := false
		for _, previous := range s.history {
			if previous.ID != job.Replaces.BatchID {
				continue
			}
			foundBatch = true
			foundJob := false
			for _, priorJob := range previous.Jobs {
				if priorJob.Job.Key == job.Replaces.JobKey && priorJob.Review != nil && priorJob.Review.Decision.Action == ReviewRework {
					foundJob = true
					break
				}
			}
			if !foundJob {
				return fmt.Errorf("%w: replacement source %s/%s is not marked for rework", ErrInvalidBatch, job.Replaces.BatchID, job.Replaces.JobKey)
			}
			break
		}
		if !foundBatch {
			return fmt.Errorf("%w: replacement source batch %q does not exist", ErrInvalidBatch, job.Replaces.BatchID)
		}
	}
	return nil
}

func (s *Session) validateHistoricalInputs(jobs []Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.validateHistoricalInputsLocked(jobs)
}

func (s *Session) validateHistoricalInputsLocked(jobs []Job) error {
	batchKeys := make(map[string]bool, len(jobs))
	for _, job := range jobs {
		batchKeys[job.Key] = true
	}
	for _, job := range jobs {
		for _, input := range job.Inputs {
			if input.Kind != InputResult || batchKeys[input.ID] {
				continue
			}
			result, ok := s.results[input.ID]
			if !ok || !result.accepted || !result.valid {
				return fmt.Errorf("%w: job %q references unaccepted result %q", ErrUnknownReference, job.Key, input.ID)
			}
			if job.IndependentGroup != "" && result.lineage[job.IndependentGroup] {
				return fmt.Errorf("%w: blind review group %q cannot receive result %q or its ancestors", ErrInvalidBatch, job.IndependentGroup, input.ID)
			}
		}
	}
	return nil
}

func (s *Session) scheduleLocked() {
	if s.closed || s.ctx.Err() != nil {
		s.cancelQueuedLocked("parent run ended")
		return
	}
	for changed := true; changed; {
		changed = false
		for _, batch := range s.batches {
			jobByKey := make(map[string]*jobRun, len(batch.jobs))
			for _, job := range batch.jobs {
				jobByKey[job.job.Key] = job
			}
			for _, job := range batch.jobs {
				if job.state != JobQueued {
					continue
				}
				ready, failedBy := dependenciesReady(job, jobByKey)
				if failedBy != "" {
					job.state = JobBlocked
					job.errText = "prerequisite did not succeed: " + failedBy
					job.finishedAt = time.Now()
					s.reserved--
					changed = true
					continue
				}
				if !ready {
					continue
				}
				if job.readyAt.IsZero() {
					job.readyAt = time.Now()
				}
				if s.runActive >= maxRunConcurrentJobs {
					continue
				}
				inputs, lineage, err := s.resolveInputsLocked(batch, job, jobByKey)
				if err != nil {
					job.state = JobFailed
					job.errText = err.Error()
					job.finishedAt = time.Now()
					s.reserved--
					changed = true
					continue
				}
				job.inputs = inputs
				job.lineage = lineage
				job.state = JobWaitingSlot
				s.runActive++
				s.waitGroup.Add(1)
				go s.runJob(batch, job, jobByKey)
				changed = true
			}
		}
	}
	s.signalLocked()
}

func dependenciesReady(job *jobRun, jobs map[string]*jobRun) (bool, string) {
	seen := make(map[string]bool)
	dependencies := append([]string(nil), job.job.DependsOn...)
	for _, input := range job.job.Inputs {
		if input.Kind == InputResult {
			if _, ok := jobs[input.ID]; ok {
				dependencies = append(dependencies, input.ID)
			}
		} else if input.Kind == InputArtifact {
			upstream := jobs[input.ID]
			if upstream == nil {
				return false, input.ID
			}
			switch upstream.state {
			case JobRunning:
				if _, available := upstream.candidateByName[input.Name]; available {
					continue
				}
				return false, ""
			case JobSucceeded:
				if _, available := upstream.candidateByName[input.Name]; available && (upstream.review == nil || upstream.review.Decision.Action == ReviewAccept) {
					continue
				}
				return false, input.ID
			case JobQueued, JobWaitingSlot:
				return false, ""
			default:
				return false, input.ID
			}
		}
	}
	for _, key := range dependencies {
		if seen[key] {
			continue
		}
		seen[key] = true
		dependency := jobs[key]
		if dependency == nil {
			return false, key
		}
		switch dependency.state {
		case JobSucceeded:
			continue
		case JobQueued, JobWaitingSlot, JobRunning:
			return false, ""
		default:
			return false, key
		}
	}
	return true, ""
}

func (s *Session) resolveInputsLocked(batch *batchRun, job *jobRun, jobs map[string]*jobRun) ([]ResolvedInput, map[string]bool, error) {
	resolved := make([]ResolvedInput, len(job.job.Inputs))
	lineage := make(map[string]bool)
	if job.job.IndependentGroup != "" {
		lineage[job.job.IndependentGroup] = true
	}
	for i, input := range job.job.Inputs {
		item := ResolvedInput{Input: input}
		switch input.Kind {
		case InputText:
			item.Body = input.Text
		case InputMaterial, InputAttachment:
			// The adapter resolves only the explicitly authorized ID.
		case InputResult:
			var result *storedResult
			if upstream := jobs[input.ID]; upstream != nil {
				if upstream.state != JobSucceeded || upstream.result == nil || upstream.outcome == nil {
					return nil, nil, fmt.Errorf("upstream result %q is not available", input.ID)
				}
				result = s.results[upstream.result.ID]
			} else {
				result = s.results[input.ID]
				if result == nil || !result.accepted || !result.valid {
					return nil, nil, fmt.Errorf("%w: %q", ErrUnknownReference, input.ID)
				}
			}
			if result == nil {
				return nil, nil, fmt.Errorf("%w: %q", ErrUnknownReference, input.ID)
			}
			if job.job.IndependentGroup != "" && result.lineage[job.job.IndependentGroup] {
				return nil, nil, fmt.Errorf("blind review group %q cannot receive result %q or its ancestors", job.job.IndependentGroup, input.ID)
			}
			ref := result.ref
			item.Result = &ref
			item.Body = result.outcome.Body
			item.Summary = result.outcome.Summary
			item.Evidence = cloneEvidence(result.outcome.Evidence)
			item.Gaps = append([]string(nil), result.outcome.Gaps...)
			for group := range result.lineage {
				lineage[group] = true
			}
		case InputArtifact:
			upstream := jobs[input.ID]
			if upstream == nil {
				return nil, nil, fmt.Errorf("%w: artifact producer %q is not in this batch", ErrUnknownReference, input.ID)
			}
			ref, ok := upstream.candidateByName[input.Name]
			if !ok {
				return nil, nil, fmt.Errorf("artifact %q from producer %q is not available", input.Name, input.ID)
			}
			if job.job.IndependentGroup != "" && upstream.lineage[job.job.IndependentGroup] {
				return nil, nil, fmt.Errorf("blind review group %q cannot receive artifact %q or its ancestors", job.job.IndependentGroup, ref.ID)
			}
			copyRef := ref
			item.Artifact = &copyRef
			for group := range upstream.lineage {
				lineage[group] = true
			}
		}
		resolved[i] = item
	}
	return resolved, lineage, nil
}

func (s *Session) runJob(batch *batchRun, job *jobRun, jobByKey map[string]*jobRun) {
	defer s.waitGroup.Done()
	select {
	case s.manager.process <- struct{}{}:
		defer func() { <-s.manager.process }()
	case <-s.ctx.Done():
		s.finishJob(batch, job, Outcome{}, s.ctx.Err(), false)
		return
	}
	if err := s.guard(s.ctx); err != nil {
		s.finishJob(batch, job, Outcome{}, err, false)
		return
	}
	s.mu.Lock()
	if s.ctx.Err() != nil || job.state != JobWaitingSlot {
		s.mu.Unlock()
		s.finishJob(batch, job, Outcome{}, context.Canceled, false)
		return
	}
	if dependency := artifactInputBlockedBy(job, jobByKey); dependency != "" {
		job.state = JobBlocked
		job.errText = "artifact producer did not succeed before a runner slot opened: " + dependency
		job.finishedAt = time.Now()
		s.runActive--
		if s.reserved > 0 {
			s.reserved--
		}
		s.scheduleLocked()
		s.signalLocked()
		s.mu.Unlock()
		return
	}
	job.state = JobRunning
	job.attempt = uuid.NewString()
	job.startedAt = time.Now()
	s.started++
	s.reserved--
	s.mu.Unlock()

	invocation := s.invocation(batch, job, jobByKey)
	outcome, runErr := s.manager.runner.Execute(s.ctx, invocation)
	if err := s.guard(s.ctx); err != nil {
		runErr = err
	}
	var artifactErr error
	outcome, artifactErr = s.collectOutcomeArtifacts(invocation, job, outcome)
	if artifactErr != nil {
		runErr = errors.Join(runErr, artifactErr)
	}
	if runErr == nil && strings.TrimSpace(outcome.Body) == "" && strings.TrimSpace(outcome.Summary) == "" && len(outcome.Gaps) == 0 && len(outcome.Artifacts) == 0 {
		runErr = errors.New("runner returned an empty result")
	}
	s.finishJob(batch, job, outcome, runErr, true)
}

func artifactInputBlockedBy(job *jobRun, jobs map[string]*jobRun) string {
	for _, resolved := range job.inputs {
		if resolved.Input.Kind != InputArtifact {
			continue
		}
		upstream := jobs[resolved.Input.ID]
		if upstream == nil || resolved.Artifact == nil {
			return resolved.Input.ID
		}
		switch upstream.state {
		case JobRunning:
			if upstream.candidateByName[resolved.Input.Name] == *resolved.Artifact {
				continue
			}
		case JobSucceeded:
			if upstream.candidateByName[resolved.Input.Name] == *resolved.Artifact && (upstream.review == nil || upstream.review.Decision.Action == ReviewAccept) {
				continue
			}
		}
		return resolved.Input.ID
	}
	return ""
}

func (s *Session) candidateReady(ctx context.Context, batch *batchRun, job *jobRun, expected sandboxartifact.Job, ref sandboxartifact.Ref) error {
	if ctx == nil {
		return errors.New("subagent: artifact callback context is required")
	}
	if err := s.guard(ctx); err != nil {
		return err
	}
	if err := validateArtifactForJob(ref, expected); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if job.state != JobRunning || job.attempt != expected.Attempt {
		return fmt.Errorf("subagent: artifact producer %q is no longer running this attempt", job.job.Key)
	}
	for _, previous := range job.candidates {
		if previous.ID == ref.ID && previous != ref {
			return fmt.Errorf("subagent: artifact id %q identifies multiple versions", ref.ID)
		}
	}
	s.publishCandidateLocked(job, ref)
	s.scheduleLocked()
	s.signalLocked()
	return nil
}

func (s *Session) collectOutcomeArtifacts(invocation Invocation, job *jobRun, outcome Outcome) (Outcome, error) {
	s.mu.Lock()
	candidates := append([]sandboxartifact.Ref(nil), job.candidates...)
	s.mu.Unlock()
	validCandidates := make([]sandboxartifact.Ref, 0, len(candidates))
	for _, ref := range candidates {
		if err := validateArtifactForJob(ref, invocation.SandboxJob()); err != nil {
			outcome.Artifacts = nil
			return outcome, err
		}
		validCandidates = appendUniqueArtifact(validCandidates, ref)
	}
	artifacts := make([]sandboxartifact.Ref, 0, len(outcome.Artifacts)+len(validCandidates))
	seen := make(map[string]sandboxartifact.Ref, len(outcome.Artifacts)+len(validCandidates))
	add := func(ref sandboxartifact.Ref) error {
		if err := validateArtifactForJob(ref, invocation.SandboxJob()); err != nil {
			return err
		}
		if previous, exists := seen[ref.ID]; exists {
			if previous != ref {
				return fmt.Errorf("subagent: artifact id %q identifies multiple versions", ref.ID)
			}
			return nil
		}
		seen[ref.ID] = ref
		artifacts = append(artifacts, ref)
		return nil
	}
	var artifactErr error
	for _, ref := range outcome.Artifacts {
		if err := add(ref); err != nil {
			artifactErr = err
			break
		}
	}
	for _, ref := range validCandidates {
		if err := add(ref); err != nil {
			if artifactErr == nil {
				artifactErr = err
			}
			break
		}
	}
	if artifactErr != nil {
		outcome.Artifacts = validCandidates
		return outcome, artifactErr
	}
	outcome.Artifacts = artifacts
	return outcome, nil
}

func appendUniqueArtifact(artifacts []sandboxartifact.Ref, ref sandboxartifact.Ref) []sandboxartifact.Ref {
	for _, item := range artifacts {
		if item.ID == ref.ID {
			return artifacts
		}
	}
	return append(artifacts, ref)
}

func (s *Session) publishCandidateLocked(job *jobRun, ref sandboxartifact.Ref) {
	for _, previous := range job.candidates {
		if previous.ID == ref.ID {
			return
		}
	}
	job.candidates = append(job.candidates, ref)
	if job.candidateByName == nil {
		job.candidateByName = make(map[string]sandboxartifact.Ref)
	}
	if _, alreadyBound := job.candidateByName[ref.Name]; !alreadyBound {
		job.candidateByName[ref.Name] = ref
	}
}

func validateArtifactForJob(ref sandboxartifact.Ref, expected sandboxartifact.Job) error {
	if expected.Validate() != nil {
		return fmt.Errorf("subagent: artifact job identity is incomplete")
	}
	if ref.ID == "" || strings.TrimSpace(ref.Name) == "" || ref.Size < 0 || ref.Producer != expected {
		return fmt.Errorf("subagent: artifact %q does not belong to producer %s/%s attempt %s", ref.ID, expected.Batch, expected.Key, expected.Attempt)
	}
	digest, err := hex.DecodeString(ref.SHA256)
	if err != nil || len(digest) != sha256.Size {
		return fmt.Errorf("subagent: artifact %q has an invalid SHA-256 digest", ref.ID)
	}
	return nil
}

func (s *Session) finishJob(batch *batchRun, job *jobRun, outcome Outcome, runErr error, started bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runActive--
	for _, candidate := range job.candidates {
		found := false
		for _, artifact := range outcome.Artifacts {
			if artifact.ID == candidate.ID {
				found = true
				break
			}
		}
		if !found {
			outcome.Artifacts = append(outcome.Artifacts, candidate)
		}
	}
	job.finishedAt = time.Now()
	if outcome.ModelCalls > 0 || outcome.Body != "" || outcome.Summary != "" || len(outcome.Gaps) > 0 || len(outcome.Artifacts) > 0 {
		copied := cloneOutcome(outcome)
		job.outcome = &copied
	}
	if s.ctx.Err() != nil {
		job.state = JobCancelled
		if s.ctx.Err() != context.Canceled {
			job.errText = s.ctx.Err().Error()
		}
	} else if runErr != nil {
		job.state = JobFailed
		job.errText = runErr.Error()
	} else {
		copied := cloneOutcome(outcome)
		job.outcome = &copied
		for _, artifact := range outcome.Artifacts {
			s.publishCandidateLocked(job, artifact)
		}
		ref := ResultRef{ID: uuid.NewString(), BatchID: batch.id, JobKey: job.job.Key, Version: textpage.Version(outcome.Body)}
		job.result = &ref
		state := JobSucceeded
		if outcome.NeedsInput {
			state = JobNeedsInput
		}
		job.state = state
		lineage := cloneSet(job.lineage)
		stored := &storedResult{ref: ref, job: job.job, outcome: copied, accepted: false, valid: true, dependencies: resultInputIDs(job.inputs), runtime: job, lineage: lineage}
		s.results[ref.ID] = stored
	}
	if s.ctx.Err() == nil && s.config.SaveOutcome != nil {
		saved := s.jobArchiveLocked(job)
		saved.Published = append([]sandboxartifact.Ref(nil), job.candidates...)
		if err := s.config.SaveOutcome(s.ctx, batch.id, saved); err != nil {
			if job.result != nil {
				delete(s.results, job.result.ID)
			}
			job.result = nil
			job.state = JobFailed
			job.errText = fmt.Sprintf("saving job outcome: %v", err)
			s.persistErr = fmt.Errorf("subagent: persist job outcome: %w", err)
			s.cancel()
		}
	}
	if !started && s.reserved > 0 && job.state != JobSucceeded && job.state != JobNeedsInput {
		s.reserved--
	}
	s.scheduleLocked()
	s.signalLocked()
}

func (s *Session) invocation(batch *batchRun, job *jobRun, jobs map[string]*jobRun) Invocation {
	definition := freezeDefinition(*job.job.Frozen)
	invocation := Invocation{
		RunID:      s.config.RunID,
		TaskID:     s.config.TaskID,
		Revision:   s.config.Revision,
		Deadline:   s.config.Deadline,
		BatchID:    batch.id,
		Job:        cloneJobs([]Job{job.job})[0],
		Definition: definition,
		Inputs:     cloneResolvedInputs(job.inputs),
		Attempt:    job.attempt,
	}
	invocation.CandidateReady = func(ctx context.Context, ref sandboxartifact.Ref) error {
		return s.candidateReady(ctx, batch, job, invocation.SandboxJob(), ref)
	}
	if definition.Executor == "general" {
		for _, candidate := range batch.jobs {
			if candidate == job {
				continue
			}
			if hasDependency(candidate.job, job.job.Key) {
				invocation.Neighbors = append(invocation.Neighbors, JobNeighbor{Key: candidate.job.Key, Definition: candidate.job.Definition, Goal: candidate.job.Goal})
			}
			if hasDependency(job.job, candidate.job.Key) {
				invocation.Neighbors = append(invocation.Neighbors, JobNeighbor{Key: candidate.job.Key, Definition: candidate.job.Definition, Goal: candidate.job.Goal})
			}
		}
	}
	return invocation
}

func hasDependency(job Job, key string) bool {
	for _, dependency := range job.DependsOn {
		if dependency == key {
			return true
		}
	}
	for _, input := range job.Inputs {
		if (input.Kind == InputResult || input.Kind == InputArtifact) && input.ID == key {
			return true
		}
	}
	return false
}

func resultInputIDs(inputs []ResolvedInput) []string {
	ids := make([]string, 0, len(inputs))
	seen := make(map[string]bool)
	for _, input := range inputs {
		if input.Result != nil && !seen[input.Result.ID] {
			seen[input.Result.ID] = true
			ids = append(ids, input.Result.ID)
		}
		if input.Artifact != nil && !seen[input.Artifact.ID] {
			seen[input.Artifact.ID] = true
			ids = append(ids, input.Artifact.ID)
		}
	}
	return ids
}
