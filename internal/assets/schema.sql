CREATE TABLE IF NOT EXISTS projects (
  id VARCHAR(32) PRIMARY KEY,
  name VARCHAR(255) NOT NULL,
  root_path VARCHAR(2048) NOT NULL,
  base_branch VARCHAR(255) NOT NULL,
  config_json LONGTEXT NOT NULL,
  created_at DATETIME(6) NOT NULL,
  updated_at DATETIME(6) NOT NULL
);

CREATE TABLE IF NOT EXISTS collections (
  id VARCHAR(32) PRIMARY KEY,
  project_id VARCHAR(32) NOT NULL,
  title VARCHAR(512) NOT NULL,
  objective LONGTEXT NOT NULL,
  status VARCHAR(32) NOT NULL,
  integration_branch VARCHAR(512),
  integration_worktree VARCHAR(2048),
  created_at DATETIME(6) NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  INDEX idx_collections_project_status (project_id, status)
);

CREATE TABLE IF NOT EXISTS tasks (
  id VARCHAR(32) PRIMARY KEY,
  project_id VARCHAR(32) NOT NULL,
  collection_id VARCHAR(32) NOT NULL,
  parent_task_id VARCHAR(32),
  requested_by_task_id VARCHAR(32),
  profile VARCHAR(32) NOT NULL,
  title VARCHAR(512) NOT NULL,
  objective LONGTEXT NOT NULL,
  reason LONGTEXT,
  status VARCHAR(32) NOT NULL,
  priority INT NOT NULL DEFAULT 50,
  depth INT NOT NULL DEFAULT 0,
  workspace_mode VARCHAR(32) NOT NULL DEFAULT 'collection',
  base_commit VARCHAR(128),
  branch_name VARCHAR(512),
  worktree_path VARCHAR(2048),
  current_head VARCHAR(128),
  dedupe_key VARCHAR(64),
  result_json LONGTEXT,
  created_at DATETIME(6) NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  INDEX idx_tasks_collection_status (collection_id, status),
  INDEX idx_tasks_project_status (project_id, status),
  INDEX idx_tasks_dedupe (collection_id, dedupe_key)
);

CREATE TABLE IF NOT EXISTS task_edges (
  from_task_id VARCHAR(32) NOT NULL,
  to_task_id VARCHAR(32) NOT NULL,
  collection_id VARCHAR(32) NOT NULL,
  relation VARCHAR(32) NOT NULL,
  created_at DATETIME(6) NOT NULL,
  PRIMARY KEY (from_task_id, to_task_id, relation),
  INDEX idx_edges_to (to_task_id, relation),
  INDEX idx_edges_from (from_task_id, relation)
);

CREATE TABLE IF NOT EXISTS attempts (
  id VARCHAR(32) PRIMARY KEY,
  task_id VARCHAR(32) NOT NULL,
  attempt_no INT NOT NULL,
  status VARCHAR(32) NOT NULL,
  exit_code INT,
  external_session_id VARCHAR(255),
  log_path VARCHAR(2048),
  started_at DATETIME(6),
  ended_at DATETIME(6),
  result_json LONGTEXT,
  created_at DATETIME(6) NOT NULL,
  UNIQUE KEY uq_attempt_no (task_id, attempt_no),
  INDEX idx_attempt_task_status (task_id, status)
);

CREATE TABLE IF NOT EXISTS sessions (
  id VARCHAR(32) PRIMARY KEY,
  attempt_id VARCHAR(32) NOT NULL,
  harness VARCHAR(64) NOT NULL,
  external_session_id VARCHAR(255),
  pid INT,
  status VARCHAR(32) NOT NULL,
  workdir VARCHAR(2048),
  started_at DATETIME(6),
  ended_at DATETIME(6),
  created_at DATETIME(6) NOT NULL,
  INDEX idx_sessions_attempt (attempt_id)
);

CREATE TABLE IF NOT EXISTS events (
  id VARCHAR(32) PRIMARY KEY,
  project_id VARCHAR(32),
  collection_id VARCHAR(32),
  task_id VARCHAR(32),
  attempt_id VARCHAR(32),
  event_type VARCHAR(128) NOT NULL,
  payload_json LONGTEXT,
  created_at DATETIME(6) NOT NULL,
  INDEX idx_events_collection (collection_id, created_at),
  INDEX idx_events_task (task_id, created_at)
);

CREATE TABLE IF NOT EXISTS memories (
  id VARCHAR(32) PRIMARY KEY,
  project_id VARCHAR(32) NOT NULL,
  collection_id VARCHAR(32),
  task_id VARCHAR(32),
  scope VARCHAR(32) NOT NULL,
  state VARCHAR(32) NOT NULL,
  kind VARCHAR(64) NOT NULL,
  text LONGTEXT NOT NULL,
  evidence_json LONGTEXT,
  created_at DATETIME(6) NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  INDEX idx_memories_project_scope (project_id, scope, state)
);

