package execution

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"kagari/internal/personal/subagent"
)

type specExampleRunner struct{}

func (specExampleRunner) Execute(_ context.Context, in subagent.Invocation) (subagent.Outcome, error) {
	parts := make([]string, 0, len(in.Inputs))
	for _, input := range in.Inputs {
		parts = append(parts, input.Body)
	}
	return subagent.Outcome{Body: strings.Join(parts, " / ")}, nil
}

// Execute the public JSON example so a changed contract also updates the spec.
func TestPublishedDelegationExample(t *testing.T) {
	content, err := os.ReadFile("../../../docs/V2-SUBAGENT-PLAN.md")
	if err != nil {
		t.Fatal(err)
	}
	_, block, ok := strings.Cut(string(content), "```json\n")
	if !ok {
		t.Fatal("missing JSON example in subagent spec")
	}
	example, _, ok := strings.Cut(block, "\n```")
	if !ok {
		t.Fatal("unfinished JSON example")
	}
	var args struct {
		Jobs []subagent.JobSpec `json:"jobs"`
	}
	decoder := json.NewDecoder(strings.NewReader(example))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&args); err != nil {
		t.Fatal(err)
	}
	jobs := make([]subagent.Job, 0, len(args.Jobs))
	for _, spec := range args.Jobs {
		jobs = append(jobs, spec.Job())
	}
	manager, err := subagent.NewManager(subagent.ManagerConfig{Runner: specExampleRunner{}, Definitions: []subagent.Definition{{Name: "general", Executor: "general"}}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	session, err := manager.NewSession(ctx, subagent.SessionConfig{RunID: 1, TaskID: 1, Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	batch, err := session.DelegateBatch(ctx, jobs)
	if err != nil {
		t.Fatal(err)
	}
	result, err := session.Wait(ctx, batch)
	if err != nil || !result.BatchComplete {
		t.Fatalf("example did not finish: %+v, %v", result, err)
	}
	var decisions []subagent.ReviewDecision
	for _, job := range result.Snapshot.Jobs {
		decisions = append(decisions, subagent.ReviewDecision{JobKey: job.Key, Action: subagent.ReviewAccept, Checked: "检查实际输入和输出", Basis: "来自指定的原文编号"})
	}
	if _, err = session.Review(ctx, batch, decisions); err != nil {
		t.Fatal(err)
	}
	if err = session.ValidateCompletion(); err != nil {
		t.Fatal(err)
	}
	archive := session.Archive()
	for _, job := range archive.Batches[0].Jobs {
		if job.Job.Key == "compare" && job.Outcome != nil && strings.Contains(job.Outcome.Body, "AX-304") && strings.Contains(job.Outcome.Body, "AX-340") {
			return
		}
	}
	t.Fatal("the comparison did not receive both source results")
}
