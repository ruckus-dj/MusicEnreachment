-- Extend the existing checks without weakening any unrelated operation rules.
DO $$
DECLARE
    item record;
    definition text;
    expanded text;
BEGIN
    FOR item IN SELECT * FROM (VALUES
        ('public.operation', 'operation_kind_check'),
        ('public.operation', 'operation_mutation_has_target_installation'),
        ('public.operation', 'operation_target_identity'),
        ('public.operation', 'operation_provider_intent'),
        ('public.matching_provider_dependency', 'matching_artist_response_shape')
    ) AS checks(table_name, constraint_name)
    LOOP
        SELECT pg_get_constraintdef(oid) INTO STRICT definition FROM pg_constraint
            WHERE conrelid=item.table_name::regclass AND conname=item.constraint_name;
        expanded := replace(definition, '''provider_artist_search''::text', '''provider_artist_search''::text, ''provider_artist_lookup''::text');
        IF expanded = definition THEN
            RAISE EXCEPTION 'missing artist search in %', item.constraint_name;
        END IF;
        EXECUTE format('ALTER TABLE %s DROP CONSTRAINT %I', item.table_name, item.constraint_name);
        EXECUTE format('ALTER TABLE %s ADD CONSTRAINT %I %s', item.table_name, item.constraint_name, expanded);
    END LOOP;
END $$;
