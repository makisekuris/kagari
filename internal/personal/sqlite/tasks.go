package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"kagari/internal/channel"
	"kagari/internal/personal"
	"kagari/internal/personal/subagent"
)

const maxTitleChars = 200

const taskColumns = `id,title,goal,context,attachments,revision,status,summary,budget_ms,used_ms,updated_at,source_run_ids,memory_refs`
const runColumns = `id,task_id,revision,event_id,kind,input,status,result,error,elapsed_ms,context_manifest`

// Task decoding, validation, and idempotent request helpers.
func scanTask(row scanner) (*personal.Task, error) {
	var task personal.Task
	var updated, attachments, sourceRuns, memoryRefs string
	if err := row.Scan(&task.ID, &task.Title, &task.Goal, &task.Context, &attachments, &task.Revision, &task.Status,
		&task.Summary, &task.BudgetMS, &task.UsedMS, &updated, &sourceRuns, &memoryRefs); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(attachments), &task.Attachments); err != nil {
		return nil, fmt.Errorf("personal: decode task attachments: %w", err)
	}
	if err := json.Unmarshal([]byte(sourceRuns), &task.SourceRunIDs); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(memoryRefs), &task.MemoryRefs); err != nil {
		return nil, err
	}
	if task.Attachments == nil {
		task.Attachments = []channel.Attachment{}
	}
	var err error
	task.UpdatedAt, err = parseTimestamp(updated)
	return &task, err
}

func scanRun(row scanner) (*personal.Run, error) {
	var run personal.Run
	var taskID sql.NullInt64
	if err := row.Scan(&run.ID, &taskID, &run.Revision, &run.EventID, &run.Kind, &run.Input, &run.Status,
		&run.Result, &run.Error, &run.ElapsedMS, &run.ContextManifest); err != nil {
		return nil, err
	}
	run.TaskID = taskID.Int64
	return &run, nil
}

func validateTaskInput(title string, input personal.TaskInput) error {
	if input.FactScope != nil {
		if input.FactRootID == "" {
			return errors.New("fact scope requires a bound directory identity")
		}
		if err := input.FactScope.Validate(); err != nil {
			return fmt.Errorf("invalid fact directory scope: %w", err)
		}
	}
	if strings.TrimSpace(title) == "" || strings.TrimSpace(input.Goal) == "" {
		return errors.New("personal: task title and goal are required")
	}
	if utf8.RuneCountInString(title) > maxTitleChars || utf8.RuneCountInString(input.Goal) > personal.MaxTaskChars || utf8.RuneCountInString(input.Context) > personal.MaxTaskChars ||
		utf8.RuneCountInString(input.Step) > personal.MaxTaskChars || utf8.RuneCountInString(input.Previous) > personal.MaxTaskChars {
		return errors.New("personal: task input exceeds its size limit")
	}
	if len(input.Jobs) > 0 {
		if err := subagent.ValidateJobs(input.Jobs); err != nil {
			return err
		}
		keys := make(map[string]bool, len(input.Jobs))
		for _, j := range input.Jobs {
			keys[j.Key] = true
		}
		for _, job := range input.Jobs {
			if job.Replaces != nil {
				return fmt.Errorf("personal: first batch job %q cannot replace a job from an earlier batch", job.Key)
			}
			if job.Frozen == nil || job.Frozen.Name != job.Definition {
				return fmt.Errorf("personal: job %q needs its selected definition", job.Key)
			}
			for _, in := range job.Inputs {
				if in.Kind == subagent.InputResult && !keys[in.ID] {
					return fmt.Errorf("personal: first batch job %q refers to unknown result %q", job.Key, in.ID)
				}
				if in.Kind != subagent.InputAttachment {
					continue
				}
				found := false
				for _, file := range input.Attachments {
					if file.ID == in.ID {
						found = true
						break
					}
				}
				if !found {
					return fmt.Errorf("personal: job %q selects an attachment outside the task", job.Key)
				}
			}
		}
	}
	if input.FileDelivery != nil {
		if len(input.Jobs) == 0 {
			return errors.New("personal: file delivery plan requires first-batch jobs")
		}
		if err := validateFileDelivery(input.FileDelivery, input.Jobs); err != nil {
			return err
		}
	}
	for _, attachment := range input.Attachments {
		if attachment.ID == "" || attachment.Size < 0 || attachment.Size > channel.MaxFileBytes {
			return errors.New("personal: task attachments must have a valid local ID and size")
		}
	}
	return nil
}

