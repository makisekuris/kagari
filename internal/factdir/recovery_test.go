package factdir

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestCancellationOrderControlsTheStartTransaction(t *testing.T) {
	f := setup(t)
	if _, err := f.db.Exec(`UPDATE runs SET active=0 WHERE run=1`); err != nil {
		t.Fatal(err)
	}
	change := Change{ID: "first", Run: firstRun, Edits: []Edit{candidate("a", "", "first"), candidate("b", "", "second")}}
	if _, err := f.s.Apply(t.Context(), testScope, change); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	results, err := f.s.Results(t.Context(), firstRun)
	if err != nil || len(results) != 0 {
		t.Fatalf("cancelled group left a receipt %+v, %v", results, err)
	}
	if files, err := os.ReadDir(f.path); err != nil || len(files) != 0 {
		t.Fatalf("cancelled group wrote files %+v, %v", files, err)
	}
	if _, err := f.db.Exec(`UPDATE runs SET active=1 WHERE run=1`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.s.afterPublish = func(name string) error {
		if name == "a" {
			cancel()
			_, err := f.db.Exec(`UPDATE runs SET active=0 WHERE run=1`)
			return err
		}
		return nil
	}
	result, err := f.s.Apply(ctx, testScope, change)
	if err != nil || result.Status != Completed || !slices.Equal(result.Applied, []string{"a", "b"}) {
		t.Fatalf("committed group stopped after cancellation: %+v %v", result, err)
	}
	f.content("a", "first")
	f.content("b", "second")
	change.ID = "next"
	change.Edits = []Edit{candidate("c", "", "must not start")}
	if _, err := f.s.Apply(t.Context(), testScope, change); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(f.path, "c")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("later group started", err)
	}
}

func interrupted(t *testing.T) (*fixture, Change) {
	t.Helper()
	f := setup(t)
	f.write("a", "old-a")
	f.write("b", "old-b")
	f.write("c", "old-c")
	change := Change{ID: "interrupted", Run: firstRun, Edits: []Edit{
		candidate("a", version([]byte("old-a")), "new-a"),
		candidate("b", version([]byte("old-b")), "new-b"),
		{Path: "c", Expected: version([]byte("old-c")), Delete: true},
	}}
	crash := errors.New("interrupted after replacement")
	f.s.afterPublish = func(string) error { return crash }
	if _, err := f.s.Apply(t.Context(), testScope, change); !errors.Is(err, crash) {
		t.Fatal(err)
	}
	f.content("a", "new-a")
	f.content("b", "old-b")
	results, err := f.s.Results(t.Context(), firstRun)
	if err != nil || len(results) != 1 || results[0].Status != Applying || len(results[0].Applied) != 0 {
		t.Fatalf("unexpected persisted progress %+v, %v", results, err)
	}
	return f, change
}

func TestRestartReconcilesDiskBeforeResuming(t *testing.T) {
	f, change := interrupted(t)
	written, err := os.Stat(filepath.Join(f.path, "a"))
	if err != nil {
		t.Fatal(err)
	}
	// A crash during the following temporary write must not poison the retry.
	var temp string
	if err := f.db.QueryRow(`SELECT temp FROM fact_candidates WHERE id=? AND path='b'`, change.ID).Scan(&temp); err != nil {
		t.Fatal(err)
	}
	f.write(temp, "partial temporary bytes")
	if _, err := f.db.Exec(`UPDATE runs SET active=0 WHERE run=1`); err != nil {
		t.Fatal(err)
	}
	f.close()
	f.start()
	got, err := os.Stat(filepath.Join(f.path, "a"))
	if err != nil || !os.SameFile(written, got) {
		t.Fatal("recovery replaced the already-published file", err)
	}
	f.content("b", "new-b")
	for _, absent := range []string{temp, "c"} {
		if _, err := os.Lstat(filepath.Join(f.path, absent)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s still present: %v", absent, err)
		}
	}
	results, err := f.s.Results(t.Context(), firstRun)
	if err != nil || len(results) != 1 || results[0].ID != change.ID || results[0].Status != Completed ||
		!slices.Equal(results[0].Applied, []string{"a", "b", "c"}) {
		t.Fatal(results, err)
	}
	var n int
	if err := f.db.QueryRow(`SELECT count(*) FROM fact_candidates WHERE id=?`, change.ID).Scan(&n); err != nil || n != 0 {
		t.Fatal("finished group retained staged bytes", n, err)
	}
}

