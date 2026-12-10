-- The timeline of one migration in voyager_core, newest last. $1 is the
-- migration uuid. Read by scripts/cp-timeline.sh and by the scenario tests,
-- which split it on its echo lines. Needs the step claiming tables.

\echo migration_state
SELECT to_char(ms.set_at, 'YYYY-MM-DD HH24:MI:SS.US') AS set_at,
       ms.name,
       ms.value::text AS value,
       coalesce(se.step, '') AS step,
       coalesce(ms.step_execution_id::text, '') AS attempt
FROM voyager_core.migration_state ms
LEFT JOIN voyager_core.step_execution se ON se.id = ms.step_execution_id
WHERE ms.migration_id = $1::uuid
ORDER BY ms.set_at, ms.id;

\echo step_execution
SELECT id::text AS attempt,
       step,
       status,
       to_char(started_at, 'YYYY-MM-DD HH24:MI:SS.US') AS started_at,
       coalesce(to_char(finished_at, 'YYYY-MM-DD HH24:MI:SS.US'), '') AS finished_at,
       coalesce(error_message, '') AS error_message
FROM voyager_core.step_execution
WHERE migration_id = $1::uuid
ORDER BY started_at, id;

\echo table_data_progress
SELECT db_role || '/' || direction AS stream,
       schema_name || '.' || table_name AS table_name,
       status,
       coalesce(snapshot_rows_estimated::text, '') AS rows_estimated,
       snapshot_rows::text AS rows,
       cdc_inserts::text AS cdc_inserts,
       cdc_updates::text AS cdc_updates,
       cdc_deletes::text AS cdc_deletes,
       coalesce(step_execution_id::text, '') AS attempt
FROM voyager_core.table_data_progress
WHERE migration_id = $1::uuid
ORDER BY db_role, schema_name, table_name;

\echo metadata
SELECT to_char(generated_at, 'YYYY-MM-DD HH24:MI:SS.US') AS generated_at,
       kind,
       payload_version,
       left(payload::text, 120) AS payload,
       coalesce(step_execution_id::text, '') AS attempt
FROM voyager_core.metadata
WHERE migration_id = $1::uuid
ORDER BY generated_at, id;
