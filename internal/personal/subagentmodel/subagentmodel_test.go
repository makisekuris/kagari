package subagentmodel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/schema"

	"kagari/internal/channel"
	"kagari/internal/config"
	"kagari/internal/personal"
	"kagari/internal/personal/sandboxartifact"
	"kagari/internal/personal/subagent"
	"kagari/internal/textpage"
)

func TestCatalogFreezesContentModelIdentityAndCurrentPermissions(t *testing.T) {
	cfg := catalogConfig()
	cfg.Subagents.Roles = []config.SubagentRole{{
		Name: "citation_checker", Executor: "general", Model: "model", Tools: []string{ToolReadMaterial},
		Instruction: "Verify each claim.", Output: "Return findings and gaps.",
	}}
	text := &scriptedModel{generate: func(context.Context, []*schema.AgenticMessage, ...model.Option) (*schema.AgenticMessage, error) {
		return assistantText("unused"), nil
	}}
	catalog, err := NewCatalog(cfg, text, nil)
	if err != nil {
		t.Fatal(err)
	}
	definitions := catalog.Definitions()
	if len(definitions) != 2 {
		t.Fatalf("executable role count = %d, want general and citation_checker; missing vision must stay hidden", len(definitions))
	}
	for _, definition := range definitions {
		if definition.Name == "vision" {
			t.Fatal("vision role exposed without a configured multimodal model")
		}
	}
	frozen, err := catalog.Freeze("citation_checker")
	if err != nil {
		t.Fatal(err)
	}
	if frozen.Version == "" || frozen.ModelName != "text-v1" || frozen.ModelIdentity == "" {
		t.Fatalf("frozen definition omitted content/model identity: %+v", frozen)
	}
	if err := catalog.ValidateFrozen(frozen); err != nil {
		t.Fatalf("current frozen role rejected: %v", err)
	}
	encoded, err := json.Marshal(frozen)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "text-secret") {
		t.Fatalf("frozen definition leaked model credentials: %s", encoded)
	}
	jobs, err := subagent.FreezeJobs(definitions, []subagent.Job{{Key: "j1", Definition: "citation_checker", Goal: "check", Acceptance: "citations"}})
	if err != nil || jobs[0].Frozen.Version != frozen.Version {
		t.Fatalf("scheduler changed frozen version: jobs=%+v err=%v", jobs, err)
	}

	changedBody := frozen
	changedBody.Instruction += " changed"
	if err := catalog.ValidateFrozen(changedBody); !errors.Is(err, errInvalidDefinition) {
		t.Fatalf("modified frozen role validation error = %v", err)
	}

	changedModelConfig := cfg
	changedModelConfig.Model.Name = "text-v2"
	changedModel, err := NewCatalog(changedModelConfig, text, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := changedModel.ValidateFrozen(frozen); !errors.Is(err, errRoleUnavailable) {
		t.Fatalf("changed model identity validation error = %v", err)
	}

	revokedConfig := cfg
	revokedConfig.Subagents.Roles = []config.SubagentRole{{
		Name: "citation_checker", Executor: "general", Model: "model",
		Instruction: "Verify each claim.", Output: "Return findings and gaps.",
	}}
	revoked, err := NewCatalog(revokedConfig, text, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := revoked.ValidateFrozen(frozen); !errors.Is(err, errRoleUnavailable) {
		t.Fatalf("revoked tool permission validation error = %v", err)
	}
}

func TestGeneralJobsKeepMaterialAuthorizationAndHistoryIsolated(t *testing.T) {
	cfg := catalogConfig()
	cfg.Subagents.Roles = []config.SubagentRole{
		{Name: "proposal_a_reader", Executor: "general", Model: "model", Tools: []string{ToolReadMaterial}, Instruction: "Extract commitments.", Output: "Return commitments."},
		{Name: "proposal_b_reader", Executor: "general", Model: "model", Tools: []string{ToolReadMaterial}, Instruction: "Extract commitments.", Output: "Return commitments."},
	}
	var mu sync.Mutex
	firstInputs := map[string]string{}
	var fake *scriptedModel
	fake = &scriptedModel{generate: func(_ context.Context, messages []*schema.AgenticMessage, _ ...model.Option) (*schema.AgenticMessage, error) {
		content := renderMessages(messages)
		key, materialID := "", ""
		switch {
		case strings.Contains(content, "m_proposal_a"):
			key, materialID = "proposal_a_reader", "m_proposal_a"
		case strings.Contains(content, "m_proposal_b"):
			key, materialID = "proposal_b_reader", "m_proposal_b"
		default:
			return nil, errors.New("job input did not include its own material reference")
		}
		if !containsToolResult(messages) {
			mu.Lock()
			firstInputs[key] = content
			mu.Unlock()
			args, _ := json.Marshal(map[string]string{"material_id": materialID})
			return functionCall("read-original-"+key, ToolReadMaterial, string(args)), nil
		}
		return assistantText("Read the assigned original for " + materialID), nil
	}}
	catalog, err := NewCatalog(cfg, fake, nil)
	if err != nil {
		t.Fatal(err)
	}
	store := &materialStore{contents: map[string]string{
		"m_proposal_a": "Proposal A original: milestone alpha.",
		"m_proposal_b": "Proposal B original: milestone beta.",
	}}
	runner, err := NewRunner(RunnerConfig{Catalog: catalog, Materials: store, MaxIterations: 5})
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		key string
		out subagent.Outcome
		err error
	}
	results := make(chan result, 2)
	for _, spec := range []struct{ role, key, material string }{
		{"proposal_a_reader", "job-a", "m_proposal_a"},
		{"proposal_b_reader", "job-b", "m_proposal_b"},
	} {
		spec := spec
		go func() {
			inv := invocationFor(t, catalog, spec.role, spec.key, []subagent.Input{{Kind: subagent.InputMaterial, ID: spec.material}}, nil)
			out, runErr := runner.Execute(context.Background(), inv)
			results <- result{key: spec.role, out: out, err: runErr}
		}()
	}
	for i := 0; i < 2; i++ {
		got := <-results
		if got.err != nil || got.out.ModelCalls != 2 {
			t.Fatalf("job %s result = %+v err=%v", got.key, got.out, got.err)
		}
	}
	mu.Lock()
	inputA, inputB := firstInputs["proposal_a_reader"], firstInputs["proposal_b_reader"]
	mu.Unlock()
	if !strings.Contains(inputA, "m_proposal_a") || strings.Contains(inputA, "m_proposal_b") {
		t.Fatalf("proposal A prompt crossed material assignments: %s", inputA)
	}
	if !strings.Contains(inputB, "m_proposal_b") || strings.Contains(inputB, "m_proposal_a") {
		t.Fatalf("proposal B prompt crossed material assignments: %s", inputB)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.readIDs) != 2 || store.readIDs[0] == store.readIDs[1] {
		t.Fatalf("material reads = %v, want one distinct authorized source per invocation", store.readIDs)
	}
}

