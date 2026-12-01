package service

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"kagari/internal/personal/internal/testkit"
	"kagari/internal/personal/sandboxartifact"
	"kagari/internal/personal/sqlite"
	"kagari/internal/personal/subagent"
)

var resumeRole = subagent.Definition{
	Name: "reports", Executor: "sandbox", Model: "fixture", Image: "fixture-image",
	Instruction: "Export the supplied reports.", Output: "Report files.",
}

var reportSources = []subagent.Input{
	{Kind: subagent.InputText, Name: "first.txt", Text: "first report\n"},
	{Kind: subagent.InputText, Name: "second.txt", Text: "second report\n"},
}

// The frozen inputs make the bytes reproducible across two independent Sessions.
type reportRunner struct {
	store *sqlite.Store
	phase string
}

func (r reportRunner) Execute(ctx context.Context, in subagent.Invocation) (subagent.Outcome, error) {
	if r.phase == "after" {
		return subagent.Outcome{}, fmt.Errorf("recovered run dispatched an already reviewed job %q", in.Job.Key)
	}
	out := subagent.Outcome{Summary: "Both reports exported.", Body: "Both reports exported."}
	for _, source := range in.Job.Inputs {
		ref, err := r.store.SaveCandidate(ctx, in.SandboxJob(), source.Name, "text/plain", strings.NewReader(source.Text))
		if err != nil {
			return subagent.Outcome{}, err
		}
		if err := in.CandidateReady(ctx, ref); err != nil {
			return subagent.Outcome{}, err
		}
		out.Artifacts = append(out.Artifacts, ref)
	}
	return out, nil
}

// Both lifetimes use the same model. Only wait_delegation can tell it which
// request is still outstanding and which artifact IDs exist in this attempt.
func reportPreviewModel(t *testing.T, firstDelivered func() error) *testkit.ResponsesFixture {
	var lastTool, batchID string
	var commitArgs map[string]any
	return &testkit.ResponsesFixture{T: t, Respond: func(raw map[string]any, step int) testkit.Response {
		call := func(name string, args any) testkit.Response {
			lastTool = name
			return testkit.ResponseTool(name, args, fmt.Sprintf("report-%d", step))
		}
		if lastTool == "" {
			batch := regexp.MustCompile(`batch_id=([A-Za-z0-9_:/-]+)`).FindStringSubmatch(testkit.RequestInput(raw))
			if len(batch) != 2 {
				t.Error("missing frozen batch ID")
				return testkit.ResponseText("Missing batch.")
			}
			batchID = batch[1]
			return call("wait_delegation", map[string]string{"batch_id": batchID})
		}
		var reply struct {
			subagent.WaitResult
			OK    bool
			Error string
		}
		if err := json.Unmarshal([]byte(lastDelegationToolReply(raw)), &reply); err != nil || !reply.OK {
			t.Errorf("%s failed: %s (%v)", lastTool, reply.Error, err)
			return testkit.ResponseText("Tool failed.")
		}
		switch lastTool {
		case "wait_delegation":
			if reply.PreviewRequest == nil {
				return testkit.ResponseText("Finished checking the reports.")
			}
			request := reply.PreviewRequest
			want := strings.TrimPrefix(request.Text, "请发回 ")
			if len(reply.Snapshot.Jobs) != 1 {
				t.Errorf("unexpected batch: %+v", reply.Snapshot)
				return testkit.ResponseText("Missing job.")
			}
			job := reply.Snapshot.Jobs[0]
			selected := ""
			for _, source := range reportSources {
				i := slices.IndexFunc(job.Artifacts, func(ref sandboxartifact.Ref) bool { return ref.Name == source.Name })
				if i < 0 || job.Artifacts[i].SHA256 != fileHash(source.Text) {
					t.Errorf("export %s failed the content check", source.Name)
					return testkit.ResponseText("Report verification failed.")
				}
				if source.Name == want {
					selected = job.Artifacts[i].ID
				}
			}
			if selected == "" || job.Result == nil {
				t.Errorf("no result for request %s (%q)", request.ID, want)
				return testkit.ResponseText("Missing report.")
			}
			if want == "second.txt" {
				if err := firstDelivered(); err != nil {
					t.Errorf("first delivery before second commit: %v", err)
					return testkit.ResponseText("First report not delivered.")
				}
			}
			commitArgs = map[string]any{
				"request_id": request.ID, "results": []subagent.ResultRef{*job.Result},
				"artifacts": []string{selected}, "text": "已核验 " + want,
			}
			if job.Review == nil {
				decisions := []subagent.ReviewDecision{{
					JobKey: job.Key, Action: subagent.ReviewAccept, Checked: "Checked the two report digests.",
					Basis: "Each exported file matches its named input by SHA-256.",
				}}
				return call("review_delegation", map[string]any{"batch_id": batchID, "decisions": decisions})
			}
			return call("commit_delegation_preview", commitArgs)
		case "review_delegation":
			return call("commit_delegation_preview", commitArgs)
		default: // The preview was committed. Check for another request.
			return call("wait_delegation", map[string]string{"batch_id": batchID})
		}
	}}
}
