package subagent

import (
	"context"
	"errors"
	"sync"
	"time"

	"kagari/internal/personal/sandboxartifact"
)

const maxRunConcurrentJobs = DefaultRunConcurrency

type jobRun struct {
	job             Job
	state           JobState
	inputs          []ResolvedInput
	lineage         map[string]bool
	attempt         string
	candidates      []sandboxartifact.Ref
	candidateByName map[string]sandboxartifact.Ref
	outcome         *Outcome
	result          *ResultRef
	errText         string
	review          *ReviewRecord
	reviewHistory   []ReviewRecord
	readyAt         time.Time
	startedAt       time.Time
	finishedAt      time.Time
}

type batchRun struct {
	id      string
	ordinal int
	jobs    []*jobRun
}

type storedResult struct {
	ref           ResultRef
	job           Job
	outcome       Outcome
	accepted      bool
	valid         bool
	dependencies  []string
	invalidatedBy []ResultRef
	runtime       *jobRun
	archive       *JobArchive
	lineage       map[string]bool
}

type Session struct {
	manager *Manager
	config  SessionConfig
	ctx     context.Context
	cancel  context.CancelFunc

	mu                 sync.Mutex
	waitMu             sync.Mutex
	reviewMu           sync.Mutex
	submitMu           sync.Mutex
	commitMu           sync.Mutex
	notify             chan struct{}
	batchByID          map[string]*batchRun
	batches            []*batchRun
	history            []BatchArchive
	results            map[string]*storedResult
	seenPreviews       map[string]bool
	emptyPreviewMarked map[string]bool
	previewByID        map[string]PreviewRequest
	pendingPreviews    []PreviewRequest
	committedPreviews  map[string]PreviewCommit
	runActive          int
	started            int
	reserved           int
	persistErr         error
	closed             bool
	waitGroup          sync.WaitGroup
	pollInterval       time.Duration
}

var (
	ErrSessionClosed   = errors.New("delegation session closed")
	ErrBatchNotFound   = errors.New("delegation batch not found")
	ErrResultNotFound  = errors.New("delegation result not found")
	ErrReviewConflict  = errors.New("delegation review conflicts with dependencies")
	ErrPreviewNotFound = errors.New("preview request not found")
)