func TestGeneralHandoffPagesBoundedResultAndReportsNeedsInput(t *testing.T) {
	cfg := catalogConfig()
	var modelCalls int
	var initialPrompt string
	var readAfterUnauthorized string
	resultBody := make([]string, 80)
	for i := range resultBody {
		resultBody[i] = "Row " + twoDigits(i+1) + ": " + strings.Repeat("x", 72)
	}
	resultBody[34] += " ROW_35_TOKEN"
	body := strings.Join(resultBody, "\n")
	targetOffset := strings.Index(body, "ROW_35_TOKEN")
	resultVersion := textpage.Version(body)
	fake := &scriptedModel{generate: func(_ context.Context, messages []*schema.AgenticMessage, _ ...model.Option) (*schema.AgenticMessage, error) {
		modelCalls++
		content := renderMessages(messages)
		switch modelCalls {
		case 1:
			initialPrompt = content
			if strings.Contains(content, "ROW_35_TOKEN") {
				return nil, errors.New("full handoff body was injected in the first model request")
			}
			args, _ := json.Marshal(resultReadArgs{ResultID: "res-not-assigned", Offset: targetOffset, Limit: 80})
			return functionCall("unassigned-page", "read_result", string(args)), nil
		case 2:
			if strings.Contains(content, "ROW_35_TOKEN") || !strings.Contains(content, "not assigned") {
				return nil, errors.New("unassigned result leaked or was not rejected")
			}
			readAfterUnauthorized = content
			args, _ := json.Marshal(resultReadArgs{ResultID: "res-bound", Offset: targetOffset, Limit: 80, Version: resultVersion})
			return functionCall("assigned-page", "read_result", string(args)), nil
		case 3:
			if !strings.Contains(content, "ROW_35_TOKEN") {
				return nil, errors.New("authorized result page did not return the requested row")
			}
			args, _ := json.Marshal(reportNeedsInputArgs{Gaps: []string{"The upstream result needs parent verification before the comparison is finalized."}})
			return functionCall("needs-input", "report_needs_input", string(args)), nil
		default:
			return assistantText("Partial comparison includes row 35; parent verification remains open."), nil
		}
	}}
	catalog, err := NewCatalog(cfg, fake, nil)
	if err != nil {
		t.Fatal(err)
	}
	runner, err := NewRunner(RunnerConfig{Catalog: catalog, MaxIterations: 6})
	if err != nil {
		t.Fatal(err)
	}
	input := subagent.Input{Kind: subagent.InputResult, ID: "upstream-job"}
	resolved := subagent.ResolvedInput{
		Input: input, Result: &subagent.ResultRef{ID: "res-bound", BatchID: "batch-1", JobKey: "upstream-job", Version: "immutable-result-v1"},
		Body: body, Summary: "The upstream job extracted a long table.",
	}
	inv := invocationFor(t, catalog, "general", "compare", []subagent.Input{input}, []subagent.ResolvedInput{resolved})
	out, err := runner.Execute(context.Background(), inv)
	if err != nil {
		t.Fatal(err)
	}
	if out.ModelCalls != 4 || !out.NeedsInput || len(out.Gaps) != 1 || !strings.Contains(out.Body, "Partial comparison") {
		t.Fatalf("handoff outcome = %+v", out)
	}
	if strings.Contains(initialPrompt, "ROW_35_TOKEN") || !strings.Contains(initialPrompt, "read_result") {
		t.Fatalf("first handoff prompt was not bounded or omitted the paging path: %s", initialPrompt)
	}
	if strings.Contains(readAfterUnauthorized, "ROW_35_TOKEN") || !strings.Contains(readAfterUnauthorized, "not assigned") {
		t.Fatalf("unassigned result was not isolated: %s", readAfterUnauthorized)
	}
	if len(out.Evidence) == 0 || out.Evidence[0].Kind != "run_result" || out.Evidence[0].ID != "res-bound" || out.Evidence[0].Start != targetOffset || !strings.Contains(out.Evidence[0].Quote, "ROW_35_TOKEN") {
		t.Fatalf("result page evidence = %+v", out.Evidence)
	}
}

