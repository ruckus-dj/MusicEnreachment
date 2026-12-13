-- Live cleanup authority can outlast the operation, attempt, claim, and job.
CREATE TABLE public.publication_workspace (
    id uuid PRIMARY KEY,
    root_path text NOT NULL CHECK (root_path <> ''),
    relative_path text NOT NULL CHECK (relative_path <> ''),
    kind text NOT NULL CHECK (kind IN ('ordinary', 'prepared')),
    operation_id uuid NOT NULL,
    application_attempt integer NOT NULL CHECK (application_attempt > 0),
    river_job_id bigint NOT NULL CHECK (river_job_id > 0),
    river_attempt integer NOT NULL CHECK (river_attempt > 0),
    claim_uuid uuid NOT NULL,
    epoch uuid NOT NULL,
    position_id uuid NOT NULL,
    candidate_generation uuid NOT NULL,
    UNIQUE (root_path, relative_path)
);
