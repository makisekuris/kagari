package previewcrash

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	modernsqlite "modernc.org/sqlite"
)

// Arm registers the crash hook for a single test subprocess. Call it once,
// after dbPath has been initialized and before opening its Store.
func Arm(t testing.TB, dbPath string, eventID int64) {
	t.Helper()
	path, err := filepath.Abs(dbPath)
	if err != nil {
		t.Fatalf("previewcrash: normalize database path: %v", err)
	}
	if eventID <= 0 {
		t.Fatalf("previewcrash: event ID must be positive, got %d", eventID)
	}
	const crashFunction = "kagari_test_previewcrash"
	if err := modernsqlite.RegisterScalarFunction(crashFunction, 0,
		func(_ *modernsqlite.FunctionContext, _ []driver.Value) (driver.Value, error) {
			if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
				return nil, fmt.Errorf("kill at preview attachment crash barrier: %w", err)
			}
			// Signal delivery may lag behind kill(2). Keep the transaction open until the child dies.
			select {}
		}); err != nil {
		t.Fatalf("previewcrash: register SQLite crash function: %v", err)
	}
	modernsqlite.RegisterConnectionHook(func(conn modernsqlite.ExecQuerierContext, dsn string) error {
		uri, err := url.Parse(dsn)
		if err != nil {
			return err
		}
		if uri.Scheme != "file" || uri.Path != path {
			return nil
		}
		statement := fmt.Sprintf(`CREATE TEMP TRIGGER stop_before_preview_attachment
			BEFORE INSERT ON personal_outbox
			WHEN NEW.event_id = %d AND NEW.attachment_id <> ''
			BEGIN SELECT %s(); END`, eventID, crashFunction)
		_, err = conn.ExecContext(context.Background(), statement, nil)
		return err
	})
}

// RequireSIGKILL distinguishes the injected crash from an ordinary failure or a test timeout.
func RequireSIGKILL(t testing.TB, childCtx context.Context, err error, output []byte) {
	t.Helper()
	if childCtx.Err() != nil {
		t.Fatalf("child timeout did not reach the crash barrier: %v output=%s", childCtx.Err(), output)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("child did not crash at the attachment barrier: %v output=%s", err, output)
	}
	waitStatus, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !waitStatus.Signaled() || waitStatus.Signal() != syscall.SIGKILL {
		t.Fatalf("child exit status=%v, want SIGKILL; output=%s", exitErr.Sys(), output)
	}
}
