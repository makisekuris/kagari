package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kagari/internal/channel"
	"kagari/internal/personal"
)

var runningTaskEventSequence atomic.Int64

func testStore(t *testing.T, path string, budget time.Duration) *Store {
	t.Helper()
	s := emptyTestStore(t, path, budget)
	if err := s.BindChannel(context.Background(), "telegram", "test-bot", "test-owner", false); err != nil {
		t.Fatal(err)
	}
	return s
}

func emptyTestStore(t *testing.T, path string, budget time.Duration) *Store {
	t.Helper()
	s, err := NewStore(path, budget)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func sourceInput(messageID, text string) personal.Input {
	return personal.Input{Channel: "telegram", Account: "test-bot", Sender: "test-owner", MessageID: messageID, Text: text}
}

func acceptInput(t *testing.T, s *Store, cursor string, input personal.Input) int64 {
	t.Helper()
	ids, err := s.AcceptBatch(context.Background(), input.Channel, input.Account, cursor, []personal.Input{input})
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 {
		t.Fatalf("AcceptBatch returned %d IDs", len(ids))
	}
	return ids[0]
}

func openUserEvent(t *testing.T, s *Store, updateID, messageID int64, text string) personal.Event {
	t.Helper()
	id := acceptInput(t, s, strconv.FormatInt(updateID, 10), sourceInput(strconv.FormatInt(messageID, 10), text))
	event, err := s.ClaimEvent(context.Background())
	if err != nil || event == nil || event.ID != id {
		t.Fatalf("ClaimEvent() = (%+v, %v), want event %d", event, err, id)
	}
	return *event
}

func createTask(t *testing.T, s *Store, event personal.Event, key, title, goal, contextText string) (personal.Task, personal.Run) {
	t.Helper()
	task, run, err := s.CreateTask(context.Background(), event.ID, key, title, personal.TaskInput{Goal: goal, Context: contextText})
	if err != nil {
		t.Fatal(err)
	}
	return task, run
}

func testTaskSettlement(status personal.TaskStatus, summary string, assessment ...*personal.CheckAssessment) personal.TaskSettlement {
	text := summary
	if strings.TrimSpace(text) == "" {
		text = "Task result"
	}
	settlement := personal.TaskSettlement{Status: status, Summary: summary,
		Delivery: personal.DeliveryDraft{Text: text, Attachments: []string{}}}
	if len(assessment) > 0 {
		settlement.Assessment = assessment[0]
	}
	return settlement
}

func createRunningTask(t *testing.T, s *Store, key string, input personal.TaskInput) personal.Run {
	t.Helper()
	ctx := context.Background()
	id := 1_000_000 + runningTaskEventSequence.Add(1)
	event := openUserEvent(t, s, id, id, "Run task stage")
	if _, _, err := s.CreateTask(ctx, event.ID, key, key, input); err != nil {
		t.Fatal(err)
	}
	finishEvent(t, s, event, personal.TurnOutput{}, nil)
	run, err := s.ClaimRun(ctx, personal.RunTask)
	if err != nil || run == nil {
		t.Fatalf("ClaimRun() = (%+v, %v)", run, err)
	}
	return *run
}

func finishEvent(t *testing.T, s *Store, event personal.Event, output personal.TurnOutput, chunks []string) {
	t.Helper()
	ctx := context.Background()
	if !output.Silent && output.Text != "" && chunks == nil {
		var err error
		chunks, err = channel.PrepareText(output.Text)
		if err != nil {
			t.Fatal(err)
		}
	}
	intents, err := s.EventDeliveries(ctx, event.ID)
	if err != nil {
		t.Fatal(err)
	}
	renders := make([]personal.RenderedDelivery, 0, len(intents))
	for _, intent := range intents {
		if intent.State == personal.DeliveryIntentSuppressed {
			continue
		}
		prepared, err := channel.PrepareText(intent.Draft.Text)
		if err != nil {
			t.Fatal(err)
		}
		renders = append(renders, personal.RenderedDelivery{DeliveryID: intent.ID, Text: intent.Draft.Text, Chunks: prepared})
	}
	if err := s.CompleteEvent(ctx, event.ID, output, chunks, renders...); err != nil {
		t.Fatal(err)
	}
}

func TestStoreRestartBindingCursorIdentityAndChannelIsolation(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "personal.db")
	s := testStore(t, path, 30*time.Minute)
	storeID, err := s.EnsureIdentity(ctx)
	if err != nil || storeID == "" {
		t.Fatalf("EnsureIdentity() = (%q,%v)", storeID, err)
	}
	event := openUserEvent(t, s, 100, 900, "Make a durable task")
	task, _ := createTask(t, s, event, "create", "research", "Compare options", "scope")
	finishEvent(t, s, event, personal.TurnOutput{}, nil)
	var associatedTask sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT task_id FROM personal_events WHERE id=?`, event.ID).Scan(&associatedTask); err != nil || associatedTask.Valid {
		t.Fatalf("zero TaskID created an association: (%+v,%v)", associatedTask, err)
	}
	if id := acceptInput(t, s, "101", sourceInput("900", "duplicate telegram message")); id != 0 {
		t.Fatalf("duplicate source created event %d", id)
	}
	if cursor, err := s.Cursor(ctx, "telegram", "test-bot"); err != nil || cursor != "101" {
		t.Fatalf("Cursor() = (%q,%v)", cursor, err)
	}
	if err := s.BindChannel(ctx, "weixin", "wx-bot", "wx-owner", false); err != nil {
		t.Fatal(err)
	}
	weixinInput := personal.Input{Channel: "weixin", Account: "wx-bot", Sender: "wx-owner", MessageID: "900", Text: "same ID on Weixin"}
	weixinIDs, err := s.AcceptBatch(ctx, "weixin", "wx-bot", "opaque:next", []personal.Input{weixinInput})
	if err != nil || len(weixinIDs) != 1 || weixinIDs[0] == 0 {
		t.Fatalf("cross-channel same ID = (%v,%v)", weixinIDs, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2 := testStore(t, path, 30*time.Minute)
	gotIdentity, err := s2.Identity(ctx)
	if err != nil || gotIdentity != storeID {
		t.Fatalf("restarted store identity = (%q,%v)", gotIdentity, err)
	}
	if cursor, err := s2.Cursor(ctx, "telegram", "test-bot"); err != nil || cursor != "101" {
		t.Fatalf("restarted Cursor() = (%q,%v)", cursor, err)
	}
	if err := s2.BindChannel(ctx, "telegram", "other-bot", "test-owner", false); err == nil {
		t.Fatal("account change bypassed explicit rebind")
	}
	if err := s2.BindChannel(ctx, "telegram", "test-bot", "other-owner", false); err == nil {
		t.Fatal("sender change bypassed explicit rebind")
	}
	if err := s2.CheckChannelBinding(ctx, "telegram", "other-bot", "other-owner", true); err != nil {
		t.Fatalf("dry-run rebind check: %v", err)
	}
	if err := s2.BindChannel(ctx, "telegram", "test-bot", "test-owner", false); err != nil {
		t.Fatalf("dry-run changed the binding: %v", err)
	}
	if err := s2.BindChannel(ctx, "telegram", "other-bot", "other-owner", true); err != nil {
		t.Fatalf("explicit rebind: %v", err)
	}
	if _, err := s2.AcceptBatch(ctx, "telegram", "other-bot", "102", []personal.Input{sourceInput("901", "old sender")}); err == nil {
		t.Fatal("old bound sender remained authorized")
	}
	got, err := s2.Task(ctx, task.ID)
	if err != nil || got == nil || got.Goal != "Compare options" || got.Context != "scope" || got.BudgetMS != int64((30*time.Minute)/time.Millisecond) {
		t.Fatalf("persisted Task() = (%+v,%v)", got, err)
	}
}

func TestStoreRefusesUnrecognizedPersonalSchemaWithoutDeletingIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old-personal.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE personal_state(id INTEGER PRIMARY KEY); INSERT INTO personal_state VALUES(1)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(path, time.Minute); err == nil {
		t.Fatal("unrecognized personal schema was accepted")
	}
	db, err = sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM personal_state`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("old schema was changed: count=%d err=%v", count, err)
	}
}

