//go:build integration_live_migration

/*
Copyright (c) YugabyteDB, Inc.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package testlivemigration

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yugabyte/yb-voyager/yb-voyager/cmd"
	cp "github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/cp/yugabytedb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/cp/yugabytedb/cptest"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/metadb"
	testcontainers "github.com/yugabyte/yb-voyager/yb-voyager/test/containers"
	testutils "github.com/yugabyte/yb-voyager/yb-voyager/test/utils"
)

// TestLiveMigrationWithYugabyteDBControlPlaneAndStepClaiming runs a live
// migration (export data, import data, archive changes, initiate cutover to
// target, end migration) as real commands with the yugabytedb control plane
// and step claiming on, as a platform launches them, and pins what lands in
// voyager_core:
//   - each command claims its planned step once and closes it succeeded;
//   - every migration_state entry the design lists for those commands is set,
//     once, stamped with the attempt of the command that owns it;
//   - detecting cutover writes *_processing_started and data.changes_* in one
//     statement (same set_at);
//   - table_data_progress has the snapshot rows and the exact CDC counts on
//     both streams, so the platform sees no backlog;
//   - the cdc_resources document names the slot and publication in the msr.
//
// No fall-back: with it the commands hand off with syscall.Exec at cutover,
// which step claiming does not support. Each table gets inserts, updates and
// deletes on distinct rows, so no event is merged and every count is exact.
func TestLiveMigrationWithYugabyteDBControlPlaneAndStepClaiming(t *testing.T) {
	t.Parallel()
	lm := NewLiveMigrationTest(t, &TestConfig{
		SourceDB: ContainerConfig{
			Type:         "postgresql",
			ForLive:      true,
			DatabaseName: "cp_live",
		},
		TargetDB: ContainerConfig{
			Type:         "yugabytedb",
			DatabaseName: "cp_live",
		},
		SchemaNames: []string{"test_schema"},
		SchemaSQL: []string{
			`CREATE SCHEMA IF NOT EXISTS test_schema;
			CREATE TABLE test_schema.orders (id int PRIMARY KEY, amount int, note text);
			CREATE TABLE test_schema.customers (id int PRIMARY KEY, name text);`,
		},
		SourceSetupSchemaSQL: []string{
			`ALTER TABLE test_schema.orders REPLICA IDENTITY FULL;`,
			`ALTER TABLE test_schema.customers REPLICA IDENTITY FULL;`,
		},
		InitialDataSQL: []string{
			`INSERT INTO test_schema.orders SELECT i, i * 10, 'initial' FROM generate_series(1, 10) i;`,
			`INSERT INTO test_schema.customers SELECT i, 'customer ' || i FROM generate_series(1, 5) i;`,
		},
		SourceDeltaSQL: []string{
			`INSERT INTO test_schema.orders VALUES (11, 110, 'new'), (12, 120, 'new'), (13, 130, 'new');`,
			`UPDATE test_schema.orders SET note = 'updated' WHERE id IN (1, 2);`,
			`DELETE FROM test_schema.orders WHERE id = 3;`,
			`INSERT INTO test_schema.customers VALUES (6, 'customer 6'), (7, 'customer 7');`,
			`UPDATE test_schema.customers SET name = 'renamed' WHERE id = 1;`,
			`DELETE FROM test_schema.customers WHERE id IN (2, 3);`,
		},
		CleanupSQL: []string{
			`DROP SCHEMA IF EXISTS test_schema CASCADE;`,
		},
	})
	defer lm.Cleanup()

	err := lm.SetupContainers(context.Background())
	testutils.FatalIfError(t, err, "failed to setup containers")
	err = lm.SetupSchema()
	testutils.FatalIfError(t, err, "failed to setup schema")

	// The platform's database lives on the target container, apart from the
	// migration's target database, which end migration cleans up.
	cpDB, cpDSN := createControlPlaneDB(t, lm.GetTargetContainer())
	require.NoError(t, cptest.CreateSchema(cpDB))

	migrationID := uuid.New()
	t.Cleanup(func() {
		timeline, err := cptest.Timeline(cpDB, migrationID)
		if err != nil {
			t.Logf("timeline: %v", err)
		}
		t.Log("timeline of migration " + migrationID.String() + "\n" + timeline)
	})
	plan := func(steps ...string) uuid.UUID {
		id, err := cptest.PlanOperation(cpDB, migrationID, steps...)
		require.NoError(t, err)
		return id
	}
	migrateData := plan(cp.STEP_EXPORT_DATA_FROM_SOURCE, cp.STEP_IMPORT_DATA_TO_TARGET, cp.STEP_ARCHIVE_CHANGES)
	cutover := plan(cp.STEP_INITIATE_CUTOVER)
	endOp := plan(cp.STEP_END_MIGRATION)
	// What the platform sets for every command of the operation it launches.
	envFor := func(operationID uuid.UUID) []string {
		return []string{
			"CONTROL_PLANE_TYPE=" + cmd.YUGABYTEDB_CONTROL_PLANE,
			yugabytedb.DB_CONN_STRING_ENV_VAR + "=" + cpDSN,
			metadb.MigrationUUIDEnvVarName + "=" + migrationID.String(),
			cp.OPERATION_ID_ENV_VAR + "=" + operationID.String(),
		}
	}

	err = lm.StartExportDataWithEnv(true, nil, envFor(migrateData))
	testutils.FatalIfError(t, err, "failed to start export data")
	err = lm.StartImportDataWithEnv(true, nil, envFor(migrateData))
	testutils.FatalIfError(t, err, "failed to start import data")

	err = lm.WaitForSnapshotComplete(map[string]int64{
		`"test_schema"."orders"`:    10,
		`"test_schema"."customers"`: 5,
	}, 120)
	testutils.FatalIfError(t, err, "failed to wait for snapshot complete")

	voyagerMigrationID, err := lm.ReadMigrationUUID()
	require.NoError(t, err)
	require.Equal(t, migrationID.String(), voyagerMigrationID, "Voyager's migration uuid is the platform's")

	err = lm.startArchiveChanges(false, true, nil, envFor(migrateData))
	testutils.FatalIfError(t, err, "failed to start archive changes")

	err = lm.ExecuteSourceDelta()
	testutils.FatalIfError(t, err, "failed to execute source delta")
	changes := map[string]ChangesCount{
		`"test_schema"."orders"`:    {Inserts: 3, Updates: 2, Deletes: 1},
		`"test_schema"."customers"`: {Inserts: 2, Updates: 1, Deletes: 2},
	}
	err = lm.WaitForForwardStreamingComplete(changes, 120, 2)
	testutils.FatalIfError(t, err, "failed to wait for streaming complete")
	err = lm.ValidateDataConsistency([]string{`"test_schema"."orders"`, `"test_schema"."customers"`}, "id")
	testutils.FatalIfError(t, err, "failed to validate data consistency")

	// End migration may remove the metaDB, so read the names now.
	msr, err := lm.GetMetaDB().GetMigrationStatusRecord()
	require.NoError(t, err)
	require.NotEmpty(t, msr.PGReplicationSlotName)
	require.NotEmpty(t, msr.PGPublicationName)

	err = lm.InitiateCutoverToTargetWithEnv(false, nil, envFor(cutover))
	testutils.FatalIfError(t, err, "failed to initiate cutover")
	err = lm.WaitForCutoverComplete(0, 180)
	testutils.FatalIfError(t, err, "failed to wait for cutover complete")

	// Each command closes its step execution, and sends its final CDC counts,
	// only when it exits.
	for _, c := range []struct {
		name   string
		runner *testutils.VoyagerCommandRunner
	}{
		{"export data", lm.exportCmd},
		{"import data", lm.importCmd},
		{"archive changes", lm.archiveChangesCmd},
	} {
		err := c.runner.WaitForAsyncCompletion(5*time.Minute, time.Minute)
		require.NoError(t, err, "%s exit; stderr:\n%s", c.name, c.runner.Stderr())
	}

	err = lm.EndMigrationWithEnv(nil, false, envFor(endOp))
	testutils.FatalIfError(t, err, "failed to end migration")

	// ---- voyager_core ----

	attempts := cpAttempts(t, cpDB, migrationID)
	attemptOf := map[string]int64{}
	for _, a := range attempts {
		assert.Equal(t, "succeeded", a.Status, "step %s attempt %d: %s", a.Step, a.ID, a.ErrorMessage)
		assert.Empty(t, a.ErrorMessage, "step %s", a.Step)
		_, dup := attemptOf[a.Step]
		assert.False(t, dup, "step %s has more than one attempt", a.Step)
		attemptOf[a.Step] = a.ID
	}
	assert.ElementsMatch(t, []string{cp.STEP_EXPORT_DATA_FROM_SOURCE, cp.STEP_IMPORT_DATA_TO_TARGET,
		cp.STEP_ARCHIVE_CHANGES, cp.STEP_INITIATE_CUTOVER, cp.STEP_END_MIGRATION},
		lo.Keys(attemptOf), "one attempt per command")

	// Every entry each command writes in this flow, by the step that writes it.
	ownerOf := map[string]string{
		"data.snapshot_export_started":      cp.STEP_EXPORT_DATA_FROM_SOURCE,
		"data.snapshot_exported":            cp.STEP_EXPORT_DATA_FROM_SOURCE,
		"data.changes_export_started":       cp.STEP_EXPORT_DATA_FROM_SOURCE,
		"cutover.export_processing_started": cp.STEP_EXPORT_DATA_FROM_SOURCE,
		"data.changes_exported":             cp.STEP_EXPORT_DATA_FROM_SOURCE,
		"cutover.export_processed":          cp.STEP_EXPORT_DATA_FROM_SOURCE,
		"data.snapshot_import_started":      cp.STEP_IMPORT_DATA_TO_TARGET,
		"data.snapshot_imported":            cp.STEP_IMPORT_DATA_TO_TARGET,
		"data.changes_import_started":       cp.STEP_IMPORT_DATA_TO_TARGET,
		"cutover.import_processing_started": cp.STEP_IMPORT_DATA_TO_TARGET,
		"data.changes_imported":             cp.STEP_IMPORT_DATA_TO_TARGET,
		"cutover.import_processed":          cp.STEP_IMPORT_DATA_TO_TARGET,
		"archive_changes.started":           cp.STEP_ARCHIVE_CHANGES,
		"archive_changes.completed":         cp.STEP_ARCHIVE_CHANGES,
		"cutover.initiate_started":          cp.STEP_INITIATE_CUTOVER,
		"cutover.initiated":                 cp.STEP_INITIATE_CUTOVER,
		"migration.end_started":             cp.STEP_END_MIGRATION,
		"migration.ended":                   cp.STEP_END_MIGRATION,
	}
	entries := cpEntries(t, cpDB, migrationID)
	byName := map[string]cpEntry{}
	for _, e := range entries {
		owner, known := ownerOf[e.Name]
		if !assert.True(t, known, "unexpected entry %s", e.Name) {
			continue
		}
		assert.True(t, e.Value, "%s is set, never unset, in this flow", e.Name)
		assert.Equal(t, attemptOf[owner], e.Attempt.Int64, "%s is stamped with the %s attempt", e.Name, owner)
		_, dup := byName[e.Name]
		assert.False(t, dup, "%s written more than once", e.Name)
		byName[e.Name] = e
	}
	assert.ElementsMatch(t, lo.Keys(ownerOf), lo.Keys(byName), "migration_state entries")

	// One statement each: detecting cutover completes the changes phase.
	assert.Equal(t, byName["cutover.export_processing_started"].SetAt, byName["data.changes_exported"].SetAt)
	assert.Equal(t, byName["cutover.import_processing_started"].SetAt, byName["data.changes_imported"].SetAt)
	// Only pairs one process writes in order, or that a process exit
	// separates: the initiate command's cutover.initiated races the
	// exporter's and importer's detection of the request.
	for _, order := range [][2]string{
		{"data.snapshot_exported", "data.changes_export_started"},
		{"data.snapshot_imported", "data.changes_import_started"},
		{"cutover.initiate_started", "cutover.initiated"},
		{"cutover.export_processing_started", "cutover.export_processed"},
		{"cutover.import_processing_started", "cutover.import_processed"},
		{"cutover.import_processed", "migration.end_started"},
		{"migration.end_started", "migration.ended"},
	} {
		assert.False(t, byName[order[1]].SetAt.Before(byName[order[0]].SetAt), "%s before %s", order[0], order[1])
	}

	// The platform's backlog for a table is export minus import counts: zero.
	progress := cpProgress(t, cpDB, migrationID)
	exportAttempt, importAttempt := attemptOf[cp.STEP_EXPORT_DATA_FROM_SOURCE], attemptOf[cp.STEP_IMPORT_DATA_TO_TARGET]
	assert.Equal(t, map[string]cpProgressRow{
		"source/export test_schema.orders":    {Status: "completed", Rows: 10, Inserts: 3, Updates: 2, Deletes: 1, Attempt: exportAttempt},
		"source/export test_schema.customers": {Status: "completed", Rows: 5, Inserts: 2, Updates: 1, Deletes: 2, Attempt: exportAttempt},
		"target/import test_schema.orders":    {Status: "completed", Rows: 10, Inserts: 3, Updates: 2, Deletes: 1, Attempt: importAttempt},
		"target/import test_schema.customers": {Status: "completed", Rows: 5, Inserts: 2, Updates: 1, Deletes: 2, Attempt: importAttempt},
	}, progress)

	assert.Equal(t, []cpDocument{{
		Kind: "cdc_resources",
		Payload: map[string]any{"source_db_type": "postgresql",
			"replication_slot": msr.PGReplicationSlotName, "publication": msr.PGPublicationName},
		Version: "1.0",
		Attempt: exportAttempt,
	}}, cpDocuments(t, cpDB, migrationID))
}

// createControlPlaneDB creates a database of its own for voyager_core on the
// container, dropped at cleanup, and returns it with its DSN.
func createControlPlaneDB(t *testing.T, container testcontainers.TestContainer) (*sql.DB, string) {
	yb := container.(*testcontainers.YugabyteDBContainer)
	name := "voyager_cp_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	require.NoError(t, yb.CreateDatabase(name))
	dsnURL, err := url.Parse(yb.GetConnectionString())
	require.NoError(t, err)
	dsnURL.Path = "/" + name
	db, err := sql.Open("pgx", dsnURL.String())
	require.NoError(t, err)
	require.NoError(t, testutils.WaitForDBToBeReady(db))
	t.Cleanup(func() {
		db.Close()
		if err := yb.DropDatabase(name); err != nil {
			t.Logf("drop control plane database %s: %v", name, err)
		}
	})
	return db, dsnURL.String()
}

type cpAttempt struct {
	ID           int64
	Step         string
	Status       string
	ErrorMessage string
}

func cpAttempts(t *testing.T, db *sql.DB, migrationID uuid.UUID) []cpAttempt {
	rows, err := db.Query(`SELECT id, step, status, coalesce(error_message, '')
		FROM voyager_core.step_execution WHERE migration_id = $1 ORDER BY id`, migrationID)
	require.NoError(t, err)
	defer rows.Close()
	var out []cpAttempt
	for rows.Next() {
		var a cpAttempt
		require.NoError(t, rows.Scan(&a.ID, &a.Step, &a.Status, &a.ErrorMessage))
		out = append(out, a)
	}
	require.NoError(t, rows.Err())
	return out
}

type cpEntry struct {
	Name    string
	Value   bool
	SetAt   time.Time
	Attempt sql.NullInt64
}

func cpEntries(t *testing.T, db *sql.DB, migrationID uuid.UUID) []cpEntry {
	rows, err := db.Query(`SELECT name, value, set_at, step_execution_id
		FROM voyager_core.migration_state WHERE migration_id = $1 ORDER BY set_at, id`, migrationID)
	require.NoError(t, err)
	defer rows.Close()
	var out []cpEntry
	for rows.Next() {
		var e cpEntry
		require.NoError(t, rows.Scan(&e.Name, &e.Value, &e.SetAt, &e.Attempt))
		out = append(out, e)
	}
	require.NoError(t, rows.Err())
	return out
}

type cpProgressRow struct {
	Status                    string
	Rows                      int64
	Inserts, Updates, Deletes int64
	Attempt                   int64
}

// cpProgress is table_data_progress keyed by "db_role/direction schema.table".
func cpProgress(t *testing.T, db *sql.DB, migrationID uuid.UUID) map[string]cpProgressRow {
	rows, err := db.Query(`SELECT db_role || '/' || direction || ' ' || schema_name || '.' || table_name,
			status, snapshot_rows, cdc_inserts, cdc_updates, cdc_deletes, coalesce(step_execution_id, 0)
		FROM voyager_core.table_data_progress WHERE migration_id = $1`, migrationID)
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]cpProgressRow{}
	for rows.Next() {
		var key string
		var r cpProgressRow
		require.NoError(t, rows.Scan(&key, &r.Status, &r.Rows, &r.Inserts, &r.Updates, &r.Deletes, &r.Attempt))
		out[key] = r
	}
	require.NoError(t, rows.Err())
	return out
}

type cpDocument struct {
	Kind    string
	Payload map[string]any
	Version string
	Attempt int64
}

func cpDocuments(t *testing.T, db *sql.DB, migrationID uuid.UUID) []cpDocument {
	rows, err := db.Query(`SELECT kind, payload::text, payload_version, coalesce(step_execution_id, 0)
		FROM voyager_core.metadata WHERE migration_id = $1 ORDER BY generated_at, id`, migrationID)
	require.NoError(t, err)
	defer rows.Close()
	var out []cpDocument
	for rows.Next() {
		var d cpDocument
		var payload string
		require.NoError(t, rows.Scan(&d.Kind, &payload, &d.Version, &d.Attempt))
		require.NoError(t, json.Unmarshal([]byte(payload), &d.Payload), "payload %s", payload)
		out = append(out, d)
	}
	require.NoError(t, rows.Err())
	return out
}
