package assistant

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"kagari/internal/channel"
	"kagari/internal/personal"
	"kagari/internal/personal/internal/testkit"
	"kagari/internal/personal/subagent"
)

func TestCreateTaskRequiresFileDecisionForAttachmentsWhenSandboxIsAvailable(t *testing.T) {
	ctx := context.Background()
	store := testkit.Store(t, ":memory:", time.Minute)
	file, err := store.SaveAttachment(ctx, "source.xlsx", "application/octet-stream", strings.NewReader("source"))
	if err != nil {
		t.Fatal(err)
	}
	unused, err := store.SaveAttachment(ctx, "other.csv", "text/csv", strings.NewReader("other"))
	if err != nil {
		t.Fatal(err)
	}
	eventID := testkit.AcceptInput(t, store, "1", personal.Input{
		Channel: "telegram", Account: "test-bot", Sender: "test-owner", MessageID: "1", Text: "Process the spreadsheet",
		Attachments: []channel.Attachment{file, unused},
	})
	event, err := store.ClaimEvent(ctx)
	if err != nil || event == nil || event.ID != eventID {
		t.Fatalf("event=%+v, err=%v", event, err)
	}
	definitions := []subagent.Definition{{Name: "sandbox", Executor: "sandbox", Image: "sandbox:test"}}
	delegations := &Delegations{Store: store, Definitions: definitions}
	p := &personalTools{store: store, event: *event, delegations: delegations, sandboxEnabled: true, taskIDs: make(map[int64]struct{})}
	tools, err := p.taskTools()
	if err != nil {
		t.Fatal(err)
	}
	args := createTaskArgs{Title: "Process workbook", Goal: "Process the supplied workbook", Attachments: []string{file.ID}}
	failed := invokeActionTool(t, tools, "create_task", args)
	if failed.OK || !strings.Contains(failed.Error, "file_delivery is required") {
		t.Fatalf("attachment task without a file decision=%+v", failed)
	}
	args.ActionID = failed.ActionID
	args.FileDelivery = &personal.FileDeliveryPlan{Files: []personal.FileOutput{}}
	retried := invokeActionTool(t, tools, "create_task", args)
	if !retried.OK || retried.Task == nil || retried.Run == nil {
		t.Fatalf("explicit no-file decision retry=%+v", retried)
	}
	saved, err := store.Run(ctx, retried.Run.ID)
	if err != nil || saved == nil {
		t.Fatalf("created run=%+v error=%v", saved, err)
	}
	input, err := personal.DecodeTaskInput(saved.Input)
	if err != nil || input.FileDelivery != nil {
		t.Fatalf("explicit empty decision should keep an ordinary input without a plan: %+v, error=%v", input, err)
	}

	planned := createTaskArgs{
		Title: "Build processed report", Goal: "Use one processed input to build the requested report",
		Jobs: []subagent.JobSpec{
			{Key: "normalize", Definition: "sandbox", Goal: "Prepare normalized.csv from the source", Acceptance: "Export normalized.csv", Inputs: []subagent.Input{{Kind: subagent.InputAttachment, ID: file.ID}}},
			{Key: "report", Definition: "sandbox", Goal: "Build processed.pdf from normalized.csv", Acceptance: "Export processed.pdf", Inputs: []subagent.Input{{Kind: subagent.InputArtifact, ID: "normalize", Name: "normalized.csv"}}},
		},
		FileDelivery: &personal.FileDeliveryPlan{
			SharedInput: &personal.FileOutput{Job: "normalize", Name: "normalized.csv"},
			Files:       []personal.FileOutput{{Job: "report", Name: "processed.pdf"}},
		},
	}
	created := invokeActionTool(t, tools, "create_task", planned)
	if !created.OK || created.Run == nil {
		t.Fatalf("planned sandbox task=%+v", created)
	}
	plannedRun, err := store.Run(ctx, created.Run.ID)
	if err != nil || plannedRun == nil {
		t.Fatalf("planned run=%+v error=%v", plannedRun, err)
	}
	plannedInput, err := personal.DecodeTaskInput(plannedRun.Input)
	if err != nil || plannedInput.FileDelivery == nil || plannedInput.FileDelivery.SharedInput == nil || len(plannedInput.FileDelivery.Files) != 1 || plannedInput.FileDelivery.Files[0].Name != "processed.pdf" {
		t.Fatalf("planned task input=%+v error=%v", plannedInput, err)
	}
	if len(plannedInput.Attachments) != 1 || plannedInput.Attachments[0].ID != file.ID {
		t.Fatalf("selected attachments = %+v", plannedInput.Attachments)
	}
	p.sandboxEnabled = false
	delegations.Definitions = nil
	planned.Attachments = []string{file.ID}
	replay := invokeActionTool(t, tools, "create_task", planned)
	if !replay.OK || replay.Run == nil || replay.Run.ID != created.Run.ID {
		t.Fatalf("explicit selection did not replay the same run: %+v", replay)
	}
	delegations.Definitions = definitions
	planned.Attachments = []string{unused.ID}
	excluded := invokeActionTool(t, tools, "create_task", planned)
	if excluded.OK || !strings.Contains(excluded.Error, "outside the task") {
		t.Fatalf("unexpected excluded-file response: %+v", excluded)
	}
	planned.Attachments = nil
	planned.Jobs[0].Inputs[0].ID = "not-on-this-event"
	foreign := invokeActionTool(t, tools, "create_task", planned)
	if foreign.OK || !strings.Contains(foreign.Error, "outside the task") {
		t.Fatalf("unexpected foreign-file response: %+v", foreign)
	}
	planned.Jobs[0].Inputs[0].ID = file.ID
	raw, err := json.Marshal(planned)
	if err != nil {
		t.Fatal(err)
	}
	var explicitEmpty map[string]json.RawMessage
	if err := json.Unmarshal(raw, &explicitEmpty); err != nil {
		t.Fatal(err)
	}
	explicitEmpty["attachments"] = json.RawMessage(`[]`)
	empty := invokeActionTool(t, tools, "create_task", explicitEmpty)
	if empty.OK || !strings.Contains(empty.Error, "outside the task") {
		t.Fatalf("explicit empty selection: %+v", empty)
	}
}