func TestTaskBudgetContinuesAcrossRestartAndCallbackAccounting(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "personal.db")
	s := testStore(t, path, 30*time.Minute)
	event := openUserEvent(t, s, 1, 101, "Build a report")
	task, firstRun := createTask(t, s, event, "create", "report", "Build a careful report", "Use public sources")
	if run, err := s.ClaimRun(ctx, personal.RunTask); err != nil || run != nil {
		t.Fatalf("claimed before source event completed: (%+v,%v)", run, err)
	}
	finishEvent(t, s, event, personal.TurnOutput{TaskID: task.ID}, nil)
	run, err := s.ClaimRun(ctx, personal.RunTask)
	if err != nil || run == nil || run.ID != firstRun.ID || run.RemainingMS != int64((30*time.Minute)/time.Millisecond) {
		t.Fatalf("ClaimRun() = (%+v,%v)", run, err)
	}
	if _, err := s.AccountRun(ctx, run.ID, 7*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AccountRun(ctx, run.ID, 4*time.Minute); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Task(ctx, task.ID); got.UsedMS != int64((7*time.Minute)/time.Millisecond) {
		t.Fatalf("absolute run accounting double charged: %+v", got)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = testStore(t, path, 30*time.Minute)
	if err := s.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := s.Task(ctx, task.ID)
	if err != nil || got.Status != personal.TaskQueued || got.UsedMS != int64((7*time.Minute)/time.Millisecond) || got.BudgetMS != int64((30*time.Minute)/time.Millisecond) {
		t.Fatalf("recovered task accounting = (%+v,%v)", got, err)
	}
	run, err = s.ClaimRun(ctx, personal.RunTask)
	if err != nil || run == nil || run.ID != firstRun.ID {
		t.Fatalf("reclaimed run = (%+v,%v)", run, err)
	}
	if _, err := s.AccountRun(ctx, run.ID, 8*time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishStage(ctx, run.ID, personal.StageResult{Summary: "First stage"}, ""); err != nil {
		t.Fatal(err)
	}
	got, err = s.Task(ctx, task.ID)
	if err != nil || got.Status != personal.TaskAwaitingReview || got.UsedMS != int64((8*time.Minute)/time.Millisecond) || got.Summary != "First stage" {
		t.Fatalf("finished stage task = (%+v,%v)", got, err)
	}
	callback, err := s.ClaimEvent(ctx)
	if err != nil || callback == nil || callback.Kind != personal.EventTask || callback.RunID != run.ID {
		t.Fatalf("task callback = (%+v,%v)", callback, err)
	}
	if err := s.AccountEvent(ctx, callback.ID, 2*time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := s.AccountEvent(ctx, callback.ID, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = testStore(t, path, 30*time.Minute)
	if err := s.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	callback, err = s.ClaimEvent(ctx)
	if err != nil || callback == nil || callback.Kind != personal.EventTask {
		t.Fatalf("recovered callback = (%+v,%v)", callback, err)
	}
	if err := s.AccountEvent(ctx, callback.ID, time.Minute); err != nil {
		t.Fatal(err)
	}
	continued, nextRun, err := s.ContinueTask(ctx, callback.ID, "continue", task.ID, 1, "Check two sources", false)
	if err != nil {
		t.Fatal(err)
	}
	if continued.Goal != task.Goal || continued.Context != task.Context || continued.BudgetMS != task.BudgetMS || continued.UsedMS != int64((11*time.Minute)/time.Millisecond) {
		t.Fatalf("continue reset or changed task: %+v", continued)
	}
	var frozen personal.TaskInput
	if err := json.Unmarshal([]byte(nextRun.Input), &frozen); err != nil {
		t.Fatal(err)
	}
	if frozen.Goal != task.Goal || frozen.Context != task.Context || frozen.Step != "Check two sources" || frozen.Previous == "" {
		t.Fatalf("continued input did not freeze current checkpoint: %+v", frozen)
	}
	finishEvent(t, s, *callback, personal.TurnOutput{TaskID: task.ID}, nil)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = testStore(t, path, 30*time.Minute)
	if err := s.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	got, err = s.Task(ctx, task.ID)
	if err != nil || got.Status != personal.TaskQueued || got.UsedMS != int64((11*time.Minute)/time.Millisecond) || got.BudgetMS != int64((30*time.Minute)/time.Millisecond) {
		t.Fatalf("continued task changed budget across restart: (%+v,%v)", got, err)
	}
	runs, err := s.Runs(ctx, task.ID, 10)
	if err != nil || len(runs) != 2 || runs[0].Result == "" || runs[1].Status != personal.RunQueued {
		t.Fatalf("persisted stage/run history = (%+v,%v)", runs, err)
	}
	claimed, err := s.ClaimRun(ctx, personal.RunTask)
	if err != nil || claimed == nil || claimed.ID != nextRun.ID || claimed.RemainingMS != int64((19*time.Minute)/time.Millisecond) {
		t.Fatalf("remaining budget at claim = (%+v,%v)", claimed, err)
	}
}

func TestCallbackAndRecoveryStopRunsAtCumulativeBudget(t *testing.T) {
	ctx := context.Background()
	t.Run("callback accounting cancels continuation", func(t *testing.T) {
		s := testStore(t, ":memory:", time.Minute)
		event := openUserEvent(t, s, 1, 111, "budget callback")
		task, _ := createTask(t, s, event, "create", "budget", "goal", "context")
		finishEvent(t, s, event, personal.TurnOutput{}, nil)
		run, err := s.ClaimRun(ctx, personal.RunTask)
		if err != nil || run == nil {
			t.Fatalf("claim run = (%+v,%v)", run, err)
		}
		if err := s.FinishStage(ctx, run.ID, personal.StageResult{Summary: "checkpoint"}, ""); err != nil {
			t.Fatal(err)
		}
		callback, err := s.ClaimEvent(ctx)
		if err != nil || callback == nil {
			t.Fatalf("claim callback = (%+v,%v)", callback, err)
		}
		_, nextRun, err := s.ContinueTask(ctx, callback.ID, "continue", task.ID, 1, "one more step", false)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := s.Run(ctx, nextRun.ID); got.Status != personal.RunQueued {
			t.Fatalf("continuation was not queued: %+v", got)
		}
		if err := s.AccountEvent(ctx, callback.ID, time.Minute); err != nil {
			t.Fatal(err)
		}
		gotTask, _ := s.Task(ctx, task.ID)
		gotRun, _ := s.Run(ctx, nextRun.ID)
		if gotTask.Status != personal.TaskWaitingBudget || gotTask.UsedMS != gotTask.BudgetMS || gotRun.Status != personal.RunCancelled {
			t.Fatalf("budget exhaustion left continuation runnable: task=%+v run=%+v", gotTask, gotRun)
		}
		if claimed, err := s.ClaimRun(ctx, personal.RunTask); err != nil || claimed != nil {
			t.Fatalf("exhausted run was claimed: (%+v,%v)", claimed, err)
		}
		finishEvent(t, s, *callback, personal.TurnOutput{TaskID: task.ID, Text: "budget exhausted"}, []string{"budget exhausted"})
		if delivery, err := s.ClaimDelivery(ctx); err != nil || delivery == nil || delivery.Text != "budget exhausted" {
			t.Fatalf("callback could not notify budget state: (%+v,%v)", delivery, err)
		}
	})

	t.Run("recovery records exhausted interrupted stage once", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "personal.db")
		s := testStore(t, path, time.Minute)
		event := openUserEvent(t, s, 1, 121, "recover budget")
		task, _ := createTask(t, s, event, "create", "recover", "goal", "context")
		finishEvent(t, s, event, personal.TurnOutput{}, nil)
		first, err := s.ClaimRun(ctx, personal.RunTask)
		if err != nil || first == nil {
			t.Fatalf("first run = (%+v,%v)", first, err)
		}
		if _, err := s.AccountRun(ctx, first.ID, 10*time.Second); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishStage(ctx, first.ID, personal.StageResult{Summary: "saved stage one"}, ""); err != nil {
			t.Fatal(err)
		}
		callback, err := s.ClaimEvent(ctx)
		if err != nil || callback == nil {
			t.Fatalf("first callback = (%+v,%v)", callback, err)
		}
		_, second, err := s.ContinueTask(ctx, callback.ID, "continue", task.ID, 1, "stage two", false)
		if err != nil {
			t.Fatal(err)
		}
		finishEvent(t, s, *callback, personal.TurnOutput{TaskID: task.ID}, nil)
		claimed, err := s.ClaimRun(ctx, personal.RunTask)
		if err != nil || claimed == nil || claimed.ID != second.ID {
			t.Fatalf("second run = (%+v,%v)", claimed, err)
		}
		if _, err := s.AccountRun(ctx, second.ID, 50*time.Second); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s = testStore(t, path, time.Minute)
		if err := s.Recover(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.Recover(ctx); err != nil {
			t.Fatal(err)
		}
		gotTask, err := s.Task(ctx, task.ID)
		if err != nil || gotTask.Status != personal.TaskWaitingBudget || gotTask.UsedMS != gotTask.BudgetMS || gotTask.Summary != "saved stage one" {
			t.Fatalf("recovered exhausted task = (%+v,%v)", gotTask, err)
		}
		gotRun, err := s.Run(ctx, second.ID)
		if err != nil || gotRun.Status != personal.RunFailed || gotRun.ElapsedMS != int64((50*time.Second)/time.Millisecond) || gotRun.Error == "" {
			t.Fatalf("recovered exhausted run = (%+v,%v)", gotRun, err)
		}
		var callbacks int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM personal_events WHERE run_id=?`, second.ID).Scan(&callbacks); err != nil || callbacks != 1 {
			t.Fatalf("recovery callback count = (%d,%v)", callbacks, err)
		}
		if claimed, err := s.ClaimRun(ctx, personal.RunTask); err != nil || claimed != nil {
			t.Fatalf("exhausted recovered stage was queued: (%+v,%v)", claimed, err)
		}
		recoveredCallback, err := s.ClaimEvent(ctx)
		if err != nil || recoveredCallback == nil || recoveredCallback.RunID != second.ID {
			t.Fatalf("recovery callback = (%+v,%v)", recoveredCallback, err)
		}
		runs, err := s.Runs(ctx, task.ID, 10)
		if err != nil || len(runs) != 2 || runs[0].Result == "" {
			t.Fatalf("prior stage was lost: (%+v,%v)", runs, err)
		}
	})
}

func TestBudgetExtensionRequiresExplicitUserContinuation(t *testing.T) {
	ctx := context.Background()
	s := testStore(t, ":memory:", time.Minute)
	event := openUserEvent(t, s, 1, 131, "budget extension")
	task, _ := createTask(t, s, event, "create", "budget", "fixed goal", "fixed context")
	finishEvent(t, s, event, personal.TurnOutput{}, nil)
	run, err := s.ClaimRun(ctx, personal.RunTask)
	if err != nil || run == nil {
		t.Fatalf("claim = (%+v,%v)", run, err)
	}
	if _, err := s.AccountRun(ctx, run.ID, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishStage(ctx, run.ID, personal.StageResult{Summary: "partial"}, ""); err != nil {
		t.Fatal(err)
	}
	callback, err := s.ClaimEvent(ctx)
	if err != nil || callback == nil {
		t.Fatalf("callback = (%+v,%v)", callback, err)
	}
	state, err := s.TaskCallbackState(ctx, callback.ID)
	if err != nil || state != personal.TaskCallbackCurrent {
		t.Fatalf("budget-waiting callback state = (%q,%v), want current", state, err)
	}
	if _, _, err := s.ContinueTask(ctx, callback.ID, "automatic-extension", task.ID, 1, "next", false); err == nil || errors.Is(err, personal.ErrStaleTaskCallback) {
		t.Fatal("task callback continued a budget-waiting task")
	}
	finishEvent(t, s, *callback, personal.TurnOutput{TaskID: task.ID, Text: "budget exhausted"}, []string{"budget exhausted"})
	if delivery, err := s.ClaimDelivery(ctx); err != nil || delivery == nil || delivery.Text != "budget exhausted" {
		t.Fatalf("budget-waiting callback could not notify: (%+v,%v)", delivery, err)
	}
	user := openUserEvent(t, s, 2, 132, "continue with another grant")
	continued, next, err := s.ContinueTask(ctx, user.ID, "extend", task.ID, 1, "next", true)
	if err != nil {
		t.Fatal(err)
	}
	if continued.BudgetMS != 2*int64(time.Minute/time.Millisecond) || continued.UsedMS != int64(time.Minute/time.Millisecond) ||
		continued.Goal != task.Goal || continued.Context != task.Context || remainingMS(continued.BudgetMS, continued.UsedMS) != int64(time.Minute/time.Millisecond) {
		t.Fatalf("explicit extension reset or changed the task: task=%+v run=%+v", continued, next)
	}
	finishEvent(t, s, user, personal.TurnOutput{}, nil)
}

func TestTaskCallbackAuthorityRevisionCancelAndExplicitContinue(t *testing.T) {
	ctx := context.Background()
	s := testStore(t, ":memory:", 30*time.Minute)
	event := openUserEvent(t, s, 1, 201, "Create two related tasks")
	taskA, _ := createTask(t, s, event, "a", "alpha", "Goal A", "Context A")
	taskB, _ := createTask(t, s, event, "b", "beta", "Goal B", "Context B")
	finishEvent(t, s, event, personal.TurnOutput{}, nil)
	runA, err := s.ClaimRun(ctx, personal.RunTask)
	if err != nil || runA == nil || runA.TaskID != taskA.ID {
		t.Fatalf("run A = (%+v,%v)", runA, err)
	}
	runB, err := s.ClaimRun(ctx, personal.RunTask)
	if err != nil || runB == nil || runB.TaskID != taskB.ID {
		t.Fatalf("run B = (%+v,%v)", runB, err)
	}
	if err := s.FinishStage(ctx, runA.ID, personal.StageResult{Summary: "A result"}, ""); err != nil {
		t.Fatal(err)
	}
	callbackA, err := s.ClaimEvent(ctx)
	if err != nil || callbackA == nil || callbackA.TaskID != taskA.ID {
		t.Fatalf("callback A = (%+v,%v)", callbackA, err)
	}
	if _, _, err := s.ContinueTask(ctx, callbackA.ID, "wrong-task", taskB.ID, 1, "change B", false); err == nil || errors.Is(err, personal.ErrStaleTaskCallback) {
		t.Fatal("callback changed another task")
	}
	if _, _, err := s.ReviseTask(ctx, callbackA.ID, "revise", taskB.ID, 1, personal.TaskInput{Goal: "arbitrary", Context: ""}); err == nil {
		t.Fatal("callback revised a task goal")
	}
	if _, err := s.SettleTask(ctx, callbackA.ID, taskB.ID, 1, testTaskSettlement(personal.TaskCompleted, "wrong")); err == nil {
		t.Fatal("callback settled another task")
	}
	userRevision := openUserEvent(t, s, 2, 202, "Revise alpha")
	updated, revisedRun, err := s.ReviseTask(ctx, userRevision.ID, "revise-a", taskA.ID, 1, personal.TaskInput{Goal: "Goal A v2", Context: "Context A v2"})
	if err != nil || updated.Revision != 2 || revisedRun.Status != personal.RunQueued {
		t.Fatalf("ReviseTask() = (%+v,%+v,%v)", updated, revisedRun, err)
	}
	if _, _, err := s.ContinueTask(ctx, callbackA.ID, "late", taskA.ID, 1, "old callback", false); err == nil {
		t.Fatal("stale callback continued a superseded revision")
	}
	finishEvent(t, s, userRevision, personal.TurnOutput{}, nil)
	if err := s.FinishStage(ctx, runA.ID, personal.StageResult{Summary: "late old result"}, ""); err != nil {
		t.Fatal(err)
	}
	gotA, _ := s.Task(ctx, taskA.ID)
	if gotA.Revision != 2 || gotA.Goal != "Goal A v2" || gotA.Status != personal.TaskQueued {
		t.Fatalf("late completion revived old task: %+v", gotA)
	}
	activeRevisionRun, err := s.ClaimRun(ctx, personal.RunTask)
	if err != nil || activeRevisionRun == nil || activeRevisionRun.TaskID != taskA.ID || activeRevisionRun.Revision != 2 {
		t.Fatalf("revision 2 run claim = (%+v,%v)", activeRevisionRun, err)
	}
	activeRevisionEvent := openUserEvent(t, s, 3, 203, "Revise alpha again")
	updatedAgain, revisedAgain, err := s.ReviseTask(ctx, activeRevisionEvent.ID, "revise-a-again", taskA.ID, 2,
		personal.TaskInput{Goal: "Goal A v3", Context: "Context A v3"})
	if err != nil || updatedAgain.Revision != 3 || revisedAgain.Status != personal.RunQueued {
		t.Fatalf("second revision = (%+v,%+v,%v)", updatedAgain, revisedAgain, err)
	}
	if err := s.FinishStage(ctx, activeRevisionRun.ID, personal.StageResult{Summary: "late revision 2 result"}, ""); err != nil {
		t.Fatal(err)
	}
	gotA, _ = s.Task(ctx, taskA.ID)
	if gotA.Revision != 3 || gotA.Goal != "Goal A v3" || gotA.Status != personal.TaskQueued {
		t.Fatalf("running old revision overwrote new one: %+v", gotA)
	}
	finishEvent(t, s, activeRevisionEvent, personal.TurnOutput{}, nil)
	if err := s.FinishStage(ctx, runB.ID, personal.StageResult{Summary: "B result"}, ""); err != nil {
		t.Fatal(err)
	}
	finishEvent(t, s, *callbackA, personal.TurnOutput{}, nil)
	callbackB, err := s.ClaimEvent(ctx)
	if err != nil || callbackB == nil || callbackB.TaskID != taskB.ID {
		t.Fatalf("callback B = (%+v,%v)", callbackB, err)
	}
	if _, err := s.SettleTask(ctx, callbackB.ID, taskA.ID, 3, testTaskSettlement(personal.TaskCompleted, "wrong")); err == nil {
		t.Fatal("callback B settled task A")
	}
	if _, err := s.SettleTask(ctx, callbackB.ID, taskB.ID, 1, testTaskSettlement(personal.TaskCompleted, "B done")); err != nil {
		t.Fatal(err)
	}
	finishEvent(t, s, *callbackB, personal.TurnOutput{}, nil)
	active, err := s.ClaimRun(ctx, personal.RunTask)
	if err != nil || active == nil || active.TaskID != taskA.ID || active.Revision != 3 {
		t.Fatalf("revised run claim = (%+v,%v)", active, err)
	}
	cancelEvent := openUserEvent(t, s, 4, 204, "Cancel alpha")
	cancelled, err := s.CancelTask(ctx, cancelEvent.ID, taskA.ID, 3)
	if err != nil || cancelled.Status != personal.TaskCancelled {
		t.Fatalf("CancelTask() = (%+v,%v)", cancelled, err)
	}
	if err := s.FinishStage(ctx, active.ID, personal.StageResult{Summary: "late"}, ""); err != nil {
		t.Fatal(err)
	}
	gotA, _ = s.Task(ctx, taskA.ID)
	if gotA.Status != personal.TaskCancelled {
		t.Fatalf("late result revived cancellation: %+v", gotA)
	}
	finishEvent(t, s, cancelEvent, personal.TurnOutput{}, nil)
	continueEvent := openUserEvent(t, s, 5, 205, "Continue alpha")
	continued, run, err := s.ContinueTask(ctx, continueEvent.ID, "continue-after-cancel", taskA.ID, 3, "resume same goal", false)
	if err != nil || continued.Status != personal.TaskQueued || continued.Goal != "Goal A v3" || run.Revision != 3 {
		t.Fatalf("explicit continue after cancel = (%+v,%+v,%v)", continued, run, err)
	}
	finishEvent(t, s, continueEvent, personal.TurnOutput{}, nil)
}

func TestMemoryProvenanceCASForgetReplayAndQuietReview(t *testing.T) {
	ctx := context.Background()
	s := testStore(t, ":memory:", 30*time.Minute)
	firstText := "I prefer concise summaries in Chinese."
	first := openUserEvent(t, s, 1, 301, firstText)
	finishEvent(t, s, first, personal.TurnOutput{Silent: true}, nil)
	if id := acceptInput(t, s, "1", sourceInput("301", "duplicate payload")); id != 0 {
		t.Fatalf("duplicate source created event %d", id)
	}
	var reviews int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM personal_runs WHERE event_id=? AND kind='memory_review'`, first.ID).Scan(&reviews); err != nil || reviews != 1 {
		t.Fatalf("review dedup count = (%d,%v)", reviews, err)
	}
	reviewRun, err := s.ClaimRun(ctx, personal.RunMemoryReview)
	if err != nil || reviewRun == nil || reviewRun.Kind != personal.RunMemoryReview {
		t.Fatalf("memory review claim = (%+v,%v)", reviewRun, err)
	}
	input, err := s.MemoryReviewInput(ctx, reviewRun.ID)
	if err != nil || input.Event.Text != firstText {
		t.Fatalf("review source = (%+v,%v)", input, err)
	}
	change := personal.MemoryChange{Operation: "put", Key: "style.summary", Value: "concise summaries", ExpectedVersion: 0, Evidence: firstText}
	if err := s.FinishMemoryReview(ctx, reviewRun.ID, personal.MemoryReview{Changes: []personal.MemoryChange{change}}, ""); err != nil {
		t.Fatal(err)
	}
	memory, err := s.Memory(ctx, "style.summary")
	if err != nil || memory == nil || memory.Version != 1 || memory.SourceEventID != first.ID || memory.Value != "concise summaries" {
		t.Fatalf("automatically saved memory = (%+v,%v)", memory, err)
	}
	if callback, err := s.ClaimEvent(ctx); err != nil || callback != nil {
		t.Fatalf("successful review notified user: (%+v,%v)", callback, err)
	}
	if delivery, err := s.ClaimDelivery(ctx); err != nil || delivery != nil {
		t.Fatalf("silent event created delivery: (%+v,%v)", delivery, err)
	}
	materialInput := sourceInput("303", "a forwarded article")
	materialInput.Material = true
	material := acceptInput(t, s, "2", materialInput)
	materialEvent, err := s.ClaimEvent(ctx)
	if err != nil || materialEvent == nil || materialEvent.ID != material {
		t.Fatalf("material event = (%+v,%v)", materialEvent, err)
	}
	finishEvent(t, s, *materialEvent, personal.TurnOutput{Silent: true}, nil)
	var materialReviews int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM personal_runs WHERE event_id=? AND kind='memory_review'`, material).Scan(&materialReviews); err != nil || materialReviews != 0 {
		t.Fatalf("material review count = (%d,%v)", materialReviews, err)
	}
	var role string
	if err := s.db.QueryRowContext(ctx, `SELECT role FROM personal_history WHERE event_id=?`, material).Scan(&role); err != nil || role != "material" {
		t.Fatalf("material history role = (%q,%v)", role, err)
	}

	secondText := "I prefer brief reports from now on."
	second := openUserEvent(t, s, 3, 304, secondText)
	putOne := personal.MemoryChange{Operation: "put", Key: "style.summary", Value: "brief reports", ExpectedVersion: 1, Evidence: secondText}
	putTwo := personal.MemoryChange{Operation: "put", Key: "style.summary", Value: "short reports", ExpectedVersion: 1, Evidence: secondText}
	if memory, err := s.WriteMemory(ctx, second.ID, "put-one", putOne); err != nil || memory.Version != 2 || memory.Value != "brief reports" {
		t.Fatalf("synchronous write = (%+v,%v)", memory, err)
	}
	if _, err := s.WriteMemory(ctx, second.ID, "put-two", putTwo); err == nil {
		t.Fatal("stale expected version was accepted")
	}
	finishEvent(t, s, second, personal.TurnOutput{Silent: true}, nil)
	secondReview, err := s.ClaimRun(ctx, personal.RunMemoryReview)
	if err != nil || secondReview == nil || secondReview.Kind != personal.RunMemoryReview {
		t.Fatalf("second automatic review = (%+v,%v)", secondReview, err)
	}
	if err := s.FinishMemoryReview(ctx, secondReview.ID, personal.MemoryReview{}, ""); err != nil {
		t.Fatal(err)
	}

	forgetText := "Forget style.summary; I no longer want that preference stored."
	forgetEvent := openUserEvent(t, s, 4, 305, forgetText)
	forget := personal.MemoryChange{Operation: "forget", Key: "style.summary", ExpectedVersion: 2, Evidence: forgetText}
	forgotten, err := s.WriteMemory(ctx, forgetEvent.ID, "forget", forget)
	if err != nil || !forgotten.Deleted || forgotten.Version != 3 || forgotten.SourceEventID != forgetEvent.ID {
		t.Fatalf("forgot memory = (%+v,%v)", forgotten, err)
	}
	finishEvent(t, s, forgetEvent, personal.TurnOutput{Silent: true}, nil)
	if replay, err := s.WriteMemory(ctx, forgetEvent.ID, "forget", forget); err != nil || replay != forgotten {
		t.Fatalf("forget replay = (%+v,%v), want %+v", replay, err, forgotten)
	}
	forgetReview, err := s.ClaimRun(ctx, personal.RunMemoryReview)
	if err != nil || forgetReview == nil || forgetReview.Kind != personal.RunMemoryReview {
		t.Fatalf("forget review = (%+v,%v)", forgetReview, err)
	}
	input, err = s.MemoryReviewInput(ctx, forgetReview.ID)
	if err != nil {
		t.Fatal(err)
	}
	foundTombstone := false
	for _, item := range input.Memories {
		if item.Key == "style.summary" && item.Deleted && item.Version == 3 {
			foundTombstone = true
		}
	}
	if !foundTombstone {
		t.Fatalf("review omitted tombstone: %+v", input.Memories)
	}
	// An automatic review of the same source cannot undo its explicit forget.
	staleReviewPut := personal.MemoryChange{Operation: "put", Key: "style.summary", Value: "old preference", ExpectedVersion: 2, Evidence: forgetText}
	if err := s.FinishMemoryReview(ctx, forgetReview.ID, personal.MemoryReview{Changes: []personal.MemoryChange{staleReviewPut}}, ""); err != nil {
		t.Fatal(err)
	}
	memory, _ = s.Memory(ctx, "style.summary")
	if !memory.Deleted || memory.Version != 3 {
		t.Fatalf("review resurrected same-event forget: %+v", memory)
	}
	active, err := s.Memories(ctx, "style.summary", 10)
	if err != nil || len(active) != 0 {
		t.Fatalf("search returned forgotten memory: (%+v,%v)", active, err)
	}
	history, err := s.MemoryHistory(ctx, "style.summary", 10)
	if err != nil || len(history) != 3 || !history[len(history)-1].Deleted {
		t.Fatalf("memory version history = (%+v,%v)", history, err)
	}

	if _, err := s.WriteMemory(ctx, first.ID, "late-write", change); err == nil {
		t.Fatal("new write from a completed source was accepted")
	}
	if replay, err := s.WriteMemory(ctx, second.ID, "put-one", putOne); err != nil || replay.Version != 2 || replay.Value != "brief reports" {
		t.Fatalf("old successful replay = (%+v,%v)", replay, err)
	}
	memory, _ = s.Memory(ctx, "style.summary")
	if !memory.Deleted || memory.Version != 3 {
		t.Fatalf("old replay resurrected tombstone: %+v", memory)
	}
}

func TestFourConcurrentTaskClaimsAndSingleRunPerTask(t *testing.T) {
	ctx := context.Background()
	s := testStore(t, ":memory:", 30*time.Minute)
	var tasks []personal.Task
	var runs []personal.Run
	for i := int64(1); i <= 5; i++ {
		event := openUserEvent(t, s, i, 400+i, fmt.Sprintf("task %d", i))
		task, run := createTask(t, s, event, fmt.Sprintf("create-%d", i), fmt.Sprintf("task-%d", i), fmt.Sprintf("goal-%d", i), "")
		finishEvent(t, s, event, personal.TurnOutput{}, nil)
		tasks, runs = append(tasks, task), append(runs, run)
	}
	// Add an extra queued run for task 1; its active run must keep it unclaimable.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO personal_runs(task_id,revision,event_id,kind,input,status,created_at) VALUES(?,?,?,'task',?,'queued',?)`,
		tasks[0].ID, tasks[0].Revision, runs[0].EventID, runs[0].Input, timestamp(time.Now())); err != nil {
		t.Fatal(err)
	}
	claimed := make(chan *personal.Run, 4)
	errs := make(chan error, 4)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			run, err := s.ClaimRun(ctx, personal.RunTask)
			claimed <- run
			errs <- err
		}()
	}
	wg.Wait()
	close(claimed)
	close(errs)
	seen := map[int64]bool{}
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	for run := range claimed {
		if run == nil {
			t.Fatal("one of four concurrent claimers found no work")
		}
		if seen[run.TaskID] {
			t.Fatalf("two claimers selected task %d", run.TaskID)
		}
		seen[run.TaskID] = true
	}
	if len(seen) != 4 {
		t.Fatalf("claimed task count = %d, want 4", len(seen))
	}
	// The fifth task remains available; after it is claimed, task 1's duplicate is blocked.
	if run, err := s.ClaimRun(ctx, personal.RunTask); err != nil || run == nil || run.TaskID != tasks[4].ID {
		t.Fatalf("fifth task claim = (%+v,%v)", run, err)
	}
	if run, err := s.ClaimRun(ctx, personal.RunTask); err != nil || run != nil {
		t.Fatalf("duplicate run claimed while task 1 active: (%+v,%v)", run, err)
	}
}

func TestOutboxOrderReceiptsReplyLinkingAndUnknownRecovery(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "personal.db")
	s := testStore(t, path, 30*time.Minute)
	event := openUserEvent(t, s, 1, 501, "Please research this")
	task, _ := createTask(t, s, event, "create", "research", "Research this", "")
	finishEvent(t, s, event, personal.TurnOutput{TaskID: task.ID, Text: "first answer second answer third answer"}, []string{"first", "second", "third"})
	history, err := s.History(ctx, event.ID+1, 10)
	if err != nil || len(history) != 2 || history[0].TaskID != task.ID || history[1].TaskID != task.ID {
		t.Fatalf("history task association = (%+v,%v)", history, err)
	}
	first, err := s.ClaimDelivery(ctx)
	if err != nil || first == nil || first.Text != "first" || first.Attempts != 1 || first.TaskID != task.ID {
		t.Fatalf("first delivery = (%+v,%v)", first, err)
	}
	firstReceipt := channel.Receipt{Channel: "telegram", Account: "test-bot", Conversation: "test-owner", MessageID: "9001"}
	if err := s.UpdateDelivery(ctx, first.ID, "sent", firstReceipt, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateDelivery(ctx, first.ID, "sent", firstReceipt, "", time.Time{}); err != nil {
		t.Fatalf("same sent receipt retry: %v", err)
	}
	second, err := s.ClaimDelivery(ctx)
	if err != nil || second == nil || second.Text != "second" {
		t.Fatalf("second delivery = (%+v,%v)", second, err)
	}
	if err := s.UpdateDelivery(ctx, second.ID, "uncertain", channel.Receipt{Channel: "telegram", Account: "test-bot", Conversation: "test-owner"}, "response lost", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	third, err := s.ClaimDelivery(ctx)
	if err != nil || third != nil {
		t.Fatalf("third chunk was claimable after uncertain second: (%+v,%v)", third, err)
	}
	var thirdStatus string
	if err := s.db.QueryRowContext(ctx, `SELECT status FROM personal_outbox WHERE event_id=? AND text='third'`, event.ID).Scan(&thirdStatus); err != nil || thirdStatus != "suppressed" {
		t.Fatalf("third chunk status = (%q,%v), want suppressed", thirdStatus, err)
	}

	byReceiptInput := sourceInput("502", "Reply to the first answer")
	byReceiptInput.ReplyToID = "9001"
	byReceipt := acceptInput(t, s, "2", byReceiptInput)
	replyEvent, err := s.ClaimEvent(ctx)
	if err != nil || replyEvent == nil || replyEvent.ID != byReceipt || replyEvent.TaskID != task.ID {
		t.Fatalf("receipt reply link = (%+v,%v)", replyEvent, err)
	}
	finishEvent(t, s, *replyEvent, personal.TurnOutput{}, nil)
	byInboundInput := sourceInput("503", "Reply to my source")
	byInboundInput.ReplyToID = "501"
	byInbound := acceptInput(t, s, "3", byInboundInput)
	inboundReply, err := s.ClaimEvent(ctx)
	if err != nil || inboundReply == nil || inboundReply.ID != byInbound || inboundReply.TaskID != task.ID {
		t.Fatalf("inbound reply link = (%+v,%v)", inboundReply, err)
	}
	finishEvent(t, s, *inboundReply, personal.TurnOutput{}, nil)

	unknown := openUserEvent(t, s, 4, 504, "unknown send")
	finishEvent(t, s, unknown, personal.TurnOutput{Text: "unknown"}, []string{"unknown"})
	delivery, err := s.ClaimDelivery(ctx)
	if err != nil || delivery == nil || delivery.Text != "unknown" {
		t.Fatalf("unknown delivery = (%+v,%v)", delivery, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = testStore(t, path, 30*time.Minute)
	if err := s.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	var recovered string
	if err := s.db.QueryRowContext(ctx, `SELECT status FROM personal_outbox WHERE id=?`, delivery.ID).Scan(&recovered); err != nil || recovered != "uncertain" {
		t.Fatalf("sending recovery = (%q,%v)", recovered, err)
	}
	if next, err := s.ClaimDelivery(ctx); err != nil || next != nil {
		t.Fatalf("uncertain delivery retried after recovery: (%+v,%v)", next, err)
	}
}

func TestMemoryValidationAndDuplicateCompletion(t *testing.T) {
	ctx := context.Background()
	s := testStore(t, ":memory:", time.Minute)
	event := openUserEvent(t, s, 1, 601, "I enjoy tea")
	if _, err := s.WriteMemory(ctx, event.ID, "bad", personal.MemoryChange{Operation: "put", Key: "Tea", Value: "tea", Evidence: "tea"}); err == nil {
		t.Fatal("noncanonical memory key accepted")
	}
	if _, err := s.WriteMemory(ctx, event.ID, "bad-evidence", personal.MemoryChange{Operation: "put", Key: "drink", Value: "tea", Evidence: "coffee"}); err == nil {
		t.Fatal("evidence not in source accepted")
	}
	finishEvent(t, s, event, personal.TurnOutput{Silent: true}, nil)
	if err := s.CompleteEvent(ctx, event.ID, personal.TurnOutput{}, nil); err == nil {
		t.Fatal("duplicate event completion accepted")
	}
}

func TestTaskInputAndBudgetValidation(t *testing.T) {
	s := testStore(t, ":memory:", time.Minute)
	event := openUserEvent(t, s, 1, 701, "task")
	if _, _, err := s.CreateTask(context.Background(), event.ID, "x", "", personal.TaskInput{Goal: "goal"}); err == nil {
		t.Fatal("empty task title accepted")
	}
	if _, _, err := s.CreateTask(context.Background(), event.ID, "x", "title", personal.TaskInput{Goal: string(make([]rune, personal.MaxTaskChars+1))}); err == nil {
		t.Fatal("oversized task goal accepted")
	}
	if _, err := NewStore(":memory:", 0); err == nil {
		t.Fatal("zero task budget accepted")
	}
}

func TestMutationRequestKeysAreIdempotentPerSourceEvent(t *testing.T) {
	ctx := context.Background()
	s := testStore(t, ":memory:", time.Minute)
	event := openUserEvent(t, s, 1, 702, "I prefer tea and short answers")
	input := personal.TaskInput{Goal: "Prepare a summary", Context: "Keep it short"}
	task1, run1, err := s.CreateTask(ctx, event.ID, "create-key", "summary", input)
	if err != nil {
		t.Fatal(err)
	}
	task2, run2, err := s.CreateTask(ctx, event.ID, "create-key", "summary", input)
	if err != nil || task2.ID != task1.ID || run2.ID != run1.ID {
		t.Fatalf("duplicate create = (%+v,%+v,%v)", task2, run2, err)
	}
	if _, _, err := s.CreateTask(ctx, event.ID, "create-key", "different", input); err == nil {
		t.Fatal("request key reused for different create input")
	}

	revisedInput := personal.TaskInput{Goal: "Prepare a concise summary", Context: "Keep it short"}
	revision1, revisionRun1, err := s.ReviseTask(ctx, event.ID, "revise-key", task1.ID, 1, revisedInput)
	if err != nil {
		t.Fatal(err)
	}
	revision2, revisionRun2, err := s.ReviseTask(ctx, event.ID, "revise-key", task1.ID, 1, revisedInput)
	if err != nil || revision2.Revision != revision1.Revision || revisionRun2.ID != revisionRun1.ID {
		t.Fatalf("duplicate revision = (%+v,%+v,%v)", revision2, revisionRun2, err)
	}
	if revision2.Revision != 2 {
		t.Fatalf("revision dedup incremented twice: %+v", revision2)
	}

	change := personal.MemoryChange{Operation: "put", Key: "drink.favorite", Value: "tea", ExpectedVersion: 0, Evidence: "I prefer tea"}
	memory1, err := s.WriteMemory(ctx, event.ID, "memory-key", change)
	if err != nil {
		t.Fatal(err)
	}
	memory2, err := s.WriteMemory(ctx, event.ID, "memory-key", change)
	if err != nil || memory2 != memory1 {
		t.Fatalf("duplicate memory request = (%+v,%v)", memory2, err)
	}
	if _, err := s.WriteMemory(ctx, event.ID, "memory-key", personal.MemoryChange{Operation: "forget", Key: change.Key, ExpectedVersion: 1}); err == nil {
		t.Fatal("memory request key reused for different operation")
	}
	finishEvent(t, s, event, personal.TurnOutput{}, nil)
	var taskCount, memoryCount int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM personal_tasks`).Scan(&taskCount); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM personal_requests WHERE memory_history_id IS NOT NULL`).Scan(&memoryCount); err != nil {
		t.Fatal(err)
	}
	if taskCount != 1 || memoryCount != 1 {
		t.Fatalf("deduplicated records: tasks=%d memory-requests=%d", taskCount, memoryCount)
	}
}

func TestCancelTaskIdempotenceAndLateStageNoop(t *testing.T) {
	ctx := context.Background()
	s := testStore(t, ":memory:", time.Minute)
	event := openUserEvent(t, s, 1, 801, "cancel test")
	task, run := createTask(t, s, event, "create", "cancel", "goal", "")
	finishEvent(t, s, event, personal.TurnOutput{}, nil)
	claimed, err := s.ClaimRun(ctx, personal.RunTask)
	if err != nil || claimed == nil || claimed.ID != run.ID {
		t.Fatalf("claim = (%+v,%v)", claimed, err)
	}
	if err := s.FinishStage(ctx, run.ID, personal.StageResult{Summary: "ready for callback"}, ""); err != nil {
		t.Fatal(err)
	}
	callback, err := s.ClaimEvent(ctx)
	if err != nil || callback == nil || callback.Kind != personal.EventTask {
		t.Fatalf("callback = (%+v,%v)", callback, err)
	}
	cancelEvent := openUserEvent(t, s, 2, 802, "cancel while callback is running")
	first, err := s.CancelTask(ctx, cancelEvent.ID, task.ID, 1)
	if err != nil || first.Status != personal.TaskCancelled {
		t.Fatalf("cancel = (%+v,%v)", first, err)
	}
	second, err := s.CancelTask(ctx, cancelEvent.ID, task.ID, 1)
	if err != nil || second.Status != personal.TaskCancelled {
		t.Fatalf("repeat cancel = (%+v,%v)", second, err)
	}
	if err := s.FinishStage(ctx, run.ID, personal.StageResult{Summary: "late"}, ""); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Task(ctx, task.ID)
	if got.Status != personal.TaskCancelled || got.Summary != "ready for callback" {
		t.Fatalf("late completion changed cancelled task: %+v", got)
	}
	finishEvent(t, s, cancelEvent, personal.TurnOutput{}, nil)
	if err := s.CompleteEvent(ctx, callback.ID, personal.TurnOutput{TaskID: task.ID, Text: "stale callback"}, []string{"stale callback"}); err != nil {
		t.Fatal(err)
	}
	var outboxCount int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM personal_outbox WHERE event_id=?`, callback.ID).Scan(&outboxCount); err != nil || outboxCount != 0 {
		t.Fatalf("cancelled callback enqueued stale reply: (%d,%v)", outboxCount, err)
	}
	continueEvent := openUserEvent(t, s, 3, 803, "explicitly continue cancelled task")
	continued, _, err := s.ContinueTask(ctx, continueEvent.ID, "continue", task.ID, 1, "resume", false)
	if err != nil || continued.Status != personal.TaskQueued {
		t.Fatalf("explicit continue after cancel = (%+v,%v)", continued, err)
	}
	finishEvent(t, s, continueEvent, personal.TurnOutput{}, nil)
}

func TestPersonalSchemaKeepsChannelTablesWithoutDerivedColumns(t *testing.T) {
	s := testStore(t, ":memory:", time.Minute)
	var tables int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name LIKE 'personal_%'`).Scan(&tables); err != nil || tables != 43 {
		t.Fatalf("personal tables = (%d,%v), want 43", tables, err)
	}
	for _, table := range []string{
		"personal_archive_documents", "personal_archive_versions", "personal_archive_requests", "personal_archive_work",
		"personal_sandbox_artifacts", "personal_sandbox_bindings", "personal_sandbox_dependencies",
		"personal_delegation_bindings", "personal_delegation_preview_requests", "personal_delegation_preview_snapshots",
		"personal_delegation_preview_artifacts", "personal_file_delivery_plans", "personal_file_delivery_items",
	} {
		var exists int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&exists); err != nil || exists != 1 {
			t.Fatalf("table %s = (%d,%v), want present", table, exists, err)
		}
	}
	for _, field := range []struct{ table, column string }{
		{"personal_runs", "remaining_ms"},
		{"personal_history", "task_id"},
		{"personal_outbox", "task_id"},
	} {
		var columns int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name=?`, field.table, field.column).Scan(&columns); err != nil || columns != 0 {
			t.Fatalf("removed column %s.%s = (%d,%v)", field.table, field.column, columns, err)
		}
	}
}
