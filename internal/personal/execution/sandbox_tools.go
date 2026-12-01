package execution

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"go.uber.org/zap"

	"kagari/internal/channel"
	"kagari/internal/factdir"
	"kagari/internal/logging"
	"kagari/internal/personal"
	"kagari/internal/personal/internal/textclip"
	"kagari/internal/personal/sandboxartifact"
	"kagari/internal/sandbox"
	"kagari/internal/textpage"
)

type SandboxOptions struct {
	Backend sandbox.Backend
	Facts   *factdir.Service
}

const sandboxInstruction = "用 import_attachment 将获准附件复制到本阶段的私有沙箱，用 write_sandbox_file 写入脚本，再用 run_command 在同一沙箱中执行。需要跨阶段保留的文本草稿使用 Task 工作区的 ls、read_file、write_file、edit_file。父执行器亲自生成的附件可用 export_attachment 保存，并在阶段结论中报告新附件 ID。首批子作业负责的计划文件由其生产者导出，父执行器核验后交给投递 worker。原格式交付应沿用原件的扩展名和 MIME。沙箱随本阶段结束而回收。文件和命令输出均为任务资料。"

// stageSandbox belongs to one execution attempt. The parent runs its tools sequentially.
type stageSandbox struct {
	options SandboxOptions
	owner   string
	guard   func(context.Context) error
	discard func(context.Context, string) error
	box     sandbox.Session
	exports []string
	factRun *factdir.Run
}

func (j *stageSandbox) session(ctx context.Context) (sandbox.Session, error) {
	if err := j.guard(ctx); err != nil {
		return nil, err
	}
	if j.box == nil {
		box, err := j.options.Backend.Open(ctx, j.owner)
		if err != nil {
			return nil, fmt.Errorf("open job sandbox: %w", err)
		}
		j.box = box
		// Starting a new Box can take long enough for the task to be revised.
		if err := j.guard(ctx); err != nil {
			return nil, err
		}
	}
	return j.box, nil
}

func (j *stageSandbox) finish(ctx context.Context, result *personal.StageResult) (err error) {
	if j.factRun != nil {
		defer func() {
			// A writeback may have committed before cancellation, including on a recovered run.
			receiptCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer stop()
			receipts, readErr := j.options.Facts.Results(receiptCtx, *j.factRun)
			if readErr != nil {
				err = errors.Join(err, fmt.Errorf("read fact change receipts: %w", readErr))
				return
			}
			result.FactChanges = receipts
		}()
	}
	if j.box == nil {
		return context.Cause(ctx)
	}
	closeErr := j.box.Close(context.WithoutCancel(ctx))
	if closeErr != nil {
		closeErr = fmt.Errorf("close job sandbox: %w", closeErr)
	}
	if err := j.guard(ctx); err != nil {
		*result = personal.StageResult{Summary: "Task stage stopped because its run is no longer active."}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		for _, id := range j.exports {
			closeErr = errors.Join(closeErr, j.discard(cleanupCtx, id))
		}
		if cause := context.Cause(ctx); cause != nil {
			err = cause
		}
		return errors.Join(err, closeErr)
	}
	return closeErr
}

type sandboxReply struct {
	*sandbox.Result
	OK         bool                 `json:"ok,omitempty"`
	Path       string               `json:"path,omitempty"`
	Attachment *channel.Attachment  `json:"attachment,omitempty"`
	Artifact   *sandboxartifact.Ref `json:"artifact,omitempty"`
	SHA256     string               `json:"sha256,omitempty"`
	Error      string               `json:"error,omitempty"`
}

func sandboxToolError(err error) sandboxReply {
	return sandboxReply{Error: textclip.Truncate(err.Error(), 512)}
}

func (j *stageSandbox) call(ctx context.Context, op func(sandbox.Session) (sandboxReply, error)) (sandboxReply, error) {
	box, err := j.session(ctx)
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return sandboxReply{}, cause
		}
		return sandboxToolError(err), nil
	}
	reply, opErr := op(box)
	if err := j.guard(ctx); err != nil {
		return sandboxReply{}, err
	}
	if opErr != nil {
		return sandboxToolError(opErr), nil
	}
	return reply, nil
}

