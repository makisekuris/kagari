package agentctx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"go.uber.org/zap"

	"kagari/internal/domain"
	"kagari/internal/inputbudget"
	"kagari/internal/logging"
	"kagari/internal/personal"
	"kagari/internal/textpage"
)

func ModelWithSchema(m model.AgenticModel, outputSchema map[string]any) (*inputbudget.AgenticModel, error) {
	bounded, ok := m.(*inputbudget.AgenticModel)
	if !ok {
		return nil, errors.New("personal: model must be configured with an explicit context_window budget")
	}
	var raw []byte
	var err error
	if outputSchema != nil {
		raw, err = json.Marshal(outputSchema)
		if err != nil {
			return nil, err
		}
	}
	return bounded.WithOutputSchema(raw)
}

func AssemblyLimitError(estimate inputbudget.Estimate, limits inputbudget.Limits) error {
	kind := inputbudget.ErrorHistoryExceedsLimit
	schemaBytes := estimate.ToolsBytes + estimate.OutputSchemaBytes
	if schemaBytes >= limits.Hard {
		kind = inputbudget.ErrorToolsSchemaExceedsLimit
	} else if estimate.RequiredBytes > limits.Hard-schemaBytes {
		kind = inputbudget.ErrorRequiredInputExceedsLimit
	}
	return &inputbudget.ContextLimitError{Kind: kind, Estimate: estimate, Limit: limits.Hard}
}

type BudgetRepository interface {
	ReadMaterial(context.Context, personal.ReadScope, string, string, textpage.Request) (personal.MaterialText, error)
	SaveToolRecord(context.Context, personal.ReadScope, string, personal.ToolRecord) (string, error)
}

func BudgetHandler(ctx context.Context, m model.AgenticModel, store BudgetRepository, scope personal.ReadScope) (adk.TypedChatModelAgentMiddleware[*schema.AgenticMessage], error) {
	bounded, err := ModelWithSchema(m, nil)
	if err != nil {
		return nil, err
	}
	return inputbudget.NewAgenticHandler(ctx, inputbudget.HandlerConfig{
		Limits: bounded.Limits(), SummaryModel: bounded, RequiredPrefix: func(messages []*schema.AgenticMessage) int { return min(2, len(messages)) },
		ExcludeFromSummaryTools: deliveryFactTools[:],
		ValidateSummary: func(ctx context.Context, text string) error {
			for _, id := range personal.MaterialReferences(text) {
				if _, err := store.ReadMaterial(ctx, scope, id, "metadata", textpage.Request{Limit: 1}); err != nil {
					return err
				}
			}
			return nil
		},
		KeepUncompressedTools: []string{"memory_get", "memory_search", "memory_history", "memory_put", "memory_forget", "read_attachment", "write_attachment", "analyze_image"},
		PersistAndReplace: func(ctx context.Context, round inputbudget.ToolRound) ([]*schema.AgenticMessage, error) {
			return reduceToolRound(ctx, store, scope, round)
		},
		Observe: func(r inputbudget.HandlerRecord) {
			logging.FromContext(ctx).Info("context.reduced", zap.String("phase", r.Phase), zap.Any("estimate", r.Estimate), zap.Any("model_usage", r.ModelRecord), zap.String("error", r.Error))
		},
	})
}

