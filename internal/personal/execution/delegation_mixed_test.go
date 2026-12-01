package execution

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/model"

	"kagari/internal/channel"
	"kagari/internal/config"
	"kagari/internal/personal"
	"kagari/internal/personal/internal/testkit"
	"kagari/internal/personal/sqlite"
	"kagari/internal/personal/subagent"
	"kagari/internal/personal/subagentmodel"
)

const (
	mixedPlanAText = "甲方案：包含备用电源，容量为 2 kWh；总预算 8,000 元。"
	mixedPlanBText = "乙方案：列出施工计划和总预算 8,000 元，没有提到备用电源。"
	mixedPlanABody = "方案甲包含备用电源，容量为 2 kWh；预算 8,000 元。"
	mixedPlanBBody = "方案乙列出施工计划和预算 8,000 元，但没有提到备用电源。"
	mixedImageBody = "图中标注备用电源额定容量为 3 kWh。"
)

type mixedDelegationFiles struct {
	planA, planB, diagram channel.Attachment
}

type mixedModelFixtures struct {
	main, text, vision *testkit.ResponsesFixture
	textInputs         []string
	textInputsByJob    map[string][]string
	visionInputs       []string
	parentInputs       []string
	textCalls          map[string]int
	batchID            string
	refsByKey          map[string]subagent.ResultRef
	readOrder          []string
}

