CREATE TABLE publication_result_receipt (
    operation_id uuid NOT NULL,
    application_attempt integer NOT NULL CHECK (application_attempt > 0),
    position_id uuid NOT NULL,
    output_epoch uuid NOT NULL,
    generation uuid NOT NULL,
    recorded_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    receipt_order bigint GENERATED ALWAYS AS IDENTITY UNIQUE,
    PRIMARY KEY (operation_id, application_attempt)
);

COMMENT ON TABLE publication_result_receipt IS
    'Append-only proof of a new track generation settled successfully. No historical backfill.';
COMMENT ON COLUMN publication_result_receipt.recorded_at IS
    'Database clock at receipt insertion in the settlement transaction, not filesystem or transaction commit time.';
COMMENT ON COLUMN publication_result_receipt.receipt_order IS
    'Deterministic tie-breaker for recorded_at, not concurrent commit order.';
