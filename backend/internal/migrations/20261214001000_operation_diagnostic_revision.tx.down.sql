-- Drop only the revision marker; keep the delivery diagnostic itself.
ALTER TABLE public.operation DROP COLUMN delivery_diagnostic_revision;