func TestDelegationMixedInputsReviewAndCompareGap(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	dbPath := filepath.Join(t.TempDir(), "mixed-delegation.db")
	store := testkit.Store(t, dbPath, time.Minute)
	files := saveMixedDelegationFiles(t, ctx, store)
	cfg := mixedDelegationConfig()
	fixtures, catalog, visionModel := newMixedModelFixtures(t, cfg)
	definitions := catalog.Definitions()
	jobs := mixedDelegationJobs(t, definitions, files)
	run := testkit.CreateRunningTask(t, store, "mixed-delegation", personal.TaskInput{
		Goal:        "比较两份方案和图中的备用电源配置，指出缺项。",
		Context:     "仅对比原文明确给出的信息。",
		Jobs:        jobs,
		Attachments: []channel.Attachment{files.planA, files.planB, files.diagram},
	})

	runner, err := subagentmodel.NewRunner(subagentmodel.RunnerConfig{
		Catalog: catalog, Materials: store, Files: store, MaxIterations: 6,
	})
	if err != nil {
		t.Fatal(err)
	}
	manager, err := subagent.NewManager(subagent.ManagerConfig{
		Definitions: definitions, Runner: runner, ProcessConcurrency: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	fixtures.configureResponses(t, files)

	engine := testkit.ReadingEngine(fixtures.main, nil)
	engine.Config = cfg
	engine.MultimodalModel = visionModel
	executor := (&Delegations{Manager: manager, Store: store}).TaskExecutor(engine, t.TempDir())
	result, err := executor(ctx, run, nil)
	if err != nil {
		t.Fatalf("TaskExecutor: %v", err)
	}

	assertMixedDelegationResult(t, result, fixtures, files)
	assertMixedImageIsolation(t, fixtures)
	assertMixedBindingsSurviveRestart(t, store, dbPath, run)
}

func mixedDelegationConfig() config.Config {
	textModel := config.Model{
		BaseURL: "https://fixture-text.example/v1", APIKey: "test-key", Name: "fixture-text",
		ContextWindow: 262144, MaxOutputTokens: 5000, Timeout: 5 * time.Second,
	}
	visionModel := config.Model{
		BaseURL: "https://fixture-vision.example/v1", APIKey: "test-key", Name: "fixture-vision",
		ContextWindow: 262144, MaxOutputTokens: 5000, Timeout: 5 * time.Second,
	}
	cfg := config.Config{Model: textModel, MultimodalModel: &visionModel}
	cfg.Agent.MaxIterations = 10
	cfg.Agent.Timeout = 20 * time.Second
	cfg.Subagents.Roles = []config.SubagentRole{
		{
			Name: "plan_reader", Executor: "general", Model: "model",
			Tools:       []string{subagentmodel.ToolReadAttachment},
			Instruction: "提取方案中的配置、容量和缺项。只依据分配的附件。",
			Output:      "简明报告方案明确给出的配置、数值和未提供项目。",
		},
		{
			Name: "diagram_reader", Executor: "vision", Model: "multimodal_model",
			Instruction: "读取图中备用电源的标注。",
			Output:      "返回图中可见的额定容量和不确定之处。",
		},
	}
	return cfg
}

func saveMixedDelegationFiles(t *testing.T, ctx context.Context, store *sqlite.Store) mixedDelegationFiles {
	t.Helper()
	planA, err := store.SaveAttachment(ctx, "plan-a.txt", "text/plain", strings.NewReader(mixedPlanAText))
	if err != nil {
		t.Fatal(err)
	}
	planB, err := store.SaveAttachment(ctx, "plan-b.txt", "text/plain", strings.NewReader(mixedPlanBText))
	if err != nil {
		t.Fatal(err)
	}
	imageBytes, err := base64.StdEncoding.DecodeString(testkit.OnePixelPNG)
	if err != nil {
		t.Fatal(err)
	}
	diagram, err := store.SaveAttachment(ctx, "diagram.png", "image/png", bytes.NewReader(imageBytes))
	if err != nil {
		t.Fatal(err)
	}
	return mixedDelegationFiles{planA: planA, planB: planB, diagram: diagram}
}

func newMixedModelFixtures(t *testing.T, cfg config.Config) (*mixedModelFixtures, *subagentmodel.Catalog, model.AgenticModel) {
	t.Helper()
	fixtures := &mixedModelFixtures{
		main:            &testkit.ResponsesFixture{T: t},
		text:            &testkit.ResponsesFixture{T: t},
		vision:          &testkit.ResponsesFixture{T: t},
		textCalls:       make(map[string]int),
		textInputsByJob: make(map[string][]string),
		refsByKey:       make(map[string]subagent.ResultRef),
	}
	textModel := fixtures.text.Model(t)
	visionModel := fixtures.vision.RawModel(t)
	catalog, err := subagentmodel.NewCatalog(cfg, textModel, visionModel)
	if err != nil {
		t.Fatal(err)
	}
	return fixtures, catalog, visionModel
}

func mixedDelegationJobs(t *testing.T, definitions []subagent.Definition, files mixedDelegationFiles) []subagent.Job {
	t.Helper()
	jobs, err := subagent.FreezeJobs(definitions, []subagent.Job{
		{
			Key: "plan-a", Definition: "plan_reader", Goal: "读取甲方案的备用电源配置和容量。",
			Acceptance: "报告原文中的明确配置和数值。",
			Inputs:     []subagent.Input{{Kind: subagent.InputAttachment, ID: files.planA.ID}},
		},
		{
			Key: "plan-b", Definition: "plan_reader", Goal: "读取乙方案的备用电源配置和容量。",
			Acceptance: "报告明确写出的配置和数值；未提及的项目要指出。",
			Inputs:     []subagent.Input{{Kind: subagent.InputAttachment, ID: files.planB.ID}},
		},
		{
			Key: "diagram", Definition: "diagram_reader", Goal: "读取图中备用电源额定容量。",
			Acceptance: "报告图中可见容量并保留单位。",
			Inputs:     []subagent.Input{{Kind: subagent.InputAttachment, ID: files.diagram.ID}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return jobs
}

func (f *mixedModelFixtures) configureResponses(t *testing.T, files mixedDelegationFiles) {
	f.configureTextResponses(t, files)
	f.configureVisionResponse()
	f.configureParentResponses(t)
}

func (f *mixedModelFixtures) configureTextResponses(t *testing.T, files mixedDelegationFiles) {
	f.text.Respond = func(request map[string]any, _ int) testkit.Response {
		input := testkit.RequestInput(request)
		f.textInputs = append(f.textInputs, input)
		key := ""
		switch {
		case strings.Contains(input, "Key: plan-a"):
			key = "plan-a"
		case strings.Contains(input, "Key: plan-b"):
			key = "plan-b"
		default:
			t.Errorf("cannot identify text job in model input: %s", input)
			return testkit.ResponseText("unknown text job")
		}
		f.textInputsByJob[key] = append(f.textInputsByJob[key], input)
		call := f.textCalls[key]
		f.textCalls[key] = call + 1
		switch key {
		case "plan-a":
			switch call {
			case 0:
				return testkit.ResponseTool("read_attachment", map[string]string{"id": files.diagram.ID}, "plan-a-unauthorized-image")
			case 1:
				if !strings.Contains(input, "attachment is not part of this job's assigned inputs") {
					t.Error("plan-a did not receive the denial for its unassigned image")
				}
				return testkit.ResponseTool("read_attachment", map[string]string{"id": files.planA.ID}, "plan-a-read")
			case 2:
				if !strings.Contains(input, mixedPlanAText) {
					t.Error("plan-a output was not grounded in its assigned attachment")
				}
				return testkit.ResponseText(mixedPlanABody)
			}
		case "plan-b":
			switch call {
			case 0:
				return testkit.ResponseTool("read_attachment", map[string]string{"id": files.planB.ID}, "plan-b-read")
			case 1:
				if !strings.Contains(input, mixedPlanBText) {
					t.Error("plan-b output was not grounded in its assigned attachment")
				}
				return testkit.ResponseText(mixedPlanBBody)
			}
		}
		t.Errorf("unexpected model request %d for %s", call+1, key)
		return testkit.ResponseText("unexpected extra call")
	}
}

func (f *mixedModelFixtures) configureVisionResponse() {
	f.vision.Respond = func(request map[string]any, _ int) testkit.Response {
		f.visionInputs = append(f.visionInputs, testkit.RequestInput(request))
		return testkit.ResponseText(`{"body":"` + mixedImageBody + `","needs_input":false,"gaps":[]}`)
	}
}

func (f *mixedModelFixtures) configureParentResponses(t *testing.T) {
	f.main.Respond = func(request map[string]any, call int) testkit.Response {
		input := testkit.RequestInput(request)
		f.parentInputs = append(f.parentInputs, input)
		switch call {
		case 0:
			match := regexp.MustCompile(`batch_id=([0-9a-f-]{36})`).FindStringSubmatch(input)
			if len(match) != 2 {
				t.Errorf("frozen first batch ID is missing from parent instructions: %s", input)
				return testkit.ResponseText("batch ID missing")
			}
			f.batchID = match[1]
			return testkit.ResponseTool("wait_delegation", map[string]string{"batch_id": f.batchID}, "mixed-wait")
		case 1:
			return f.reviewCompletedJobs(t, request)
		case 2, 3, 4:
			return f.readCompletedResult(t, call-2)
		case 5:
			for _, want := range []string{mixedPlanABody, mixedPlanBBody, mixedImageBody} {
				if !strings.Contains(input, want) {
					t.Errorf("parent compared results before reading %q", want)
				}
			}
			return testkit.ResponseText("核验后对比：方案甲明确给出备用电源容量 2 kWh；方案乙只写施工计划和预算，缺少备用电源容量，属于未覆盖项。图中标注额定容量 3 kWh。")
		default:
			t.Errorf("unexpected parent model call %d", call+1)
			return testkit.ResponseText("unexpected extra parent call")
		}
	}
}

func (f *mixedModelFixtures) reviewCompletedJobs(t *testing.T, request map[string]any) testkit.Response {
	t.Helper()
	output, ok := lastFixtureToolOutput(request)
	if !ok {
		t.Error("wait_delegation returned no tool output")
		return testkit.ResponseText("wait output missing")
	}
	var wait struct {
		BatchID  string                 `json:"batch_id"`
		Snapshot subagent.BatchSnapshot `json:"snapshot"`
	}
	if err := json.Unmarshal([]byte(output), &wait); err != nil {
		t.Errorf("decode wait output: %v (%s)", err, output)
		return testkit.ResponseText("wait output invalid")
	}
	if wait.BatchID != f.batchID || len(wait.Snapshot.Jobs) != 3 {
		t.Errorf("wait returned batch=%q jobs=%d", wait.BatchID, len(wait.Snapshot.Jobs))
		return testkit.ResponseText("unexpected jobs")
	}
	for _, job := range wait.Snapshot.Jobs {
		if job.Result == nil {
			t.Errorf("job %q produced no result reference", job.Key)
			continue
		}
		f.refsByKey[job.Key] = *job.Result
	}
	keys := []string{"plan-a", "plan-b", "diagram"}
	decisions := make([]subagent.ReviewDecision, 0, len(keys))
	for _, key := range keys {
		if _, ok := f.refsByKey[key]; !ok {
			t.Errorf("wait omitted result reference for %s", key)
		}
		decisions = append(decisions, subagent.ReviewDecision{
			JobKey: key, Action: subagent.ReviewAccept,
			Checked: "已读取分配的原始附件并逐项核对。", Basis: "结果中的配置与分配的原文对应。",
		})
	}
	return testkit.ResponseTool("review_delegation", map[string]any{"batch_id": f.batchID, "decisions": decisions}, "mixed-review")
}

func (f *mixedModelFixtures) readCompletedResult(t *testing.T, index int) testkit.Response {
	t.Helper()
	keys := []string{"plan-a", "plan-b", "diagram"}
	key := keys[index]
	ref, ok := f.refsByKey[key]
	if !ok {
		t.Errorf("missing reference for %s", key)
		return testkit.ResponseText("reference missing")
	}
	f.readOrder = append(f.readOrder, ref.ID)
	return testkit.ResponseTool("read_delegation_result", map[string]any{
		"ref": ref, "offset": 0, "limit": 1000, "version": ref.Version,
	}, fmt.Sprintf("mixed-read-%s", key))
}

func assertMixedDelegationResult(t *testing.T, result personal.StageResult, fixtures *mixedModelFixtures, files mixedDelegationFiles) {
	t.Helper()
	parentPrompt := strings.Join(fixtures.parentInputs, "\n")
	if strings.Contains(parentPrompt, "sandbox") || strings.Contains(parentPrompt, "file_delivery") {
		t.Fatalf("text-only delegation prompt exposes disabled sandbox planning: %s", parentPrompt)
	}
	for _, request := range fixtures.main.Requests {
		for _, raw := range request["tools"].([]any) {
			name := raw.(map[string]any)["name"].(string)
			switch name {
			case "run_command", "write_sandbox_file", "import_attachment", "export_attachment":
				t.Errorf("text-only delegation exposes sandbox tool %q", name)
			}
		}
	}
	if !strings.Contains(result.Summary, "方案乙") || !strings.Contains(result.Summary, "缺少备用电源容量") || !strings.Contains(result.Summary, "3 kWh") {
		t.Fatalf("parent summary does not compare the missing item against the image: %q", result.Summary)
	}
	if result.Delegations == nil || len(result.Delegations.Batches) != 1 || len(result.Delegations.Batches[0].Jobs) != 3 {
		t.Fatalf("delegation archive does not contain all three assigned jobs: %+v", result.Delegations)
	}
	archiveJobs := make(map[string]subagent.JobArchive, 3)
	for _, job := range result.Delegations.Batches[0].Jobs {
		archiveJobs[job.Job.Key] = job
		if job.Job.Frozen == nil || job.Job.Frozen.Version == "" {
			t.Errorf("job %q did not retain its frozen configured definition", job.Job.Key)
		}
		if job.Result == nil || job.Result.ID == "" || job.Result.Version == "" {
			t.Errorf("job %q has no immutable result reference", job.Job.Key)
		}
		if job.Review == nil || job.Review.Decision.Action != subagent.ReviewAccept {
			t.Errorf("job %q was not accepted by the parent", job.Job.Key)
		}
	}
	for key, wantID := range map[string]string{"plan-a": files.planA.ID, "plan-b": files.planB.ID, "diagram": files.diagram.ID} {
		job, ok := archiveJobs[key]
		if !ok || len(job.Job.Inputs) != 1 || job.Job.Inputs[0].Kind != subagent.InputAttachment || job.Job.Inputs[0].ID != wantID {
			t.Errorf("job %q was not frozen to its one authorized attachment: %+v", key, job.Job.Inputs)
		}
		if !ok || len(job.Inputs) != 1 || job.Inputs[0].Input.ID != wantID {
			t.Errorf("job %q resolved an input outside its assignment: %+v", key, job.Inputs)
		}
		if !ok || job.Outcome == nil {
			t.Errorf("job %q has no completed outcome evidence", key)
			continue
		}
		cited := false
		for _, evidence := range job.Outcome.Evidence {
			if evidence.Kind == "attachment" && evidence.ID == wantID {
				cited = true
				break
			}
		}
		if !cited {
			t.Errorf("job %q did not cite its assigned attachment as evidence: %+v", key, job.Outcome.Evidence)
		}
	}
	if len(fixtures.readOrder) != 3 {
		t.Fatalf("parent read %d result references, want 3", len(fixtures.readOrder))
	}
	for _, key := range []string{"plan-a", "plan-b", "diagram"} {
		if job, ok := archiveJobs[key]; !ok || job.Result == nil || !containsString(fixtures.readOrder, job.Result.ID) {
			t.Errorf("parent did not read the actual result reference for %s", key)
		}
	}
}

func assertMixedImageIsolation(t *testing.T, fixtures *mixedModelFixtures) {
	t.Helper()
	textInputs := strings.Join(fixtures.textInputs, "\n")
	if !strings.Contains(textInputs, "attachment is not part of this job's assigned inputs") || !strings.Contains(textInputs, mixedPlanAText) {
		t.Error("text worker did not demonstrate per-job attachment authorization")
	}
	if strings.Contains(textInputs, testkit.OnePixelPNG) || strings.Contains(strings.Join(fixtures.parentInputs, "\n"), testkit.OnePixelPNG) {
		t.Error("image bytes leaked into a text-model request")
	}
	if strings.Contains(strings.Join(fixtures.textInputsByJob["plan-a"], "\n"), mixedPlanBText) ||
		strings.Contains(strings.Join(fixtures.textInputsByJob["plan-b"], "\n"), mixedPlanAText) {
		t.Error("a text worker received the other plan's attachment content")
	}
	if len(fixtures.visionInputs) != 1 || !strings.Contains(fixtures.visionInputs[0], testkit.OnePixelPNG) {
		t.Fatalf("vision worker did not receive exactly the assigned image: calls=%d", len(fixtures.visionInputs))
	}
	if strings.Contains(fixtures.visionInputs[0], mixedPlanAText) || strings.Contains(fixtures.visionInputs[0], mixedPlanBText) {
		t.Error("vision worker received an unassigned plan attachment")
	}
}

func assertMixedBindingsSurviveRestart(t *testing.T, store *sqlite.Store, dbPath string, run personal.Run) {
	t.Helper()
	input, err := personal.DecodeTaskInput(run.Input)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := sqlite.NewStore(dbPath, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })

	changed := append([]subagent.Job(nil), input.Jobs...)
	for i := range changed {
		definition := *changed[i].Frozen
		definition.Instruction = "changed after dispatch"
		definition.Version = "changed-after-dispatch"
		changed[i].Frozen = &definition
	}
	replayed, err := reopened.BindDelegationJobs(context.Background(), run, 1, changed)
	if err != nil {
		t.Fatal(err)
	}
	for i := range replayed {
		if replayed[i].Frozen == nil || replayed[i].Frozen.Version != input.Jobs[i].Frozen.Version || replayed[i].Frozen.Instruction != input.Jobs[i].Frozen.Instruction {
			t.Errorf("job %q did not recover its original frozen definition: got=%+v want=%+v", replayed[i].Key, replayed[i].Frozen, input.Jobs[i].Frozen)
		}
	}
}

func lastFixtureToolOutput(request map[string]any) (string, bool) {
	items, ok := request["input"].([]any)
	if !ok {
		return "", false
	}
	var last string
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok || item["type"] != "function_call_output" {
			continue
		}
		parts, ok := item["output"].([]any)
		if !ok {
			continue
		}
		for _, rawPart := range parts {
			part, ok := rawPart.(map[string]any)
			if !ok {
				continue
			}
			if text, ok := part["text"].(string); ok && text != "" {
				last = text
			}
		}
	}
	return last, last != ""
}

func containsString(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}
