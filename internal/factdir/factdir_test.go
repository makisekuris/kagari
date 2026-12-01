package factdir

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

var firstRun = Run{TaskID: 1, RunID: 1, Revision: 1}
var testScope = Scope{Read: []string{"."}, Create: []string{"."}, Replace: []string{"."}, Delete: []string{"."}}

type fixture struct {
	t      *testing.T
	path   string
	dbPath string
	db     *sql.DB
	s      *Service
}

func setup(t *testing.T) *fixture {
	f := &fixture{t: t, path: t.TempDir(), dbPath: filepath.Join(t.TempDir(), "state.db")}
	f.start()
	t.Cleanup(f.close)
	return f
}

func (f *fixture) start() {
	f.t.Helper()
	var err error
	f.db, err = sql.Open("sqlite", f.dbPath)
	if err != nil {
		f.t.Fatal(err)
	}
	f.db.SetMaxOpenConns(1)
	_, err = f.db.Exec(`CREATE TABLE IF NOT EXISTS runs(task INTEGER,run INTEGER,revision INTEGER,active INTEGER,PRIMARY KEY(task,run));
INSERT OR IGNORE INTO runs VALUES (1,1,1,1),(2,2,1,1)`)
	if err != nil {
		f.t.Fatal(err)
	}
	f.s, err = Open(f.t.Context(), f.path, f.db, func(ctx context.Context, tx *sql.Tx, run Run) error {
		var active bool
		err := tx.QueryRowContext(ctx, `SELECT active FROM runs WHERE task=? AND run=? AND revision=?`, run.TaskID, run.RunID, run.Revision).Scan(&active)
		if err == nil && !active {
			return context.Canceled
		}
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) close() {
	f.t.Helper()
	if f.s != nil {
		if err := f.s.Close(); err != nil {
			f.t.Fatal(err)
		}
		f.s = nil
	}
	if f.db != nil {
		if err := f.db.Close(); err != nil {
			f.t.Fatal(err)
		}
		f.db = nil
	}
}

func (f *fixture) write(name, data string) {
	f.t.Helper()
	full := filepath.Join(f.path, name)
	if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(data), 0640); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) content(name, want string) {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.path, name))
	if err != nil || string(raw) != want {
		f.t.Fatalf("%s = %q, %v; want %q", name, raw, err, want)
	}
}

func candidate(name, old, data string) Edit {
	return Edit{Path: name, Expected: old, Artifact: "accepted/" + version([]byte(data)), Data: []byte(data)}
}