func TestVisionReturnsCompleteObservationAndDoesNotReceiveNeighborData(t *testing.T) {
	cfg := catalogConfig()
	cfg.MultimodalModel = &config.Model{
		BaseURL: "https://vision.example/v1", APIKey: "vision-secret", Name: "vision-v1",
		Timeout: cfg.Model.Timeout, MaxOutputTokens: cfg.Model.MaxOutputTokens, MaxConcurrentRequests: 1,
	}
	observation := make([]string, 45)
	for i := range observation {
		observation[i] = "Image row " + twoDigits(i+1) + ": " + strings.Repeat("visible text ", 8)
	}
	fullObservation := strings.Join(observation, "\n")
	imageModel := &scriptedModel{generate: func(_ context.Context, messages []*schema.AgenticMessage, opts ...model.Option) (*schema.AgenticMessage, error) {
		if len(opts) != 1 {
			return nil, errors.New("vision request did not include its strict structured output option")
		}
		content := renderMessages(messages)
		if strings.Contains(content, "PEER_ONLY_SECRET") {
			return nil, errors.New("vision request received neighboring-job data")
		}
		encoded, _ := json.Marshal(map[string]any{"body": fullObservation, "needs_input": false, "gaps": []string{}})
		return assistantText(string(encoded)), nil
	}}
	textModel := &scriptedModel{generate: func(context.Context, []*schema.AgenticMessage, ...model.Option) (*schema.AgenticMessage, error) {
		return assistantText("unused"), nil
	}}
	catalog, err := NewCatalog(cfg, textModel, imageModel)
	if err != nil {
		t.Fatal(err)
	}
	files := newTestFiles(t, "image-35", testPNG(t))
	runner, err := NewRunner(RunnerConfig{Catalog: catalog, Files: files, MaxIterations: 4})
	if err != nil {
		t.Fatal(err)
	}
	input := subagent.Input{Kind: subagent.InputAttachment, ID: "image-35"}
	inv := invocationFor(t, catalog, "vision", "transcribe", []subagent.Input{input}, nil)
	inv.Neighbors = []subagent.JobNeighbor{{Key: "blind-peer", Definition: "general", Goal: "PEER_ONLY_SECRET"}}
	out, err := runner.Execute(context.Background(), inv)
	if err != nil {
		t.Fatal(err)
	}
	if out.Body != fullObservation || !strings.Contains(out.Body, "Image row 35:") || out.ModelCalls != 1 {
		t.Fatalf("vision output was not complete: len=%d modelcalls=%d", len([]rune(out.Body)), out.ModelCalls)
	}
}

