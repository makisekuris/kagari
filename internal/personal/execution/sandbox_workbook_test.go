package execution

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"kagari/internal/channel"
	"kagari/internal/personal"
	"kagari/internal/personal/internal/testkit"
	"kagari/internal/personal/service"
	"kagari/internal/sandbox"
)

const workbookMIME = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"

const deduplicateWorkbook = `from hashlib import sha256
from pathlib import Path
from openpyxl import load_workbook

book = load_workbook("input.xlsx")
sheet = book["Records"]
seen = set()
duplicates = []
for index, row in enumerate(sheet.values, 1):
    if index == 1:
        continue
    if row in seen:
        duplicates.append(index)
    seen.add(row)
for index in reversed(duplicates):
    sheet.delete_rows(index)
book.save("unique.xlsx")
data = Path("unique.xlsx").read_bytes()
print(len(data), sha256(data).hexdigest())
`

type sandboxFixture struct {
	files  map[string][]byte
	owners []string
	closes int
	onOpen func(context.Context) error
	run    func(context.Context, []string, string) (sandbox.Result, error)
	get    func(context.Context, string, io.Writer) error
}

func (*sandboxFixture) ImageReference() string { return "fixture-image" }

func (s *sandboxFixture) Open(ctx context.Context, owner string) (sandbox.Session, error) {
	s.owners = append(s.owners, owner)
	if s.onOpen != nil {
		if err := s.onOpen(ctx); err != nil {
			return nil, err
		}
	}
	s.files = make(map[string][]byte)
	return s, nil
}

func (s *sandboxFixture) Run(ctx context.Context, argv []string, cwd string) (sandbox.Result, error) {
	return s.run(ctx, argv, cwd)
}

func (s *sandboxFixture) Put(_ context.Context, path string, r io.Reader) error {
	data, err := io.ReadAll(r)
	if err == nil {
		s.files[path] = data
	}
	return err
}

func (s *sandboxFixture) Get(ctx context.Context, path string, w io.Writer) error {
	if s.get != nil {
		return s.get(ctx, path, w)
	}
	data, ok := s.files[path]
	if !ok {
		return os.ErrNotExist
	}
	_, err := w.Write(data)
	return err
}

func (s *sandboxFixture) Close(ctx context.Context) error {
	s.closes++
	s.files = nil
	return ctx.Err()
}