CREATE TABLE IF NOT EXISTS decisions (
  id VARCHAR(32) PRIMARY KEY,
  project_id VARCHAR(32) NOT NULL,
  collection_id VARCHAR(32),
  task_id VARCHAR(32),
  statement LONGTEXT NOT NULL,
  rationale LONGTEXT,
  evidence_json LONGTEXT,
  alternatives_json LONGTEXT,
  superseded_by VARCHAR(32),
  created_at DATETIME(6) NOT NULL,
  INDEX idx_decisions_project (project_id, created_at)
);



CREATE TABLE IF NOT EXISTS collection_revisions (
  id VARCHAR(32) PRIMARY KEY,
  project_id VARCHAR(32) NOT NULL,
  collection_id VARCHAR(32) NOT NULL,
  reason LONGTEXT NOT NULL,
  status VARCHAR(32) NOT NULL,
  coordinator_task_id VARCHAR(32),
  created_at DATETIME(6) NOT NULL,
  satisfied_at DATETIME(6),
  INDEX idx_collection_revisions_collection (collection_id, status, created_at)
);

CREATE TABLE IF NOT EXISTS collection_acceptances (
  id VARCHAR(32) PRIMARY KEY,
  project_id VARCHAR(32) NOT NULL,
  collection_id VARCHAR(32) NOT NULL,
  target_branch VARCHAR(512) NOT NULL,
  source_branch VARCHAR(512) NOT NULL,
  source_commit VARCHAR(128) NOT NULL,
  target_before_commit VARCHAR(128) NOT NULL,
  accepted_commit VARCHAR(128) NOT NULL,
  merge_mode VARCHAR(32) NOT NULL,
  actor VARCHAR(255),
  created_at DATETIME(6) NOT NULL,
  UNIQUE KEY uq_collection_accept_target (collection_id, target_branch),
  INDEX idx_acceptances_project (project_id, created_at),
  INDEX idx_acceptances_collection (collection_id, created_at)
);

CREATE TABLE IF NOT EXISTS collection_pull_requests (
  id VARCHAR(32) PRIMARY KEY,
  project_id VARCHAR(32) NOT NULL,
  collection_id VARCHAR(32) NOT NULL,
  provider VARCHAR(32) NOT NULL,
  remote_name VARCHAR(255) NOT NULL,
  repository VARCHAR(1024),
  pr_number INT NOT NULL,
  url VARCHAR(2048) NOT NULL,
  state VARCHAR(32) NOT NULL,
  is_draft BOOLEAN NOT NULL DEFAULT 0,
  base_branch VARCHAR(512) NOT NULL,
  head_branch VARCHAR(512) NOT NULL,
  source_commit VARCHAR(128) NOT NULL,
  title VARCHAR(1024) NOT NULL,
  actor VARCHAR(255),
  created_at DATETIME(6) NOT NULL,
  updated_at DATETIME(6) NOT NULL,
  UNIQUE KEY uq_collection_pr_provider (collection_id, provider),
  INDEX idx_collection_prs_project (project_id, created_at),
  INDEX idx_collection_prs_collection (collection_id, created_at)
);

-- pr_plans is the durable half of the PR plan/execute handshake: `collection pr`
-- (the plan step) INSERTs one row pinning every delivery pointer (head SHA, base,
-- remote, source branch, title/body, draft) plus an informational gate_verdicts
-- snapshot and a NULL consumed_at; `collection pr deliver` consumes it exactly once
-- via a guarded UPDATE (consumed_at IS NULL -> timestamp). It is created with
-- CREATE TABLE IF NOT EXISTS only, which is the entire migration surface because
-- Bootstrap re-applies schema.sql on every store open (there is no schema_version
-- or migrations table and none may be introduced).
CREATE TABLE IF NOT EXISTS pr_plans (
  id VARCHAR(32) PRIMARY KEY,
  project_id VARCHAR(32) NOT NULL,
  collection_id VARCHAR(32) NOT NULL,
  head_sha VARCHAR(128) NOT NULL,
  base VARCHAR(512) NOT NULL,
  remote VARCHAR(255) NOT NULL,
  source_branch VARCHAR(512) NOT NULL,
  title VARCHAR(1024) NOT NULL,
  body LONGTEXT NOT NULL,
  is_draft BOOLEAN NOT NULL DEFAULT 0,
  gate_verdicts LONGTEXT,
  created_at DATETIME(6) NOT NULL,
  consumed_at DATETIME(6),
  INDEX idx_pr_plans_collection (collection_id, created_at),
  INDEX idx_pr_plans_project (project_id, created_at)
);

-- Missing rows keep pre-upgrade collection semantics. New runs pin the
-- operator's policy in the same transaction as their initial coordinator.
CREATE TABLE IF NOT EXISTS verification_policies (
  collection_id VARCHAR(32) PRIMARY KEY,
  verification_level VARCHAR(16) NOT NULL
);