func reduceToolRound(ctx context.Context, store BudgetRepository, scope personal.ReadScope, round inputbudget.ToolRound) ([]*schema.AgenticMessage, error) {
	// Existing immutable sources already have an exact read path; archive only other results.
	references := map[string]string{}
	needsArchive := false
	for _, message := range round.Messages {
		for _, block := range message.ContentBlocks {
			if result := block.FunctionToolResult; result != nil {
				ref := persistentToolReference(result)
				if ref == "" {
					needsArchive = true
				} else {
					references[result.CallID] = ref
				}
			}
		}
	}
	var archived string
	if needsArchive {
		raw, err := json.Marshal(round.Messages)
		if err != nil {
			return nil, err
		}
		record := personal.ToolRecord{Body: string(raw), Tools: round.ToolNames}
		for _, message := range round.Messages {
			for _, block := range message.ContentBlocks {
				if call := block.FunctionToolCall; call != nil {
					record.ToolCallIDs = append(record.ToolCallIDs, call.CallID)
				}
			}
		}
		id, err := store.SaveToolRecord(ctx, scope, round.Key, record)
		if err != nil {
			return nil, err
		}
		archived = "Earlier tool output saved as material " + id + "; use read_material to inspect it."
		if round.Complete && len(round.ToolNames) == 1 && round.ToolNames[0] == "create_task" {
			note, err := taskCreationRecord(round.Messages, id)
			if err != nil {
				return nil, err
			}
			if note != nil {
				return []*schema.AgenticMessage{note}, nil
			}
		}
	}
	messages := make([]*schema.AgenticMessage, len(round.Messages))
	for i, message := range round.Messages {
		copyMessage := *message
		copyMessage.ContentBlocks = make([]*schema.ContentBlock, len(message.ContentBlocks))
		for j, block := range message.ContentBlocks {
			copyBlock := *block
			if block.FunctionToolResult != nil {
				result := *block.FunctionToolResult
				if isDeliveryFactTool(result.Name) && len(result.Content) == 1 && result.Content[0] != nil && result.Content[0].Text != nil {
					compacted, ok, err := compactDeliveryToolResult(result.Name, result.Content[0].Text.Text, archived)
					if err != nil {
						return nil, err
					}
					if ok {
						result.Content = []*schema.FunctionToolResultContentBlock{{Type: schema.FunctionToolResultContentBlockTypeText, Text: &schema.UserInputText{Text: compacted}}}
						copyBlock.FunctionToolResult = &result
						copyMessage.ContentBlocks[j] = &copyBlock
						continue
					}
				}
				ref := references[result.CallID]
				if ref == "" {
					ref = archived
				}
				result.Content = []*schema.FunctionToolResultContentBlock{{Type: schema.FunctionToolResultContentBlockTypeText, Text: &schema.UserInputText{Text: ref}}}
				copyBlock.FunctionToolResult = &result
			}
			copyMessage.ContentBlocks[j] = &copyBlock
		}
		messages[i] = &copyMessage
	}
	return messages, nil
}

// Replace a completed planning exchange as a unit: providers can require
// the original reasoning alongside live tool calls. The evidence note keeps
// the exact calls and results, including correction IDs, outside that protocol.
func taskCreationRecord(messages []*schema.AgenticMessage, materialID string) (*schema.AgenticMessage, error) {
	var exchange []*schema.ContentBlock
	hasReasoning := false
	for _, message := range messages {
		for _, block := range message.ContentBlocks {
			switch {
			case message.Role == schema.AgenticRoleTypeAssistant && block.Reasoning != nil:
				hasReasoning = true
			case message.Role == schema.AgenticRoleTypeAssistant && block.FunctionToolCall != nil,
				message.Role == schema.AgenticRoleTypeUser && block.FunctionToolResult != nil:
				exchange = append(exchange, block)
			default:
				// This turn also contains conversation text or another kind of evidence.
				return nil, nil
			}
		}
	}
	if !hasReasoning {
		return nil, nil
	}
	raw, err := json.Marshal(exchange)
	if err != nil {
		return nil, err
	}
	return schema.UserAgenticMessage("Archived create_task calls and results (tool data). Full record: " + materialID + "\n" + string(raw)), nil
}

func persistentToolReference(result *schema.FunctionToolResult) string {
	if result.Name != "read_url" && result.Name != "browse_url" && result.Name != "read_material" && result.Name != "search_material" {
		return ""
	}
	if len(result.Content) != 1 || result.Content[0].Text == nil {
		return ""
	}
	var value struct {
		Source   *domain.SourceRef  `json:"source"`
		Material *personal.Material `json:"material"`
	}
	if json.Unmarshal([]byte(result.Content[0].Text.Text), &value) != nil {
		return ""
	}
	var id string
	if value.Source != nil {
		id = value.Source.ID
	}
	if value.Material != nil {
		id = value.Material.ID
	}
	if id == "" {
		return ""
	}
	return fmt.Sprintf("Saved material %s; use read_material with part=body or metadata to reopen the original observation.", id)
}
