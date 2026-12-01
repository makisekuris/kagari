package personal

import (
	"context"
	"errors"
)

type PlannedFileStatus struct {
	Name             string `json:"name"`
	Status           string `json:"status"`
	ReceiptMessageID string `json:"receipt_message_id,omitempty"`
}

type TurnInput struct {
	PlannedFiles      []PlannedFileStatus                 `json:"planned_files,omitempty"`
	OnInterimReply    func(context.Context, string) error `json:"-"`
	RepliedMessage    *Message                            `json:"replied_message,omitempty"`
	PendingInputs     []Event                             `json:"pending_inputs,omitempty"`
	PendingTaskInputs []Event                             `json:"pending_task_inputs,omitempty"`
	ReferencedTaskIDs []int64                             `json:"referenced_task_ids,omitempty"`
	ReplySuggestions  []ScheduleSuggestion                `json:"reply_suggestions,omitempty"`
	Suggestions       []ScheduleSuggestion                `json:"suggestions,omitempty"`
	Schedule          *ScheduleContext                    `json:"schedule,omitempty"`
	Event             Event                               `json:"event"`
	History           []Message                           `json:"history"`
	Tasks             []Task                              `json:"tasks"`
	Memories          []Memory                            `json:"memories"`
	CurrentRun        *Run                                `json:"current_run,omitempty"`
}

type ReplyKind string

const (
	ReplySilent  ReplyKind = "silent"
	ReplyReceipt ReplyKind = "receipt"
	ReplyContent ReplyKind = "content"
)

// ReplyFormatError carries the validator's user-facing reason when a repair fails.
// Err retains the underlying failure for logging and provider error handling.
type ReplyFormatError struct {
	Reason string
	Err    error
}

func (e *ReplyFormatError) Error() string { return e.Err.Error() }
func (e *ReplyFormatError) Unwrap() error { return e.Err }

func ReplyFormatMessage(err error) string {
	var formatErr *ReplyFormatError
	if errors.As(err, &formatErr) {
		return "回复格式未能自动修复，" + formatErr.Reason + "。"
	}
	return ""
}

type TurnOutput struct {
	ScheduleID                  int64
	Text                        string
	Attachments                 []string
	TaskID                      int64
	TaskIDs                     []int64            `json:"-"`
	RequiredFeedback            string             `json:"-"`
	SupplementalReply           *SupplementalReply `json:"-"`
	CommittedActionsNeedReceipt bool               `json:"-"`
	SkipReplyPresentation       bool               `json:"-"`
	Silent                      bool
	ReplyKind                   ReplyKind       `json:"-"`
	Purpose                     DeliveryPurpose `json:"-"`
}

type ThinkFunc func(context.Context, TurnInput) (TurnOutput, error)
type ExecuteFunc func(context.Context, Run, func(string) error) (StageResult, error)
type ReviewMemoryFunc func(context.Context, MemoryReviewInput) (MemoryReview, error)
