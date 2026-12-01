package execution

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kagari/internal/logging"
	"kagari/internal/personal"
	"kagari/internal/personal/internal/testkit"
	"kagari/internal/personal/subagent"
	"kagari/internal/personal/subagentmodel"
)

type evaluationTransport struct {
	http.RoundTripper
	calls atomic.Int64
}

func (t *evaluationTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.calls.Add(1)
	return t.RoundTripper.RoundTrip(r)
}

func TestLiveSubagentSelection(t *testing.T) {
	transport := &evaluationTransport{RoundTripper: http.DefaultTransport}
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = transport.RoundTripper })
	engine := testkit.LiveEngine(t)
	// The fixture suite normally allows two minutes for a single-model stage.
	// This evaluation also includes the independent reviews and parent verification.
	engine.Config.Agent.Timeout = 4 * time.Minute
	engine.Config.Agent.MaxIterations = 16
	catalog, err := subagentmodel.NewCatalog(engine.Config, engine.Model, engine.MultimodalModel)
	if err != nil {
		t.Fatal(err)
	}
	defs := catalog.Definitions()
	const heavy = "请分别审读附件甲和乙。让两位审阅者独立工作，逐份列出里程碑编号和工期，最后汇总成一个答复。原文没有工期的请明确写未给出，不要推算。"
	for _, tc := range []struct {
		name, goal        string
		wantJobs, enabled bool
	}{
		{"simple", "只需要重复本条消息中的编号 SIMPLE-270。", false, true},
		{"independent_reviews", heavy, true, true},
		{"single_executor", "逐份列出附件甲和乙的里程碑编号和工期，汇总成一个答复。原文没有工期的请明确写未给出。", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			db := testkit.Store(t, filepath.Join(t.TempDir(), "eval.db"), 5*time.Minute)
			input := personal.TaskInput{Goal: tc.goal}
			if tc.name != "simple" {
				for _, doc := range []struct{ name, text string }{{"甲.txt", "虚构方案甲。里程碑 AX-304。工期五天。"}, {"乙.txt", "虚构方案乙。里程碑 BZ-807。预算九百元。"}} {
					file, err := db.SaveAttachment(ctx, doc.name, "text/plain", strings.NewReader(doc.text))
					if err != nil {
						t.Fatal(err)
					}
					input.Attachments = append(input.Attachments, file)
				}
			}
			run := testkit.CreateRunningTask(t, db, "selection", input)
			execute := TaskExecutor(engine, db, t.TempDir())
			if tc.enabled {
				runner, err := subagentmodel.NewRunner(subagentmodel.RunnerConfig{Catalog: catalog, Materials: db, Files: db, MaxIterations: 6})
				if err != nil {
					t.Fatal(err)
				}
				manager, err := subagent.NewManager(subagent.ManagerConfig{Definitions: defs, Runner: runner})
				if err != nil {
					t.Fatal(err)
				}
				execute = (&Delegations{Manager: manager, Store: db}).TaskExecutor(engine, t.TempDir())
			}
			start := time.Now()
			before := transport.calls.Load()
			result, err := execute(ctx, run, nil)
			var count int
			if result.Delegations != nil {
				for _, batch := range result.Delegations.Batches {
					count += len(batch.Jobs)
				}
			}
			t.Logf("%s: elapsed=%s http_requests=%d jobs=%d", tc.name, time.Since(start).Round(time.Millisecond), transport.calls.Load()-before, count)
			if err != nil {
				t.Fatal(logging.ErrorReason(err))
			}
			if tc.wantJobs && count < 2 || !tc.wantJobs && count != 0 {
				t.Errorf("unexpected job count %d", count)
			}
			if tc.name == "simple" {
				if !strings.Contains(result.Summary, "SIMPLE-270") {
					t.Error("missing simple code")
				}
				return
			}
			for _, id := range []string{"AX-304", "BZ-807"} {
				if !strings.Contains(result.Summary, id) {
					t.Errorf("missing %s", id)
				}
			}
			compact := strings.ReplaceAll(result.Summary, " ", "")
			if !strings.Contains(compact, "五天") && !strings.Contains(compact, "5天") && !strings.Contains(compact, "5日") && !strings.Contains(compact, "五日") {
				t.Error("missing five-day duration")
			}
			if !strings.Contains(result.Summary, "未") && !strings.Contains(result.Summary, "没有") {
				t.Errorf("missing coverage gap: %s", result.Summary)
			}
		})
	}
}
