package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"kagari/internal/config"
	"kagari/internal/personal/internal/testkit"
	"kagari/internal/personal/subagent"
)

// Every barrier is between model turns, after the previous real tool reply.
// Each branch has its own HTTP fixture so a paused model never locks a sibling.
type fileFlow struct {
	t                               *testing.T
	ctx                             context.Context
	imported                        chan string
	cWorking, delivered, bSucceeded chan struct{}
	bootIDs                         chan string
}

func (f *fileFlow) pause(signal <-chan struct{}) {
	select {
	case <-signal:
	case <-f.ctx.Done():
		f.t.Errorf("file handoff barrier: %v", f.ctx.Err())
	}
}

const seedData = "alpha\nbeta\n"

func fileHash(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

var assignedVersion = regexp.MustCompile(`id=([^ ]+) sha256=([a-f0-9]{64})`)

func (f *fileFlow) branch(key string, raw map[string]any, step int) testkit.Response {
	if key == "observer" {
		// An ordinary ordering dependency is a deterministic external witness
		// that the scheduler has recorded B as succeeded.
		close(f.bSucceeded)
		return testkit.ResponseText("B has returned.")
	}
	call := func(name string, args any) testkit.Response {
		return testkit.ResponseTool(name, args, fmt.Sprintf("%s-%d", key, step))
	}
	command := func(code string) testkit.Response {
		return call("run_command", map[string]any{"argv": []string{"python3", "-c", code}})
	}
	export := func(name string) testkit.Response {
		return call("export_artifact", map[string]string{"path": name, "mime": "text/plain"})
	}
	var reply struct {
		Error          string
		ExitCode       int `json:"exit_code"`
		Stdout, Stderr string
	}
	if step > 0 {
		last := lastDelegationToolReply(raw)
		if err := json.Unmarshal([]byte(last), &reply); err != nil || reply.Error != "" || reply.ExitCode != 0 {
			f.t.Errorf("%s step %d tool reply %s: %v", key, step, last, err)
			return testkit.ResponseText("tool failed")
		}
	}
	const boot = "print(Path('/proc/sys/kernel/random/boot_id').read_text().strip())"
	if key == "A" {
		switch step {
		case 0:
			return command(fmt.Sprintf("from pathlib import Path\nPath('seed.txt').write_text(%q)\nPath('only-A').touch()\n%s", seedData, boot))
		case 1:
			f.bootIDs <- strings.TrimSpace(reply.Stdout)
			return export("seed.txt")
		case 2:
			select {
			case <-f.imported:
			case <-f.ctx.Done():
				f.t.Error("no consumer imported before A finished")
			}
			return testkit.ResponseText("Exported seed.txt.")
		}
	}
	switch step {
	case 0:
		ref := assignedVersion.FindStringSubmatch(testkit.RequestInput(raw))
		if len(ref) != 3 || ref[2] != fileHash(seedData) {
			f.t.Errorf("%s missing exact assigned seed", key)
			return testkit.ResponseText("missing input")
		}
		return call("import_artifact", map[string]string{"id": ref[1], "sha256": ref[2], "path": "seed.txt"})
	case 1:
		f.imported <- key
		return command(fmt.Sprintf("from pathlib import Path\nassert not Path('only-A').exists()\np=Path('seed.txt'); assert p.read_bytes()==%q.encode()\nPath('work.txt').write_text(%q+p.read_text())\n%s", seedData, key+": ", boot))
	case 2:
		f.bootIDs <- strings.TrimSpace(reply.Stdout)
		if key == "C" {
			close(f.cWorking)
			f.pause(f.delivered)
		} else {
			f.pause(f.cWorking)
		}
		return command("from pathlib import Path\np=Path('work.txt'); assert p.read_text().startswith('" + key + ": '); p.rename('report.txt')")
	case 3:
		return export("report.txt")
	case 4:
		return testkit.ResponseText(key + " finished report.txt")
	}
	f.t.Errorf("unexpected %s step %d", key, step)
	return testkit.ResponseText("unexpected step")
}

func (f *fileFlow) modelConfig() config.Model {
	fixtures := map[string]*testkit.ResponsesFixture{}
	for _, key := range []string{"A", "B", "C", "observer"} {
		fixtures[key] = &testkit.ResponsesFixture{T: f.t, Respond: func(raw map[string]any, i int) testkit.Response { return f.branch(key, raw, i) }}
	}
	jobKey := regexp.MustCompile(`Key: (A|B|C|observer)\\nGoal:`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		m := jobKey.FindSubmatch(data)
		if len(m) != 2 {
			f.t.Error("missing assigned job key in model request")
			http.Error(w, "unknown job", 400)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(data))
		fixtures[string(m[1])].ServeHTTP(w, r)
	}))
	f.t.Cleanup(server.Close)
	return config.Model{BaseURL: server.URL + "/v1", APIKey: "fixture", Name: "fixture", APIType: config.ModelAPIResponses, ContextWindow: 131072, MaxOutputTokens: 5000, Timeout: 90 * time.Second}
}

