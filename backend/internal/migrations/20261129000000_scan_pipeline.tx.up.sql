CREATE TABLE scan_pipeline_run (
    scan_operation_id uuid NOT NULL REFERENCES operation(id) ON DELETE CASCADE,
    scan_attempt integer NOT NULL CHECK (scan_attempt > 0),
    started_at timestamptz NOT NULL,
    scan_finished_at timestamptz,
    scan_safe_error text,
    grouping_pending boolean NOT NULL DEFAULT false,
    grouped_at timestamptz,
    result jsonb,
    PRIMARY KEY (scan_operation_id, scan_attempt)
);

CREATE INDEX scan_pipeline_run_pending_grouping ON scan_pipeline_run (scan_operation_id, scan_attempt)
    WHERE grouping_pending;

-- Keep the identity even if the source inventory later retires this work.
CREATE TABLE scan_pipeline_analysis (
    scan_operation_id uuid NOT NULL,
    scan_attempt integer NOT NULL,
    work_id uuid NOT NULL,
    step text NOT NULL CHECK (step IN ('sha256', 'probe', 'fingerprint', 'metadata')),
    operation_id uuid,
    outcome text CHECK (outcome IN ('succeeded', 'failed', 'skipped', 'superseded')),
    safe_error text,
    settled_at timestamptz,
    PRIMARY KEY (scan_operation_id, scan_attempt, work_id, step),
    FOREIGN KEY (scan_operation_id, scan_attempt) REFERENCES scan_pipeline_run ON DELETE CASCADE
);

CREATE INDEX scan_pipeline_analysis_open_work ON scan_pipeline_analysis (work_id, step)
    WHERE outcome IS NULL;
CREATE INDEX scan_pipeline_analysis_operation ON scan_pipeline_analysis (operation_id)
    WHERE operation_id IS NOT NULL;

CREATE TABLE scan_pipeline_folder (
    scan_operation_id uuid NOT NULL,
    scan_attempt integer NOT NULL,
    root_id uuid NOT NULL,
    folder text NOT NULL,
    pending boolean NOT NULL DEFAULT true,
    PRIMARY KEY (scan_operation_id, scan_attempt, root_id, folder),
    FOREIGN KEY (scan_operation_id, scan_attempt) REFERENCES scan_pipeline_run ON DELETE CASCADE
);

CREATE TABLE scan_pipeline_match_request (
    scan_operation_id uuid NOT NULL,
    scan_attempt integer NOT NULL,
    group_id uuid NOT NULL,
    generation bigint NOT NULL,
    manual boolean NOT NULL,
    PRIMARY KEY (scan_operation_id, scan_attempt, group_id, generation),
    FOREIGN KEY (scan_operation_id, scan_attempt) REFERENCES scan_pipeline_run ON DELETE CASCADE
);

-- Admission is versioned separately from the consumer's ACK. An ACK can
-- cover multiple requests and an admission may adopt an existing run.
CREATE TABLE scan_pipeline_match_admission (
    group_id uuid NOT NULL,
    generation bigint NOT NULL,
    run_id uuid,
    acknowledged_at timestamptz,
    manual boolean NOT NULL DEFAULT false,
    PRIMARY KEY (group_id, generation)
);

CREATE TABLE scan_pipeline_match_followup (
    parent_run_id uuid NOT NULL,
    group_id uuid NOT NULL,
    generation bigint NOT NULL,
    PRIMARY KEY (parent_run_id, group_id, generation)
);

CREATE TABLE scan_pipeline_match_review (
    run_id uuid NOT NULL,
    group_id uuid NOT NULL,
    PRIMARY KEY (run_id, group_id)
);

CREATE TABLE scan_pipeline_recheck_completion (
    parent_run_id uuid PRIMARY KEY,
    settled_at timestamptz NOT NULL
);

CREATE TABLE scan_pipeline_album (
    apply_operation_id uuid PRIMARY KEY,
    job_id bigint NOT NULL,
    completed_at timestamptz,
    failed boolean NOT NULL DEFAULT false
);

CREATE TABLE scan_pipeline_publication (
    parent_operation_id uuid NOT NULL,
    operation_id uuid NOT NULL,
    PRIMARY KEY (parent_operation_id, operation_id)
);

CREATE INDEX scan_pipeline_publication_child ON scan_pipeline_publication(operation_id);

-- Explicit retry may reuse an operation ID. Keep the automatic episode's
-- terminal state separate from later work started by the operator.
CREATE TABLE scan_pipeline_operation_end (
    operation_id uuid PRIMARY KEY,
    stage text NOT NULL,
    settled_at timestamptz NOT NULL,
    manual boolean NOT NULL DEFAULT false
);
