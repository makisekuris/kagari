package personal

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"kagari/internal/personal/sandboxartifact"
	"kagari/internal/textpage"
)

var ErrDelegationPreviewInactive = errors.New("personal: delegation preview run is no longer active")

type DelegationPreviewRequestStatus string

const (
	DelegationPreviewPending   DelegationPreviewRequestStatus = "pending"
	DelegationPreviewCommitted DelegationPreviewRequestStatus = "committed"
	DelegationPreviewInvalid   DelegationPreviewRequestStatus = "invalid"
)

// DelegationPreviewRequest ties a user's early-view request to the exact Task
// version and Run that may satisfy it.
type DelegationPreviewRequest struct {
	ID            int64                          `json:"id"`
	EventID       int64                          `json:"event_id"`
	TaskID        int64                          `json:"task_id"`
	Revision      int64                          `json:"revision"`
	RunID         int64                          `json:"run_id"`
	Status        DelegationPreviewRequestStatus `json:"status"`
	CheckedEmpty  bool                           `json:"checked_empty"`
	Text          string                         `json:"text,omitempty"`
	TextTruncated bool                           `json:"text_truncated,omitempty"`
	CreatedAt     time.Time                      `json:"created_at"`
}

// DelegationPreviewCommit contains the already-reviewed evidence and the
// prepared notification. The Store commits both together with its outbox row.
type DelegationPreviewCommit struct {
	RequestID int64 `json:"request_id"`
	TaskID    int64 `json:"task_id"`
	Revision  int64 `json:"revision"`
	RunID     int64 `json:"run_id"`
	// Artifacts are exact immutable refs selected from accepted delegation results.
	Artifacts []sandboxartifact.Ref `json:"artifacts,omitempty"`
	Evidence  json.RawMessage       `json:"evidence"`
	Reply     DeliveryDraft         `json:"reply"`
	Chunks    []string              `json:"-"`
}

// DelegationPreviewSnapshot is an immutable evidence record produced for one
// request. Evidence is read through ReadDelegationPreview so callers can page it.
type DelegationPreviewSnapshot struct {
	ID         int64     `json:"id"`
	EventID    int64     `json:"event_id"`
	TaskID     int64     `json:"task_id"`
	Revision   int64     `json:"revision"`
	RunID      int64     `json:"run_id"`
	DeliveryID int64     `json:"delivery_id"`
	CreatedAt  time.Time `json:"created_at"`
}

type DelegationPreviewPage struct {
	Snapshot DelegationPreviewSnapshot `json:"snapshot"`
	Page     textpage.Page             `json:"page"`
}

type DelegationPreviewQuery struct {
	TaskID   int64 `json:"task_id"`
	BeforeID int64 `json:"before_id,omitempty"`
	Limit    int   `json:"limit,omitempty"`
}

type DelegationPreviewList struct {
	Items        []DelegationPreviewSnapshot `json:"items"`
	NextBeforeID int64                       `json:"next_before_id,omitempty"`
	HasMore      bool                        `json:"has_more"`
}

type DelegationPreviewRepository interface {
	RequestDelegationPreview(context.Context, int64, int64, int64, int64) (DelegationPreviewRequest, bool, error)
	PendingDelegationPreviews(context.Context, int64, int64, int64) ([]DelegationPreviewRequest, error)
	CheckEmptyDelegationPreview(context.Context, int64) (bool, error)
	CommitDelegationPreview(context.Context, DelegationPreviewCommit) (DelegationPreviewSnapshot, error)
	ReadDelegationPreview(context.Context, ReadScope, int64, textpage.Request) (DelegationPreviewPage, error)
	ListDelegationPreviews(context.Context, ReadScope, DelegationPreviewQuery) (DelegationPreviewList, error)
	RetireDelegationPreviews(context.Context, int64, int64, int64) error
}
