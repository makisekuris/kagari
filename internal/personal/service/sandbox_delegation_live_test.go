package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"kagari/internal/channel"
	"kagari/internal/config"
	"kagari/internal/modelprovider"
	"kagari/internal/personal"
	"kagari/internal/personal/assistant"
	"kagari/internal/personal/execution"
	"kagari/internal/personal/internal/testkit"
	"kagari/internal/personal/sandboxartifact"
	"kagari/internal/personal/subagent"
	"kagari/internal/sandbox"
)

func TestBoxLiteDelegatedFilePreview(t *testing.T) {
	image := os.Getenv("KAGARI_TEST_BOXLITE_IMAGE")
	if image == "" {
		t.Skip("set KAGARI_TEST_BOXLITE_IMAGE to a pinned Python image")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	home := os.Getenv("KAGARI_TEST_BOXLITE_HOME")
	if home == "" {
		home = t.TempDir()
	}
	box, err := sandbox.NewBoxLite(sandbox.Options{Binary: os.Getenv("KAGARI_TEST_BOXLITE_BINARY"), SupervisorBinary: os.Getenv("KAGARI_TEST_KAGARI_BINARY"), Home: home, Owner: "delegated-preview-test", Image: image, CPUs: 1, MemoryMiB: 256, DiskGB: 1, CommandTimeout: 60 * time.Second, CleanupTimeout: 15 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := box.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if err := box.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	store := testkit.Store(t, filepath.Join(t.TempDir(), "delegation.db"), 3*time.Minute)
	f := &fileFlow{t: t, ctx: ctx, imported: make(chan string, 2), cWorking: make(chan struct{}), delivered: make(chan struct{}), bSucceeded: make(chan struct{}), bootIDs: make(chan string, 3)}
	cfg := config.Config{Model: f.modelConfig(), Agent: config.Agent{MaxIterations: 8}, Sandbox: config.Sandbox{Enabled: true, Image: image}}
	childModel, err := modelprovider.New(ctx, cfg.Model)
	if err != nil {
		t.Fatal(err)
	}
	delegations, err := execution.NewDelegations(cfg, childModel, nil, store, execution.SandboxOptions{Backend: box})
	if err != nil {
		t.Fatal(err)
	}
	jobs := []subagent.JobSpec{{Key: "A", Definition: "sandbox", Goal: "导出 seed.txt", Acceptance: "alpha 和 beta 各占一行"}}
	for _, key := range []string{"B", "C"} {
		jobs = append(jobs, subagent.JobSpec{Key: key, Definition: "sandbox", Goal: "独立生成 " + key + " 的 report.txt", Acceptance: "保留输入并加分支前缀", Inputs: []subagent.Input{{Kind: subagent.InputArtifact, ID: "A", Name: "seed.txt"}}})
	}
	jobs = append(jobs, subagent.JobSpec{Key: "observer", Definition: "general", Goal: "记录 B 已返回", Acceptance: "报告 B 结束", DependsOn: []string{"B"}})
	engine := testkit.ReadingEngine(fileStage(t), nil)
	engine.Config.Agent.Timeout = 2 * time.Minute
	engine.Config.Agent.MaxIterations = 10
	r := testRuntime(store)
	r.TaskConcurrency = 1
	r.Execute = delegations.TaskExecutor(engine, t.TempDir())
	owner := &testkit.ResponsesFixture{T: t, Respond: func(_ map[string]any, i int) testkit.Response {
		switch i {
		case 0:
			return testkit.ResponseTool("create_task", map[string]any{
				"title": "处理共享文件", "goal": "分别处理同一版文件", "context": "", "jobs": jobs,
				// The owner selects B's file in a later preview request.
				"file_delivery": personal.FileDeliveryPlan{Files: []personal.FileOutput{}},
			}, "create")
		case 1:
			return testkit.ResponseText(`{"reply_kind":"receipt","text":"已开始处理。","attachments":[]}`)
		case 2:
			runs, err := store.Runs(ctx, 1, 1)
			if err != nil || len(runs) != 1 {
				t.Errorf("missing active run: %v %v", runs, err)
				return testkit.ResponseText("missing run")
			}
			return testkit.ResponseTool("request_delegation_preview", map[string]any{"task_id": runs[0].TaskID, "revision": runs[0].Revision, "run_id": runs[0].ID}, "preview")
		case 3:
			return testkit.ResponseText(`{"reply_kind":"receipt","text":"已登记先发 B。","attachments":[]}`)
		case 4:
			return testkit.ResponseTool("settle_task", map[string]any{"task_id": 1, "expected_revision": 1, "status": "completed", "summary": "文件处理完成", "delivery": map[string]any{"text": "全部完成", "attachments": []string{}}}, "settle")
		default:
			return testkit.ResponseText(`{"reply_kind":"content","text":"全部完成","attachments":[]}`)
		}
	}}
	main := &assistant.MainAgent{Store: store, Model: owner.Model(t), MaxIterations: 6, Timeout: 20 * time.Second, SandboxEnabled: true, Delegations: &assistant.Delegations{Store: store, Definitions: delegations.Manager.Definitions()}}
	r.Think = main.Think
	fileSent, completed := make(chan string, 4), make(chan struct{}, 1)
	r.Send = func(ctx context.Context, item channel.Content) (channel.Receipt, error) {
		if item.AttachmentID != "" {
			meta, err := store.Attachment(ctx, item.AttachmentID)
			if err != nil {
				return channel.Receipt{}, err
			}
			src, err := store.OpenAttachment(ctx, item.AttachmentID)
			if err != nil {
				return channel.Receipt{}, err
			}
			data, err := io.ReadAll(src)
			_ = src.Close()
			if err != nil || string(data) != "B: "+seedData || meta.Name != "report.txt" || meta.MIME != "text/plain" {
				return channel.Receipt{}, fmt.Errorf("unexpected delivery %+v %q, %v", meta, data, err)
			}
			fileSent <- item.AttachmentID
		}
		if item.Text == "全部完成" {
			completed <- struct{}{}
		}
		return channel.Receipt{Channel: "telegram", Account: "test-bot", Conversation: "test-owner", MessageID: "delivery-" + item.AttachmentID}, nil
	}
	testkit.AcceptInput(t, store, "1", testkit.SourceInput("1", "分别处理同一版文件"))
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	wait := func(signal <-chan struct{}, phase string) {
		t.Helper()
		select {
		case <-signal:
		case <-ctx.Done():
			t.Fatalf("%s: %v", phase, ctx.Err())
		case <-completed:
			snap, _ := store.Runs(context.Background(), 1, 1)
			t.Fatalf("%s: task ended early: %+v", phase, snap)
		}
	}
	wait(f.bSucceeded, "waiting for scheduler to finish B")
	testkit.AcceptInput(t, store, "2", testkit.SourceInput("2", "先发 B 的结果"))
	var attachmentID string
	select {
	case attachmentID = <-fileSent:
	case <-ctx.Done():
		t.Fatal("missing early file")
	case <-completed:
		runs, _ := store.Runs(ctx, 1, 1)
		t.Fatalf("settled before file: %+v", runs)
	}
	runs, err := store.Runs(ctx, 1, 1)
	if err != nil || len(runs) != 1 || runs[0].Status != personal.RunRunning {
		t.Fatalf("file sent after stage completion: %+v %v", runs, err)
	}
	runID := runs[0].ID
	handoffs, err := store.SandboxHandoffs(ctx, runID)
	if err != nil || len(handoffs) != 2 || handoffs[0].Input != handoffs[1].Input || handoffs[0].Consumer.Key == handoffs[1].Consumer.Key || handoffs[0].Consumer.Attempt == handoffs[1].Consumer.Attempt {
		t.Fatalf("ambiguous handoffs: %+v %v", handoffs, err)
	}
	for _, h := range handoffs {
		if h.UsedReview != sandboxartifact.Pending || h.BoundReview != sandboxartifact.Pending || h.Input.Producer.Key != "A" {
			t.Fatalf("unexpected consumption: %+v", h)
		}
	}
	close(f.delivered)
	select {
	case <-completed:
	case <-ctx.Done():
		t.Fatal("C did not finish after B was delivered")
	}
	run, err := store.Run(ctx, runID)
	var result personal.StageResult
	if err != nil || run.Status != personal.RunCompleted || json.Unmarshal([]byte(run.Result), &result) != nil || result.Delegations == nil || len(result.Delegations.Batches) != 1 {
		t.Fatalf("incomplete final run: %+v %v", run, err)
	}
	for _, job := range result.Delegations.Batches[0].Jobs {
		if job.Review == nil || job.Review.Decision.Action != subagent.ReviewAccept {
			t.Fatalf("unreviewed job: %+v", job)
		}
	}
	if len(f.bootIDs) != 3 {
		t.Fatal("missing guest boot IDs")
	}
	boots := map[string]bool{}
	for range 3 {
		boots[<-f.bootIDs] = true
	}
	if len(boots) != 3 || boots[""] {
		t.Fatalf("expected three distinct guest boots: %v", boots)
	}
	diagnostic, err := store.Diagnostic(ctx, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, part := range diagnostic.Deliveries {
		if part.AttachmentID == "" {
			continue
		}
		count++
		if part.AttachmentID != attachmentID || part.Status != "sent" || part.Attempts != 1 || part.Receipt == nil || part.Receipt.MessageID != "delivery-"+attachmentID {
			t.Fatalf("invalid stored file receipt: %+v", part)
		}
	}
	if count != 1 {
		t.Fatalf("sent %d files, expected B only", count)
	}
}
