package subagent

import (
	"context"
	"time"

	"kagari/internal/personal/sandboxartifact"
	"kagari/internal/textpage"
)

const (
	MaxJobsPerAttempt     = 6
	DefaultRunConcurrency = 2
	DefaultProcessSlots   = 4
)

const (
	InputMaterial   = "material"
	InputAttachment = "attachment"
	InputText       = "text"
	InputResult     = "result"
	InputArtifact   = "artifact"
)

type Definition struct {
	Name          string   `json:"name"`
	Executor      string   `json:"executor"`
	Instruction   string   `json:"instruction"`
	Model         string   `json:"model"`
	ModelName     string   `json:"model_name,omitempty"`
	ModelIdentity string   `json:"model_identity,omitempty"`
	Image         string   `json:"image,omitempty"`
	Tools         []string `json:"tools,omitempty"`
	Output        string   `json:"output,omitempty"`
	Version       string   `json:"version"`
}

// JobSpec is the model-facing shape. Frozen is intentionally unavailable here.
type JobOrigin struct {
	BatchID string `json:"batch_id"`
	JobKey  string `json:"job_key"`
}

type JobSpec struct {
	Key                    string     `json:"key"`
	Definition             string     `json:"definition"`
	Goal                   string     `json:"goal"`
	Acceptance             string     `json:"acceptance"`
	Inputs                 []Input    `json:"inputs,omitempty"`
	DependsOn              []string   `json:"depends_on,omitempty"`
	IndependentGroup       string     `json:"independent_group,omitempty"`
	RequireDifferentModels bool       `json:"require_different_models,omitempty"`
	Replaces               *JobOrigin `json:"replaces,omitempty"`
}

type Job struct {
	Key                    string      `json:"key"`
	Definition             string      `json:"definition"`
	Goal                   string      `json:"goal"`
	Acceptance             string      `json:"acceptance"`
	Inputs                 []Input     `json:"inputs,omitempty"`
	DependsOn              []string    `json:"depends_on,omitempty"`
	IndependentGroup       string      `json:"independent_group,omitempty"`
	RequireDifferentModels bool        `json:"require_different_models,omitempty"`
	Replaces               *JobOrigin  `json:"replaces,omitempty"`
	Frozen                 *Definition `json:"frozen,omitempty"`
}

type Input struct {
	Kind string `json:"kind"`
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
	Text string `json:"text,omitempty"`
}

type ResolvedInput struct {
	Input    Input                `json:"input"`
	Result   *ResultRef           `json:"result,omitempty"`
	Artifact *sandboxartifact.Ref `json:"artifact,omitempty"`
	Body     string               `json:"body,omitempty"`
	Summary  string               `json:"summary,omitempty"`
	Evidence []Evidence           `json:"evidence,omitempty"`
	Gaps     []string             `json:"gaps,omitempty"`
}

type Invocation struct {
	RunID          int64                                            `json:"run_id"`
	TaskID         int64                                            `json:"task_id"`
	Revision       int64                                            `json:"revision"`
	Deadline       time.Time                                        `json:"deadline,omitempty"`
	BatchID        string                                           `json:"batch_id"`
	Attempt        string                                           `json:"attempt"`
	Job            Job                                              `json:"job"`
	Definition     Definition                                       `json:"definition"`
	Inputs         []ResolvedInput                                  `json:"inputs,omitempty"`
	Neighbors      []JobNeighbor                                    `json:"neighbors,omitempty"`
	CandidateReady func(context.Context, sandboxartifact.Ref) error `json:"-"`
}

func (i Invocation) SandboxJob() sandboxartifact.Job {
	return sandboxartifact.Job{
		Image: i.Definition.Image, TaskID: i.TaskID, RunID: i.RunID, Revision: i.Revision,
		Batch: i.BatchID, Key: i.Job.Key, Attempt: i.Attempt,
	}
}

type JobNeighbor struct {
	Key        string `json:"key"`
	Definition string `json:"definition"`
	Goal       string `json:"goal"`
}

type Runner interface {
	Execute(context.Context, Invocation) (Outcome, error)
}

