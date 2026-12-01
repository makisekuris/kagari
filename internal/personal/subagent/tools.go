package subagent

import (
	"context"
	"errors"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"kagari/internal/textpage"
)

type delegateBatchReply struct {
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
	BatchID string `json:"batch_id,omitempty"`
	Jobs    int    `json:"jobs,omitempty"`
}

type waitDelegationReply struct {
	ReviewRequired []ResultRef      `json:"review_required,omitempty"`
	OK             bool             `json:"ok"`
	Error          string           `json:"error,omitempty"`
	BatchID        string           `json:"batch_id,omitempty"`
	BatchComplete  bool             `json:"batch_complete,omitempty"`
	OtherReady     []ResultRef      `json:"other_ready,omitempty"`
	PreviewEmpty   bool             `json:"preview_empty,omitempty"`
	PreviewRequest *PreviewRequest  `json:"preview_request,omitempty"`
	Snapshot       BatchSnapshot    `json:"snapshot,omitempty"`
	Committed      CommittedSummary `json:"committed,omitempty"`
}

type reviewDelegationReply struct {
	OK       bool   `json:"ok"`
	Error    string `json:"error,omitempty"`
	BatchID  string `json:"batch_id,omitempty"`
	Reviewed int    `json:"reviewed,omitempty"`
}

type readDelegationResultReply struct {
	OK              bool          `json:"ok"`
	Error           string        `json:"error,omitempty"`
	Ref             ResultRef     `json:"ref,omitempty"`
	Summary         string        `json:"summary,omitempty"`
	Evidence        []Evidence    `json:"evidence,omitempty"`
	EvidenceOmitted int           `json:"evidence_omitted,omitempty"`
	Gaps            []string      `json:"gaps,omitempty"`
	GapsOmitted     int           `json:"gaps_omitted,omitempty"`
	Body            textpage.Page `json:"body,omitempty"`
}

func (s *Session) Tools() ([]tool.BaseTool, error) {
	delegate, err := utils.InferTool("delegate_batch", "创建一个有界 DAG 作业批次。result 输入的 ID 可用同批 job key 或已采纳结果 ref ID；Frozen 角色由程序绑定。", func(ctx context.Context, args struct {
		Jobs []JobSpec `json:"jobs"`
	}) (delegateBatchReply, error) {
		jobs := make([]Job, len(args.Jobs))
		for i, spec := range args.Jobs {
			jobs[i] = spec.Job()
		}
		id, err := s.DelegateBatch(ctx, jobs)
		if err != nil {
			if isToolInputError(err) {
				return delegateBatchReply{OK: false, Error: clipRunes(err.Error(), 512)}, nil
			}
			return delegateBatchReply{}, err
		}
		return delegateBatchReply{OK: true, BatchID: id, Jobs: len(jobs)}, nil
	})
	if err != nil {
		return nil, err
	}

	wait, err := utils.InferTool("wait_delegation", "计划交付中，review_required 会持续返回可核验结果；先用 review_delegation 给出决定，再等其余作业。若用户登记了提前查看请求，返回请求及已完成项快照；结果全文用 read_delegation_result 分页读取。", func(ctx context.Context, args struct {
		BatchID string `json:"batch_id"`
	}) (waitDelegationReply, error) {
		result, err := s.Wait(ctx, args.BatchID)
		if err != nil {
			if isToolInputError(err) {
				return waitDelegationReply{OK: false, Error: clipRunes(err.Error(), 512)}, nil
			}
			return waitDelegationReply{}, err
		}
		preview := result.PreviewRequest
		if preview != nil {
			copyPreview := *preview
			copyPreview.Text = clipRunes(copyPreview.Text, 512)
			preview = &copyPreview
		}
		return waitDelegationReply{
			OK:             true,
			BatchID:        result.BatchID,
			BatchComplete:  result.BatchComplete,
			PreviewEmpty:   result.PreviewEmpty,
			OtherReady:     result.OtherReady,
			ReviewRequired: result.ReviewRequired,
			PreviewRequest: preview,
			Snapshot:       result.Snapshot,
			Committed:      boundedCommittedSummary(result.Committed),
		}, nil
	})
	if err != nil {
		return nil, err
	}

	review, err := utils.InferTool("review_delegation", "按依赖顺序核验已返回的作业；仍在运行的兄弟作业可在后续调用中核验。accept 表示采纳；依赖结果只在上游已采纳后才可采纳。rework 必须提供 retry_instruction，后续替代作业需用 replaces 指向原 batch_id/job_key；discard 必须说明原因。", func(ctx context.Context, args struct {
		BatchID   string           `json:"batch_id"`
		Decisions []ReviewDecision `json:"decisions"`
	}) (reviewDelegationReply, error) {
		result, err := s.Review(ctx, args.BatchID, args.Decisions)
		if err != nil {
			if isToolInputError(err) {
				return reviewDelegationReply{OK: false, Error: clipRunes(err.Error(), 512)}, nil
			}
			return reviewDelegationReply{}, err
		}
		return reviewDelegationReply{OK: true, BatchID: result.BatchID, Reviewed: result.Reviewed}, nil
	})
	if err != nil {
		return nil, err
	}

	read, err := utils.InferTool("read_delegation_result", "按 result ref 和 Unicode 码点 offset/limit 分页读取完整子作业结果；后续页带上 page.version。", func(ctx context.Context, args struct {
		Ref ResultRef `json:"ref"`
		textpage.Request
	}) (readDelegationResultReply, error) {
		page, err := s.ReadResult(ctx, args.Ref, args.Request)
		if err != nil {
			if isToolInputError(err) || errors.Is(err, textpage.ErrInvalidPage) || errors.Is(err, textpage.ErrVersionRequired) {
				return readDelegationResultReply{OK: false, Error: clipRunes(err.Error(), 512)}, nil
			}
			return readDelegationResultReply{}, err
		}
		return readDelegationResultReply{
			OK:              true,
			Ref:             page.Ref,
			Summary:         page.Summary,
			Evidence:        page.Evidence,
			EvidenceOmitted: page.EvidenceOmitted,
			Gaps:            page.Gaps,
			GapsOmitted:     page.GapsOmitted,
			Body:            page.Body,
		}, nil
	})
	if err != nil {
		return nil, err
	}
	return []tool.BaseTool{delegate, wait, review, read}, nil
}

func isToolInputError(err error) bool {
	for _, target := range []error{ErrInvalidBatch, ErrUnknownReference, ErrAttemptLimit, ErrReviewConflict, ErrResultNotFound, ErrPreviewNotFound, ErrBatchNotFound} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func boundedCommittedSummary(summary CommittedSummary) CommittedSummary {
	out := CommittedSummary{RunID: summary.RunID, TaskID: summary.TaskID, Revision: summary.Revision, Results: make([]CommittedResult, len(summary.Results))}
	for i, item := range summary.Results {
		out.Results[i] = item
		out.Results[i].Summary = clipRunes(item.Summary, 400)
		out.Results[i].Evidence, _ = boundedEvidence(item.Evidence, 3, 200)
		out.Results[i].Gaps, _ = boundedStrings(item.Gaps, 3, 240)
	}
	return out
}
