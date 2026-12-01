package agentctx

import (
	"context"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"

	"kagari/internal/personal"
	"kagari/internal/textpage"
)

// PreviewReadTools exposes only snapshots that the event or task run may read.
func PreviewReadTools(store personal.DelegationPreviewRepository, scope personal.ReadScope) ([]tool.BaseTool, error) {
	list, err := utils.InferTool("list_delegation_previews", "列出指定任务已核验并保存的提前交付，返回可回读的快照 ID。", func(ctx context.Context, q personal.DelegationPreviewQuery) (personal.DelegationPreviewList, error) {
		return store.ListDelegationPreviews(ctx, scope, q)
	})
	if err != nil {
		return nil, err
	}
	read, err := utils.InferTool("read_delegation_preview", "读取提前交付时保存的原版核验依据。后续页传回 version 和 next_offset。", func(ctx context.Context, q struct {
		ID int64 `json:"id"`
		textpage.Request
	}) (personal.DelegationPreviewPage, error) {
		page, err := store.ReadDelegationPreview(ctx, scope, q.ID, q.Request)
		if err == nil {
			_, err = textpage.EncodeBounded(&page, textpage.MaxBytes(ctx), page.Page.Shrink)
		}
		return page, err
	})
	if err != nil {
		return nil, err
	}
	return []tool.BaseTool{list, read}, nil
}