func TestRestartReportsThirdVersionAndRetainsPendingBytes(t *testing.T) {
	f, change := interrupted(t)
	f.close()
	f.write("b", "edited by user")
	f.start()
	r, err := f.s.Results(t.Context(), firstRun)
	if err != nil || len(r) != 1 || r[0].Status != Conflict || !slices.Equal(r[0].Applied, []string{"a"}) ||
		!slices.Equal(r[0].Pending, []string{"c"}) || !slices.Equal(r[0].Conflicts, []string{"b"}) {
		t.Fatal(r, err)
	}
	f.content("a", "new-a")
	f.content("b", "edited by user")
	f.content("c", "old-c")
	var kept []byte
	if err := f.db.QueryRow(`SELECT content FROM fact_candidates WHERE id=? AND path='b'`, change.ID).Scan(&kept); err != nil || string(kept) != "new-b" {
		t.Fatal(string(kept), err)
	}
	result, err := f.s.Apply(t.Context(), testScope, change)
	if !errors.Is(err, ErrConflict) || result.ID != change.ID {
		t.Fatal(result, err)
	}
}

func TestRestartDetectsReplacedRoot(t *testing.T) {
	f, _ := interrupted(t)
	f.close()
	moved := filepath.Join(t.TempDir(), "previous-root")
	if err := os.Rename(f.path, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(f.path, 0700); err != nil {
		t.Fatal(err)
	}
	f.write("b", "old-b")
	f.start()
	results, err := f.s.Results(t.Context(), firstRun)
	if err != nil || len(results) != 1 || results[0].Status != Conflict || !slices.Equal(results[0].Conflicts, []string{"a", "b", "c"}) {
		t.Fatal(results, err)
	}
	f.content("b", "old-b")
	if _, err := os.Stat(filepath.Join(f.path, "a")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestLiveRootReplacementStopsRemainingFiles(t *testing.T) {
	f := setup(t)
	f.write("a", "old-a")
	f.write("b", "old-b")
	moved := filepath.Join(t.TempDir(), "moved")
	f.s.afterPublish = func(name string) error {
		if name != "a" {
			return nil
		}
		if err := os.Rename(f.path, moved); err != nil {
			return err
		}
		return os.Mkdir(f.path, 0700)
	}
	change := Change{ID: "moved-root", Run: firstRun, Edits: []Edit{
		candidate("a", version([]byte("old-a")), "new-a"), candidate("b", version([]byte("old-b")), "new-b"),
	}}
	r, err := f.s.Apply(t.Context(), testScope, change)
	if !errors.Is(err, ErrConflict) || !slices.Equal(r.Conflicts, []string{"a", "b"}) || !slices.Equal(r.PreviouslyApplied, []string{"a"}) {
		t.Fatal(r, err)
	}
	if data, err := os.ReadFile(filepath.Join(moved, "b")); err != nil || string(data) != "old-b" {
		t.Fatal("changed a file after it left the configured root", string(data), err)
	}
	if files, err := os.ReadDir(f.path); err != nil || len(files) != 0 {
		t.Fatal("wrote into the replacement directory", files, err)
	}
}

func TestRecoveryFindsSameRootByIdentityAndRemovesInterruptedCreateLink(t *testing.T) {
	f := setup(t)
	change := Change{ID: "new-files", Run: firstRun, Edits: []Edit{candidate("a", "", "a"), candidate("b", "", "b")}}
	f.s.afterPublish = func(string) error { return errors.New("stopped") }
	if _, err := f.s.Apply(t.Context(), testScope, change); err == nil {
		t.Fatal("expected interruption")
	}
	var temp string
	if err := f.db.QueryRow(`SELECT temp FROM fact_candidates WHERE id=? AND path='b'`, change.ID).Scan(&temp); err != nil {
		t.Fatal(err)
	}
	f.write(temp, "b")
	if err := os.Link(filepath.Join(f.path, temp), filepath.Join(f.path, "b")); err != nil {
		t.Fatal(err)
	}
	original, err := os.Stat(filepath.Join(f.path, "b"))
	if err != nil {
		t.Fatal(err)
	}
	f.close()
	alias := filepath.Join(t.TempDir(), "configured-alias")
	if err := os.Symlink(f.path, alias); err != nil {
		t.Fatal(err)
	}
	f.path = alias
	f.start()
	results, err := f.s.Results(t.Context(), firstRun)
	if err != nil || len(results) != 1 || results[0].Status != Completed || !slices.Equal(results[0].Applied, []string{"a", "b"}) {
		t.Fatal(results, err)
	}
	final, err := os.Stat(filepath.Join(f.path, "b"))
	if err != nil || !os.SameFile(original, final) {
		t.Fatal("recovery replaced an already published candidate", err)
	}
	if _, err := os.Stat(filepath.Join(f.path, temp)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("staged link survived recovery", err)
	}
}
