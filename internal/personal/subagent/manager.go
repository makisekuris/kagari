package subagent

import (
	"context"
	"errors"
	"fmt"
	"time"
)

type Manager struct {
	definitions []Definition
	byName      map[string]Definition
	runner      Runner
	process     chan struct{}
}

func NewManager(config ManagerConfig) (*Manager, error) {
	if config.Runner == nil {
		return nil, errors.New("subagent: runner is required")
	}
	limit := config.ProcessConcurrency
	if limit == 0 {
		limit = DefaultProcessSlots
	}
	if limit < 1 {
		return nil, errors.New("subagent: process concurrency must be positive")
	}
	definitions := make([]Definition, 0, len(config.Definitions))
	byName := make(map[string]Definition, len(config.Definitions))
	for _, item := range config.Definitions {
		definition := freezeDefinition(item)
		if err := validateDefinition(definition); err != nil {
			return nil, fmt.Errorf("subagent: %w", err)
		}
		if _, exists := byName[definition.Name]; exists {
			return nil, fmt.Errorf("subagent: duplicate definition %q", definition.Name)
		}
		byName[definition.Name] = definition
		definitions = append(definitions, definition)
	}
	return &Manager{
		definitions: definitions,
		byName:      byName,
		runner:      config.Runner,
		process:     make(chan struct{}, limit),
	}, nil
}

func (m *Manager) Definitions() []Definition {
	out := make([]Definition, len(m.definitions))
	for i, definition := range m.definitions {
		out[i] = freezeDefinition(definition)
	}
	return out
}

func (m *Manager) NewSession(parent context.Context, config SessionConfig) (*Session, error) {
	if parent == nil {
		return nil, errors.New("subagent: parent context is required")
	}
	if config.RunID <= 0 || config.TaskID <= 0 || config.Revision <= 0 {
		return nil, errors.New("subagent: positive run, task, and revision ids are required")
	}
	if config.PreviewPollInterval <= 0 {
		config.PreviewPollInterval = 250 * time.Millisecond
	}
	ctx := parent
	cancel := func() {}
	if !config.Deadline.IsZero() {
		var deadlineCancel context.CancelFunc
		ctx, deadlineCancel = context.WithDeadline(parent, config.Deadline)
		cancel = deadlineCancel
	} else {
		var contextCancel context.CancelFunc
		ctx, contextCancel = context.WithCancel(parent)
		cancel = contextCancel
	}
	session := &Session{
		manager:            m,
		config:             config,
		ctx:                ctx,
		cancel:             cancel,
		notify:             make(chan struct{}),
		batchByID:          make(map[string]*batchRun),
		results:            make(map[string]*storedResult),
		seenPreviews:       make(map[string]bool),
		emptyPreviewMarked: make(map[string]bool),
		previewByID:        make(map[string]PreviewRequest),
		committedPreviews:  make(map[string]PreviewCommit),
		pollInterval:       config.PreviewPollInterval,
	}
	if err := session.restoreHistorical(config.HistoricalArchives); err != nil {
		cancel()
		return nil, err
	}
	return session, nil
}
