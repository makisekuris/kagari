package service

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kagari/internal/channel"
	"kagari/internal/personal"
	"kagari/internal/personal/assistant"
	"kagari/internal/personal/execution"
	"kagari/internal/personal/internal/testkit"
	"kagari/internal/personal/sqlite"
	"kagari/internal/personal/subagent"
)

type previewFlowRunner struct {
	release chan struct{}
}

func (r previewFlowRunner) Execute(ctx context.Context, in subagent.Invocation) (subagent.Outcome, error) {
	if in.Job.Key == "j5" {
		select {
		case <-r.release:
		case <-ctx.Done():
			return subagent.Outcome{}, ctx.Err()
		}
	}
	return subagent.Outcome{Body: "证据 " + in.Job.Key, Summary: "完成 " + in.Job.Key}, nil
}

type previewFlowStore struct {
	*sqlite.Store
	saved chan string
}

func (s previewFlowStore) SaveDelegationOutcome(ctx context.Context, run personal.Run, batchID string, job subagent.JobArchive) error {
	if err := s.Store.SaveDelegationOutcome(ctx, run, batchID, job); err != nil {
		return err
	}
	s.saved <- job.Job.Key
	return nil
}

func TestDelegationPreviewBeforeFifthJobFinishes(t *testing.T) {
	const flowTimeout = 30 * time.Second
	ctx, cancel := context.WithTimeout(t.Context(), flowTimeout)
	defer cancel()
	store := testkit.Store(t, ":memory:", time.Minute)
	saved := make(chan string, 5)
	runner := previewFlowRunner{release: make(chan struct{})}
	defs := []subagent.Definition{{Name: "general", Executor: "general", Model: "text", Output: "evidence"}}
	manager, err := subagent.NewManager(subagent.ManagerConfig{Definitions: defs, Runner: runner})
	if err != nil {
		t.Fatal(err)
	}
	mainModel := previewConversationFixture(t, ctx, store)
	main := assistant.MainAgent{Store: store, Model: mainModel.Model(t), MaxIterations: 6, Timeout: flowTimeout, Delegations: &assistant.Delegations{Definitions: defs, Store: store}}
	stage := previewStageFixture(t)
	engine := testkit.ReadingEngine(stage, nil)
	engine.Config.Agent.Timeout = flowTimeout
	engine.Config.Agent.MaxIterations = 12
	d := &execution.Delegations{Store: previewFlowStore{Store: store, saved: saved}, Manager: manager}
	r := testRuntime(store)
	r.idleDelay = 0 // Use the service's normal scheduling and budget accounting interval.
	r.Think = main.Think
	execute := d.TaskExecutor(engine, t.TempDir())
	r.Execute = func(ctx context.Context, run personal.Run, progress func(string) error) (personal.StageResult, error) {
		result, err := execute(ctx, run, progress)
		if err != nil {
			t.Logf("stage executor error: %v", err)
		}
		return result, err
	}
	r.TaskConcurrency = 1
	sent := make(chan string, 10)
	var seq atomic.Int64
	r.Send = func(_ context.Context, c channel.Content) (channel.Receipt, error) {
		sent <- c.Text
		return channel.Receipt{Channel: "telegram", Account: "test-bot", Conversation: "test-owner", MessageID: fmt.Sprint(seq.Add(1))}, nil
	}
	done := make(chan struct{})
	var runErr error
	go func() {
		runErr = r.Run(ctx)
		close(done)
	}()
	defer func() {
		cancel()
		receive(t, done)
		if runErr != nil {
			t.Error(runErr)
		}
	}()
	add := func(id, text string) { testkit.AcceptInput(t, store, id, testkit.SourceInput(id, text)) }
	next := func(events <-chan string, want string) string {
		t.Helper()
		select {
		case value := <-events:
			return value
		case <-ctx.Done():
			t.Fatalf("waiting for %q: %v", want, ctx.Err())
		case <-done:
			t.Fatalf("runtime stopped while waiting for %q: %v", want, runErr)
		}
		return ""
	}
	waitText := func(want string) {
		t.Helper()
		for {
			got := next(sent, want)
			if got == "五项全部核验。" && want != "五项全部核验" {
				t.Fatalf("received final result before %q", want)
			}
			if strings.Contains(got, want) {
				return
			}
		}
	}
	add("1", "核对五个编号")
	for range 4 {
		if key := next(saved, "saved job outcome"); key == "j5" {
			t.Fatal("fifth job finished before preview")
		}
	}
	add("2", "浙江省会是哪里？")
	waitText("杭州")
	add("3", "把核验好的部分先发我")
	waitText("前四项已核验")
	runs, err := store.Runs(ctx, 1, 10)
	if err != nil || len(runs) != 1 || runs[0].Status != personal.RunRunning {
		t.Fatalf("before unblocking fifth: %+v, %v", runs, err)
	}
	close(runner.release)
	waitText("五项全部核验")
	final, err := store.Run(ctx, runs[0].ID)
	if err != nil || final == nil || final.Status != personal.RunCompleted {
		t.Fatalf("stage: %+v, %v", final, err)
	}
	var result personal.StageResult
	if err = json.Unmarshal([]byte(final.Result), &result); err != nil || result.Delegations == nil || len(result.Delegations.Batches) != 1 || len(result.Delegations.Batches[0].Jobs) != 5 {
		t.Fatalf("saved stage %s, %v", final.Result, err)
	}
	for _, job := range result.Delegations.Batches[0].Jobs {
		if job.Outcome == nil || job.Review == nil || job.Review.Decision.Action != subagent.ReviewAccept {
			t.Fatalf("unreviewed job: %+v", job)
		}
	}
}

