package sqlite

const delegationPreviewSchema = `
CREATE TABLE IF NOT EXISTS personal_delegation_preview_requests (
	id INTEGER PRIMARY KEY,
	event_id INTEGER NOT NULL REFERENCES personal_events(id),
	task_id INTEGER NOT NULL REFERENCES personal_tasks(id),
	revision INTEGER NOT NULL CHECK(revision>0),
	run_id INTEGER NOT NULL REFERENCES personal_runs(id),
	status TEXT NOT NULL CHECK(status IN ('pending','committed','invalid')),
	checked_empty INTEGER NOT NULL DEFAULT 0 CHECK(checked_empty IN (0,1)),
	created_at TEXT NOT NULL,
	UNIQUE(event_id,task_id,revision,run_id)
);
CREATE INDEX IF NOT EXISTS personal_delegation_preview_pending
	ON personal_delegation_preview_requests(task_id,revision,run_id,status,id);
CREATE TABLE IF NOT EXISTS personal_delegation_preview_snapshots (
	id INTEGER PRIMARY KEY,
	request_id INTEGER NOT NULL UNIQUE REFERENCES personal_delegation_preview_requests(id),
	event_id INTEGER NOT NULL REFERENCES personal_events(id),
	task_id INTEGER NOT NULL REFERENCES personal_tasks(id),
	revision INTEGER NOT NULL CHECK(revision>0),
	run_id INTEGER NOT NULL REFERENCES personal_runs(id),
	delivery_id INTEGER NOT NULL REFERENCES personal_delivery_intents(id),
	evidence_json TEXT NOT NULL CHECK(json_valid(evidence_json)),
	created_at TEXT NOT NULL,
	UNIQUE(event_id,task_id,revision,run_id)
);
CREATE INDEX IF NOT EXISTS personal_delegation_preview_snapshots_task
	ON personal_delegation_preview_snapshots(task_id,id DESC);
CREATE TABLE IF NOT EXISTS personal_delegation_preview_artifacts (
	request_id INTEGER NOT NULL REFERENCES personal_delegation_preview_requests(id),
	artifact_id TEXT NOT NULL REFERENCES personal_sandbox_artifacts(id),
	attachment_id TEXT NOT NULL UNIQUE REFERENCES personal_attachments(id),
	ref_json TEXT NOT NULL CHECK(json_valid(ref_json)),
	PRIMARY KEY(request_id,artifact_id)
);
CREATE TRIGGER IF NOT EXISTS personal_delegation_preview_artifact_no_update
BEFORE UPDATE ON personal_delegation_preview_artifacts
BEGIN
	SELECT RAISE(ABORT,'delegation preview artifact bindings are immutable');
END;
CREATE TRIGGER IF NOT EXISTS personal_delegation_preview_artifact_no_delete
BEFORE DELETE ON personal_delegation_preview_artifacts
BEGIN
	SELECT RAISE(ABORT,'delegation preview artifact bindings are immutable');
END;
CREATE TRIGGER IF NOT EXISTS personal_delegation_preview_run_ended
AFTER UPDATE OF status ON personal_runs
WHEN OLD.status='running' AND NEW.status IN ('completed','failed','cancelled')
BEGIN
	UPDATE personal_delegation_preview_requests SET status='invalid'
	WHERE run_id=NEW.id AND status='pending';
END;
CREATE TRIGGER IF NOT EXISTS personal_delegation_preview_task_revised
AFTER UPDATE OF revision ON personal_tasks
WHEN NEW.revision<>OLD.revision
BEGIN
	UPDATE personal_delegation_preview_requests SET status='invalid'
	WHERE task_id=NEW.id AND status='pending';
END;
CREATE TRIGGER IF NOT EXISTS personal_delegation_preview_task_stopped
AFTER UPDATE OF status ON personal_tasks
WHEN OLD.status='running' AND NEW.status IN ('awaiting_review','waiting_input','waiting_budget','completed','failed','cancelled')
BEGIN
	UPDATE personal_delegation_preview_requests SET status='invalid'
	WHERE task_id=NEW.id AND status='pending';
END;
CREATE TRIGGER IF NOT EXISTS personal_delegation_preview_snapshot_no_update
BEFORE UPDATE ON personal_delegation_preview_snapshots
BEGIN
	SELECT RAISE(ABORT,'delegation preview snapshots are immutable');
END;
CREATE TRIGGER IF NOT EXISTS personal_delegation_preview_snapshot_no_delete
BEFORE DELETE ON personal_delegation_preview_snapshots
BEGIN
	SELECT RAISE(ABORT,'delegation preview snapshots are immutable');
END;
`