func TestSandboxRoleFreezesConfiguredImageAndRequiresRunner(t *testing.T) {
	image := "registry.local/kagari/python@sha256:" + strings.Repeat("a", 64)
	cfg := catalogConfig()
	cfg.Sandbox.Enabled = true
	cfg.Sandbox.Image = image
	fake := &scriptedModel{generate: func(context.Context, []*schema.AgenticMessage, ...model.Option) (*schema.AgenticMessage, error) {
		return assistantText("unused"), nil
	}}
	catalog, err := NewCatalog(cfg, fake, nil)
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := catalog.Freeze("sandbox")
	if err != nil {
		t.Fatal(err)
	}
	if frozen.Executor != "sandbox" || frozen.Model != "model" || frozen.Image != image || frozen.Version == "" {
		t.Fatalf("sandbox role did not freeze the configured image: %+v", frozen)
	}
	general, err := catalog.Freeze("general")
	if err != nil {
		t.Fatal(err)
	}
	encodedGeneral, err := json.Marshal(general)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encodedGeneral), `"image"`) {
		t.Fatalf("legacy general role unexpectedly serialized an image field: %s", encodedGeneral)
	}
	if _, err := NewRunner(RunnerConfig{Catalog: catalog, MaxIterations: 4}); err == nil || !strings.Contains(err.Error(), "sandbox runner") {
		t.Fatalf("missing sandbox runner error = %v", err)
	}

	changed := cfg
	changed.Sandbox.Image = "registry.local/kagari/python@sha256:" + strings.Repeat("b", 64)
	changedCatalog, err := NewCatalog(changed, fake, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := changedCatalog.ValidateFrozen(frozen); !errors.Is(err, errRoleUnavailable) {
		t.Fatalf("changed frozen sandbox image was accepted: %v", err)
	}

	invalid := cfg
	invalid.Sandbox.Image = "registry.local/kagari/python:latest"
	invalid.Subagents.Roles = []config.SubagentRole{{
		Name: "code_worker", Executor: "sandbox", Model: "model", Instruction: "Process files.", Output: "Return artifacts.",
	}}
	if err := invalid.ValidateSubagents(); err == nil || !strings.Contains(err.Error(), "sha256 digest") {
		t.Fatalf("mutable sandbox image was accepted: %v", err)
	}
	disabled := catalogConfig()
	disabled.Subagents.Roles = append([]config.SubagentRole(nil), invalid.Subagents.Roles...)
	disabled.Sandbox.Binary = "boxlite-not-installed-for-test"
	if err := disabled.ValidateSubagents(); err != nil {
		t.Fatalf("disabled sandbox role should remain dormant: %v", err)
	}
	disabledCatalog, err := NewCatalog(disabled, fake, nil)
	if err != nil {
		t.Fatalf("disabled sandbox role prevented base role registration: %v", err)
	}
	definitions := disabledCatalog.Definitions()
	if len(definitions) != 1 || definitions[0].Name != "general" {
		t.Fatalf("disabled sandbox roles = %+v, want only executable general role", definitions)
	}
	if _, err := disabledCatalog.Freeze("code_worker"); !errors.Is(err, errUnknownRole) {
		t.Fatalf("dormant sandbox role was registered: %v", err)
	}
	if _, err := NewRunner(RunnerConfig{Catalog: disabledCatalog, MaxIterations: 4}); err != nil {
		t.Fatalf("base roles required a sandbox runner: %v", err)
	}
}