func fileStage(t *testing.T) *testkit.ResponsesFixture {
	var batch, request string
	var selected subagent.ResultRef
	var artifact string
	return &testkit.ResponsesFixture{T: t, Respond: func(raw map[string]any, i int) testkit.Response {
		call := func(name string, args any) testkit.Response {
			return testkit.ResponseTool(name, args, fmt.Sprintf("parent-%d", i))
		}
		review := func(keys ...string) testkit.Response {
			var decisions []subagent.ReviewDecision
			for _, key := range keys {
				decisions = append(decisions, subagent.ReviewDecision{JobKey: key, Action: subagent.ReviewAccept, Checked: "比对文件名、内容的预期 SHA-256 及来源作业", Basis: "与固定输入及所需输出一致"})
			}
			return call("review_delegation", map[string]any{"batch_id": batch, "decisions": decisions})
		}
		wait := func() testkit.Response { return call("wait_delegation", map[string]string{"batch_id": batch}) }
		if i > 0 {
			var status struct {
				OK    bool
				Error string
			}
			if err := json.Unmarshal([]byte(lastDelegationToolReply(raw)), &status); err != nil || !status.OK {
				t.Errorf("stage step %d: %+v %v", i, status, err)
				return testkit.ResponseText("parent tool failed")
			}
		}
		switch i {
		case 0:
			buf, _ := json.Marshal(raw)
			m := regexp.MustCompile(`batch_id=([A-Za-z0-9_:/-]+)`).FindSubmatch(buf)
			if len(m) != 2 {
				t.Error("missing frozen batch")
				return testkit.ResponseText("missing batch")
			}
			batch = string(m[1])
			return wait()
		case 1, 4:
			var s subagent.WaitResult
			if err := json.Unmarshal([]byte(lastDelegationToolReply(raw)), &s); err != nil {
				t.Error(err)
				return testkit.ResponseText("invalid snapshot")
			}
			for _, j := range s.Snapshot.Jobs {
				if j.Key == "observer" {
					continue
				}
				if i == 1 && j.Key == "C" {
					if j.State != subagent.JobRunning || len(j.Artifacts) > 0 {
						t.Errorf("premature C outcome: %+v", j)
					}
					continue
				}
				expected, name := j.Key+": "+seedData, "report.txt"
				if j.Key == "A" {
					expected, name = seedData, "seed.txt"
				}
				if j.State != subagent.JobSucceeded || j.Result == nil || len(j.Artifacts) != 1 || j.Artifacts[0].SHA256 != fileHash(expected) || j.Artifacts[0].Name != name || j.Artifacts[0].Producer.Key != j.Key {
					t.Errorf("stage cannot verify %s in snapshot: %+v", j.Key, j)
					return testkit.ResponseText("verification failed")
				}
				if j.Key == "B" {
					selected = *j.Result
					artifact = j.Artifacts[0].ID
				}
			}
			if i == 4 {
				if !s.BatchComplete {
					t.Error("C never finished")
				}
				return review("C", "observer")
			}
			if s.PreviewRequest == nil || s.BatchComplete {
				t.Error("expected early-view request in running batch")
				return testkit.ResponseText("invalid preview")
			}
			request = s.PreviewRequest.ID
			return review("A", "B")
		case 2:
			return call("commit_delegation_preview", map[string]any{"request_id": request, "results": []subagent.ResultRef{selected}, "artifacts": []string{artifact}, "text": "B 的文件已经核验。C 仍在处理。"})
		case 3:
			return wait()
		default:
			return testkit.ResponseText("A、B、C 的文件均已核验。")
		}
	}}
}
