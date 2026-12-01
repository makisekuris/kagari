// Package sandboxartifact describes the file handoff between a task scheduler
// and an isolated job. A candidate becomes deliverable after its parent review.
package sandboxartifact

import (
	"context"
	"errors"
	"io"
	"strings"
)

type Job struct {
	Image    string `json:"image"`
	TaskID   int64  `json:"task_id"`
	RunID    int64  `json:"run_id"`
	Revision int64  `json:"revision"`
	Batch    string `json:"batch"`
	Key      string `json:"key"`
	Attempt  string `json:"attempt"`
}

func (j Job) Validate() error {
	if strings.TrimSpace(j.Image) == "" {
		return errors.New("handoff requires a frozen image reference")
	}
	if j.TaskID < 1 || j.RunID < 1 || j.Revision < 1 || strings.TrimSpace(j.Batch) == "" || strings.TrimSpace(j.Key) == "" || strings.TrimSpace(j.Attempt) == "" {
		return errors.New("handoff requires a task, run, revision, batch, job and attempt")
	}
	return nil
}

type Ref struct {
	ID       string `json:"id"`
	SHA256   string `json:"sha256"`
	Name     string `json:"name"`
	MIME     string `json:"mime,omitempty"`
	Size     int64  `json:"size"`
	Producer Job    `json:"producer"`
}
type Review string

const (
	Pending  Review = "pending"
	Accepted Review = "accepted"
	Rejected Review = "rejected"
)

type Repository interface {
	SaveCandidate(ctx context.Context, producer Job, name, mime string, r io.Reader) (Ref, error)
	OpenAssigned(ctx context.Context, consumer Job, ref Ref) (io.ReadCloser, error)
}

// Handoff describes assignment and first consumption independently. A missing
// UsedReview means that the consuming attempt never opened this input.
type Handoff struct {
	Consumer    Job    `json:"consumer"`
	Input       Ref    `json:"input"`
	BoundReview Review `json:"bound_review"`
	UsedReview  Review `json:"used_review,omitempty"`
}
