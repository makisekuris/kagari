package execution

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/cloudwego/eino/components/tool"

	"kagari/internal/agent"
	"kagari/internal/personal"
	"kagari/internal/personal/agentctx"
	"kagari/internal/textpage"
	"kagari/internal/workspace"
)

// TaskExecutor runs a stage with persistent files; Runtime serializes each task's stages.
func TaskExecutor(engine *agent.Engine, store Repository, directory string) personal.ExecuteFunc {
	return taskExecutor(engine, store, directory, SandboxOptions{}, nil, nil)
}

// TaskExecutorWithSandbox also provides private, per-attempt execution when a backend is configured.
func TaskExecutorWithSandbox(engine *agent.Engine, store SandboxRepository, directory string, options SandboxOptions) personal.ExecuteFunc {
	if options.Backend == nil || store == nil {
		return TaskExecutor(engine, store, directory)
	}
	return taskExecutor(engine, store, directory, options, store.DeleteAttachment, nil)
}

func taskExecutor(engine *agent.Engine, store Repository, directory string, options SandboxOptions, discard func(context.Context, string) error, delegations *Delegations) personal.ExecuteFunc {
	return func(ctx context.Context, run personal.Run, progress func(string) error) (result personal.StageResult, err error) {
		if err := checkTaskRun(ctx, store, run); err != nil {
			return personal.StageResult{Summary: "Task stage could not start: its run is no longer active."}, err
		}
		if engine == nil {
			return personal.StageResult{Summary: "Task stage could not start: reading engine is unavailable."}, errors.New("personal: reading engine is unavailable")
		}
		if strings.TrimSpace(directory) == "" {
			return personal.StageResult{Summary: "Task stage could not start: task workspace is unavailable."}, errors.New("personal: task workspace directory is required")
		}
		taskPath := filepath.Join(directory, "tasks", strconv.FormatInt(run.TaskID, 10))
		ws, openErr := workspace.Open(taskPath)
		if openErr != nil {
			return personal.StageResult{Summary: "Task stage could not open its workspace."}, fmt.Errorf("personal: open task workspace: %w", openErr)
		}
		defer func() {
			closeErr := ws.Close()
			result.Files = append(result.Files, ws.Files()...)
			if closeErr != nil {
				if err == nil {
					result.Summary = "Task stage could not close its workspace."
				}
				err = errors.Join(err, fmt.Errorf("personal: close task workspace: %w", closeErr))
			}
		}()

		workspaceTools, err := ws.Tools(func(toolCtx context.Context) error {
			return checkTaskRun(toolCtx, store, run)
		})
		if err != nil {
			return personal.StageResult{Summary: "Task stage could not prepare its workspace tools."}, fmt.Errorf("personal: prepare task workspace tools: %w", err)
		}
		ledger := agentctx.NewReadLedger()
		ws.ObserveReads = func(path string, page textpage.Page) {
			ledger.Observe("file", path, page)
		}
		stageEngine := *engine
		stageEngine.AdditionalTools = append(append([]tool.BaseTool(nil), engine.AdditionalTools...), workspaceTools...)
		stageEngine.AdditionalInstruction = strings.TrimSpace(engine.AdditionalInstruction + "\n\n" + workspace.Instruction)
		stage := &executorContext{ledger: ledger, readFile: ws.ReadFilePage}
		if options.Backend != nil {
			var cancel context.CancelCauseFunc
			ctx, cancel = context.WithCancelCause(ctx)
			defer cancel(nil)
			stage.sandbox = &stageSandbox{
				options: options, discard: discard,
				owner: fmt.Sprintf("task-%d-run-%d-rev-%d-parent", run.TaskID, run.ID, run.Revision),
				guard: func(toolCtx context.Context) error {
					if err := checkTaskRun(toolCtx, store, run); err != nil {
						cancel(err)
						return err
					}
					return nil
				},
			}
			stageEngine.AdditionalInstruction += "\n\n" + sandboxInstruction
			defer func() {
				if finishErr := stage.sandbox.finish(ctx, &result); finishErr != nil {
					err = errors.Join(err, finishErr)
				}
			}()
		}
		if delegations != nil {
			session, setupErr := delegations.attach(ctx, &stageEngine, run, stage)
			if setupErr != nil {
				return personal.StageResult{Summary: "无法准备本阶段的子作业。"}, setupErr
			}
			defer func() {
				if err == nil {
					if reviewErr := session.ValidateCompletion(); reviewErr != nil {
						err = reviewErr
						result.Summary = boundSummary("子作业核验未完成：" + reviewErr.Error() + "\n" + result.Summary)
					}
				}
				session.Close()
				archive := session.Archive()
				if len(archive.Batches) > 0 {
					result.Delegations = &archive
					logDelegations(ctx, archive)
				}
			}()
		}
		result, err = readingExecutor(&stageEngine, store, stage)(ctx, run, progress)
		return result, err
	}
}

func checkTaskRun(ctx context.Context, store Repository, run personal.Run) error {
	_, err := activeTaskRun(ctx, store, run)
	return err
}

func activeTaskRun(ctx context.Context, store Repository, run personal.Run) (*personal.Run, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if store == nil || run.Kind != personal.RunTask || run.ID <= 0 || run.TaskID <= 0 || run.Revision <= 0 {
		return nil, errors.New("personal: an active task run and store are required")
	}
	current, err := store.Run(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	if current == nil || current.Kind != personal.RunTask || current.Status != personal.RunRunning || current.TaskID != run.TaskID || current.Revision != run.Revision {
		return nil, fmt.Errorf("personal: task run %d is no longer active", run.ID)
	}
	task, err := store.Task(ctx, run.TaskID)
	if err != nil {
		return nil, err
	}
	if task == nil || task.Status != personal.TaskRunning || task.Revision != run.Revision {
		return nil, fmt.Errorf("personal: task %d revision %d is no longer active", run.TaskID, run.Revision)
	}
	return current, nil
}