type Outcome struct {
	Summary    string                `json:"summary,omitempty"`
	ModelCalls int                   `json:"model_calls,omitempty"`
	Body       string                `json:"body"`
	Evidence   []Evidence            `json:"evidence,omitempty"`
	Gaps       []string              `json:"gaps,omitempty"`
	NeedsInput bool                  `json:"needs_input,omitempty"`
	Artifacts  []sandboxartifact.Ref `json:"artifacts,omitempty"`
}

type Evidence struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Version string `json:"version,omitempty"`
	Start   int    `json:"start,omitempty"`
	End     int    `json:"end,omitempty"`
	Quote   string `json:"quote,omitempty"`
}

type ResultRef struct {
	ID      string `json:"id"`
	BatchID string `json:"batch_id"`
	JobKey  string `json:"job_key"`
	Version string `json:"version"`
}

type JobState string

const (
	JobQueued      JobState = "queued"
	JobWaitingSlot JobState = "waiting_slot"
	JobRunning     JobState = "running"
	JobSucceeded   JobState = "succeeded"
	JobNeedsInput  JobState = "needs_input"
	JobFailed      JobState = "failed"
	JobBlocked     JobState = "blocked"
	JobCancelled   JobState = "cancelled"
)

type ReviewAction string

const (
	ReviewAccept  ReviewAction = "accept"
	ReviewRework  ReviewAction = "rework"
	ReviewDiscard ReviewAction = "discard"
)

type ReviewDecision struct {
	JobKey           string       `json:"job_key"`
	Action           ReviewAction `json:"action"`
	Checked          string       `json:"checked"`
	Basis            string       `json:"basis,omitempty"`
	Gaps             []string     `json:"gaps,omitempty"`
	RetryInstruction string       `json:"retry_instruction,omitempty"`
}

type ReviewRecord struct {
	RunID      int64                 `json:"run_id"`
	TaskID     int64                 `json:"task_id"`
	Revision   int64                 `json:"revision"`
	BatchID    string                `json:"batch_id"`
	JobKey     string                `json:"job_key"`
	Result     *ResultRef            `json:"result,omitempty"`
	Artifacts  []sandboxartifact.Ref `json:"artifacts,omitempty"`
	Decision   ReviewDecision        `json:"decision"`
	ReviewedAt time.Time             `json:"reviewed_at"`
	Supersedes bool                  `json:"supersedes,omitempty"`
}

type PreviewRequest struct {
	ID           string    `json:"id"`
	RunID        int64     `json:"run_id"`
	TaskID       int64     `json:"task_id"`
	Revision     int64     `json:"revision"`
	MessageID    int64     `json:"message_id,omitempty"`
	Text         string    `json:"text,omitempty"`
	CreatedAt    time.Time `json:"created_at,omitempty"`
	CheckedEmpty bool      `json:"checked_empty,omitempty"`
}

type PreviewCommit struct {
	RequestID   string                `json:"request_id"`
	RunID       int64                 `json:"run_id"`
	TaskID      int64                 `json:"task_id"`
	Revision    int64                 `json:"revision"`
	Text        string                `json:"text"`
	Attachments []string              `json:"attachments,omitempty"`
	Results     []ResultRef           `json:"results"`
	ArtifactIDs []string              `json:"artifact_ids,omitempty"`
	Artifacts   []sandboxartifact.Ref `json:"artifacts,omitempty"`
	Evidence    []JobArchive          `json:"-"`
}

type SessionConfig struct {
	ReviewAsReady       bool // Return actionable results until the parent records its review.
	RunID               int64
	TaskID              int64
	Revision            int64
	Deadline            time.Time
	Guard               func(context.Context) error
	SaveBatch           func(context.Context, string, int, []Job) error
	SaveOutcome         func(context.Context, string, JobArchive) error
	BindJobs            func(context.Context, int, []Job) ([]Job, error)
	PreviewRequests     func(context.Context, int64) ([]PreviewRequest, error)
	MarkPreviewSeen     func(context.Context, string) error
	MarkPreviewEmpty    func(context.Context, string) error
	PersistReviews      func(context.Context, []ReviewRecord) error
	CommitPreview       func(context.Context, PreviewCommit) error
	PreviewPollInterval time.Duration
	HistoricalArchives  []Archive
}

type ManagerConfig struct {
	Definitions        []Definition
	Runner             Runner
	ProcessConcurrency int
}

type BatchStatus string