func validateFileDelivery(plan *personal.FileDeliveryPlan, jobs []subagent.Job) error {
	if err := plan.Validate(); err != nil {
		return err
	}
	byKey := make(map[string]subagent.Job, len(jobs))
	for _, job := range jobs {
		byKey[job.Key] = job
	}
	artifactProducer := func(file personal.FileOutput) (subagent.Job, error) {
		job, ok := byKey[file.Job]
		if !ok {
			return subagent.Job{}, fmt.Errorf("personal: file %q refers to unknown first-batch job %q", file.Name, file.Job)
		}
		if job.Frozen == nil || job.Frozen.Executor != "sandbox" || strings.TrimSpace(job.Frozen.Image) == "" {
			return subagent.Job{}, fmt.Errorf("personal: file producer %q must use a sandbox job", file.Job)
		}
		return job, nil
	}
	for _, file := range plan.Files {
		if _, err := artifactProducer(file); err != nil {
			return err
		}
	}
	if plan.SharedInput == nil {
		return nil
	}
	if _, err := artifactProducer(*plan.SharedInput); err != nil {
		return fmt.Errorf("personal: shared input: %w", err)
	}
	for _, file := range plan.Files {
		if file.Job == plan.SharedInput.Job {
			return fmt.Errorf("personal: shared-input producer %q cannot also produce a listed delivery file", file.Job)
		}
		job := byKey[file.Job]
		consumesSharedInput := false
		for _, in := range job.Inputs {
			if in.Kind == subagent.InputAttachment {
				return fmt.Errorf("personal: delivery job %q cannot directly read an original attachment when a shared input is planned", job.Key)
			}
			if in.Kind == subagent.InputArtifact && in.ID == plan.SharedInput.Job && in.Name == plan.SharedInput.Name {
				consumesSharedInput = true
			}
		}
		if !consumesSharedInput {
			return fmt.Errorf("personal: delivery job %q must directly consume shared artifact %q from job %q", job.Key, plan.SharedInput.Name, plan.SharedInput.Job)
		}
	}
	return nil
}

func encodeTaskInput(input personal.TaskInput) (string, error) {
	raw, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func (s *Store) canonicalTaskAttachments(ctx context.Context, tx *sql.Tx, attachments []channel.Attachment) ([]channel.Attachment, error) {
	if len(attachments) == 0 {
		return nil, nil
	}
	result := make([]channel.Attachment, 0, len(attachments))
	for _, item := range attachments {
		canonical, err := s.validateStoredAttachment(ctx, tx, item.ID)
		if err != nil {
			return nil, err
		}
		result = append(result, canonical)
	}
	return result, nil
}

func mergeAttachments(groups ...[]channel.Attachment) []channel.Attachment {
	seen := map[string]bool{}
	merged := []channel.Attachment{}
	for _, group := range groups {
		for _, attachment := range group {
			if attachment.ID == "" || seen[attachment.ID] {
				continue
			}
			seen[attachment.ID] = true
			merged = append(merged, attachment)
		}
	}
	return merged
}

func previousStageAttachments(ctx context.Context, tx *sql.Tx, taskID int64) ([]channel.Attachment, error) {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT result FROM personal_runs WHERE task_id=? AND kind='task' ORDER BY id DESC LIMIT 1`, taskID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && raw == "") {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var result personal.StageResult
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return nil, err
	}
	return result.Attachments, nil
}

func (s *Store) refreshRunAttachments(ctx context.Context, query attachmentQuery, run *personal.Run) error {
	if run == nil || run.Kind != personal.RunTask {
		return nil
	}
	var input personal.TaskInput
	if err := json.Unmarshal([]byte(run.Input), &input); err != nil {
		return err
	}
	if err := s.refreshAttachments(ctx, query, input.Attachments); err != nil {
		return err
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return err
	}
	run.Input = string(raw)
	return nil
}

func requestKeyValid(key string) bool {
	return strings.TrimSpace(key) != "" && utf8.RuneCountInString(key) <= 256
}

func eventState(ctx context.Context, tx *sql.Tx, eventID int64) (kind personal.EventKind, status personal.EventStatus, err error) {
	err = tx.QueryRowContext(ctx, `SELECT kind,status FROM personal_events WHERE id=?`, eventID).Scan(&kind, &status)
	return
}

func requireUserEvent(ctx context.Context, tx *sql.Tx, eventID int64, allowCompleted bool) error {
	kind, status, err := eventState(ctx, tx, eventID)
	if err != nil {
		return err
	}
	if kind != personal.EventUser || (status != personal.EventRunning && !(allowCompleted && status == personal.EventCompleted)) {
		return errors.New("personal: mutation requires an active persisted user event")
	}
	return nil
}

func requireCallback(ctx context.Context, tx *sql.Tx, eventID, taskID, revision int64) error {
	state, identity, err := taskCallbackStateTx(ctx, tx, eventID)
	if err != nil {
		return err
	}
	if identity.eventStatus != personal.EventRunning {
		return errors.New("personal: task callback mutation requires an active source event")
	}
	if identity.taskID != taskID {
		return errors.New("personal: task callback cannot mutate this task")
	}
	if state == personal.TaskCallbackStale {
		return personal.ErrStaleTaskCallback
	}
	if identity.revision != revision {
		return errors.New("personal: task callback revision does not match its source run")
	}
	var settled int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM personal_delivery_intents
		WHERE event_id=? AND settlement_task_id=? AND settlement_revision=?)`, eventID, taskID, revision).Scan(&settled); err != nil {
		return err
	}
	if settled != 0 {
		return errors.New("personal: task callback already committed a settlement")
	}
	if state == personal.TaskCallbackContinued {
		return errors.New("personal: continued task callback cannot mutate this task")
	}
	if identity.taskStatus == personal.TaskWaitingBudget {
		return errors.New("personal: task callback cannot mutate a budget-waiting task")
	}
	return nil
}

