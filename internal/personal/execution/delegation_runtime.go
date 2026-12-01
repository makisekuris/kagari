package execution

import (
	"github.com/cloudwego/eino/components/model"

	"kagari/internal/config"
	"kagari/internal/personal/subagent"
	"kagari/internal/personal/subagentmodel"
)

type delegationStore interface {
	DelegationRepository
	SandboxJobRepository
}

// NewDelegations shares the configured roles and process slots across workers.
// TaskExecutor creates a fresh session for each parent run.
func NewDelegations(cfg config.Config, text, vision model.AgenticModel, store delegationStore, options SandboxOptions) (*Delegations, error) {
	catalog, err := subagentmodel.NewCatalog(cfg, text, vision)
	if err != nil {
		return nil, err
	}
	runnerCfg := subagentmodel.RunnerConfig{Catalog: catalog, Materials: store, Files: store, MaxIterations: cfg.Agent.MaxIterations}
	if options.Backend != nil {
		runnerCfg.SandboxRun = SandboxInvocationRunner(options.Backend, store)
	}
	runner, err := subagentmodel.NewRunner(runnerCfg)
	if err != nil {
		return nil, err
	}
	manager, err := subagent.NewManager(subagent.ManagerConfig{Definitions: catalog.Definitions(), Runner: runner})
	if err != nil {
		return nil, err
	}
	return &Delegations{Manager: manager, Store: store, Sandbox: options}, nil
}
