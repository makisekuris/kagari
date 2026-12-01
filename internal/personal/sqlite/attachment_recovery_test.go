package sqlite

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRecoverRemovesOnlyUnregisteredPublishedAttachmentFiles(t *testing.T) {
	ctx := context.Background()
	s := emptyTestStore(t, filepath.Join(t.TempDir(), "personal.db"), time.Minute)
	dir, err := s.prepareAttachmentDir(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var keep []string
	for _, status := range []string{"deleting", "deleted"} {
		file, err := s.SaveAttachment(ctx, "registered.txt", "text/plain", strings.NewReader(status))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE personal_attachments SET status=? WHERE id=?`, status, file.ID); err != nil {
			t.Fatal(err)
		}
		keep = append(keep, filepath.Join(dir, file.ID+".bin"))
	}
	orphanPath := filepath.Join(dir, strings.Repeat("c", 32)+".bin")
	writeAttachmentTestFile(t, orphanPath)
	for _, name := range []string{strings.Repeat("D", 32) + ".bin", strings.Repeat("e", 32) + ".BIN", strings.Repeat("f", 32) + ".txt", strings.Repeat("1", 31) + ".bin", ".pending-recovery"} {
		path := filepath.Join(dir, name)
		writeAttachmentTestFile(t, path)
		keep = append(keep, path)
	}

	directoryID := strings.Repeat("2", 32)
	directoryPath := filepath.Join(dir, directoryID+".bin")
	if err := os.Mkdir(directoryPath, 0700); err != nil {
		t.Fatal(err)
	}
	linkID := strings.Repeat("3", 32)
	linkPath := filepath.Join(dir, linkID+".bin")
	linkTarget := filepath.Join(t.TempDir(), "outside.bin")
	writeAttachmentTestFile(t, linkTarget)
	if err := os.Symlink(linkTarget, linkPath); err != nil {
		t.Fatal(err)
	}

	otherStoreDir := filepath.Join(s.db.attachmentDir, "attachments-another-store")
	if err := os.Mkdir(otherStoreDir, 0700); err != nil {
		t.Fatal(err)
	}
	otherStoreFile := filepath.Join(otherStoreDir, strings.Repeat("4", 32)+".bin")
	writeAttachmentTestFile(t, otherStoreFile)

	if err := s.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(orphanPath); !os.IsNotExist(err) {
		t.Fatalf("orphaned file still exists: %v", err)
	}
	for _, path := range append(keep, directoryPath, linkPath, linkTarget, otherStoreFile) {
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("expected path %q to remain: %v", path, err)
		}
	}
}

func TestRecoverDoesNotInitializeMissingAttachmentIdentity(t *testing.T) {
	ctx := context.Background()
	s := emptyTestStore(t, filepath.Join(t.TempDir(), "personal.db"), time.Minute)
	if err := s.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Identity(ctx); err != nil || got != "" {
		t.Fatalf("Identity after recovery = (%q, %v), want empty identity", got, err)
	}
	if _, err := os.Stat(filepath.Join(s.db.attachmentDir, "attachments-")); !os.IsNotExist(err) {
		t.Fatalf("recovery created attachment directory: %v", err)
	}
}

func TestRecoverCanRetryAfterCanceledContext(t *testing.T) {
	s := emptyTestStore(t, filepath.Join(t.TempDir(), "personal.db"), time.Minute)
	storeID, err := s.EnsureIdentity(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(s.db.attachmentDir, "attachments-"+storeID)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(dir, strings.Repeat("6", 32)+".bin")
	writeAttachmentTestFile(t, orphan)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Recover(ctx); err == nil {
		t.Fatal("Recover() succeeded with a canceled context")
	}
	if _, err := os.Lstat(orphan); err != nil {
		t.Fatalf("canceled recovery removed attachment: %v", err)
	}
	if err := s.Recover(context.Background()); err != nil {
		t.Fatalf("retry recovery: %v", err)
	}
	if _, err := os.Lstat(orphan); !os.IsNotExist(err) {
		t.Fatalf("retry recovery left orphaned attachment: %v", err)
	}
}

func TestRecoverRejectsAttachmentStoreIdentityWithPathSeparator(t *testing.T) {
	ctx := context.Background()
	s := emptyTestStore(t, filepath.Join(t.TempDir(), "personal.db"), time.Minute)
	if _, err := s.EnsureIdentity(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE personal_meta SET value='../outside' WHERE key='store_id'`); err != nil {
		t.Fatal(err)
	}
	if err := s.Recover(ctx); err == nil {
		t.Fatal("Recover() accepted an attachment store identity with a path separator")
	}
}

func TestRecoverRejectsSymlinkAttachmentDirectory(t *testing.T) {
	ctx := context.Background()
	s := emptyTestStore(t, filepath.Join(t.TempDir(), "personal.db"), time.Minute)
	storeID, err := s.EnsureIdentity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	outsideDir := t.TempDir()
	orphan := filepath.Join(outsideDir, strings.Repeat("5", 32)+".bin")
	writeAttachmentTestFile(t, orphan)
	dir := filepath.Join(s.db.attachmentDir, "attachments-"+storeID)
	if err := os.Symlink(outsideDir, dir); err != nil {
		t.Fatal(err)
	}

	if err := s.Recover(ctx); err == nil {
		t.Fatal("Recover() accepted a symlink attachment directory")
	}
	if _, err := os.Lstat(orphan); err != nil {
		t.Fatalf("recovery removed file outside the attachment directory: %v", err)
	}
}

func TestRecoverDoesNotInitializeAttachmentsForMemoryURI(t *testing.T) {
	ctx := context.Background()
	s := emptyTestStore(t, "file::memory:?cache=shared", time.Minute)
	if s.db.attachmentDir != "" {
		t.Fatalf("memory URI attachment directory = %q, want empty", s.db.attachmentDir)
	}
	if err := s.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Identity(ctx); err != nil || got != "" {
		t.Fatalf("Identity after recovery = (%q, %v), want empty identity", got, err)
	}
}

func writeAttachmentTestFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("attachment"), 0600); err != nil {
		t.Fatal(err)
	}
}
