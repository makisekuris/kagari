package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"go.uber.org/zap"

	"kagari/internal/agent"
	"kagari/internal/channel"
	"kagari/internal/logging"
	"kagari/internal/personal"
	"kagari/internal/personal/agentctx"
	"kagari/internal/personal/sandboxartifact"
	"kagari/internal/personal/subagent"
	"kagari/internal/textpage"
)

type DelegationRepository interface {
	SandboxRepository
	FileOutputsReviewed(context.Context, personal.Run, int) (bool, error)
	personal.DelegationPreviewRepository
	DelegationBatches(context.Context, personal.Run) ([]subagent.BatchArchive, error)
	SaveDelegationBatch(context.Context, personal.Run, string, int, []subagent.Job) error
	SaveDelegationOutcome(context.Context, personal.Run, string, subagent.JobArchive) error
	BindDelegationJobs(context.Context, personal.Run, int, []subagent.Job) ([]subagent.Job, error)
	PersistDelegationReviews(context.Context, []subagent.ReviewRecord) error
}

// Delegations is shared by the workers. Each execution attempt gets a new Session.
type Delegations struct {
	Manager *subagent.Manager
	Store   DelegationRepository
	Sandbox SandboxOptions
}

func (d *Delegations) TaskExecutor(engine *agent.Engine, directory string) personal.ExecuteFunc {
	return taskExecutor(engine, d.Store, directory, d.Sandbox, d.Store.DeleteAttachment, d)
}

const delegationInstruction = `For a heavy stage, split independent work with clear inputs and a checkable deliverable into a delegate_batch. Use one batch for known dependencies. Use result inputs for completed text results. Directly answer simple questions. For independent reviews use independent_group with the same original evidence and blind inputs. Set require_different_models only if the owner requires different models.
Wait with wait_delegation. Inspect the primary sources or full results and review every job with review_delegation. Record which evidence supports each decision, any coverage gaps, and how a replacement fulfils the original requirement. For factual claims check the cited original. The preview request text can select already assigned work. Changes to the frozen goal require a task revision. When a preview request arrives, verify the finished branches and their inputs first (other_ready lists results from sibling batches), then call commit_delegation_preview with the request ID, accepted result references and, for selected files, their artifact IDs from the accepted results. Include an owner-facing answer stating what is covered and what remains. Continue the same batch after committing. Put the complete conclusion and any corrections to earlier previews in the stage summary. Preserve any unresolved disagreement. Use submit_progress for findings needed by the next stage.`

const sandboxDelegationInstruction = `To pass a file between sandbox jobs in the same batch, give the consumer an input {"kind":"artifact","id":"producer_key","name":"output.csv"} and tell the producer to export that exact filename. The first complete export with that name releases the consumer. Add depends_on only when the producer must finish first.`