func TestGroupedRenameAndStableReceipts(t *testing.T) {
	f := setup(t)
	f.write("notes/old.md", "body")
	f.write("index.txt", "old.md")
	scope := Scope{Read: []string{"notes/"}, Create: []string{"notes/new.md"}, Replace: []string{"index.txt"}, Delete: []string{"notes/old.md"}}
	body, old, err := f.s.Read(t.Context(), scope, "notes/old.md")
	if err != nil || string(body) != "body" || old != version(body) {
		t.Fatalf("read %q %q %v", body, old, err)
	}
	indexVersion, err := f.s.Version(t.Context(), scope, "index.txt")
	if err != nil {
		t.Fatal(err)
	}
	change := Change{ID: "rename", Run: firstRun, Inputs: []Snapshot{{Files: map[string]string{"notes/old.md": old}}}, Edits: []Edit{
		candidate("notes/new.md", "", string(body)), candidate("index.txt", indexVersion, "new.md"), {Path: "notes/old.md", Expected: old, Delete: true},
	}}
	result, err := f.s.Apply(t.Context(), scope, change)
	if err != nil || result.Status != Completed || !slices.Equal(result.Applied, []string{"notes/new.md", "index.txt", "notes/old.md"}) {
		t.Fatalf("result %+v, %v", result, err)
	}
	f.content("notes/new.md", "body")
	f.content("index.txt", "new.md")
	if _, err := os.Stat(filepath.Join(f.path, "notes/old.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("old path still present", err)
	}
	info, err := os.Stat(filepath.Join(f.path, "index.txt"))
	if err != nil || info.Mode().Perm() != 0640 {
		t.Fatal("replacement permissions", info, err)
	}
	f.close()
	f.start()
	results, err := f.s.Results(t.Context(), firstRun)
	if err != nil || len(results) != 1 || results[0].Edits[1].Artifact != change.Edits[1].Artifact {
		t.Fatalf("receipts %+v %v", results, err)
	}
	f.write("index.txt", "a later user edit")
	result, err = f.s.Apply(t.Context(), scope, change)
	if err != nil || result.Status != Completed {
		t.Fatal(result, err)
	}
	f.content("index.txt", "a later user edit")
	change.Edits[1] = candidate("index.txt", indexVersion, "different proposal")
	if _, err := f.s.Apply(t.Context(), scope, change); err == nil {
		t.Fatal("an ID was rebound to different bytes")
	}
}

func TestDirectoryInputsDetectNewRemovedAndEditedFiles(t *testing.T) {
	f := setup(t)
	f.write("notes/nested/old.md", "keep")
	f.write("notes/removed.md", "remove")
	f.write("notes/ignored.txt", "skip")
	f.write("index", "old")
	scope := Scope{Read: []string{"notes/"}, Replace: []string{"index"}}
	snap, err := f.s.Snapshot(t.Context(), scope, "notes", "*.md")
	if err != nil || len(snap.Files) != 2 || snap.Files["notes/nested/old.md"] != version([]byte("keep")) {
		t.Fatalf("snapshot %+v %v", snap, err)
	}
	f.write("notes/new.md", "new")
	f.write("notes/nested/old.md", "edited")
	if err := os.Remove(filepath.Join(f.path, "notes/removed.md")); err != nil {
		t.Fatal(err)
	}
	change := Change{ID: "index", Run: firstRun, Inputs: []Snapshot{snap}, Edits: []Edit{candidate("index", version([]byte("old")), "stale")}}
	result, err := f.s.Apply(t.Context(), scope, change)
	if !errors.Is(err, ErrConflict) || !slices.Equal(result.Pending, []string{"index"}) || !slices.Equal(result.InputConflicts, []string{"notes/nested/old.md", "notes/new.md", "notes/removed.md"}) {
		t.Fatalf("result %+v, %v", result, err)
	}
	f.content("index", "old")
	change.Inputs[0], err = f.s.Snapshot(t.Context(), scope, "notes", "*.md")
	if err != nil {
		t.Fatal(err)
	}
	change.ID, change.Edits[0] = "index-recomputed", candidate("index", version([]byte("old")), "index includes new.md")
	if _, err := f.s.Apply(t.Context(), scope, change); err != nil {
		t.Fatal(err)
	}
	f.content("index", "index includes new.md")
	f.write("index", "user version")
	change.ID = "changed-output"
	result, err = f.s.Apply(t.Context(), scope, change)
	if !errors.Is(err, ErrConflict) || !slices.Equal(result.Conflicts, []string{"index"}) || len(result.Applied) != 0 {
		t.Fatal(result, err)
	}
	f.content("index", "user version")
}

func TestConcurrentTasksCheckTheSameExpectedVersion(t *testing.T) {
	f := setup(t)
	f.write("index", "old")
	base := version([]byte("old"))
	changes := []Change{
		{ID: "one", Run: firstRun, Edits: []Edit{candidate("index", base, "one")}},
		{ID: "two", Run: Run{2, 2, 1}, Edits: []Edit{candidate("index", base, "two")}},
	}
	type outcome struct {
		id  string
		err error
	}
	outcomes := make(chan outcome, 2)
	start := make(chan struct{})
	for _, change := range changes {
		go func() {
			<-start
			_, err := f.s.Apply(t.Context(), testScope, change)
			outcomes <- outcome{change.ID, err}
		}()
	}
	close(start)
	a, b := <-outcomes, <-outcomes
	if a.err != nil {
		a, b = b, a
	}
	if a.err != nil || !errors.Is(b.err, ErrConflict) {
		t.Fatal(a, b)
	}
	f.content("index", a.id)
	if other, err := Open(t.Context(), f.path, f.db, f.s.guard); err == nil {
		other.Close()
		t.Fatal("a second service obtained the same fact directory")
	}
}

func TestScopeAndSymlinkBoundaries(t *testing.T) {
	f := setup(t)
	f.write("private/record", "mine")
	f.write("allowed/note", "note")
	if err := os.Symlink("../private", filepath.Join(f.path, "allowed/alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../private/record", filepath.Join(f.path, "allowed/link")); err != nil {
		t.Fatal(err)
	}
	scope := Scope{Read: []string{"allowed/"}, Replace: []string{"allowed/"}, Create: []string{"allowed/"}}
	for _, name := range []string{"allowed/../private/record", "/private/record", "private/record", "allowed/alias/record", "allowed/link"} {
		if _, _, err := f.s.Read(t.Context(), scope, name); err == nil {
			t.Fatalf("read %q", name)
		}
	}
	snap, err := f.s.Snapshot(t.Context(), scope, "allowed", "*")
	if err != nil || len(snap.Files) != 1 || snap.Files["allowed/note"] == "" {
		t.Fatalf("snapshot through links: %+v %v", snap, err)
	}
	for _, name := range []string{"allowed/link", "allowed/alias/record"} {
		r, err := f.s.Apply(t.Context(), scope, Change{ID: name, Run: firstRun, Edits: []Edit{candidate(name, version([]byte("mine")), "wrong")}})
		if !errors.Is(err, ErrConflict) || !slices.Equal(r.Conflicts, []string{name}) {
			t.Fatalf("%q %+v %v", name, r, err)
		}
	}
	for _, edit := range []Edit{{Path: "allowed/note", Expected: version([]byte("note")), Delete: true}, candidate("private/record", "", "wrong"), candidate("allowed/../private/record", "", "wrong")} {
		if _, err := f.s.Apply(t.Context(), scope, Change{ID: "ungranted", Run: firstRun, Edits: []Edit{edit}}); err == nil || errors.Is(err, ErrConflict) {
			t.Fatal(edit.Path, err)
		}
	}
	f.content("private/record", "mine")
	f.content("allowed/note", "note")
	for _, grant := range []string{"", "/", "..", "allowed/../", "a//b", "./", "a\\b"} {
		if err := (Scope{Read: []string{grant}}).Validate(); err == nil {
			t.Fatal("accepted invalid grant", grant)
		}
	}
}

func TestReadLimitAndMissingVersusEmpty(t *testing.T) {
	f := setup(t)
	v, err := f.s.Version(t.Context(), testScope, "not/created")
	if err != nil || v != "" {
		t.Fatal(v, err)
	}
	if _, _, err := f.s.Read(t.Context(), testScope, "not/created"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	edit := Edit{Path: "not/created", Artifact: "empty-artifact"}
	if _, err := f.s.Apply(t.Context(), testScope, Change{ID: "empty", Run: firstRun, Edits: []Edit{edit}}); err != nil {
		t.Fatal(err)
	}
	data, v, err := f.s.Read(t.Context(), testScope, edit.Path)
	if err != nil || len(data) != 0 || v != version(nil) {
		t.Fatal(data, v, err)
	}
	if err := os.Truncate(filepath.Join(f.path, edit.Path), MaxReadBytes+1); err != nil {
		t.Fatal(err)
	}
	data, v, err = f.s.Read(t.Context(), testScope, edit.Path)
	if err == nil || !strings.Contains(err.Error(), "exceeds") || data != nil || v != "" {
		t.Fatalf("oversize read returned %d bytes, %q, %v", len(data), v, err)
	}
	if v, err := f.s.Version(t.Context(), testScope, edit.Path); err != nil || v == "" {
		t.Fatal("streaming the version", v, err)
	}
}

func TestReadOnlyReceiptsAcrossRootsAndOlderStores(t *testing.T) {
	f := setup(t)
	second, err := Open(t.Context(), t.TempDir(), f.db, f.s.guard)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	change := Change{ID: "same-local-id", Run: firstRun, Edits: []Edit{candidate("file", "", "one")}}
	a, err := f.s.Apply(t.Context(), testScope, change)
	if err != nil {
		t.Fatal(err)
	}
	b, err := second.Apply(t.Context(), testScope, change)
	if err != nil {
		t.Fatal(err)
	}
	readOnly, err := sql.Open("sqlite", "file:"+f.dbPath+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer readOnly.Close()
	all, err := ResultsForRun(t.Context(), readOnly, firstRun)
	if err != nil || len(all) != 2 || a.Root == "" || a.Root == b.Root || all[0].Root != a.Root || all[1].Root != b.Root {
		t.Fatalf("cross-root receipts %+v, %v", all, err)
	}
	oldPath := filepath.Join(t.TempDir(), "old.sqlite")
	if err := os.WriteFile(oldPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	old, err := sql.Open("sqlite", "file:"+oldPath+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if receipts, err := ResultsForRun(t.Context(), old, firstRun); err != nil || len(receipts) != 0 {
		t.Fatal(receipts, err)
	}
}

func TestAggregateCandidatesAndCreateOnlyGrant(t *testing.T) {
	f := setup(t)
	part := make([]byte, MaxChangeBytes/2+1)
	change := Change{ID: "over-limit", Run: firstRun, Edits: []Edit{
		{Path: "a", Artifact: "accepted-a", Data: part}, {Path: "b", Artifact: "accepted-b", Data: part},
	}}
	if _, err := f.s.Apply(t.Context(), testScope, change); err == nil || !strings.Contains(err.Error(), "exceed") {
		t.Fatalf("aggregate size check: %v", err)
	}
	if got, err := f.s.Results(t.Context(), firstRun); err != nil || len(got) != 0 {
		t.Fatalf("oversize group retained a receipt %+v, %v", got, err)
	}
	scope := Scope{Create: []string{"nested/path"}}
	change = Change{ID: "created", Run: firstRun, Edits: []Edit{candidate("nested/path", "", "new")}}
	if _, err := f.s.Apply(t.Context(), scope, change); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(f.path, "nested/path"))
	if err != nil || info.Mode().Perm()&0077 != 0 {
		t.Fatal("permissions on new file", info, err)
	}
	if _, _, err := f.s.Read(t.Context(), scope, "nested/path"); err == nil {
		t.Fatal("create grant allowed reading content")
	}
	change.ID, change.Edits[0] = "replace", candidate("nested/path", version([]byte("new")), "modified")
	if _, err := f.s.Apply(t.Context(), scope, change); err == nil || errors.Is(err, ErrConflict) {
		t.Fatal("create grant allowed replacing the file", err)
	}
	f.content("nested/path", "new")
}

func TestRetryUsesFrozenSelections(t *testing.T) {
	f := setup(t)
	f.write("notes/a", "old")
	file := Snapshot{Files: map[string]string{"notes/a": version([]byte("old"))}}
	dir, err := f.s.Snapshot(t.Context(), testScope, "notes", "*")
	if err != nil {
		t.Fatal(err)
	}
	change := Change{ID: "snapshot", Run: firstRun, Inputs: []Snapshot{file, dir}, Edits: []Edit{candidate("index", "", "original")}}
	first, err := f.s.Apply(t.Context(), testScope, change)
	if err != nil {
		t.Fatal(err)
	}
	f.write("notes/a", "later input")
	f.write("index", "later output")
	change.Inputs = []Snapshot{dir, dir, {}, file}
	r, err := f.s.Apply(t.Context(), testScope, change)
	if err != nil || r.ID != first.ID || r.Root != f.s.Identity() || r.Status != Completed {
		t.Fatal(r, err)
	}
	f.content("index", "later output")
	change.Inputs[3].Files["notes/a"] = version([]byte("later input"))
	if _, err := f.s.Apply(t.Context(), testScope, change); err == nil {
		t.Fatal("a new frozen version reused a previous change ID")
	}
}

func TestHardLinkedFactFileCannotBeImportedOrChanged(t *testing.T) {
	f := setup(t)
	original := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(original, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(original, filepath.Join(f.path, "alias.txt")); err != nil {
		t.Fatal(err)
	}
	if data, _, err := f.s.Read(t.Context(), testScope, "alias.txt"); !errors.Is(err, errHardLink) || data != nil {
		t.Fatal("read through a hard link", err)
	}
	if _, err := f.s.Version(t.Context(), testScope, "alias.txt"); !errors.Is(err, errHardLink) {
		t.Fatal("hashed through a hard link", err)
	}
	if _, err := f.s.Snapshot(t.Context(), testScope, ".", "*.txt"); !errors.Is(err, errHardLink) || !strings.Contains(err.Error(), "alias.txt") {
		t.Fatal("snapshot accepted a hard link", err)
	}
	change := Change{ID: "linked", Run: firstRun, Edits: []Edit{candidate("alias.txt", version([]byte("outside")), "wrong")}}
	r, err := f.s.Apply(t.Context(), testScope, change)
	if !errors.Is(err, ErrConflict) || !slices.Equal(r.Conflicts, []string{"alias.txt"}) {
		t.Fatal(r, err)
	}
	f.content("alias.txt", "outside")
	data, err := os.ReadFile(original)
	if err != nil || string(data) != "outside" {
		t.Fatal(data, err)
	}
}