func TestNoSandboxPromptAndTaskDescriptionOmitFilePlanRequirements(t *testing.T) {
	store := testkit.Store(t, ":memory:", time.Minute)
	delegations := &Delegations{Store: store, Definitions: []subagent.Definition{
		{Name: "general", Executor: "general"},
		{Name: "vision", Executor: "vision"},
	}}
	prompt := personalInstruction("", "", false)
	prompt += "\n" + delegations.instruction()
	for _, hidden := range []string{"sandbox", "file_delivery", "planned_files"} {
		if strings.Contains(prompt, hidden) {
			t.Errorf("no-sandbox prompt exposes %q: %s", hidden, prompt)
		}
	}
	p := &personalTools{delegations: delegations, store: store, event: personal.Event{ID: 1, Kind: personal.EventUser}, taskIDs: make(map[int64]struct{})}
	tools, err := p.taskTools()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"create_task", "update_task"} {
		found := false
		for _, registered := range tools {
			info, err := registered.Info(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if info.Name == name && strings.Contains(info.Desc, "file_delivery") {
				t.Errorf("%s requires an irrelevant file plan: %s", name, info.Desc)
			}
			if info.Name == name {
				found = true
				params, err := info.ParamsOneOf.ToJSONSchema()
				if err != nil {
					t.Fatal(err)
				}
				encoded, err := json.Marshal(params)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(encoded), "file_delivery") {
					t.Errorf("%s schema exposes disabled file_delivery: %s", name, encoded)
				}
				if strings.Contains(string(encoded), "fact_scope") {
					t.Errorf("%s schema exposes an unconfigured fact directory: %s", name, encoded)
				}
			}
		}
		if !found {
			t.Errorf("missing %s tool", name)
		}
	}
	createArgs, _ := json.Marshal(map[string]any{
		"title": "Report", "goal": "Create a report",
		"file_delivery": personal.FileDeliveryPlan{Files: []personal.FileOutput{{Job: "report", Name: "report.pdf"}}},
	})
	result := invokeActionTool(t, tools, "create_task", json.RawMessage(createArgs))
	if result.OK || result.Error == "" || p.taskResultCommitted || len(p.taskIDs) != 0 {
		t.Fatalf("disabled nonempty file plan was not rejected before task creation: %+v", result)
	}
}

func TestSandboxPromptKeepsSharedPlanAndReceiptGuidance(t *testing.T) {
	prompt := personalInstruction("", "", false) + "\n" + sandboxFileDeliveryInstruction
	for _, required := range []string{
		"file_delivery.shared_input",
		"directly consume that exact artifact",
		"Do not split one shared-processing request into multiple create_task calls",
		"report channel acceptance only for entries with a successful receipt",
		"file_delivery with files=[]",
	} {
		if !strings.Contains(prompt, required) {
			t.Errorf("sandbox prompt lost file delivery guidance %q", required)
		}
	}
}

