ALTER TABLE public.publication_reconciliation_request
    ADD COLUMN requires_current boolean NOT NULL DEFAULT false;
