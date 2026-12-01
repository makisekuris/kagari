package execution

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"kagari/internal/factdir"
	"kagari/internal/personal"
	"kagari/internal/sandbox"
	"kagari/internal/textpage"
)

type factJob struct {
	service     *factdir.Service
	scope       factdir.Scope
	run         factdir.Run
	box         func(context.Context) (sandbox.Session, error)
	targets     map[string]string
	sources     map[string]string
	directories map[[2]string]factdir.Snapshot
}

type factEdit struct {
	Path      string `json:"path"`
	Candidate string `json:"candidate,omitempty"`
	Delete    bool   `json:"delete,omitempty"`
}

type factPath struct {
	Path string `json:"path"`
}
type factImport struct {
	Path        string `json:"path"`
	Destination string `json:"destination"`
}
type factList struct {
	Dir     string `json:"dir"`
	Pattern string `json:"pattern"`
	Offset  int    `json:"offset,omitempty"`
}
type factGroup struct {
	ID    string     `json:"id"`
	Edits []factEdit `json:"edits"`
}
type factReply struct {
	Path    string           `json:"path,omitempty"`
	Version string           `json:"version,omitempty"`
	Exists  *bool            `json:"exists,omitempty"`
	Paths   []string         `json:"paths,omitempty"`
	Next    *int             `json:"next_offset,omitempty"`
	Results []factdir.Result `json:"results,omitempty"`
	Error   string           `json:"error,omitempty"`
}

func factTool[I any](name, desc string, guard func(context.Context) error, fn func(context.Context, I) (factReply, error)) (tool.BaseTool, error) {
	return utils.InferTool(name, desc, func(ctx context.Context, in I) (factReply, error) {
		if err := guard(ctx); err != nil {
			return factReply{}, err
		}
		out, err := fn(ctx, in)
		if err != nil {
			if ctx.Err() != nil {
				return factReply{}, ctx.Err()
			}
			if out.Results == nil {
				out = factReply{}
			}
			out.Error = err.Error()
		}
		_, err = textpage.EncodeBounded(out, textpage.MaxBytes(ctx), nil)
		if err != nil {
			return factReply{Error: "result exceeds the tool response budget; use a smaller selection or inspect the saved change receipt"}, nil
		}
		return out, guard(ctx)
	})
}

func factTools(service *factdir.Service, scope factdir.Scope, run personal.Run, box func(context.Context) (sandbox.Session, error), guard func(context.Context) error) ([]tool.BaseTool, error) {
	j := factJob{service: service, scope: scope, run: factdir.Run{TaskID: run.TaskID, RunID: run.ID, Revision: run.Revision}, box: box, targets: map[string]string{}, sources: map[string]string{}, directories: map[[2]string]factdir.Snapshot{}}
	inspect, err := factTool("inspect_fact_target", "在开始生成候选文件前查看写回目标的当前版本；不存在也会登记，供创建时校验。", guard, j.inspect)
	if err != nil {
		return nil, err
	}
	read, err := factTool("import_fact_file", "将获准事实文件的当前版本复制到本作业的相对路径 destination。写回前复核所有已导入文件。", guard, j.read)
	if err != nil {
		return nil, err
	}
	list, err := factTool("list_fact_files", "递归列出授权目录中匹配文件名 glob 的输入集合，默认 *。每次从 offset=0 开始获取新快照，用 next_offset 读下一页。写回当前目录的索引前用此工具记录集合。", guard, j.list)
	if err != nil {
		return nil, err
	}
	apply, err := factTool("apply_fact_changes", "按顺序写回已经核验的候选文件。id 在本 Run 内固定，edits 每项指定事实 path 和沙箱 candidate，删除用 delete=true。每个目标需先检查或导入。冲突后重新阅读相关输入，重新计算，并用新 id 提交。", guard, j.apply)
	if err != nil {
		return nil, err
	}
	history, err := factTool("get_fact_changes", "查看当前 Run 已开始的写回和冲突，恢复执行时先读此记录。offset 为回执序号，每次返回一组。", guard, j.history)
	if err != nil {
		return nil, err
	}
	return []tool.BaseTool{inspect, read, list, apply, history}, nil
}

