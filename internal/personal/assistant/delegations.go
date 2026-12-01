package assistant

import (
	"context"
	"errors"
	"strings"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"

	"kagari/internal/personal"
	"kagari/internal/personal/subagent"
)

// Delegations shares the enabled role list with the background task executor.
type Delegations struct {
	Definitions []subagent.Definition
	Store       interface {
		personal.DelegationPreviewRepository
		TaskRequestJobs(context.Context, int64, string, string) ([]subagent.Job, error)
		ContinueTaskWithJobs(context.Context, int64, string, int64, int64, string, bool, []subagent.Job) (personal.Task, personal.Run, error)
	}
}

func (d *Delegations) freeze(ctx context.Context, eventID int64, key, operation string, specs []subagent.JobSpec) ([]subagent.Job, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	if d == nil {
		return nil, errors.New("subagent delegation is unavailable")
	}
	saved, err := d.Store.TaskRequestJobs(ctx, eventID, key, operation)
	if err != nil {
		return nil, err
	}
	if len(saved) > 0 {
		return saved, nil
	}
	jobs := make([]subagent.Job, 0, len(specs))
	for _, spec := range specs {
		jobs = append(jobs, spec.Job())
	}
	return subagent.FreezeJobs(d.Definitions, jobs)
}

func (d *Delegations) instruction() string {
	var b strings.Builder
	b.WriteString("For substantial work create one background task with its selected attachments and explicit requirements. You may specify its first batch in jobs (key, definition, goal, acceptance, inputs); otherwise the executor chooses. Return to the conversation when queued. Available definitions:")
	for _, def := range d.Definitions {
		b.WriteString("\n- " + def.Name + " (" + def.Executor + "): " + def.Output)
	}
	for _, def := range d.Definitions {
		if def.Executor == "sandbox" {
			b.WriteString("\nFor sandbox tasks that produce files, freeze file_delivery with only the user-facing outputs in delivery order. When multiple files depend on one processing result, use one Task and first-batch DAG: file_delivery.shared_input names the producer and exact filename; each output job must consume that artifact directly and must not also consume the original attachment. Set files_only only when the requested files satisfy the whole request. Do not infer shared processing from filenames or extensions.")
			b.WriteString(`
A sandbox job can export a file for other sandbox jobs in the same batch. Set the consumer input to {"kind":"artifact","id":"producer_key","name":"output.csv"} and specify that export name in the producer goal. Multiple consumers get the same version. Use depends_on only for work that requires the producer to finish.`)
			break
		}
	}
	b.WriteString("\nFor a status question consult task/run state. When the owner explicitly asks to see completed parts early, use request_delegation_preview for that active run. Continue answering other messages. At settlement give the complete verified answer, call out corrections to earlier findings and any uncovered items. If independent reviews disagree, re-read the sources and disclose remaining uncertainty; commission another review only if it can resolve a specific open question. Judge completion against the owner's required coverage.")
	return b.String()
}

type previewRequestReply struct {
	OK      bool                               `json:"ok"`
	Request *personal.DelegationPreviewRequest `json:"request,omitempty"`
	Error   string                             `json:"error,omitempty"`
}

func (p *personalTools) previewTool() (tool.BaseTool, error) {
	return utils.InferTool("request_delegation_preview", "用户明确要求先看已完成部分时，为该运行中的任务登记一次核验与提前交付。通过 list_runs 查找当前 run_id。", func(ctx context.Context, args struct {
		TaskID   int64 `json:"task_id"`
		Revision int64 `json:"revision"`
		RunID    int64 `json:"run_id"`
	}) (previewRequestReply, error) {
		if err := p.directUserMutation(); err != nil {
			return previewRequestReply{Error: err.Error()}, nil
		}
		req, _, err := p.delegations.Store.RequestDelegationPreview(ctx, p.event.ID, args.TaskID, args.Revision, args.RunID)
		if errors.Is(err, personal.ErrDelegationPreviewInactive) || errors.Is(err, personal.ErrRecordNotFound) {
			return previewRequestReply{Error: "任务状态已变化，请重新读取任务或最新阶段的成果。"}, nil
		}
		if err != nil {
			return previewRequestReply{}, err
		}
		if req.Status == personal.DelegationPreviewInvalid {
			return previewRequestReply{Error: "原版本已结束，请读取最新阶段。"}, nil
		}
		p.addTaskID(args.TaskID)
		p.addSupplementalTask(args.TaskID, personal.DeliveryStatus)
		return previewRequestReply{OK: true, Request: &req}, nil
	})
}