func TestFrozenPlanCallbackPromptSurvivesSandboxDisable(t *testing.T) {
	ctx := context.Background()
	raw, err := json.Marshal(personal.TaskInput{
		Goal:         "Return the processed report",
		FileDelivery: &personal.FileDeliveryPlan{Files: []personal.FileOutput{{Job: "report", Name: "report.pdf"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	fixture := &testkit.ResponsesFixture{T: t, Responses: []testkit.Response{
		testkit.ResponseText(`{"text":"The saved report is ready.","reply_kind":"content","attachments":[]}`),
	}}
	main := newMainAgent(t, fixture, newToolRepo())
	main.SandboxEnabled = false
	_, err = main.Think(ctx, personal.TurnInput{
		Event:        personal.Event{ID: 40, Kind: personal.EventTask, TaskID: 8},
		CurrentRun:   &personal.Run{ID: 90, TaskID: 8, Revision: 1, Kind: personal.RunTask, Status: personal.RunCompleted, Input: string(raw)},
		PlannedFiles: []personal.PlannedFileStatus{{Name: "report.pdf", Status: "sent", ReceiptMessageID: "receipt-1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	prompt := testkit.RequestInput(fixture.Requests[0])
	if !strings.Contains(prompt, "report channel acceptance only for entries with a successful receipt") || !strings.Contains(prompt, "delivery.attachments=[]") {
		t.Fatalf("frozen plan callback lost delivery guidance after sandbox disable: %s", prompt)
	}
}

func TestAttachmentPlanRequirementFollowsSandboxAvailability(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		sandbox bool
		textJob bool
	}{
		{name: "ordinary attachment task"},
		{name: "text-only first batch with sandbox available", sandbox: true, textJob: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := testkit.Store(t, ":memory:", time.Minute)
			file, err := store.SaveAttachment(ctx, "source.txt", "text/plain", strings.NewReader("source"))
			if err != nil {
				t.Fatal(err)
			}
			eventID := testkit.AcceptInput(t, store, "1", personal.Input{
				Channel: "telegram", Account: "test-bot", Sender: "test-owner", MessageID: "1", Text: "Summarize the source", Attachments: []channel.Attachment{file},
			})
			event, err := store.ClaimEvent(ctx)
			if err != nil || event == nil || event.ID != eventID {
				t.Fatalf("event=%+v, err=%v", event, err)
			}
			definitions := []subagent.Definition{{Name: "general", Executor: "general"}, {Name: "vision", Executor: "vision"}}
			if tc.sandbox {
				definitions = append(definitions, subagent.Definition{Name: "sandbox", Executor: "sandbox", Image: "sandbox:test"})
			}
			delegations := &Delegations{Store: store, Definitions: definitions}
			p := &personalTools{delegations: delegations, sandboxEnabled: tc.sandbox, store: store, event: *event, taskIDs: make(map[int64]struct{})}
			args := createTaskArgs{Title: "Summarize source", Goal: "Summarize the attached source"}
			if tc.textJob {
				args.Jobs = []subagent.JobSpec{{Key: "read", Definition: "general", Goal: "Read the source", Acceptance: "Return a supported summary", Inputs: []subagent.Input{{Kind: subagent.InputAttachment, ID: file.ID}}}}
			} else {
				args.Attachments = []string{file.ID}
			}
			tools, err := p.taskTools()
			if err != nil {
				t.Fatal(err)
			}
			created := invokeActionTool(t, tools, "create_task", args)
			if tc.sandbox {
				if created.OK || !strings.Contains(created.Error, "file_delivery is required") {
					t.Fatalf("sandbox-enabled task without a file decision=%+v", created)
				}
				return
			}
			if !created.OK || created.Run == nil {
				t.Fatalf("attachment task without a file output plan=%+v", created)
			}
			run, err := store.Run(ctx, created.Run.ID)
			if err != nil || run == nil {
				t.Fatalf("created run=%+v error=%v", run, err)
			}
			input, err := personal.DecodeTaskInput(run.Input)
			if err != nil || input.FileDelivery != nil || len(input.Attachments) != 1 || input.Attachments[0].ID != file.ID {
				t.Fatalf("task input=%+v error=%v", input, err)
			}
		})
	}
}