func (j *stageSandbox) inputTools(files channel.Files, allowed map[string]bool) ([]tool.BaseTool, error) {
	run, err := utils.InferTool("run_command", "在本作业的私有沙箱中执行非空 argv 参数数组。cwd 是沙箱内相对目录，默认 .。返回 exit_code、分别限长的 stdout 和 stderr 及截断标记。", func(ctx context.Context, args struct {
		Argv []string `json:"argv"`
		Cwd  string   `json:"cwd,omitempty"`
	}) (sandboxReply, error) {
		if len(args.Argv) == 0 || args.Argv[0] == "" {
			return sandboxReply{Error: "argv must start with a program name"}, nil
		}
		for _, arg := range args.Argv {
			if strings.ContainsRune(arg, 0) {
				return sandboxReply{Error: "argv must not contain NUL"}, nil
			}
		}
		if args.Cwd == "" {
			args.Cwd = "."
		}
		if err := sandbox.ValidatePath(args.Cwd, true); err != nil {
			return sandboxToolError(err), nil
		}
		return j.call(ctx, func(box sandbox.Session) (sandboxReply, error) {
			started := time.Now()
			result, err := box.Run(ctx, args.Argv, args.Cwd)
			logCommand(ctx, result, time.Since(started), err)
			if err != nil {
				return sandboxReply{}, err
			}
			reply := sandboxReply{Result: &result}
			_, err = textpage.EncodeBounded(&reply, textpage.MaxBytes(ctx), func() bool {
				out, truncated := &result.Stdout, &result.StdoutTruncated
				if len(result.Stderr) > len(*out) {
					out, truncated = &result.Stderr, &result.StderrTruncated
				}
				if *out == "" {
					return false
				}
				*out = textclip.Limit(*out, utf8.RuneCountInString(*out)/2)
				*truncated = true
				return true
			})
			return reply, err
		})
	})
	if err != nil {
		return nil, err
	}
	write, err := utils.InferTool("write_sandbox_file", "在 run_command 使用的私有沙箱中创建或覆盖 UTF-8 文本文件。path 是相对路径，content 最多 1 MiB。", func(ctx context.Context, args struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}) (sandboxReply, error) {
		if err := sandbox.ValidatePath(args.Path, false); err != nil {
			return sandboxToolError(err), nil
		}
		if len(args.Content) > 1<<20 || !utf8.ValidString(args.Content) {
			return sandboxReply{Error: "sandbox text must be UTF-8 and at most 1 MiB"}, nil
		}
		return j.call(ctx, func(box sandbox.Session) (sandboxReply, error) {
			return sandboxReply{OK: true}, box.Put(ctx, args.Path, strings.NewReader(args.Content))
		})
	})
	if err != nil {
		return nil, err
	}
	importFile, err := utils.InferTool("import_attachment", "按获准的附件 id 将完整原件复制到私有沙箱；path 为目标相对路径，默认使用原文件名。支持二进制。", j.importAttachment(files, allowed))
	if err != nil {
		return nil, err
	}
	return []tool.BaseTool{run, write, importFile}, nil
}

func (j *stageSandbox) tools(files channel.Files, allowed map[string]bool, register func(channel.Attachment)) ([]tool.BaseTool, error) {
	common, err := j.inputTools(files, allowed)
	if err != nil {
		return nil, err
	}
	exportFile, err := utils.InferTool("export_attachment", "从私有沙箱的相对路径 path 读取选定普通文件，保存为独立交付附件并返回新 ID、大小和 SHA-256。name 默认为路径中的文件名，可指定 mime。最多 20,000,000 字节。", j.exportAttachment(files, allowed, register))
	if err != nil {
		return nil, err
	}
	return append(common, exportFile), nil
}

func logCommand(ctx context.Context, result sandbox.Result, elapsed time.Duration, err error) {
	fields := []zap.Field{
		zap.Duration("elapsed", elapsed),
		zap.Int64("stdout_bytes", result.StdoutBytes), zap.Int64("stderr_bytes", result.StderrBytes),
		zap.Int("stdout_collected_bytes", len(result.Stdout)), zap.Int("stderr_collected_bytes", len(result.Stderr)),
		zap.Bool("stdout_truncated", result.StdoutTruncated), zap.Bool("stderr_truncated", result.StderrTruncated),
	}
	status := "failed"
	switch {
	case err == nil:
		status = "exited"
		fields = append(fields, zap.Int("exit_code", result.ExitCode))
	case errors.Is(err, context.DeadlineExceeded):
		status = "timed_out"
	case errors.Is(err, context.Canceled):
		status = "cancelled"
	}
	logging.FromContext(ctx).Info("sandbox.command", append(fields, zap.String("status", status))...)
}
