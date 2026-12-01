package execution

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"

	"kagari/internal/channel"
	"kagari/internal/personal"
	"kagari/internal/personal/agentctx"
	"kagari/internal/personal/sandboxartifact"
	"kagari/internal/sandbox"
)

// SandboxJobSpec is built by the parent scheduler for one code-authorized attempt.
// The scheduler binds each exact candidate version to Job before starting its consumer.
type SandboxJobSpec struct {
	Job           sandboxartifact.Job
	AttachmentIDs []string
	Inputs        []sandboxartifact.Ref
	// CandidateReady may bind a complete version to downstream jobs while its
	// producer continues. Use the immutable ref ID for idempotent dispatch.
	CandidateReady func(context.Context, sandboxartifact.Ref) error
}

// RunSandboxJob lends a job-private set of tools to execute for the duration of its call.
// The runner supplies the assignment to its model, uses the provided context, and
// invokes these tools sequentially. Different calls may run concurrently.
func RunSandboxJob(ctx context.Context, backend sandbox.Backend, store Repository, artifacts sandboxartifact.Repository, spec SandboxJobSpec, execute func(context.Context, []tool.BaseTool) error) (candidates []sandboxartifact.Ref, err error) {
	if backend == nil || artifacts == nil || execute == nil {
		return nil, errors.New("sandbox job requires a backend, an artifact store and a runner")
	}
	if err := spec.Job.Validate(); err != nil {
		return nil, err
	}
	if spec.Job.Image != backend.ImageReference() {
		return nil, errors.New("the job's frozen image differs from the configured sandbox image")
	}
	run := personal.Run{Kind: personal.RunTask, ID: spec.Job.RunID, TaskID: spec.Job.TaskID, Revision: spec.Job.Revision}
	current, err := activeTaskRun(ctx, store, run)
	if err != nil {
		return nil, err
	}
	input, err := personal.DecodeTaskInput(current.Input)
	if err != nil {
		return nil, err
	}
	taskAttachments := make(map[string]bool, len(input.Attachments))
	for _, file := range input.Attachments {
		taskAttachments[file.ID] = true
	}
	allowed := make(map[string]bool, len(spec.AttachmentIDs))
	for _, id := range spec.AttachmentIDs {
		if id == "" || !taskAttachments[id] {
			return nil, errors.New("job attachment is not assigned to its parent run")
		}
		allowed[id] = true
	}
	inputs := make(map[string]sandboxartifact.Ref, len(spec.Inputs))
	for _, ref := range spec.Inputs {
		if ref.Producer.TaskID != run.TaskID || ref.Producer.RunID != run.ID || ref.Producer.Revision != run.Revision || ref.Producer == spec.Job {
			return nil, errors.New("job artifact input must come from another job in this parent run and revision")
		}
		if ref.ID == "" || len(ref.SHA256) != sha256.Size*2 || ref.Size < 0 || ref.Size > channel.MaxFileBytes {
			return nil, errors.New("invalid job artifact reference")
		}
		if _, exists := inputs[ref.ID]; exists {
			return nil, errors.New("duplicate job artifact input")
		}
		inputs[ref.ID] = ref
	}

	owner, err := json.Marshal(spec.Job)
	if err != nil {
		return nil, err
	}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	job := &stageSandbox{owner: string(owner), options: SandboxOptions{Backend: backend}, guard: func(callCtx context.Context) error {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		if err := checkTaskRun(callCtx, store, run); err != nil {
			stop(err)
			return err
		}
		return nil
	}}
	defer func() {
		if job.box != nil {
			err = errors.Join(err, job.box.Close(context.WithoutCancel(ctx)))
		}
		if guardErr := job.guard(ctx); guardErr != nil {
			err = errors.Join(err, guardErr)
		}
		if err != nil {
			candidates = nil
		}
	}()
	tools, err := job.inputTools(store, allowed)
	if err != nil {
		return nil, err
	}
	hand := jobHandoff{box: job, producer: spec.Job, store: artifacts, inputs: inputs, stop: stop, ready: spec.CandidateReady}
	read, err := utils.InferTool("import_artifact", "将分配给当前作业的精确产物版本复制到沙箱相对路径 path。请提供输入引用中的 id 和 sha256。", hand.importFile)
	if err != nil {
		return nil, err
	}
	write, err := utils.InferTool("export_artifact", "将沙箱中选定的普通文件保存为候选交接产物。返回不可变版本、SHA-256 和生产作业，供父执行器分配或核验。", hand.exportFile)
	if err != nil {
		return nil, err
	}
	err = execute(ctx, agentctx.BoundTools(append(tools, read, write)))
	return hand.candidates, err
}