func (d *Delegations) attach(ctx context.Context, engine *agent.Engine, run personal.Run, exec *executorContext) (*subagent.Session, error) {
	input, err := personal.DecodeTaskInput(run.Input)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]bool, len(input.Attachments))
	for _, file := range input.Attachments {
		allowed[file.ID] = true
	}
	// Parent tools run sequentially. Add a newly written immutable file before
	// the next dispatch can select it as input.
	exec.addAttachment = func(id string) { allowed[id] = true }
	scope := personal.ReadScope{RunID: run.ID}
	deadline, _ := ctx.Deadline()
	cfg := subagent.SessionConfig{
		ReviewAsReady: input.FileDelivery != nil,
		RunID:         run.ID, TaskID: run.TaskID, Revision: run.Revision, Deadline: deadline,
		Guard: func(ctx context.Context) error { return checkTaskRun(ctx, d.Store, run) },
		SaveBatch: func(ctx context.Context, id string, n int, jobs []subagent.Job) error {
			return d.Store.SaveDelegationBatch(ctx, run, id, n, jobs)
		},
		SaveOutcome: func(ctx context.Context, id string, j subagent.JobArchive) error {
			return d.Store.SaveDelegationOutcome(ctx, run, id, j)
		},
		BindJobs: func(ctx context.Context, ordinal int, jobs []subagent.Job) ([]subagent.Job, error) {
			for _, job := range jobs {
				for _, in := range job.Inputs {
					switch in.Kind {
					case subagent.InputAttachment:
						if !allowed[in.ID] {
							return nil, fmt.Errorf("%w: job %q selects an attachment outside this run", subagent.ErrInvalidBatch, job.Key)
						}
						if job.Frozen.Executor == "sandbox" && !slices.ContainsFunc(input.Attachments, func(file channel.Attachment) bool { return file.ID == in.ID }) {
							return nil, fmt.Errorf("%w: sandbox job %q requires an attachment assigned to its parent task or a named artifact from a producer job", subagent.ErrInvalidBatch, job.Key)
						}
					case subagent.InputMaterial:
						if _, err := d.Store.ReadMaterial(ctx, scope, in.ID, "body", textpage.Request{Limit: 1}); err != nil {
							return nil, fmt.Errorf("job %q material: %w", job.Key, err)
						}
					}
				}
			}
			return d.Store.BindDelegationJobs(ctx, run, ordinal, jobs)
		},
		PreviewRequests: func(ctx context.Context, _ int64) ([]subagent.PreviewRequest, error) {
			requests, err := d.Store.PendingDelegationPreviews(ctx, run.TaskID, run.Revision, run.ID)
			if err != nil {
				return nil, err
			}
			out := make([]subagent.PreviewRequest, 0, len(requests))
			for _, r := range requests {
				out = append(out, subagent.PreviewRequest{ID: strconv.FormatInt(r.ID, 10), MessageID: r.EventID, Text: r.Text, CheckedEmpty: r.CheckedEmpty, RunID: r.RunID, TaskID: r.TaskID, Revision: r.Revision, CreatedAt: r.CreatedAt})
			}
			return out, nil
		},
		MarkPreviewEmpty: func(ctx context.Context, id string) error {
			requestID, err := strconv.ParseInt(id, 10, 64)
			if err != nil {
				return err
			}
			_, err = d.Store.CheckEmptyDelegationPreview(ctx, requestID)
			return err
		},
		PersistReviews: d.Store.PersistDelegationReviews,
		CommitPreview:  d.commitPreview,
	}
	session, err := d.Manager.NewSession(ctx, cfg)
	if err != nil {
		return nil, err
	}
	registered, err := d.tools(session, run, allowed)
	if err != nil {
		session.Close()
		return nil, err
	}
	instruction := delegationInstruction + "\nAvailable subagent definitions:"
	if d.Sandbox.Backend != nil {
		instruction += "\n" + sandboxDelegationInstruction
	}
	if input.FileDelivery != nil {
		plan, err := json.Marshal(input.FileDelivery)
		if err != nil {
			session.Close()
			return nil, err
		}
		instruction += "\nFrozen file delivery plan: " + string(plan) + ". Review finished jobs promptly, including the shared producer before its consumers. wait_delegation may return a partial snapshot. Review each review_required result using its batch and job key before waiting again. Read the evidence needed for that review now. Accepted planned files are sent separately in the specified order by the delivery worker. Do not copy or send them again."
	}
	for _, def := range d.Manager.Definitions() {
		instruction += "\n- " + def.Name + " (" + def.Executor + "): " + def.Output
	}
	batches, err := d.Store.DelegationBatches(ctx, run)
	if err == nil && len(batches) > 0 {
		err = session.Resume(ctx, batches)
		instruction += "\nThis run resumed after interruption. Its existing batches are already dispatched. Accepted work is final. Call wait_delegation for each existing batch and review only unreviewed jobs. Do not resubmit work, reimport accepted files or read historical tool transcripts to repeat a review."
		for _, batch := range batches {
			instruction += "\nbatch_id=" + batch.ID
		}
	} else if err == nil && len(input.Jobs) > 0 {
		var batch string
		batch, err = session.DelegateBatch(ctx, input.Jobs)
		if err == nil {
			instruction += "\nThe frozen first batch is already dispatched. Call wait_delegation with batch_id=" + batch + ". Do not resubmit it."
		}
	}
	if err != nil {
		session.Close()
		return nil, err
	}
	if input.FileDelivery != nil && input.FileDelivery.FilesOnly && input.FactScope == nil && len(input.InputEvents) == 0 && input.Trigger == nil {
		plan := input.FileDelivery
		engine.StageCompletion = func(ctx context.Context) (string, error) {
			accepted, err := session.AllJobsAccepted()
			if err != nil || !accepted {
				return "", err
			}
			ready, err := d.Store.FileOutputsReviewed(ctx, run, len(plan.Files))
			if err != nil || !ready {
				return "", err
			}
			names := make([]string, 0, len(plan.Files))
			for _, file := range plan.Files {
				names = append(names, file.Name)
			}
			return "已核验计划文件：" + strings.Join(names, "、") + "。交付状态见各文件的渠道回执。", nil
		}
	}
	engine.AdditionalTools = append(engine.AdditionalTools, registered...)
	engine.AdditionalInstruction = strings.TrimSpace(engine.AdditionalInstruction + "\n\n" + instruction)
	return session, nil
}

type previewCommitReply struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