const (
	BatchRunning   BatchStatus = "running"
	BatchCompleted BatchStatus = "completed"
	BatchCancelled BatchStatus = "cancelled"
)

type JobSnapshot struct {
	Key             string                `json:"key"`
	Definition      string                `json:"definition"`
	State           JobState              `json:"state"`
	Summary         string                `json:"summary,omitempty"`
	Result          *ResultRef            `json:"result,omitempty"`
	Artifacts       []sandboxartifact.Ref `json:"artifacts,omitempty"`
	Evidence        []Evidence            `json:"evidence,omitempty"`
	Gaps            []string              `json:"gaps,omitempty"`
	Error           string                `json:"error,omitempty"`
	Review          *ReviewRecord         `json:"review,omitempty"`
	EvidenceOmitted int                   `json:"evidence_omitted,omitempty"`
	GapsOmitted     int                   `json:"gaps_omitted,omitempty"`
}

type BatchSnapshot struct {
	ID     string        `json:"id"`
	Status BatchStatus   `json:"status"`
	Jobs   []JobSnapshot `json:"jobs"`
}

type WaitResult struct {
	ReviewRequired []ResultRef      `json:"review_required,omitempty"`
	BatchID        string           `json:"batch_id"`
	BatchComplete  bool             `json:"batch_complete"`
	OtherReady     []ResultRef      `json:"other_ready,omitempty"`
	PreviewEmpty   bool             `json:"preview_empty,omitempty"`
	PreviewRequest *PreviewRequest  `json:"preview_request,omitempty"`
	Snapshot       BatchSnapshot    `json:"snapshot"`
	Committed      CommittedSummary `json:"committed,omitempty"`
}

type ResultPage struct {
	Ref             ResultRef     `json:"ref"`
	Summary         string        `json:"summary,omitempty"`
	Evidence        []Evidence    `json:"evidence,omitempty"`
	EvidenceOmitted int           `json:"evidence_omitted,omitempty"`
	Gaps            []string      `json:"gaps,omitempty"`
	GapsOmitted     int           `json:"gaps_omitted,omitempty"`
	Body            textpage.Page `json:"body"`
}

type ReviewResult struct {
	BatchID  string `json:"batch_id"`
	Reviewed int    `json:"reviewed"`
}

type BatchArchive struct {
	ID      string       `json:"id"`
	Ordinal int          `json:"ordinal"`
	Status  BatchStatus  `json:"status"`
	Jobs    []JobArchive `json:"jobs"`
}

type JobArchive struct {
	Job           Job                   `json:"job"`
	State         JobState              `json:"state"`
	Inputs        []ResolvedInput       `json:"resolved_inputs,omitempty"`
	Outcome       *Outcome              `json:"outcome,omitempty"`
	Result        *ResultRef            `json:"result,omitempty"`
	ResultValid   bool                  `json:"result_valid,omitempty"`
	InvalidatedBy []ResultRef           `json:"invalidated_by,omitempty"`
	Error         string                `json:"error,omitempty"`
	Review        *ReviewRecord         `json:"review,omitempty"`
	ReviewHistory []ReviewRecord        `json:"review_history,omitempty"`
	Published     []sandboxartifact.Ref `json:"published,omitempty"`
	ReadyAt       time.Time             `json:"ready_at,omitempty"`
	StartedAt     time.Time             `json:"started_at,omitempty"`
	FinishedAt    time.Time             `json:"finished_at,omitempty"`
}

type Archive struct {
	RunID        int64          `json:"run_id"`
	TaskID       int64          `json:"task_id"`
	Revision     int64          `json:"revision"`
	AttemptCount int            `json:"attempt_count"`
	Batches      []BatchArchive `json:"batches"`
}

type CommittedResult struct {
	BatchID  string     `json:"batch_id"`
	JobKey   string     `json:"job_key"`
	Summary  string     `json:"summary,omitempty"`
	Result   ResultRef  `json:"result"`
	Evidence []Evidence `json:"evidence,omitempty"`
	Gaps     []string   `json:"gaps,omitempty"`
}

type CommittedSummary struct {
	RunID    int64             `json:"run_id"`
	TaskID   int64             `json:"task_id"`
	Revision int64             `json:"revision"`
	Results  []CommittedResult `json:"results"`
}
