package agent

import (
	"context"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
)

// Eino's pre-model hook can stop the graph by returning an error. Only this
// private signal is consumed as success by RunTaskStage. In particular a
// timeout or a failure reading the completion evidence still fails the stage.
type stageCompleted struct{ summary string }

func (s *stageCompleted) Error() string { return "stage completion condition met" }

type stageCompletionCheck struct {
	adk.TypedBaseChatModelAgentMiddleware[*schema.AgenticMessage]
	check func(context.Context) (string, error)
}

func (h *stageCompletionCheck) BeforeModelRewriteState(ctx context.Context, state *adk.TypedChatModelAgentState[*schema.AgenticMessage], _ *adk.TypedModelContext[*schema.AgenticMessage]) (context.Context, *adk.TypedChatModelAgentState[*schema.AgenticMessage], error) {
	summary, err := h.check(ctx)
	if err == nil && summary != "" {
		err = &stageCompleted{summary: summary}
	}
	return ctx, state, err
}
