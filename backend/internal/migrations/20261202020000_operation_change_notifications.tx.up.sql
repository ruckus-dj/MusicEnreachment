CREATE FUNCTION public.notify_operation_change() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        PERFORM pg_notify('operation_changed', OLD.id::text);
        RETURN OLD;
    END IF;
    PERFORM pg_notify('operation_changed', NEW.id::text);
    RETURN NEW;
END;
$$;

CREATE TRIGGER operation_change_notify
AFTER INSERT OR UPDATE OR DELETE ON public.operation
FOR EACH ROW EXECUTE FUNCTION public.notify_operation_change();
