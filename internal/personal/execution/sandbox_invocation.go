package execution

import (
	"context"
	"errors"

	"github.com/cloudwego/eino/components/tool"

	"kagari/internal/personal/sandboxartifact"
	"kagari/internal/personal/subagent"
	"kagari/internal/sandbox"
)

type SandboxJobRepository interface {
	Repository
	sandboxartifact.Repository
	BindInput(context.Context, sandboxartifact.Job, sandboxartifact.Ref) error
}

// SandboxInvocationRunner binds the scheduler's exact input versions to the new
// attempt before lending the model tools for that attempt's private Box.
func SandboxInvocationRunner(backend sandbox.Backend, store SandboxJobRepository) func(context.Context, subagent.Invocation, func(context.Context, []tool.BaseTool) error) ([]sandboxartifact.Ref, error) {
	return func(ctx context.Context, inv subagent.Invocation, execute func(context.Context, []tool.BaseTool) error) ([]sandboxartifact.Ref, error) {
		job := inv.SandboxJob()
		spec := SandboxJobSpec{Job: job, CandidateReady: inv.CandidateReady}
		for _, in := range inv.Inputs {
			switch in.Input.Kind {
			case subagent.InputAttachment:
				spec.AttachmentIDs = append(spec.AttachmentIDs, in.Input.ID)
			case subagent.InputArtifact:
				ref := in.Artifact
				if ref == nil || ref.Producer.Batch != inv.BatchID || ref.Producer.Key != in.Input.ID || ref.Name != in.Input.Name {
					return nil, errors.New("artifact input does not match the scheduled producer and filename")
				}
				if err := store.BindInput(ctx, job, *ref); err != nil {
					return nil, err
				}
				spec.Inputs = append(spec.Inputs, *ref)
			}
		}
		return RunSandboxJob(ctx, backend, store, store, spec, execute)
	}
}