func (j *factJob) inspect(ctx context.Context, in factPath) (factReply, error) {
	v, err := j.service.Version(ctx, j.scope, in.Path)
	if err != nil {
		return factReply{}, err
	}
	j.targets[in.Path] = v
	exists := v != ""
	return factReply{Path: in.Path, Version: v, Exists: &exists}, nil
}
func (j *factJob) read(ctx context.Context, in factImport) (factReply, error) {
	if err := sandbox.ValidatePath(in.Destination, false); err != nil {
		return factReply{}, err
	}
	data, v, err := j.service.Read(ctx, j.scope, in.Path)
	if err != nil {
		return factReply{}, err
	}
	box, err := j.box(ctx)
	if err != nil {
		return factReply{}, err
	}
	if err := box.Put(ctx, in.Destination, bytes.NewReader(data)); err != nil {
		return factReply{}, err
	}
	j.sources[in.Path] = v
	j.targets[in.Path] = v
	return factReply{Path: in.Destination, Version: v}, nil
}
func (j *factJob) list(ctx context.Context, in factList) (factReply, error) {
	if in.Pattern == "" {
		in.Pattern = "*"
	}
	key := [2]string{in.Dir, in.Pattern}
	snap, ok := j.directories[key]
	if in.Offset == 0 {
		var err error
		snap, err = j.service.Snapshot(ctx, j.scope, in.Dir, in.Pattern)
		if err != nil {
			return factReply{}, err
		}
		// On a fresh listing, vanished members no longer supply bytes to the
		// recomputed result. Changed members still require an explicit re-import.
		for name := range j.directories[key].Files {
			if _, wasImported := j.sources[name]; wasImported {
				if _, present := snap.Files[name]; !present {
					j.sources[name] = ""
				}
			}
		}
		j.directories[key] = snap
	} else if !ok {
		return factReply{}, errors.New("request the first page before a continuation")
	}
	paths := slices.Sorted(maps.Keys(snap.Files))
	if in.Offset < 0 || in.Offset > len(paths) {
		return factReply{}, errors.New("invalid fact snapshot offset")
	}
	end := min(in.Offset+64, len(paths))
	out := factReply{Paths: paths[in.Offset:end]}
	setNext := func() {
		if end < len(paths) {
			next := end
			out.Next = &next
		}
	}
	setNext()
	_, err := textpage.EncodeBounded(&out, textpage.MaxBytes(ctx), func() bool {
		if len(out.Paths) <= 1 {
			return false
		}
		end--
		out.Paths = paths[in.Offset:end]
		setNext()
		return true
	})
	return out, err
}

// Limit aggregate candidate bytes before placing the group in the durable journal.
type candidateBuffer struct {
	data  bytes.Buffer
	limit int
}

func (b *candidateBuffer) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.data.Len() {
		return 0, errors.New("fact change candidates exceed the 20,000,000 byte group limit")
	}
	return b.data.Write(p)
}

func (j *factJob) apply(ctx context.Context, in factGroup) (factReply, error) {
	if strings.TrimSpace(in.ID) == "" || len(in.ID) > 96 {
		return factReply{}, errors.New("change id must contain 1 to 96 bytes")
	}
	if len(in.Edits) == 0 {
		return factReply{}, errors.New("change group is empty")
	}
	change := factdir.Change{ID: fmt.Sprintf("%d/%d/%d/%s", j.run.TaskID, j.run.Revision, j.run.RunID, in.ID), Run: j.run}
	for _, snap := range j.directories {
		change.Inputs = append(change.Inputs, snap)
	}
	slices.SortFunc(change.Inputs, func(a, b factdir.Snapshot) int {
		if a.Dir == b.Dir {
			return strings.Compare(a.Pattern, b.Pattern)
		}
		return strings.Compare(a.Dir, b.Dir)
	})
	if len(j.sources) > 0 {
		change.Inputs = append(change.Inputs, factdir.Snapshot{Files: maps.Clone(j.sources)})
	}
	size := 0
	for _, item := range in.Edits {
		v, ok := j.targets[item.Path]
		if !ok {
			return factReply{}, fmt.Errorf("inspect the expected version of %q first", item.Path)
		}
		edit := factdir.Edit{Path: item.Path, Expected: v, Delete: item.Delete}
		if item.Delete {
			if item.Candidate != "" {
				return factReply{}, errors.New("delete must not specify a candidate")
			}
		} else {
			if err := sandbox.ValidatePath(item.Candidate, false); err != nil {
				return factReply{}, err
			}
			box, err := j.box(ctx)
			if err != nil {
				return factReply{}, err
			}
			buf := candidateBuffer{limit: int(factdir.MaxChangeBytes) - size}
			if err := box.Get(ctx, item.Candidate, &buf); err != nil {
				return factReply{}, err
			}
			size += buf.data.Len()
			edit.Data = buf.data.Bytes()
			edit.Artifact = fmt.Sprintf("sha256:%x", sha256.Sum256(edit.Data))
		}
		change.Edits = append(change.Edits, edit)
	}
	result, err := j.service.Apply(ctx, j.scope, change)
	if result.ID == "" {
		return factReply{}, err
	}
	return factReply{Results: []factdir.Result{result}}, err
}

func (j *factJob) history(ctx context.Context, in struct {
	Offset int `json:"offset,omitempty"`
}) (factReply, error) {
	results, err := j.service.Results(ctx, j.run)
	if err != nil {
		return factReply{}, err
	}
	if in.Offset < 0 || in.Offset > len(results) {
		return factReply{}, errors.New("invalid receipt offset")
	}
	if in.Offset == len(results) {
		return factReply{}, nil
	}
	out := factReply{Results: results[in.Offset : in.Offset+1]}
	if next := in.Offset + 1; next < len(results) {
		out.Next = &next
	}
	return out, nil
}