func TestSandboxExecutionUsesSandboxToolsAndReturnsArtifactRefs(t *testing.T) {
	image := "registry.local/kagari/python@sha256:" + strings.Repeat("c", 64)
	cfg := catalogConfig()
	cfg.Sandbox.Enabled = true
	cfg.Sandbox.Image = image
	inputRef := sandboxartifact.Ref{
		ID: "artifact-input", SHA256: strings.Repeat("d", 64), Name: "source.csv", MIME: "text/csv", Size: 42,
		Producer: sandboxartifact.Job{Image: image, TaskID: 7, RunID: 11, Revision: 3, Batch: "batch-producer", Key: "producer", Attempt: "producer-attempt"},
	}
	jobRef := sandboxartifact.Ref{
		ID: "artifact-output", SHA256: strings.Repeat("e", 64), Name: "converted.csv", MIME: "text/csv", Size: 31,
		Producer: sandboxartifact.Job{Image: image, TaskID: 7, RunID: 11, Revision: 3, Batch: "batch-test", Key: "consumer", Attempt: "consumer-attempt"},
	}
	var prompt string
	fake := &scriptedModel{generate: func(_ context.Context, messages []*schema.AgenticMessage, _ ...model.Option) (*schema.AgenticMessage, error) {
		prompt = renderMessages(messages)
		if !containsToolResult(messages) {
			args, _ := json.Marshal(map[string]any{"argv": []string{"python3", "convert.py"}})
			return functionCall("run-sandbox-command", "run_command", string(args)), nil
		}
		return assistantText("Converted the assigned CSV."), nil
	}}
	catalog, err := NewCatalog(cfg, fake, nil)
	if err != nil {
		t.Fatal(err)
	}
	var readyCalls int
	invocation := invocationFor(t, catalog, "sandbox", "consumer", []subagent.Input{{Kind: subagent.InputArtifact, ID: "producer", Name: "source.csv"}}, []subagent.ResolvedInput{{
		Input: subagent.Input{Kind: subagent.InputArtifact, ID: "producer", Name: "source.csv"}, Artifact: &inputRef,
	}})
	invocation.Attempt = "consumer-attempt"
	invocation.CandidateReady = func(_ context.Context, ref sandboxartifact.Ref) error {
		readyCalls++
		if ref != jobRef {
			return fmt.Errorf("unexpected candidate: %+v", ref)
		}
		return nil
	}
	toolCalls := 0
	sandboxTool, err := utils.InferTool("run_command", "test sandbox command", func(_ context.Context, args struct {
		Argv []string `json:"argv"`
	}) (string, error) {
		toolCalls++
		if !strings.EqualFold(strings.Join(args.Argv, " "), "python3 convert.py") {
			return "", fmt.Errorf("unexpected argv: %v", args.Argv)
		}
		return "exit 0", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var sandboxRuns int
	runner, err := NewRunner(RunnerConfig{
		Catalog: catalog, MaxIterations: 5,
		SandboxRun: func(ctx context.Context, got subagent.Invocation, execute func(context.Context, []tool.BaseTool) error) ([]sandboxartifact.Ref, error) {
			sandboxRuns++
			if got.Attempt != "consumer-attempt" || got.Definition.Image != image || got.CandidateReady == nil || got.Inputs[0].Artifact == nil || *got.Inputs[0].Artifact != inputRef {
				return nil, fmt.Errorf("sandbox runner received incomplete frozen assignment: %+v", got)
			}
			if err := execute(ctx, []tool.BaseTool{sandboxTool}); err != nil {
				return nil, err
			}
			if err := got.CandidateReady(ctx, jobRef); err != nil {
				return nil, err
			}
			return []sandboxartifact.Ref{jobRef}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := runner.Execute(context.Background(), invocation)
	if err != nil {
		t.Fatal(err)
	}
	if sandboxRuns != 1 || toolCalls != 1 || readyCalls != 1 || out.ModelCalls != 2 || out.Body != "Converted the assigned CSV." || len(out.Artifacts) != 1 || out.Artifacts[0] != jobRef {
		t.Fatalf("sandbox result = %+v runs=%d toolcalls=%d ready=%d", out, sandboxRuns, toolCalls, readyCalls)
	}
	for _, required := range []string{image, "consumer-attempt", "artifact-input", inputRef.SHA256, "source.csv", "producer-attempt"} {
		if !strings.Contains(prompt, required) {
			t.Fatalf("sandbox prompt omitted %q: %s", required, prompt)
		}
	}
	tools, _, _, err := runner.sandboxTools(invocation, []tool.BaseTool{sandboxTool})
	if err != nil {
		t.Fatal(err)
	}
	toolNames := make(map[string]bool, len(tools))
	for _, candidate := range tools {
		info, err := candidate.Info(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		toolNames[info.Name] = true
	}
	if !toolNames["run_command"] || toolNames[ToolReadMaterial] || toolNames[ToolReadAttachment] {
		t.Fatalf("sandbox executor received unexpected tools: %v", toolNames)
	}
	generalInvocation := invocationFor(t, catalog, "general", "read-only", nil, nil)
	generalTools, _, _, err := runner.generalTools(generalInvocation, map[string]bool{}, map[string]bool{})
	if err != nil {
		t.Fatal(err)
	}
	for _, candidate := range generalTools {
		info, err := candidate.Info(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(info.Name, "run_") || strings.Contains(info.Name, "sandbox") || strings.HasPrefix(info.Name, "import_") || strings.HasPrefix(info.Name, "export_") {
			t.Fatalf("general executor received sandbox tool %q", info.Name)
		}
	}
}

func TestAssignedAttachmentAndResultToolsRejectUnlistedIDs(t *testing.T) {
	data := []byte("line one\nline two\nline three")
	files := newTestFiles(t, "text-1", data)
	collector := &evidenceCollector{}
	attachmentTool, err := attachmentReadTool(files, map[string]bool{"text-1": true}, collector)
	if err != nil {
		t.Fatal(err)
	}
	reply := callTool[attachmentReadReply](t, attachmentTool, readAttachmentArgs{ID: "text-2"})
	if !strings.Contains(reply.Error, "not part") || reply.Page != nil {
		t.Fatalf("unassigned attachment reply = %+v", reply)
	}
	firstPage := callTool[attachmentReadReply](t, attachmentTool, readAttachmentArgs{ID: "text-1", Limit: 8})
	if firstPage.Error != "" || firstPage.Page == nil || firstPage.Page.Text != "line one" || !firstPage.Page.HasMore {
		t.Fatalf("first authorized attachment page = %+v", firstPage)
	}
	secondPage := callTool[attachmentReadReply](t, attachmentTool, readAttachmentArgs{ID: "text-1", Offset: firstPage.Page.End, Limit: 9, Version: firstPage.Page.Version})
	if secondPage.Error != "" || secondPage.Page == nil || strings.TrimSpace(secondPage.Page.Text) != "line two" {
		t.Fatalf("second authorized attachment page = %+v", secondPage)
	}

	input := subagent.ResolvedInput{
		Input:  subagent.Input{Kind: subagent.InputResult, ID: "job-1"},
		Result: &subagent.ResultRef{ID: "res-1", JobKey: "job-1", Version: "v1"}, Body: "private result content",
	}
	resultTool, err := resultReadTool(authorizedResults([]subagent.ResolvedInput{input}), collector)
	if err != nil {
		t.Fatal(err)
	}
	resultReply := callTool[resultReadReply](t, resultTool, resultReadArgs{ResultID: "res-2"})
	if !strings.Contains(resultReply.Error, "not assigned") || strings.Contains(fmt.Sprint(resultReply), "private result content") {
		t.Fatalf("unassigned result reply = %+v", resultReply)
	}
}

func invocationFor(t *testing.T, catalog *Catalog, role, key string, inputs []subagent.Input, resolved []subagent.ResolvedInput) subagent.Invocation {
	t.Helper()
	definition, err := catalog.Freeze(role)
	if err != nil {
		t.Fatal(err)
	}
	return subagent.Invocation{
		RunID: 11, TaskID: 7, Revision: 3, BatchID: "batch-test",
		Job:        subagent.Job{Key: key, Definition: role, Goal: "Complete " + key, Acceptance: "Return evidence and gaps.", Inputs: inputs, Frozen: &definition},
		Definition: definition, Inputs: resolvedInputs(inputs, resolved),
	}
}

func resolvedInputs(inputs []subagent.Input, resolved []subagent.ResolvedInput) []subagent.ResolvedInput {
	if len(resolved) > 0 {
		return resolved
	}
	out := make([]subagent.ResolvedInput, len(inputs))
	for i, input := range inputs {
		out[i] = subagent.ResolvedInput{Input: input}
	}
	return out
}

func catalogConfig() config.Config {
	return config.Config{Model: config.Model{
		BaseURL: "https://text.example/v1", APIKey: "text-secret", Name: "text-v1",
		APIType: config.ModelAPIResponses, ContextWindow: 32768, Timeout: 0, MaxOutputTokens: 2048,
	}}
}

type scriptedModel struct {
	generate func(context.Context, []*schema.AgenticMessage, ...model.Option) (*schema.AgenticMessage, error)
}

func (m *scriptedModel) Generate(ctx context.Context, messages []*schema.AgenticMessage, opts ...model.Option) (*schema.AgenticMessage, error) {
	return m.generate(ctx, messages, opts...)
}

func (m *scriptedModel) Stream(ctx context.Context, messages []*schema.AgenticMessage, opts ...model.Option) (*schema.StreamReader[*schema.AgenticMessage], error) {
	response, err := m.Generate(ctx, messages, opts...)
	if err != nil {
		return nil, err
	}
	return schema.StreamReaderFromArray([]*schema.AgenticMessage{response}), nil
}

type materialStore struct {
	mu       sync.Mutex
	contents map[string]string
	readIDs  []string
}

func (s *materialStore) ReadMaterial(_ context.Context, scope personal.ReadScope, id, part string, request textpage.Request) (personal.MaterialText, error) {
	if scope.RunID != 11 || part != "body" {
		return personal.MaterialText{}, errors.New("unexpected material read scope")
	}
	s.mu.Lock()
	s.readIDs = append(s.readIDs, id)
	body, ok := s.contents[id]
	s.mu.Unlock()
	if !ok {
		return personal.MaterialText{}, errors.New("material is not available")
	}
	page, err := textpage.Read(body, request, false)
	if err != nil {
		return personal.MaterialText{}, err
	}
	return personal.MaterialText{Material: personal.Material{ID: id, Version: "version-" + id}, Page: page}, nil
}

type testFiles struct {
	mu   sync.Mutex
	data map[string][]byte
}

func newTestFiles(t *testing.T, id string, data []byte) *testFiles {
	t.Helper()
	return &testFiles{data: map[string][]byte{id: append([]byte(nil), data...)}}
}

func (f *testFiles) SaveAttachment(context.Context, string, string, io.Reader) (channel.Attachment, error) {
	return channel.Attachment{}, errors.New("not implemented")
}

func (f *testFiles) Attachment(_ context.Context, id string) (channel.Attachment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.data[id]
	if !ok {
		return channel.Attachment{}, errors.New("attachment not found")
	}
	mime := http.DetectContentType(data)
	return channel.Attachment{ID: id, Name: id, MIME: mime, Size: int64(len(data))}, nil
}

func (f *testFiles) OpenAttachment(_ context.Context, id string) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.data[id]
	if !ok {
		return nil, errors.New("attachment not found")
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func testPNG(t *testing.T) []byte {
	t.Helper()
	var buffer bytes.Buffer
	img := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.NRGBA{R: 255, A: 255})
	if err := png.Encode(&buffer, img); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func assistantText(text string) *schema.AgenticMessage {
	return &schema.AgenticMessage{Role: schema.AgenticRoleTypeAssistant, ContentBlocks: []*schema.ContentBlock{schema.NewContentBlock(&schema.AssistantGenText{Text: text})}}
}

func functionCall(id, name, arguments string) *schema.AgenticMessage {
	return &schema.AgenticMessage{Role: schema.AgenticRoleTypeAssistant, ContentBlocks: []*schema.ContentBlock{schema.NewContentBlock(&schema.FunctionToolCall{CallID: id, Name: name, Arguments: arguments})}}
}

func renderMessages(messages []*schema.AgenticMessage) string {
	encoded, _ := json.Marshal(messages)
	return string(encoded)
}

func containsToolResult(messages []*schema.AgenticMessage) bool {
	for _, message := range messages {
		for _, block := range message.ContentBlocks {
			if block != nil && block.FunctionToolResult != nil {
				return true
			}
		}
	}
	return false
}

func twoDigits(value int) string {
	if value < 10 {
		return "0" + string(rune('0'+value))
	}
	return string(rune('0'+value/10)) + string(rune('0'+value%10))
}

func callTool[T any](t *testing.T, base tool.BaseTool, args any) T {
	t.Helper()
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	invokable, ok := base.(tool.InvokableTool)
	if !ok {
		t.Fatal("tool is not invokable")
	}
	output, err := invokable.InvokableRun(context.Background(), string(encoded))
	if err != nil {
		t.Fatal(err)
	}
	var value T
	if err := json.Unmarshal([]byte(output), &value); err != nil {
		t.Fatalf("decode tool output: %v; body=%s", err, output)
	}
	return value
}