func TestTaskSandboxWorkbookDelivery(t *testing.T) {
	guest := &sandboxFixture{}
	original, err := os.ReadFile("testdata/duplicate-records.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	unique, err := os.ReadFile("testdata/unique-records.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	guest.run = func(_ context.Context, argv []string, cwd string) (sandbox.Result, error) {
		if !slices.Equal(argv, []string{"python3", "dedupe.py"}) || cwd != "." ||
			!bytes.Equal(guest.files["input.xlsx"], original) || string(guest.files["dedupe.py"]) != deduplicateWorkbook {
			return sandbox.Result{}, errors.New("expected selected workbook and script in the same private box")
		}
		guest.files["unique.xlsx"] = unique
		output := fmt.Sprintf("%d %x\n", len(unique), sha256.Sum256(unique))
		return sandbox.Result{Stdout: output, StdoutBytes: int64(len(output))}, nil
	}
	exerciseWorkbookTask(t, guest)
	if len(guest.owners) != 1 || !strings.Contains(guest.owners[0], "-rev-1-parent") || guest.closes != 1 || guest.files != nil {
		t.Fatalf("sandbox lifecycle owners=%v closes=%d", guest.owners, guest.closes)
	}
}

func TestBoxLiteWorkbookTask(t *testing.T) {
	image := os.Getenv("KAGARI_TEST_BOXLITE_IMAGE")
	if image == "" {
		t.Skip("set KAGARI_TEST_BOXLITE_IMAGE to a pinned image containing Python and openpyxl")
	}
	supervisor := os.Getenv("KAGARI_TEST_KAGARI_BINARY")
	if supervisor == "" {
		t.Fatal("KAGARI_TEST_KAGARI_BINARY must name the built kagari executable")
	}
	home := os.Getenv("KAGARI_TEST_BOXLITE_HOME")
	if home == "" {
		home = filepath.Join(t.TempDir(), "boxlite")
	}
	backend, err := sandbox.NewBoxLite(sandbox.Options{
		Owner: "workbook-task-test", Home: home, Binary: os.Getenv("KAGARI_TEST_BOXLITE_BINARY"),
		SupervisorBinary: supervisor, Image: image, MemoryMiB: 512, CommandTimeout: 3 * time.Minute, CleanupTimeout: 20 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := backend.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	})
	exerciseWorkbookTask(t, backend)
}

func exerciseWorkbookTask(t *testing.T, backend sandbox.Backend) {
	t.Helper()
	ctx := t.Context()
	store := testkit.Store(t, filepath.Join(t.TempDir(), "personal.db"), 5*time.Minute)
	original, err := os.ReadFile("testdata/duplicate-records.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	source, err := store.SaveAttachment(ctx, "Records.xlsx", workbookMIME, bytes.NewReader(original))
	if err != nil {
		t.Fatal(err)
	}
	const goal = "Remove exact duplicate rows, preserve row order and formulas, and send the workbook back."
	incoming := testkit.SourceInput("1", goal)
	incoming.Attachments = []channel.Attachment{source}
	inboundID := testkit.AcceptInput(t, store, "1", incoming)

	fixture := &testkit.ResponsesFixture{T: t, Responses: []testkit.Response{
		testkit.ResponseTool("import_attachment", map[string]string{"id": source.ID, "path": "input.xlsx"}, "import"),
		testkit.ResponseTool("write_sandbox_file", map[string]string{"path": "dedupe.py", "content": deduplicateWorkbook}, "script"),
		testkit.ResponseTool("run_command", map[string]any{"argv": []string{"python3", "dedupe.py"}}, "process"),
		testkit.ResponseTool("export_attachment", map[string]string{"path": "unique.xlsx", "name": "Records-unique.xlsx", "mime": workbookMIME}, "export"),
		testkit.ResponseTool("write_attachment", map[string]string{"name": "scratch.txt", "text": "unselected notes"}, "notes"),
		testkit.ResponseText("The deduplicated workbook is ready."),
	}}
	engine := testkit.ReadingEngine(fixture, nil)
	engine.Config.Agent.Timeout = 5 * time.Minute
	engine.Config.Agent.MaxIterations = 8
	workspace := t.TempDir()
	runCtx, stop := context.WithTimeout(ctx, 6*time.Minute)
	defer stop()
	client := &workbookChannel{files: store, stop: stop}
	var taskID int64
	var result personal.StageResult
	var callbackErr error
	runtime := &service.Runtime{
		Store: store, TaskConcurrency: 1, Execute: TaskExecutorWithSandbox(engine, store, workspace, SandboxOptions{Backend: backend}),
		Think: func(ctx context.Context, turn personal.TurnInput) (personal.TurnOutput, error) {
			switch turn.Event.Kind {
			case personal.EventUser:
				if turn.Event.ID != inboundID {
					return personal.TurnOutput{}, fmt.Errorf("unexpected inbound event %d", turn.Event.ID)
				}
				task, _, err := store.CreateTask(ctx, turn.Event.ID, "workbook", "Workbook", personal.TaskInput{Goal: turn.Event.Text, Attachments: turn.Event.Attachments})
				taskID = task.ID
				return personal.TurnOutput{TaskID: task.ID, Silent: true}, err
			case personal.EventTask:
				if turn.CurrentRun == nil || turn.Event.TaskID != taskID || turn.CurrentRun.ID != turn.Event.RunID {
					return personal.TurnOutput{}, errors.New("missing original task callback")
				}
				if err := json.Unmarshal([]byte(turn.CurrentRun.Result), &result); err != nil {
					callbackErr = err
					return personal.TurnOutput{}, err
				}
				if len(result.Attachments) != 2 || result.Attachments[0].Name != "Records-unique.xlsx" {
					callbackErr = fmt.Errorf("stage result=%+v, failure=%s", result, turn.CurrentRun.Error)
					return personal.TurnOutput{}, callbackErr
				}
				_, err := store.SettleTask(ctx, turn.Event.ID, taskID, turn.CurrentRun.Revision, personal.TaskSettlement{
					Status: personal.TaskCompleted, Summary: result.Summary, Delivery: personal.DeliveryDraft{Attachments: []string{result.Attachments[0].ID}},
				})
				callbackErr = err
				return personal.TurnOutput{TaskID: taskID}, err
			default:
				return personal.TurnOutput{}, fmt.Errorf("unexpected event %s", turn.Event.Kind)
			}
		},
		ReviewMemory: func(context.Context, personal.MemoryReviewInput) (personal.MemoryReview, error) {
			return personal.MemoryReview{}, nil
		},
		PresentReply: func(_ context.Context, _ personal.Event, draft string) (string, error) { return draft, nil },
		Prepare:      channel.PrepareText, Poll: client.Poll, Ready: client.Ready, Send: client.Send,
	}
	runtimeErr := runtime.Run(runCtx)
	if len(fixture.Requests) != 6 {
		t.Fatalf("model calls=%d stage=%v channel=%v runtime=%v", len(fixture.Requests), callbackErr, client.err, runtimeErr)
	}
	for i, call := range []string{"import", "script", "process", "export", "notes"} {
		if r := sandboxToolOutput(t, fixture.Requests[i+1], call); r.Error != "" {
			t.Fatalf("%s: %s", call, r.Error)
		}
	}
	if err := errors.Join(runtimeErr, callbackErr, client.err); err != nil {
		t.Fatal(err)
	}
	if client.calls != 1 || len(result.Attachments) != 2 || len(result.Files) != 0 {
		t.Fatalf("sends=%d stage files=%v attachments=%+v", client.calls, result.Files, result.Attachments)
	}

	entries, err := os.ReadDir(filepath.Join(workspace, "tasks", fmt.Sprint(taskID)))
	if err != nil || len(entries) != 0 {
		t.Fatalf("persistent workspace contains private files: entries=%v err=%v", entries, err)
	}
	file := result.Attachments[0]
	process := sandboxToolOutput(t, fixture.Requests[3], "process")
	export := sandboxToolOutput(t, fixture.Requests[4], "export")
	if process.Result == nil || process.ExitCode != 0 || export.Attachment == nil || *export.Attachment != file || file.ID == source.ID || file.Name != "Records-unique.xlsx" || file.MIME != workbookMIME {
		t.Fatalf("process=%+v export=%+v stage attachment=%+v", process.Result, export, file)
	}
	if client.file != file || client.file.ID == result.Attachments[1].ID {
		t.Fatalf("client received %+v, selected %+v", client.file, file)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(client.data))
	if int64(len(client.data)) != file.Size || digest != export.SHA256 || fmt.Sprintf("%d %s", len(client.data), digest) != strings.TrimSpace(process.Stdout) {
		t.Fatalf("delivery size/sha256 differs from guest: delivery=%d/%s command=%q export=%s", len(client.data), digest, process.Stdout, export.SHA256)
	}
	initial, err := readStoredFile(ctx, store, source.ID)
	if err != nil || !bytes.Equal(initial, original) {
		t.Fatalf("original workbook changed or unavailable: %v", err)
	}
	query := testkit.OpenUserEvent(t, store, 2, 2, "Which file was delivered?")
	page, err := store.QueryDeliveries(ctx, personal.ReadScope{EventID: query.ID}, personal.DeliveryQuery{TaskID: taskID})
	if err != nil || len(page.Items) != 1 || page.Items[0].Progress == nil || !page.Items[0].Progress.FullyAccepted || len(page.Items[0].Progress.Items) != 1 {
		t.Fatalf("delivery state=%+v err=%v", page, err)
	}
	item := page.Items[0].Progress.Items[0]
	if item.Status != "sent" || item.Attempts != 1 || item.AttachmentID != file.ID || item.Receipt == nil || *item.Receipt != workbookReceipt {
		t.Fatalf("stored channel receipt=%+v", item)
	}
}

var workbookReceipt = channel.Receipt{Channel: "telegram", Account: "test-bot", Conversation: "test-owner", MessageID: "sent-workbook"}

type workbookChannel struct {
	files channel.Files
	stop  context.CancelFunc
	calls int
	file  channel.Attachment
	data  []byte
	err   error
}

var _ channel.Client = (*workbookChannel)(nil)

func (c *workbookChannel) Poll(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
func (c *workbookChannel) Ready(context.Context) error    { return nil }

func (c *workbookChannel) Send(ctx context.Context, item channel.Content) (receipt channel.Receipt, err error) {
	c.calls++
	defer func() { c.err = err; c.stop() }()
	if item.Text != "" || item.AttachmentID == "" {
		return receipt, fmt.Errorf("unexpected channel content: %+v", item)
	}
	c.file, err = c.files.Attachment(ctx, item.AttachmentID)
	if err != nil {
		return receipt, err
	}
	if c.file.Name != "Records-unique.xlsx" || c.file.MIME != workbookMIME {
		return receipt, fmt.Errorf("channel received unexpected attachment: %+v", c.file)
	}
	c.data, err = readStoredFile(ctx, c.files, item.AttachmentID)
	if err != nil {
		return receipt, err
	}
	if err := verifyDeduplicatedWorkbook(c.data); err != nil {
		return receipt, err
	}
	return workbookReceipt, nil
}

func readStoredFile(ctx context.Context, files channel.Files, id string) ([]byte, error) {
	reader, err := files.OpenAttachment(ctx, id)
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(reader)
	return data, errors.Join(readErr, reader.Close())
}

func sandboxToolOutput(t *testing.T, request map[string]any, callID string) sandboxReply {
	t.Helper()
	for _, value := range request["input"].([]any) {
		item := value.(map[string]any)
		if item["type"] != "function_call_output" || item["call_id"] != callID {
			continue
		}
		var reply sandboxReply
		text := item["output"].([]any)[0].(map[string]any)["text"].(string)
		if err := json.Unmarshal([]byte(text), &reply); err != nil {
			t.Fatal(err)
		}
		return reply
	}
	t.Fatalf("missing tool output for %q", callID)
	return sandboxReply{}
}

func verifyDeduplicatedWorkbook(data []byte) error {
	book, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return err
	}
	part := func(name string, target any) error {
		r, err := book.Open(name)
		if err != nil {
			return err
		}
		return errors.Join(xml.NewDecoder(r).Decode(target), r.Close())
	}
	var workbook struct {
		Sheets []struct {
			Name string `xml:"name,attr"`
		} `xml:"sheets>sheet"`
	}
	if err := part("xl/workbook.xml", &workbook); err != nil {
		return err
	}
	if len(workbook.Sheets) != 2 || workbook.Sheets[0].Name != "Records" || workbook.Sheets[1].Name != "Summary" {
		return fmt.Errorf("worksheets=%+v", workbook.Sheets)
	}
	type worksheet struct {
		Rows []struct {
			Cells []struct {
				Text    string `xml:"is>t"`
				Number  string `xml:"v"`
				Formula string `xml:"f"`
			} `xml:"c"`
		} `xml:"sheetData>row"`
	}
	var records, summary worksheet
	if err := part("xl/worksheets/sheet1.xml", &records); err != nil {
		return err
	}
	if err := part("xl/worksheets/sheet2.xml", &summary); err != nil {
		return err
	}
	var values []string
	for _, row := range records.Rows {
		for _, cell := range row.Cells {
			values = append(values, cell.Text+cell.Number)
		}
	}
	if !slices.Equal(values, []string{"Name", "Amount", "Alpha", "11", "Beta", "7", "Gamma", "5"}) {
		return fmt.Errorf("deduplicated cells=%v", values)
	}
	if len(summary.Rows) != 1 || len(summary.Rows[0].Cells) != 1 || summary.Rows[0].Cells[0].Formula != "SUM(Records!B2:B99)" {
		return fmt.Errorf("formula sheet=%+v", summary.Rows)
	}
	return nil
}
