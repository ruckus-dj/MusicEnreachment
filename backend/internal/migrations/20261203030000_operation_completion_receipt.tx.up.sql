-- Minimal terminal projection retained after a successful operation row is
-- physically deleted. REST followers can keep their positive terminal response
-- without a second copy of the operation: the input snapshot, targets, progress,
-- errors, and River identity are intentionally absent.
CREATE TABLE public.operation_completion_receipt (
    operation_id uuid NOT NULL,
    kind text NOT NULL,
    stage text NOT NULL,
    created_at timestamp with time zone NOT NULL,
    updated_at timestamp with time zone NOT NULL,
    finished_at timestamp with time zone NOT NULL,
    CONSTRAINT operation_completion_receipt_pkey PRIMARY KEY (operation_id)
);
