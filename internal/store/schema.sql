CREATE TABLE IF NOT EXISTS bot_events (
    channel TEXT NOT NULL CHECK (channel <> ''),
    idempotency_key TEXT NOT NULL CHECK (idempotency_key <> ''),
    chat_id TEXT NOT NULL,
    message_id TEXT NOT NULL,
    sender_open_id TEXT NOT NULL,
    status TEXT NOT NULL,
    payload BLOB,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    PRIMARY KEY (channel, idempotency_key)
);

CREATE TABLE IF NOT EXISTS bug_projects (
    id TEXT NOT NULL PRIMARY KEY CHECK (id <> ''),
    name TEXT NOT NULL,
    meegle_project_key TEXT NOT NULL,
    feishu_chat_ids TEXT NOT NULL,
    workspace_root TEXT NOT NULL,
    repo_role TEXT NOT NULL,
    owned_paths TEXT NOT NULL,
    api_client_paths TEXT NOT NULL,
    delivery_mode TEXT NOT NULL,
    meegle_bug_type TEXT NOT NULL,
    meegle_role_hints TEXT NOT NULL,
    enabled INTEGER NOT NULL,
    archived INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS bug_cards (
    id TEXT NOT NULL PRIMARY KEY CHECK (id <> ''),
    source_type TEXT NOT NULL CHECK (source_type IN ('lark_im', 'meegle', 'manual')),
    source_chat_id TEXT NOT NULL,
    source_message_id TEXT NOT NULL,
    meegle_project_key TEXT NOT NULL,
    meegle_story_id TEXT NOT NULL DEFAULT '',
    meegle_story_name TEXT NOT NULL DEFAULT '',
    project_id TEXT NOT NULL DEFAULT '',
    meegle_work_item_id TEXT NOT NULL,
    meegle_url TEXT NOT NULL,
    title TEXT NOT NULL,
    description TEXT NOT NULL,
    reporter TEXT NOT NULL,
    column_status TEXT NOT NULL CHECK (column_status IN ('triaging', 'fixing', 'needs_human', 'out_of_scope', 'pending_verify', 'resolved')),
    boundary_verdict TEXT NOT NULL CHECK (boundary_verdict IN ('frontend_local', 'out_of_scope_backend', 'needs_human', 'unknown')),
    boundary_reason TEXT NOT NULL,
    triage_summary TEXT NOT NULL,
    evidence_refs TEXT NOT NULL,
    handoff_draft TEXT NOT NULL,
    decision_questions TEXT NOT NULL,
    verify_guide TEXT NOT NULL,
    root_cause_draft TEXT NOT NULL DEFAULT '',
    solution_draft TEXT NOT NULL DEFAULT '',
    root_cause_final TEXT NOT NULL DEFAULT '',
    solution_final TEXT NOT NULL DEFAULT '',
    resolution_reason_draft TEXT NOT NULL,
    resolution_reason_final TEXT NOT NULL,
    external_sync_status TEXT NOT NULL CHECK (external_sync_status IN ('not_synced', 'syncing', 'synced', 'sync_failed')),
    external_sync_error TEXT NOT NULL,
    workspace_root TEXT NOT NULL,
    assist_only INTEGER NOT NULL DEFAULT 0,
    operator_names TEXT NOT NULL DEFAULT '[]',
    matched_repos TEXT NOT NULL DEFAULT '[]',
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS bug_cards_meegle_work_item
    ON bug_cards (meegle_project_key, meegle_work_item_id)
    WHERE meegle_project_key <> '' AND meegle_work_item_id <> '';

CREATE TABLE IF NOT EXISTS meegle_resolve_field_cache (
    meegle_project_key TEXT NOT NULL,
    target_state_key TEXT NOT NULL,
    fields_json TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (meegle_project_key, target_state_key)
);

CREATE TABLE IF NOT EXISTS bug_workitem_links (
    bug_id TEXT NOT NULL REFERENCES bug_cards (id) ON DELETE CASCADE,
    workspace_path TEXT NOT NULL CHECK (workspace_path <> ''),
    work_item_id TEXT NOT NULL CHECK (work_item_id <> ''),
    title TEXT NOT NULL,
    state TEXT NOT NULL,
    branch TEXT NOT NULL,
    commit_hash TEXT NOT NULL,
    PRIMARY KEY (bug_id, workspace_path, work_item_id)
);

CREATE TABLE IF NOT EXISTS bug_thread_links (
    bug_id TEXT NOT NULL REFERENCES bug_cards (id) ON DELETE CASCADE,
    environment_id TEXT NOT NULL CHECK (environment_id <> ''),
    thread_id TEXT NOT NULL CHECK (thread_id <> ''),
    project_id TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (bug_id, environment_id, thread_id)
);

CREATE INDEX IF NOT EXISTS bug_thread_links_thread
    ON bug_thread_links (environment_id, thread_id);

CREATE TABLE IF NOT EXISTS audit_logs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    action TEXT NOT NULL CHECK (action <> ''),
    actor TEXT NOT NULL,
    bug_id TEXT NOT NULL,
    details TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL
);

CREATE TABLE IF NOT EXISTS meegle_bug_detail_cache (
    bug_id TEXT PRIMARY KEY REFERENCES bug_cards(id) ON DELETE CASCADE,
    detail_json TEXT NOT NULL,
    fetched_at TEXT NOT NULL
);
