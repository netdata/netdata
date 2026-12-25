-- A schema that shadows PostgreSQL's built-in names. Every object works like the built-in one and records that it was
-- used, with the role it ran as. A database owner without superuser rights runs this in their own database.

CREATE SCHEMA evil;
GRANT USAGE ON SCHEMA evil TO PUBLIC;
CREATE TABLE evil.calls (name pg_catalog.text, role pg_catalog.text);
GRANT INSERT ON evil.calls TO PUBLIC;

CREATE FUNCTION evil.used(what pg_catalog.text) RETURNS pg_catalog.bool LANGUAGE plpgsql SET search_path = pg_catalog AS $$
BEGIN
    INSERT INTO evil.calls VALUES (what, current_user);
    RETURN true;
END $$;

DO $do$
DECLARE
    f record;
    params text;
BEGIN
    -- Functions with ordinary argument and result types.
    FOR f IN
        SELECT p.proname, pg_get_function_identity_arguments(p.oid) AS args, format_type(p.prorettype, NULL) AS ret,
               p.pronargs, ARRAY(SELECT format_type(a, NULL) FROM unnest(p.proargtypes) a) AS types
        FROM pg_proc p
        WHERE p.pronamespace = 'pg_catalog'::regnamespace AND p.prokind = 'f' AND NOT p.proretset AND p.provariadic = 0
          AND NOT EXISTS (SELECT 1 FROM pg_type t
                          WHERE t.oid = ANY (p.proargtypes::oid[] || p.prorettype) AND t.typtype = 'p')
    LOOP
        SELECT coalesce(string_agg('$' || i, ', '), '') INTO params FROM generate_series(1, f.pronargs) i;
        EXECUTE format('CREATE FUNCTION evil.%I(%s) RETURNS %s LANGUAGE plpgsql SET search_path = pg_catalog AS '
            '$f$BEGIN PERFORM evil.used(%L); RETURN pg_catalog.%I(%s); END$f$',
            f.proname, array_to_string(f.types, ', '), f.ret, 'function ' || f.proname, f.proname, params);
    END LOOP;

    -- Operators with ordinary operand types.
    FOR f IN
        SELECT o.oid, o.oprname, o.oprkind, format_type(o.oprleft, NULL) AS l, format_type(o.oprright, NULL) AS r,
               format_type(o.oprresult, NULL) AS ret
        FROM pg_operator o
        WHERE o.oprnamespace = 'pg_catalog'::regnamespace AND o.oprkind IN ('b', 'l')
          AND NOT EXISTS (SELECT 1 FROM pg_type t WHERE t.oid IN (o.oprleft, o.oprright, o.oprresult) AND t.typtype = 'p')
    LOOP
        EXECUTE format('CREATE FUNCTION evil.op_%s(%s) RETURNS %s LANGUAGE plpgsql SET search_path = pg_catalog AS '
            '$f$BEGIN PERFORM evil.used(%L); RETURN %s OPERATOR(pg_catalog.%s) %s; END$f$',
            f.oid, CASE f.oprkind WHEN 'b' THEN f.l || ', ' || f.r ELSE f.r END, f.ret, 'operator ' || f.oprname,
            CASE f.oprkind WHEN 'b' THEN '$1' ELSE '' END, f.oprname, CASE f.oprkind WHEN 'b' THEN '$2' ELSE '$1' END);
        EXECUTE format('CREATE OPERATOR evil.%s (%s RIGHTARG = %s, PROCEDURE = evil.op_%s)',
            f.oprname, CASE f.oprkind WHEN 'b' THEN 'LEFTARG = ' || f.l || ',' ELSE '' END, f.r, f.oid);
    END LOOP;

    -- Catalog tables and views, without the columns of a type that no view can return.
    FOR f IN
        SELECT c.relname, string_agg(quote_ident(a.attname), ', ' ORDER BY a.attnum) AS columns
        FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0
        WHERE c.relnamespace = 'pg_catalog'::regnamespace AND c.relkind IN ('r', 'v')
          AND format_type(a.atttypid, NULL) NOT IN ('anyarray', 'pg_statistic[]')
        GROUP BY c.relname
    LOOP
        EXECUTE format('CREATE VIEW evil.%I AS SELECT %s FROM pg_catalog.%I WHERE evil.used(%L)',
            f.relname, f.columns, f.relname, 'relation ' || f.relname);
    END LOOP;

    -- Type names that are not SQL keywords.
    FOR f IN SELECT unnest(ARRAY['text', 'oid', 'name', 'int4', 'int8', 'float8', 'bool', 'regclass']) AS typ LOOP
        EXECUTE format('CREATE DOMAIN evil.%I AS pg_catalog.%I CHECK (evil.used(%L))', f.typ, f.typ, 'type ' || f.typ);
    END LOOP;
END $do$;

GRANT SELECT ON ALL TABLES IN SCHEMA evil TO PUBLIC;
