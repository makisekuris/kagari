package sqlite

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"kagari/internal/channel"
	"kagari/internal/personal"
	"kagari/internal/personal/sandboxartifact"
)

func sandboxTestJob(run personal.Run, key string) sandboxartifact.Job {
	return sandboxartifact.Job{Image: "fixture-image", TaskID: run.TaskID, RunID: run.ID, Revision: run.Revision, Batch: "batch", Key: key, Attempt: "first"}
}

func saveSandboxTestFile(t *testing.T, s *Store, job sandboxartifact.Job, content string) sandboxartifact.Ref {
	t.Helper()
	ref, err := s.SaveCandidate(t.Context(), job, "output.bin", "application/octet-stream", strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

func consumeSandboxTestFile(t *testing.T, s *Store, job sandboxartifact.Job, ref sandboxartifact.Ref, want string) {
	t.Helper()
	if err := s.BindInput(t.Context(), job, ref); err != nil {
		t.Fatal(err)
	}
	reader, err := s.OpenAssigned(t.Context(), job, ref)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(reader)
	reader.Close()
	if err != nil || string(data) != want {
		t.Fatalf("read %q, %v; want %q", data, err, want)
	}
}

func TestSandboxArtifactHandoffReviewAndTransitiveInvalidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "personal.sqlite")
	s := testStore(t, path, time.Hour)
	run := createRunningTask(t, s, "dag", personal.TaskInput{Goal: "process and review files"})
	a, b, c, d := sandboxTestJob(run, "A"), sandboxTestJob(run, "B"), sandboxTestJob(run, "C"), sandboxTestJob(run, "D")
	ra := saveSandboxTestFile(t, s, a, "source")
	if got := saveSandboxTestFile(t, s, a, "source"); got != ra {
		t.Fatal("retry minted another reference", got, ra)
	}
	if _, err := s.Attachment(t.Context(), ra.ID); err == nil {
		t.Fatal("candidate became a channel attachment")
	}
	if _, err := s.OpenAssigned(t.Context(), b, ra); err == nil {
		t.Fatal("unassigned source was readable")
	}
	unused := sandboxTestJob(run, "assigned-but-unopened")
	if err := s.BindInput(t.Context(), unused, ra); err != nil {
		t.Fatal(err)
	}
	consumeSandboxTestFile(t, s, b, ra, "source")
	consumeSandboxTestFile(t, s, c, ra, "source")
	rb, rc := saveSandboxTestFile(t, s, b, "index"), saveSandboxTestFile(t, s, c, "links")
	if err := s.BindInput(t.Context(), a, rb); err == nil {
		t.Fatal("a producer could consume a derivative of its own attempt")
	}
	consumeSandboxTestFile(t, s, d, rb, "index")
	rd := saveSandboxTestFile(t, s, d, "downstream")
	re := saveSandboxTestFile(t, s, unused, "independent")
	for _, ref := range []sandboxartifact.Ref{rb, rc, rd, re} {
		if err := s.ReviewCandidate(t.Context(), run, ref, sandboxartifact.Accepted); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.OpenAccepted(t.Context(), run, rd); err == nil {
		t.Fatal("promoted a derivative of a still-pending source")
	}
	if err := s.ReviewCandidate(t.Context(), run, ra, sandboxartifact.Accepted); err != nil {
		t.Fatal(err)
	}
	file, err := s.OpenAccepted(t.Context(), run, rd)
	if err != nil {
		t.Fatal(err)
	}
	published, err := s.SaveAttachment(t.Context(), rd.Name, rd.MIME, file)
	file.Close()
	if err != nil || published.ID == rd.ID {
		t.Fatal(published, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = testStore(t, path, time.Hour)
	if err := s.ReviewCandidate(t.Context(), run, ra, sandboxartifact.Rejected); err != nil {
		t.Fatal(err)
	}
	jobs, err := s.AffectedJobs(t.Context(), run, ra)
	if err != nil || !slices.Equal(jobs, []sandboxartifact.Job{b, c, d}) {
		t.Fatalf("affected %+v, %v", jobs, err)
	}
	for _, ref := range []sandboxartifact.Ref{ra, rb, rc, rd} {
		if r, err := s.OpenAccepted(t.Context(), run, ref); err == nil || r != nil {
			t.Fatal("promoted rejected lineage", ref.ID)
		}
	}
	if r, err := s.OpenAccepted(t.Context(), run, re); err != nil {
		t.Fatal("an unused assignment invalidated independent work", err)
	} else {
		r.Close()
	}
	newA := a
	newA.Attempt = "corrected"
	replacement := saveSandboxTestFile(t, s, newA, "corrected source")
	if replacement.ID == ra.ID || replacement.SHA256 == ra.SHA256 {
		t.Fatal("rework replaced an immutable reference")
	}
	if r, err := s.OpenAssigned(t.Context(), b, replacement); err == nil || r != nil {
		t.Fatal("old assignment granted the corrected version")
	}
	delivery, err := s.OpenAttachment(t.Context(), published.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer delivery.Close()
	data, err := io.ReadAll(delivery)
	if err != nil || string(data) != "downstream" {
		t.Fatal("previous delivery changed", string(data), err)
	}
	var bound, used, frozen sandboxartifact.Review
	key, _ := artifactJobKey(b)
	err = s.db.QueryRow(`SELECT b.bound_review,b.used_review,d.used_review FROM personal_sandbox_bindings b
		JOIN personal_sandbox_dependencies d ON d.input_id=b.input_id WHERE b.consumer=? AND d.output_id=?`, key, rb.ID).Scan(&bound, &used, &frozen)
	if err != nil || bound != sandboxartifact.Pending || used != sandboxartifact.Pending || frozen != sandboxartifact.Pending {
		t.Fatal("lost review at consumption", bound, used, frozen, err)
	}
	records, err := s.SandboxHandoffs(t.Context(), run.ID)
	if err != nil || len(records) != 4 {
		t.Fatal("handoff receipts", records, err)
	}
	for _, record := range records {
		if record.Consumer == unused {
			if record.Input != ra || record.UsedReview != "" || record.BoundReview != sandboxartifact.Pending {
				t.Fatal("unopened allocation", record)
			}
		} else if record.BoundReview != sandboxartifact.Pending || record.UsedReview != sandboxartifact.Pending {
			t.Fatal("historical review states", record)
		}
	}
}

func TestSandboxArtifactReferenceAndAttemptIsolation(t *testing.T) {
	s := testStore(t, filepath.Join(t.TempDir(), "personal.sqlite"), time.Hour)
	run := createRunningTask(t, s, "one", personal.TaskInput{Goal: "process files"})
	other := createRunningTask(t, s, "two", personal.TaskInput{Goal: "another task"})
	a, b := sandboxTestJob(run, "A"), sandboxTestJob(run, "B")
	ref := saveSandboxTestFile(t, s, a, "data")
	if err := s.BindInput(t.Context(), sandboxTestJob(other, "B"), ref); err == nil {
		t.Fatal("cross-run assignment accepted")
	}
	if err := s.ReviewCandidate(t.Context(), other, ref, sandboxartifact.Accepted); err == nil {
		t.Fatal("another parent could approve the candidate")
	}
	if err := s.BindInput(t.Context(), b, ref); err != nil {
		t.Fatal(err)
	}
	changed := ref
	changed.Producer.Attempt = "another-producer"
	if _, err := s.OpenAssigned(t.Context(), b, changed); err == nil {
		t.Fatal("forged producer accepted")
	}
	changed = ref
	changed.SHA256 = strings.Repeat("0", 64)
	if _, err := s.OpenAssigned(t.Context(), b, changed); err == nil {
		t.Fatal("forged content version accepted")
	}
	otherAttempt := b
	otherAttempt.Attempt = "next"
	if _, err := s.OpenAssigned(t.Context(), otherAttempt, ref); err == nil {
		t.Fatal("a later attempt inherited an earlier assignment")
	}
	original := saveSandboxTestFile(t, s, b, "same bytes")
	consumeSandboxTestFile(t, s, b, ref, "data")
	derived := saveSandboxTestFile(t, s, b, "same bytes")
	if original.ID == derived.ID {
		t.Fatal("later consumption rewrote an earlier output's provenance")
	}
	if err := s.ReviewCandidate(t.Context(), run, original, sandboxartifact.Accepted); err != nil {
		t.Fatal(err)
	}
	if err := s.ReviewCandidate(t.Context(), run, ref, sandboxartifact.Rejected); err != nil {
		t.Fatal(err)
	}
	if r, err := s.OpenAccepted(t.Context(), run, original); err != nil {
		t.Fatal(err)
	} else {
		r.Close()
	}
}

type sandboxReadFunc func([]byte) (int, error)

func (f sandboxReadFunc) Read(p []byte) (int, error) { return f(p) }

func TestSandboxArtifactLimitsAndCancellationBeforeCommit(t *testing.T) {
	s := testStore(t, filepath.Join(t.TempDir(), "personal.sqlite"), time.Hour)
	run := createRunningTask(t, s, "limits", personal.TaskInput{Goal: "process files"})
	a := sandboxTestJob(run, "A")
	if ref, err := s.SaveCandidate(t.Context(), a, "large", "", bytes.NewReader(make([]byte, channel.MaxFileBytes+1))); err == nil || ref.ID != "" {
		t.Fatal("oversize candidate", ref, err)
	}
	broken := errors.New("export broke")
	if ref, err := s.SaveCandidate(t.Context(), a, "partial", "", io.MultiReader(strings.NewReader("partial"), sandboxReadFunc(func([]byte) (int, error) { return 0, broken }))); !errors.Is(err, broken) || ref.ID != "" {
		t.Fatal("partial export", ref, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	source := sandboxReadFunc(func([]byte) (int, error) { cancel(); return 0, io.EOF })
	if ref, err := s.SaveCandidate(ctx, a, "cancelled", "", source); !errors.Is(err, context.Canceled) || ref.ID != "" {
		t.Fatal("cancelled job published", ref, err)
	}
	event := openUserEvent(t, s, 900101, 900101, "cancel")
	input := io.MultiReader(strings.NewReader("late bytes"), sandboxReadFunc(func([]byte) (int, error) {
		if _, err := s.CancelTask(t.Context(), event.ID, run.TaskID, run.Revision); err != nil {
			t.Fatal(err)
		}
		return 0, io.EOF
	}))
	if ref, err := s.SaveCandidate(t.Context(), a, "late", "", input); err == nil || ref.ID != "" {
		t.Fatal("cancelled run published", ref, err)
	}
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM personal_sandbox_artifacts`).Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
}

func TestSandboxHandoffsInspectLegacyDatabaseReadOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old, err := openDatabase(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`CREATE TABLE personal_schema(version INTEGER); INSERT INTO personal_schema VALUES(6)`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	ro, err := openExistingDatabase(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	s := &Store{db: ro}
	if records, err := s.SandboxHandoffs(t.Context(), 1); err != nil || len(records) != 0 {
		t.Fatalf("old database: %+v, %v", records, err)
	}
	var tables int
	if err := ro.QueryRow(`SELECT COUNT(*) FROM sqlite_schema WHERE name LIKE 'personal_sandbox_%'`).Scan(&tables); err != nil || tables != 0 {
		t.Fatal("read-only inspection added schema", tables, err)
	}
}
