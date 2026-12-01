package execution

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"kagari/internal/factdir"
	"kagari/internal/personal"
	"kagari/internal/personal/internal/testkit"
	"kagari/internal/sandbox"
)

func TestFactToolsRecomputeWhenDirectoryMembershipChanges(t *testing.T) {
	ctx := t.Context()
	store := testkit.Store(t, filepath.Join(t.TempDir(), "state.db"), time.Minute)
	root := t.TempDir()
	service, err := store.OpenFactDirectory(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	scope := factdir.Scope{Read: []string{"notes/"}, Create: []string{"index.md"}}
	run := testkit.CreateRunningTask(t, store, "index", personal.TaskInput{Goal: "Index all notes", FactScope: &scope, FactRootID: service.Identity()})
	if err := os.Mkdir(filepath.Join(root, "notes"), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(p, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, p), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("notes/old.md", "old")
	guest := &sandboxFixture{files: map[string][]byte{"index": []byte("old")}}
	tools, err := factTools(service, scope, run, func(context.Context) (sandbox.Session, error) { return guest, nil }, func(ctx context.Context) error { return checkTaskRun(ctx, store, run) })
	if err != nil {
		t.Fatal(err)
	}
	invoke := func(tool string, args any) factReply {
		t.Helper()
		s := invokeTaskProcessingTool(t, ctx, tools, tool, args)
		var out factReply
		if err := json.Unmarshal([]byte(s), &out); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
		return out
	}
	list := factList{Dir: "notes", Pattern: "*.md"}
	if page := invoke("list_fact_files", list); len(page.Paths) != 1 {
		t.Fatalf("page: %+v", page)
	}
	if r := invoke("import_fact_file", factImport{"notes/old.md", "old"}); r.Error != "" {
		t.Fatal(r)
	}
	if r := invoke("import_fact_file", factImport{"private.txt", "leak"}); r.Error == "" {
		t.Fatal("unauthorized read succeeded")
	}
	if r := invoke("inspect_fact_target", factPath{"index.md"}); r.Exists == nil || *r.Exists {
		t.Fatal(r)
	}
	if err := os.Remove(filepath.Join(root, "notes/old.md")); err != nil {
		t.Fatal(err)
	}
	write("notes/new.md", "new")
	apply := func(id string) factReply {
		return invoke("apply_fact_changes", factGroup{ID: id, Edits: []factEdit{{Path: "index.md", Candidate: "index"}}})
	}
	first := apply("original")
	if len(first.Results) != 1 || first.Results[0].Status != factdir.Conflict {
		t.Fatal(first)
	}
	if _, err := os.Stat(filepath.Join(root, "index.md")); !os.IsNotExist(err) {
		t.Fatalf("preflight wrote index: %v", err)
	}
	if page := invoke("list_fact_files", list); len(page.Paths) != 1 || page.Paths[0] != "notes/new.md" {
		t.Fatal(page)
	}
	if r := invoke("import_fact_file", factImport{"notes/new.md", "index"}); r.Error != "" {
		t.Fatal(r)
	}
	second := apply("updated")
	if len(second.Results) != 1 || second.Results[0].Status != factdir.Completed {
		t.Fatal(second)
	}
	saved, err := os.ReadFile(filepath.Join(root, "index.md"))
	if err != nil || string(saved) != "new" {
		t.Fatalf("index: %q, %v", saved, err)
	}
}