type requestPayload struct {
	TaskID       int64                  `json:"task_id,omitempty"`
	Revision     int64                  `json:"revision,omitempty"`
	Title        string                 `json:"title,omitempty"`
	Input        personal.TaskInput     `json:"input,omitempty"`
	Step         string                 `json:"step,omitempty"`
	ExtendBudget bool                   `json:"extend_budget,omitempty"`
	Change       *personal.MemoryChange `json:"change,omitempty"`
}

func encodeRequest(payload requestPayload) (string, error) {
	// Idempotency follows the caller's request. A replay after a configuration
	// change returns the original Run and its original bindings.
	if len(payload.Input.Jobs) > 0 {
		payload.Input.Jobs = append([]subagent.Job(nil), payload.Input.Jobs...)
		for i := range payload.Input.Jobs {
			payload.Input.Jobs[i].Frozen = nil
		}
	}
	raw, err := json.Marshal(payload)
	return string(raw), err
}

func previousRequest(ctx context.Context, tx *sql.Tx, eventID int64, key, operation, payload string) (taskID, runID, memoryHistoryID int64, found bool, err error) {
	var storedOperation, storedPayload string
	var storedTaskID, storedRunID, storedMemoryHistoryID sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT operation,payload,task_id,run_id,memory_history_id FROM personal_requests WHERE event_id=? AND request_key=?`, eventID, key).
		Scan(&storedOperation, &storedPayload, &storedTaskID, &storedRunID, &storedMemoryHistoryID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, 0, false, err
	}
	if storedOperation != operation || storedPayload != payload {
		return 0, 0, 0, false, errors.New("personal: request key reused with different input")
	}
	return storedTaskID.Int64, storedRunID.Int64, storedMemoryHistoryID.Int64, true, nil
}

func insertRequest(ctx context.Context, tx *sql.Tx, eventID int64, key, operation, payload string, taskID, runID, memoryHistoryID int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO personal_requests(event_id,request_key,operation,payload,task_id,run_id,memory_history_id) VALUES(?,?,?,?,?,?,?)`,
		eventID, key, operation, payload, nullableID(taskID), nullableID(runID), nullableID(memoryHistoryID))
	return err
}

// Task creation and revision transitions.
func (s *Store) taskRun(ctx context.Context, tx *sql.Tx, task *personal.Task, eventID int64, input personal.TaskInput, now time.Time) (personal.Run, error) {
	if err := bindTaskReferences(ctx, tx, task, eventID, &input); err != nil {
		return personal.Run{}, err
	}
	trigger, err := scheduledTaskTrigger(ctx, tx, task.ID)
	if err != nil {
		return personal.Run{}, err
	}
	input.Trigger = trigger
	if err := s.withTaskInputsTx(ctx, tx, task.ID, &input); err != nil {
		return personal.Run{}, err
	}
	encoded, err := encodeTaskInput(input)
	if err != nil {
		return personal.Run{}, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO personal_runs(task_id,revision,event_id,kind,input,status,created_at)
		VALUES(?,?,?,'task',?,'queued',?)`, task.ID, task.Revision, eventID, encoded, timestamp(now))
	if err != nil {
		return personal.Run{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return personal.Run{}, err
	}
	if err := markTaskInputsRunTx(ctx, tx, task.ID, id); err != nil {
		return personal.Run{}, err
	}
	return personal.Run{ID: id, TaskID: task.ID, Revision: task.Revision, EventID: eventID, Kind: personal.RunTask,
		Input: encoded, Status: personal.RunQueued}, nil
}

// createTaskRunTx leaves authorization and transaction ownership with its caller.
func (s *Store) createTaskRunTx(ctx context.Context, tx *sql.Tx, eventID int64, title string, input personal.TaskInput, budgetMS int64, now time.Time) (personal.Task, personal.Run, error) {
	if err := validateTaskInput(title, input); err != nil {
		return personal.Task{}, personal.Run{}, err
	}
	attachments, err := json.Marshal(input.Attachments)
	if err != nil {
		return personal.Task{}, personal.Run{}, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO personal_tasks(title,goal,context,attachments,revision,status,budget_ms,updated_at)
		VALUES(?,?,?,?,1,'queued',?,?)`, title, input.Goal, input.Context, string(attachments), budgetMS, timestamp(now))
	if err != nil {
		return personal.Task{}, personal.Run{}, err
	}
	taskID, err := res.LastInsertId()
	if err != nil {
		return personal.Task{}, personal.Run{}, err
	}
	task := personal.Task{ID: taskID, Title: title, Goal: input.Goal, Context: input.Context, Attachments: input.Attachments, Revision: 1,
		Status: personal.TaskQueued, BudgetMS: budgetMS, UpdatedAt: now}
	run, err := s.taskRun(ctx, tx, &task, eventID, input, now)
	if err != nil {
		return personal.Task{}, personal.Run{}, err
	}
	return task, run, nil
}

// Stage results and execution-time accounting.