func (d *Delegations) tools(session *subagent.Session, run personal.Run, allowed map[string]bool) ([]tool.BaseTool, error) {
	registered, err := session.Tools()
	if err != nil {
		return nil, err
	}
	commit, err := utils.InferTool("commit_delegation_preview", "为当前提前查看请求交付已核验的结果。text 写给用户，说明已覆盖范围、结论和剩余工作，results 引用已采纳的原版结果，artifacts 可选择这些结果中的不可变文件 ID。", func(ctx context.Context, a struct {
		RequestID   string               `json:"request_id"`
		Text        string               `json:"text"`
		Results     []subagent.ResultRef `json:"results"`
		Artifacts   []string             `json:"artifacts,omitempty"`
		Attachments []string             `json:"attachments,omitempty"`
	}) (previewCommitReply, error) {
		for _, id := range a.Attachments {
			if !allowed[id] {
				return previewCommitReply{Error: fmt.Sprintf("preview attachment %q is outside this run", id)}, nil
			}
		}
		err := session.CommitPreview(ctx, subagent.PreviewCommit{RequestID: a.RequestID, Text: a.Text, Results: a.Results, ArtifactIDs: a.Artifacts, Attachments: a.Attachments, RunID: run.ID, TaskID: run.TaskID, Revision: run.Revision})
		if errors.Is(err, subagent.ErrInvalidBatch) || errors.Is(err, subagent.ErrReviewConflict) || errors.Is(err, subagent.ErrResultNotFound) || errors.Is(err, subagent.ErrPreviewNotFound) || errors.Is(err, subagent.ErrUnknownReference) {
			return previewCommitReply{Error: err.Error()}, nil
		}
		return previewCommitReply{OK: err == nil}, err
	})
	if err != nil {
		return nil, err
	}
	history, err := agentctx.PreviewReadTools(d.Store, personal.ReadScope{RunID: run.ID})
	if err != nil {
		return nil, err
	}
	return append(append(registered, commit), history...), nil
}

func (d *Delegations) commitPreview(ctx context.Context, c subagent.PreviewCommit) error {
	id, err := strconv.ParseInt(c.RequestID, 10, 64)
	if err != nil {
		return err
	}
	if strings.TrimSpace(c.Text) == "" || utf8.RuneCountInString(c.Text) > personal.MaxTaskChars {
		return fmt.Errorf("%w: preview text must be nonempty and fit the task reply limit", subagent.ErrInvalidBatch)
	}
	chunks, err := channel.PrepareText(c.Text)
	if err != nil {
		return err
	}
	evidence, err := json.Marshal(struct {
		Results   []subagent.ResultRef  `json:"results"`
		Artifacts []sandboxartifact.Ref `json:"artifacts,omitempty"`
		Jobs      []subagent.JobArchive `json:"jobs"`
		Text      string                `json:"text"`
	}{c.Results, c.Artifacts, c.Evidence, c.Text})
	if err != nil {
		return err
	}
	_, err = d.Store.CommitDelegationPreview(ctx, personal.DelegationPreviewCommit{RequestID: id, TaskID: c.TaskID, Revision: c.Revision, RunID: c.RunID, Artifacts: c.Artifacts, Reply: personal.DeliveryDraft{Text: c.Text, Attachments: append([]string{}, c.Attachments...)}, Chunks: chunks, Evidence: evidence})
	return err
}

func logDelegations(ctx context.Context, archive subagent.Archive) {
	log := logging.FromContext(ctx).With(zap.Int64("task_id", archive.TaskID), zap.Int64("run_id", archive.RunID), zap.Int64("revision", archive.Revision))
	for _, batch := range archive.Batches {
		for _, job := range batch.Jobs {
			fields := []zap.Field{zap.String("batch_id", batch.ID), zap.String("job_key", job.Job.Key), zap.String("definition", job.Job.Definition), zap.String("state", string(job.State))}
			if !job.ReadyAt.IsZero() && !job.StartedAt.IsZero() {
				fields = append(fields, zap.Duration("queue_wait", job.StartedAt.Sub(job.ReadyAt)))
			}
			if !job.StartedAt.IsZero() && !job.FinishedAt.IsZero() {
				fields = append(fields, zap.Duration("execution_time", job.FinishedAt.Sub(job.StartedAt)))
			}
			if job.Outcome != nil {
				fields = append(fields, zap.Int("model_calls", job.Outcome.ModelCalls))
			}
			if job.Review != nil {
				fields = append(fields, zap.String("review", string(job.Review.Decision.Action)))
			}
			log.Info("task.delegation.outcome", fields...)
		}
	}
}
