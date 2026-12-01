package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"kagari/internal/channel"
	"kagari/internal/personal"
	"kagari/internal/personal/execution"
	"kagari/internal/personal/internal/testkit"
	"kagari/internal/personal/internal/testkit/previewcrash"
	"kagari/internal/personal/sqlite"
	"kagari/internal/personal/subagent"
)

const previewCrashEnv = "KAGARI_TEST_REPORT_PREVIEW_CRASH"

type previewRestartCase struct {
	Dir                     string
	FirstEvent, SecondEvent int64
}

// Each entry represents an actual channel Send call, independently of SQLite.
type receivedReport struct {
	ID, Name, Body string
	Receipt        channel.Receipt
}

func (c previewRestartCase) start(t *testing.T, ctx context.Context, store *sqlite.Store, phase string) (*Runtime, <-chan error) {
	t.Helper()
	serviceCtx, stop := context.WithCancel(ctx)
	t.Cleanup(stop)
	manager, err := subagent.NewManager(subagent.ManagerConfig{Definitions: []subagent.Definition{resumeRole}, Runner: reportRunner{store: store, phase: phase}})
	if err != nil {
		t.Fatal(err)
	}
	fixture := reportPreviewModel(t, func() error {
		for {
			delivered, err := previewDelivered(serviceCtx, store, c.FirstEvent)
			if err != nil || delivered {
				return err
			}
			select {
			case <-serviceCtx.Done():
				return serviceCtx.Err()
			case <-time.After(5 * time.Millisecond):
			}
		}
	})
	engine := testkit.ReadingEngine(fixture, nil)
	engine.Config.Agent.MaxIterations = 12
	engine.Config.Agent.Timeout = 12 * time.Second
	d := &execution.Delegations{Store: store, Manager: manager}
	r := testRuntime(store)
	r.TaskConcurrency = 1
	r.Execute = d.TaskExecutor(engine, filepath.Join(c.Dir, "workspace"))
	r.Think = func(_ context.Context, in personal.TurnInput) (personal.TurnOutput, error) {
		if in.Event.Kind != personal.EventTask {
			return personal.TurnOutput{}, fmt.Errorf("unexpected owner event %d", in.Event.ID)
		}
		if phase == "before" {
			t.Errorf("unexpected task callback before the crash: run %d, %s", in.Event.RunID, in.Event.Text)
			stop()
		}
		return personal.TurnOutput{Silent: true}, nil
	}
	var sequence int
	r.Send = func(ctx context.Context, part channel.Content) (channel.Receipt, error) {
		sequence++
		receipt := channel.Receipt{Channel: "telegram", Account: "test-bot", Conversation: "test-owner", MessageID: fmt.Sprintf("%s-%d", phase, sequence)}
		if part.AttachmentID == "" {
			return receipt, nil
		}
		meta, err := store.Attachment(ctx, part.AttachmentID)
		if err != nil {
			return channel.Receipt{}, err
		}
		stream, err := store.OpenAttachment(ctx, meta.ID)
		if err != nil {
			return channel.Receipt{}, err
		}
		data, err := io.ReadAll(stream)
		if err := errors.Join(err, stream.Close()); err != nil {
			return channel.Receipt{}, err
		}
		log, err := os.OpenFile(filepath.Join(c.Dir, "channel.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			return channel.Receipt{}, err
		}
		err = json.NewEncoder(log).Encode(receivedReport{ID: meta.ID, Name: meta.Name, Body: string(data), Receipt: receipt})
		return receipt, errors.Join(err, log.Close())
	}
	done := make(chan error, 1)
	go func() { done <- r.Run(serviceCtx) }()
	return r, done
}

func TestDelegationPreviewResumesSameOwnerRequestAfterCrash(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if payload := os.Getenv(previewCrashEnv); payload != "" {
		var c previewRestartCase
		if err := json.Unmarshal([]byte(payload), &c); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(c.Dir, "personal.sqlite")
		previewcrash.Arm(t, path, c.SecondEvent)
		_, done := c.start(t, ctx, testkit.EmptyStore(t, path, time.Minute), "before")
		t.Fatalf("service exited before the attachment commit barrier: %v", <-done)
	}

	c := previewRestartCase{Dir: t.TempDir()}
	path := filepath.Join(c.Dir, "personal.sqlite")
	store := testkit.Store(t, path, time.Minute)
	jobs, err := subagent.FreezeJobs([]subagent.Definition{resumeRole}, []subagent.Job{{
		Key: "reports", Definition: resumeRole.Name, Goal: "Export the reports",
		Acceptance: "Match the supplied bytes", Inputs: reportSources,
	}})
	if err != nil {
		t.Fatal(err)
	}
	seed := testkit.OpenUserEvent(t, store, 1, 1, "准备两份报告")
	task, run, err := store.CreateTask(ctx, seed.ID, "reports", "报告", personal.TaskInput{Goal: "分别交付两份报告", Jobs: jobs})
	if err != nil {
		t.Fatal(err)
	}
	testkit.FinishEvent(t, store, seed, personal.TurnOutput{TaskID: task.ID}, nil)
	claimed, err := store.ClaimRun(ctx, personal.RunTask)
	if err != nil || claimed == nil || claimed.ID != run.ID {
		t.Fatalf("creating active Run: %+v, %v", claimed, err)
	}
	var requests []personal.DelegationPreviewRequest
	for i, source := range reportSources {
		id := int64(i + 2)
		event := testkit.OpenUserEvent(t, store, id, id, "请发回 "+source.Name)
		request, created, err := store.RequestDelegationPreview(ctx, event.ID, task.ID, run.Revision, run.ID)
		if err != nil || !created {
			t.Fatalf("registering preview: %+v, %v", request, err)
		}
		testkit.FinishEvent(t, store, event, personal.TurnOutput{Silent: true}, nil)
		requests = append(requests, request)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	c.FirstEvent, c.SecondEvent = requests[0].EventID, requests[1].EventID
	payload, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(ctx, binary, "-test.v", "-test.run=^TestDelegationPreviewResumesSameOwnerRequestAfterCrash$")
	child.Env = append(os.Environ(), previewCrashEnv+"="+string(payload))
	output, err := child.CombinedOutput()
	previewcrash.RequireSIGKILL(t, ctx, err, output)

	store = testkit.EmptyStore(t, path, time.Minute)
	pending, err := store.PendingDelegationPreviews(ctx, task.ID, run.Revision, run.ID)
	if err != nil || len(pending) != 1 || pending[0].ID != requests[1].ID {
		t.Fatalf("requests after the crash: %+v, %v", pending, err)
	}
	first := c.checkDeliveries(t, store, reportSources[:1])
	secondState, err := store.Diagnostic(ctx, c.SecondEvent, 0)
	if err != nil || len(secondState.Deliveries) != 0 {
		t.Fatalf("second outbox before recovery: %+v, %v", secondState.Deliveries, err)
	}

	// No request, result reference, or commit payload is supplied to the new executor.
	runCtx, stop := context.WithCancel(ctx)
	r, done := c.start(t, runCtx, store, "after")
	join := sync.OnceFunc(func() {
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	defer join()
	eventually(t, func() bool {
		current, err := store.Run(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.Status == personal.RunFailed {
			t.Fatalf("recovered Run failed: %s", current.Error)
		}
		if current.Status != personal.RunCompleted {
			return false
		}
		delivered, err := previewDelivered(ctx, store, c.SecondEvent)
		if err != nil {
			t.Fatal(err)
		}
		return delivered
	})
	join()
	// Drain the real delivery worker once more so an extra queued part is observable.
	for {
		worked, err := r.deliver(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !worked {
			break
		}
	}
	for _, original := range requests {
		request, created, err := store.RequestDelegationPreview(ctx, original.EventID, task.ID, run.Revision, run.ID)
		if err != nil || created || request.ID != original.ID || request.Status != personal.DelegationPreviewCommitted {
			t.Fatalf("original request %d: %+v, newly created %v, error %v", original.ID, request, created, err)
		}
	}
	rows := c.checkDeliveries(t, store, reportSources)
	if !reflect.DeepEqual(first[0], rows[0]) {
		t.Fatalf("first delivery changed: %+v -> %+v", first[0], rows[0])
	}
}

func previewDelivered(ctx context.Context, store *sqlite.Store, eventID int64) (bool, error) {
	state, err := store.Diagnostic(ctx, eventID, 0)
	if err != nil {
		return false, err
	}
	for _, intent := range state.DeliveryIntents {
		if intent.Purpose == personal.DeliveryResult && intent.Progress != nil && intent.Progress.FullyAccepted {
			return true, nil
		}
	}
	return false, nil
}

// Match every file observed by the channel to its outbox row and full persisted receipt.
func (c previewRestartCase) checkDeliveries(t *testing.T, store *sqlite.Store, sources []subagent.Input) []sqlite.DeliveryRecord {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(c.Dir, "channel.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	var rows []sqlite.DeliveryRecord
	events := []int64{c.FirstEvent, c.SecondEvent}
	for i, source := range sources {
		var sent receivedReport
		if err := dec.Decode(&sent); err != nil {
			t.Fatalf("channel send %d: %v", i+1, err)
		}
		if sent.Name != source.Name || sent.Body != source.Text || !strings.HasPrefix(sent.Receipt.MessageID, []string{"before-", "after-"}[i]) {
			t.Fatalf("channel send %d: %+v", i+1, sent)
		}
		state, err := store.Diagnostic(t.Context(), events[i], 0)
		if err != nil {
			t.Fatal(err)
		}
		var files []sqlite.DeliveryRecord
		for _, row := range state.Deliveries {
			if row.AttachmentID != "" {
				files = append(files, row)
			}
		}
		if len(files) != 1 {
			t.Fatalf("event %d has %d file deliveries: %+v", events[i], len(files), files)
		}
		row := files[0]
		if row.AttachmentID != sent.ID || row.Status != "sent" || row.Attempts != 1 || row.Receipt == nil || *row.Receipt != sent.Receipt {
			t.Fatalf("outbox %+v, channel %+v", row, sent)
		}
		rows = append(rows, row)
	}
	var extra receivedReport
	if err := dec.Decode(&extra); err != io.EOF {
		t.Fatalf("unexpected extra channel send %+v, error %v", extra, err)
	}
	return rows
}
