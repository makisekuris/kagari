package execution

import (
	"context"

	"kagari/internal/domain"
	"kagari/internal/personal"
	"kagari/internal/personal/agentctx"
)

type Repository interface {
	agentctx.BudgetRepository
	agentctx.MemoryRepository
	agentctx.ReadRepository
	agentctx.ProgressRepository
	personal.TaskInputProcessingRepository
	SaveSource(context.Context, int64, string, domain.Source) (domain.SourceRef, error)
	Task(context.Context, int64) (*personal.Task, error)
}

// SandboxRepository can discard an export if its run is revoked while the bytes are being saved.
type SandboxRepository interface {
	Repository
	DeleteAttachment(context.Context, string) error
}
