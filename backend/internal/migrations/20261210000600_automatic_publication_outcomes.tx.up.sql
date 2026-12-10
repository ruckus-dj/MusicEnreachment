CREATE TABLE automatic_publication_outcome (
    -- Manual confirmations own a grant UUID even without a matching operation.
    apply_operation_id uuid NOT NULL,
    output_epoch uuid NOT NULL,
    release_id uuid NOT NULL,
    position_id uuid NOT NULL,
    state text NOT NULL CHECK (state IN ('admitted', 'superseded', 'blocked')),
    reason text NOT NULL DEFAULT '',
    warning text NOT NULL DEFAULT '',
    publication_operation_id uuid,
    recorded_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (apply_operation_id, position_id),
    CHECK ((state = 'admitted') = (publication_operation_id IS NOT NULL)),
    CHECK ((state = 'blocked') = (reason <> ''))
);

CREATE INDEX automatic_publication_outcome_recent
    ON automatic_publication_outcome (output_epoch,
        (CASE WHEN state = 'blocked' THEN 0 WHEN warning <> '' THEN 1 ELSE 2 END),
        recorded_at DESC, apply_operation_id, position_id);