func previewConversationFixture(t *testing.T, ctx context.Context, store *sqlite.Store) *testkit.ResponsesFixture {
	var jobs []subagent.JobSpec
	for i := 1; i <= 5; i++ {
		key := fmt.Sprintf("j%d", i)
		jobs = append(jobs, subagent.JobSpec{Key: key, Goal: "提取 " + key, Definition: "general", Acceptance: "核对原始编号", Inputs: []subagent.Input{{Kind: "text", Text: key}}})
	}
	reply := func(text, kind string) testkit.Response {
		b, _ := json.Marshal(map[string]any{"text": text, "reply_kind": kind, "attachments": []string{}})
		return testkit.ResponseText(string(b))
	}
	return &testkit.ResponsesFixture{T: t, Respond: func(_ map[string]any, i int) testkit.Response {
		switch i {
		case 0:
			return testkit.ResponseTool("create_task", map[string]any{"title": "五份材料", "goal": "逐份核对五个编号", "context": "", "jobs": jobs}, "create")
		case 1:
			return reply("已开始核对。", "receipt")
		case 2:
			return reply("杭州是浙江省会。", "content")
		case 3:
			runs, err := store.Runs(ctx, 1, 10)
			if err != nil || len(runs) != 1 {
				t.Errorf("active task runs = %v, %v", runs, err)
				return reply("未找到任务", "content")
			}
			return testkit.ResponseTool("request_delegation_preview", map[string]any{"task_id": 1, "revision": 1, "run_id": runs[0].ID}, "preview")
		case 4:
			return reply("已登记先看。", "receipt")
		case 5:
			return testkit.ResponseTool("settle_task", map[string]any{"task_id": 1, "expected_revision": 1, "status": "completed", "summary": "五项通过", "delivery": map[string]any{"text": "五项全部核验。", "attachments": []string{}}}, "settle")
		default:
			return reply("五项全部核验。", "content")
		}
	}}
}

func previewStageFixture(t *testing.T) *testkit.ResponsesFixture {
	stage := &testkit.ResponsesFixture{T: t}
	var batch, request string
	var refs []subagent.ResultRef
	stage.Respond = func(raw map[string]any, i int) testkit.Response {
		if i > 0 {
			var status struct {
				OK    bool
				Error string
			}
			if err := json.Unmarshal([]byte(lastDelegationToolReply(raw)), &status); err != nil || !status.OK {
				t.Errorf("stage tool at step %d: %+v %v", i, status, err)
				return testkit.ResponseText("Stage tool failed.")
			}
		}
		call := func(name string, args any) testkit.Response {
			return testkit.ResponseTool(name, args, fmt.Sprintf("step%d", i))
		}
		decisions := func(keys []string) []subagent.ReviewDecision {
			var out []subagent.ReviewDecision
			for _, key := range keys {
				out = append(out, subagent.ReviewDecision{JobKey: key, Action: subagent.ReviewAccept, Checked: "比对给定编号", Basis: key + " 与原文一致"})
			}
			return out
		}
		switch i {
		case 0:
			buf, _ := json.Marshal(raw)
			match := regexp.MustCompile(`batch_id=([A-Za-z0-9_:/-]+)`).FindSubmatch(buf)
			if len(match) != 2 {
				t.Error("first batch ID missing from stage instructions")
				return testkit.ResponseText("missing batch")
			}
			batch = string(match[1])
			return call("wait_delegation", map[string]any{"batch_id": batch})
		case 1:
			input, _ := raw["input"].([]any)
			var snapshot subagent.WaitResult
			for _, item := range input {
				obj, _ := item.(map[string]any)
				if obj["type"] == "function_call_output" {
					parts, _ := obj["output"].([]any)
					if len(parts) == 0 {
						t.Error("wait result contains no parts")
						continue
					}
					part, _ := parts[0].(map[string]any)
					value, _ := part["text"].(string)
					if err := json.Unmarshal([]byte(value), &snapshot); err != nil {
						t.Errorf("decode wait result: %s (%v)", value, err)
					}
				}
			}
			if snapshot.PreviewRequest == nil {
				t.Error("wait returned without preview request")
				return testkit.ResponseText("missing request")
			}
			request = snapshot.PreviewRequest.ID
			var keys []string
			for _, job := range snapshot.Snapshot.Jobs {
				if job.Result != nil {
					refs = append(refs, *job.Result)
					keys = append(keys, job.Key)
				}
			}
			if len(keys) != 4 {
				t.Errorf("finished keys before preview: %v", keys)
			}
			return call("review_delegation", map[string]any{"batch_id": batch, "decisions": decisions(keys)})
		case 2:
			return call("commit_delegation_preview", map[string]any{"request_id": request, "results": refs, "text": "前四项已核验，第五项仍在核对。"})
		case 3:
			return call("wait_delegation", map[string]any{"batch_id": batch})
		case 4:
			return call("review_delegation", map[string]any{"batch_id": batch, "decisions": decisions([]string{"j5"})})
		default:
			return testkit.ResponseText("五个编号均已核对。")
		}
	}
	return stage
}

func lastDelegationToolReply(raw map[string]any) string {
	items, _ := raw["input"].([]any)
	for i := len(items) - 1; i >= 0; i-- {
		obj, _ := items[i].(map[string]any)
		if obj["type"] != "function_call_output" {
			continue
		}
		parts, _ := obj["output"].([]any)
		if len(parts) > 0 {
			part, _ := parts[0].(map[string]any)
			value, _ := part["text"].(string)
			return value
		}
	}
	return ""
}
