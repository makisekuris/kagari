package sqlite

import (
	"context"
	"strings"
	"testing"
	"time"

	"kagari/internal/channel"
	"kagari/internal/personal"
	"kagari/internal/personal/subagent"
)

func fileDeliveryJobs(sourceID string) []subagent.Job {
	definition := &subagent.Definition{Name: "sandbox", Executor: "sandbox", Image: "sandbox:test", Version: "v1"}
	return []subagent.Job{
		{
			Key: "shared", Definition: definition.Name, Goal: "Prepare the common input", Acceptance: "The named artifact is exported",
			Inputs: []subagent.Input{{Kind: subagent.InputAttachment, ID: sourceID}}, Frozen: definition,
		},
		{
			Key: "report", Definition: definition.Name, Goal: "Write the report", Acceptance: "The requested report is exported",
			Inputs: []subagent.Input{{Kind: subagent.InputArtifact, ID: "shared", Name: "normalized.csv"}}, Frozen: definition,
		},
		{
			Key: "workbook", Definition: definition.Name, Goal: "Write the workbook", Acceptance: "The requested workbook is exported",
			Inputs: []subagent.Input{{Kind: subagent.InputArtifact, ID: "shared", Name: "normalized.csv"}}, Frozen: definition,
		},
	}
}

func sharedFileDeliveryPlan() *personal.FileDeliveryPlan {
	return &personal.FileDeliveryPlan{
		SharedInput: &personal.FileOutput{Job: "shared", Name: "normalized.csv"},
		Files:       []personal.FileOutput{{Job: "report", Name: "summary.pdf"}, {Job: "workbook", Name: "details.xlsx"}},
	}
}

func TestValidateTaskInputRequiresSharedArtifactForEveryDeliveryJob(t *testing.T) {
	source := channel.Attachment{ID: "source", Name: "source.xlsx"}
	base := personal.TaskInput{Goal: "Prepare and deliver two related files", Attachments: []channel.Attachment{source}, Jobs: fileDeliveryJobs(source.ID), FileDelivery: sharedFileDeliveryPlan()}
	if err := validateTaskInput("Deliverables", base); err != nil {
		t.Fatalf("valid shared file plan rejected: %v", err)
	}
	tests := []struct {
		name string
		edit func(*personal.TaskInput)
		want string
	}{
		{
			name: "missing shared artifact input",
			edit: func(input *personal.TaskInput) { input.Jobs[1].Inputs = nil },
			want: "must directly consume shared artifact",
		},
		{
			name: "original attachment bypass",
			edit: func(input *personal.TaskInput) {
				input.Jobs[1].Inputs = append(input.Jobs[1].Inputs, subagent.Input{Kind: subagent.InputAttachment, ID: source.ID})
			},
			want: "cannot directly read an original attachment",
		},
		{
			name: "unknown delivery job",
			edit: func(input *personal.TaskInput) { input.FileDelivery.Files[0].Job = "missing" },
			want: "unknown first-batch job",
		},
		{
			name: "non-sandbox producer",
			edit: func(input *personal.TaskInput) {
				definition := *input.Jobs[1].Frozen
				definition.Executor = "general"
				input.Jobs[1].Frozen = &definition
			},
			want: "must use a sandbox job",
		},
		{
			name: "no first-batch jobs",
			edit: func(input *personal.TaskInput) { input.Jobs = nil },
			want: "requires first-batch jobs",
		},
		{
			name: "unsafe filename",
			edit: func(input *personal.TaskInput) { input.FileDelivery.Files[0].Name = "../summary.pdf" },
			want: "safe basename",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := base
			input.Jobs = append([]subagent.Job(nil), base.Jobs...)
			input.FileDelivery = sharedFileDeliveryPlan()
			for i := range input.Jobs {
				input.Jobs[i].Inputs = append([]subagent.Input(nil), input.Jobs[i].Inputs...)
			}
			tt.edit(&input)
			err := validateTaskInput("Deliverables", input)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("validateTaskInput() error=%v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestFileDeliveryPlanPersistsAcrossCreateReviseAndSameRevisionContinue(t *testing.T) {
	ctx := context.Background()
	store := testStore(t, ":memory:", time.Hour)
	source, err := store.SaveAttachment(ctx, "source.xlsx", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", strings.NewReader("source"))
	if err != nil {
		t.Fatal(err)
	}
	event := openUserEvent(t, store, 901, 1901, "Prepare the related files")
	task, run, err := store.CreateTask(ctx, event.ID, "create-with-plan", "Deliverables", personal.TaskInput{
		Goal: "Prepare and deliver two related files", Attachments: []channel.Attachment{source},
		Jobs: fileDeliveryJobs(source.ID), FileDelivery: sharedFileDeliveryPlan(),
	})
	if err != nil {
		t.Fatal(err)
	}
	createdInput, err := personal.DecodeTaskInput(run.Input)
	if err != nil || createdInput.FileDelivery == nil || len(createdInput.FileDelivery.Files) != 2 {
		t.Fatalf("created run file plan=%+v, error=%v", createdInput.FileDelivery, err)
	}
	finishEvent(t, store, event, personal.TurnOutput{Silent: true}, nil)
	claimedRun, err := store.ClaimRun(ctx, personal.RunTask)
	if err != nil || claimedRun == nil || claimedRun.ID != run.ID {
		t.Fatalf("claimed run=%+v error=%v, want run %d", claimedRun, err, run.ID)
	}
	if err := store.FinishStage(ctx, claimedRun.ID, personal.StageResult{Summary: "The shared input is ready"}, ""); err != nil {
		t.Fatal(err)
	}
	callback, err := store.ClaimEvent(ctx)
	if err != nil || callback == nil || callback.Kind != personal.EventTask {
		t.Fatalf("callback=%+v, err=%v", callback, err)
	}
	continued, continuedRun, err := store.ContinueTask(ctx, callback.ID, "continue-with-plan", task.ID, task.Revision, "Finish the two planned outputs", false)
	if err != nil {
		t.Fatal(err)
	}
	continuedInput, err := personal.DecodeTaskInput(continuedRun.Input)
	if err != nil || continuedInput.FileDelivery == nil || continuedInput.FileDelivery.SharedInput == nil || len(continuedInput.FileDelivery.Files) != 2 {
		t.Fatalf("continued run file plan=%+v, error=%v", continuedInput.FileDelivery, err)
	}
	if continuedInput.FileDelivery.Files[0].Name != "summary.pdf" || continuedInput.FileDelivery.Files[1].Name != "details.xlsx" {
		t.Fatalf("continued delivery order=%+v", continuedInput.FileDelivery.Files)
	}
	finishEvent(t, store, *callback, personal.TurnOutput{Silent: true}, nil)

	updateEvent := openUserEvent(t, store, 902, 1902, "Revise the deliverables")
	updatedJobs := fileDeliveryJobs(source.ID)
	updatedPlan := sharedFileDeliveryPlan()
	updatedPlan.Files = []personal.FileOutput{{Job: "workbook", Name: "revised.xlsx"}}
	updated, revisedRun, err := store.ReviseTask(ctx, updateEvent.ID, "revise-with-plan", task.ID, continued.Revision, personal.TaskInput{
		Goal: "Prepare the revised output", Attachments: []channel.Attachment{source}, Jobs: updatedJobs, FileDelivery: updatedPlan,
	})
	if err != nil {
		t.Fatal(err)
	}
	revisedInput, err := personal.DecodeTaskInput(revisedRun.Input)
	if err != nil || revisedInput.FileDelivery == nil || len(revisedInput.FileDelivery.Files) != 1 || revisedInput.FileDelivery.Files[0].Name != "revised.xlsx" {
		t.Fatalf("revised task=%+v input=%+v error=%v", updated, revisedInput.FileDelivery, err)
	}
}
