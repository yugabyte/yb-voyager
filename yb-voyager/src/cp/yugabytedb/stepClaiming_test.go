//go:build integration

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
package yugabytedb

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/cp"

	testcontainers "github.com/yugabyte/yb-voyager/yb-voyager/test/containers"
	testutils "github.com/yugabyte/yb-voyager/yb-voyager/test/utils"
)

// stepClaimSchemaDDL is what the platform adds for step claiming. Voyager
// never creates it, so the test does.
var stepClaimSchemaDDL = []string{
	`CREATE TABLE voyager_core.operation (
		id              uuid PRIMARY KEY,
		migration_id    uuid,
		sequence_id     bigint,
		issued_by       text,
		name            text,
		config          jsonb,
		idempotency_key text,
		created_at      timestamptz DEFAULT now()
	)`,
	`CREATE TABLE voyager_core.operation_step (
		id           bigserial PRIMARY KEY,
		operation_id uuid,
		step         text,
		ordinal      int,
		UNIQUE (operation_id, step)
	)`,
	`CREATE TABLE voyager_core.step_execution (
		id                bigserial PRIMARY KEY,
		migration_id      uuid NOT NULL,
		operation_step_id bigint NOT NULL,
		step              text NOT NULL,
		executor_ref      jsonb,
		started_at        timestamptz DEFAULT now(),
		last_heartbeat_at timestamptz DEFAULT now(),
		status            text DEFAULT 'running' CHECK (status IN ('running','succeeded','failed','stopped')),
		reason            text,
		error_message     text,
		finished_at       timestamptz
	)`,
	`CREATE UNIQUE INDEX one_running_per_step ON voyager_core.step_execution (migration_id, step) WHERE status = 'running'`,
	`ALTER TABLE voyager_core.migration_state ADD COLUMN step_execution_id bigint`,
	`ALTER TABLE voyager_core.metadata ADD COLUMN step_execution_id bigint`,
	`ALTER TABLE voyager_core.table_data_progress ADD COLUMN step_execution_id bigint`,
}

func TestStepClaiming(t *testing.T) {
	ctx := context.Background()

	yugabyteDBContainer := testcontainers.NewTestContainer("yugabytedb", nil)
	require.NoError(t, yugabyteDBContainer.Start(ctx), "Failed to start yugabytedb container")

	// The schema name voyager_core is fixed in the control plane, so this test
	// works in a database of its own and leaves the container's default
	// database to TestYugabyteDBControlPlaneWrites.
	adminDSN := yugabyteDBContainer.GetConnectionString()
	adminDB, err := sql.Open("pgx", adminDSN)
	require.NoError(t, err)
	defer adminDB.Close()
	require.NoError(t, testutils.WaitForDBToBeReady(adminDB))
	_, err = adminDB.Exec(`DROP DATABASE IF EXISTS step_claiming`)
	require.NoError(t, err)
	_, err = adminDB.Exec(`CREATE DATABASE step_claiming`)
	require.NoError(t, err)
	dsnURL, err := url.Parse(adminDSN)
	require.NoError(t, err)
	dsnURL.Path = "/step_claiming"
	dsn := dsnURL.String()
	db, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, testutils.WaitForDBToBeReady(db))

	t.Setenv(DB_CONN_STRING_ENV_VAR, dsn)
	t.Setenv(OPERATION_ID_ENV_VAR, "")
	t.Setenv(REPLACED_OPERATION_IDS_ENV_VAR, "")
	t.Setenv(STEP_EXECUTION_ID_ENV_VAR, "")
	t.Setenv(EXECUTOR_REF_ENV_VAR, "")

	for _, ddl := range controlPlaneSchemaDDL {
		_, err = db.Exec(ddl)
		require.NoError(t, err, ddl)
	}

	operationID := uuid.New()
	// newControlPlane is Init'ed with the operation env vars as set by the caller.
	newControlPlane := func(t *testing.T) *YugabyteDB {
		controlPlane := New(t.TempDir())
		controlPlane.heartbeatInterval = 100 * time.Millisecond
		require.NoError(t, controlPlane.Init())
		t.Cleanup(controlPlane.Finalize)
		return controlPlane
	}
	// plan registers an operation of migrationID with the given steps.
	plan := func(t *testing.T, migrationID uuid.UUID, steps ...string) uuid.UUID {
		id := uuid.New()
		_, err := db.Exec(`INSERT INTO voyager_core.operation (id, migration_id) VALUES ($1, $2)`, id, migrationID)
		require.NoError(t, err)
		for i, step := range steps {
			_, err := db.Exec(`INSERT INTO voyager_core.operation_step (operation_id, step, ordinal) VALUES ($1, $2, $3)`, id, step, i)
			require.NoError(t, err)
		}
		return id
	}
	withOperation := func(t *testing.T, id uuid.UUID) {
		t.Setenv(OPERATION_ID_ENV_VAR, id.String())
	}
	neverLost := func(t *testing.T) func(error) {
		return func(err error) { t.Errorf("unexpected loss of the step: %v", err) }
	}
	type attemptRow struct {
		id                    int64
		status                string
		reason, errorMessage  sql.NullString
		executorRef           sql.NullString
		finished              bool
		heartbeatAfterStarted bool
	}
	attempts := func(t *testing.T, migrationID uuid.UUID, step string) []attemptRow {
		rows, err := db.Query(`SELECT id, status, reason, error_message, executor_ref::text, finished_at IS NOT NULL,
				last_heartbeat_at > started_at
			FROM voyager_core.step_execution WHERE migration_id = $1 AND step = $2 ORDER BY id`, migrationID, step)
		require.NoError(t, err)
		defer rows.Close()
		var result []attemptRow
		for rows.Next() {
			var r attemptRow
			require.NoError(t, rows.Scan(&r.id, &r.status, &r.reason, &r.errorMessage, &r.executorRef, &r.finished, &r.heartbeatAfterStarted))
			result = append(result, r)
		}
		require.NoError(t, rows.Err())
		return result
	}
	stampedEntries := func(t *testing.T, migrationID uuid.UUID) map[string]sql.NullInt64 {
		rows, err := db.Query(`SELECT name, step_execution_id FROM voyager_core.migration_state WHERE migration_id = $1`, migrationID)
		require.NoError(t, err)
		defer rows.Close()
		result := map[string]sql.NullInt64{}
		for rows.Next() {
			var name string
			var id sql.NullInt64
			require.NoError(t, rows.Scan(&name, &id))
			result[name] = id
		}
		require.NoError(t, rows.Err())
		return result
	}
	// rowStamp is the step_execution_id of the migration's single table_data_progress row.
	rowStamp := func(t *testing.T, migrationID uuid.UUID) sql.NullInt64 {
		var id sql.NullInt64
		require.NoError(t, db.QueryRow(`SELECT step_execution_id FROM voyager_core.table_data_progress WHERE migration_id = $1`, migrationID).Scan(&id))
		return id
	}
	progress := func(migrationID uuid.UUID, rows int64) []TableProgress {
		return []TableProgress{{MigrationUUID: migrationID, EventType: "EXPORT DATA", SchemaName: "public", TableName: "orders",
			Status: STATUS_IN_PROGRESS, TotalRowCount: 10, CompletedRowCount: rows}}
	}
	cdcCounts := func(migrationID uuid.UUID, inserts int64) []TableCDCCounts {
		return []TableCDCCounts{{MigrationUUID: migrationID, EventType: "EXPORT CHANGES", SchemaName: "public", TableName: "orders", Inserts: inserts}}
	}
	waitFor := func(t *testing.T, what string, cond func() bool) {
		deadline := time.Now().Add(15 * time.Second)
		for !cond() {
			require.True(t, time.Now().Before(deadline), "timed out waiting for %s", what)
			time.Sleep(50 * time.Millisecond)
		}
	}
	sendEvent := func(t *testing.T, controlPlane *YugabyteDB, migrationID uuid.UUID, eventType, status, payload string) error {
		return controlPlane.sendMigrationEvent(MigrationEvent{
			MigrationUUID: migrationID, EventType: eventType, Status: status, Payload: payload})
	}

	t.Run("environment is validated", func(t *testing.T) {
		t.Setenv(OPERATION_ID_ENV_VAR, "not-a-uuid")
		assert.ErrorContains(t, New(t.TempDir()).Init(), OPERATION_ID_ENV_VAR)

		t.Setenv(OPERATION_ID_ENV_VAR, uuid.NewString())
		for _, executorRef := range []string{"not json", `["a"]`, "null", `"x"`} {
			t.Setenv(EXECUTOR_REF_ENV_VAR, executorRef)
			assert.ErrorContains(t, New(t.TempDir()).Init(), EXECUTOR_REF_ENV_VAR, executorRef)
		}
	})

	t.Run("init fails fast when the platform tables are missing", func(t *testing.T) {
		withOperation(t, operationID)
		assert.ErrorContains(t, New(t.TempDir()).Init(), "table voyager_core.operation does not exist")
	})

	for _, ddl := range stepClaimSchemaDDL {
		_, err = db.Exec(ddl)
		require.NoError(t, err, ddl)
	}

	t.Run("init fails fast when a column is missing", func(t *testing.T) {
		withOperation(t, operationID)
		_, err := db.Exec(`ALTER TABLE voyager_core.metadata DROP COLUMN step_execution_id`)
		require.NoError(t, err)
		assert.ErrorContains(t, New(t.TempDir()).Init(),
			"column step_execution_id of table voyager_core.metadata does not exist")
		_, err = db.Exec(`ALTER TABLE voyager_core.metadata ADD COLUMN step_execution_id bigint`)
		require.NoError(t, err)

		_, err = db.Exec(`ALTER TABLE voyager_core.table_data_progress DROP COLUMN step_execution_id`)
		require.NoError(t, err)
		assert.ErrorContains(t, New(t.TempDir()).Init(),
			"column step_execution_id of table voyager_core.table_data_progress does not exist")
		_, err = db.Exec(`ALTER TABLE voyager_core.table_data_progress ADD COLUMN step_execution_id bigint`)
		require.NoError(t, err)
	})

	t.Run("operation id unset: no claim, no rows, no stamp", func(t *testing.T) {
		migrationID := uuid.New()
		controlPlane := newControlPlane(t)
		assert.False(t, controlPlane.stepClaimingEnabled())
		require.NoError(t, sendEvent(t, controlPlane, migrationID, "EXPORT SCHEMA", STATUS_IN_PROGRESS, ""))
		require.NoError(t, sendEvent(t, controlPlane, migrationID, "EXPORT SCHEMA", STATUS_COMPLETED, ""))

		assert.Equal(t, map[string]sql.NullInt64{
			"schema.export_started": {}, "schema.exported": {},
		}, stampedEntries(t, migrationID))
		var count int
		require.NoError(t, db.QueryRow(`SELECT count(*) FROM voyager_core.step_execution WHERE migration_id = $1`, migrationID).Scan(&count))
		assert.Equal(t, 0, count)

		require.NoError(t, controlPlane.sendTableDataProgress(progress(migrationID, 3)))
		assert.Equal(t, sql.NullInt64{}, rowStamp(t, migrationID))
		require.NoError(t, controlPlane.sendTableCDCCounts(cdcCounts(migrationID, 2)))
		assert.Equal(t, sql.NullInt64{}, rowStamp(t, migrationID))
	})

	t.Run("claim, heartbeat, stamped entries; the done event leaves the step running", func(t *testing.T) {
		migrationID := uuid.New()
		withOperation(t, plan(t, migrationID, cp.STEP_ASSESS_MIGRATION, cp.STEP_EXPORT_SCHEMA))
		t.Setenv(EXECUTOR_REF_ENV_VAR, `{"executor_id":"pod-1"}`)
		controlPlane := newControlPlane(t)
		require.True(t, controlPlane.stepClaimingEnabled())

		require.NoError(t, controlPlane.claimStep(migrationID, cp.STEP_EXPORT_SCHEMA, neverLost(t)))
		running := attempts(t, migrationID, cp.STEP_EXPORT_SCHEMA)
		require.Len(t, running, 1)
		assert.Equal(t, "running", running[0].status)
		assert.JSONEq(t, `{"executor_id":"pod-1"}`, running[0].executorRef.String)
		attemptID := running[0].id

		waitFor(t, "a heartbeat", func() bool { return attempts(t, migrationID, cp.STEP_EXPORT_SCHEMA)[0].heartbeatAfterStarted })

		require.NoError(t, sendEvent(t, controlPlane, migrationID, "EXPORT SCHEMA", STATUS_IN_PROGRESS, ""))
		// A phase that is not the attempt's own step is stamped but does not close it.
		require.NoError(t, sendEvent(t, controlPlane, migrationID, "ASSESS MIGRATION", STATUS_COMPLETED, `{"PayloadVersion":"1.8"}`))
		assert.Equal(t, "running", attempts(t, migrationID, cp.STEP_EXPORT_SCHEMA)[0].status)
		var metadataStamp sql.NullInt64
		require.NoError(t, db.QueryRow(`SELECT step_execution_id FROM voyager_core.metadata WHERE migration_id = $1`, migrationID).Scan(&metadataStamp))
		assert.Equal(t, sql.NullInt64{Int64: attemptID, Valid: true}, metadataStamp)

		// table_data_progress carries the step execution that last wrote the row.
		require.NoError(t, controlPlane.sendTableDataProgress(progress(migrationID, 3)))
		assert.Equal(t, sql.NullInt64{Int64: attemptID, Valid: true}, rowStamp(t, migrationID))

		require.NoError(t, sendEvent(t, controlPlane, migrationID, "EXPORT SCHEMA", STATUS_COMPLETED, ""))
		stillRunning := attempts(t, migrationID, cp.STEP_EXPORT_SCHEMA)
		require.Len(t, stillRunning, 1)
		assert.Equal(t, "running", stillRunning[0].status)
		assert.False(t, stillRunning[0].finished)
		stamp := sql.NullInt64{Int64: attemptID, Valid: true}
		assert.Equal(t, map[string]sql.NullInt64{
			"schema.export_started": stamp, "schema.exported": stamp, "assessment.completed": stamp,
		}, stampedEntries(t, migrationID))

		require.NoError(t, controlPlane.CloseStep(nil))
		closed := attempts(t, migrationID, cp.STEP_EXPORT_SCHEMA)
		require.Len(t, closed, 1)
		assert.Equal(t, "succeeded", closed[0].status)
		assert.True(t, closed[0].finished)

		// Later closes are no-ops, and later writes are rejected, not left unstamped.
		require.NoError(t, controlPlane.CloseStep(errors.New("late")))
		assert.Equal(t, "succeeded", attempts(t, migrationID, cp.STEP_EXPORT_SCHEMA)[0].status)
		assert.ErrorContains(t, sendEvent(t, controlPlane, migrationID, "IMPORT SCHEMA", STATUS_IN_PROGRESS, ""),
			"IMPORT SCHEMA not recorded: step claiming is on but no step execution is held")
		assert.NotContains(t, stampedEntries(t, migrationID), "schema.import_started")

		// The row keeps the stamp of the step execution that wrote it; a refused write changes nothing.
		assert.ErrorContains(t, controlPlane.sendTableDataProgress(progress(migrationID, 9)),
			"table data progress not recorded: step claiming is on but no step execution is held")
		assert.ErrorContains(t, controlPlane.sendTableCDCCounts(cdcCounts(migrationID, 9)),
			"table CDC counts not recorded: step claiming is on but no step execution is held")
		assert.Equal(t, sql.NullInt64{Int64: attemptID, Valid: true}, rowStamp(t, migrationID))
		var snapshotRows, cdcInserts int64
		require.NoError(t, db.QueryRow(`SELECT snapshot_rows, cdc_inserts FROM voyager_core.table_data_progress WHERE migration_id = $1`, migrationID).Scan(&snapshotRows, &cdcInserts))
		assert.Equal(t, []int64{3, 0}, []int64{snapshotRows, cdcInserts})
	})

	t.Run("a failed write of the step's own done event closes the step failed", func(t *testing.T) {
		migrationID := uuid.New()
		withOperation(t, plan(t, migrationID, cp.STEP_ASSESS_MIGRATION))
		controlPlane := newControlPlane(t)
		require.NoError(t, controlPlane.claimStep(migrationID, cp.STEP_ASSESS_MIGRATION, neverLost(t)))

		// A payload that is not JSON fails before any statement runs.
		require.Error(t, sendEvent(t, controlPlane, migrationID, "ASSESS MIGRATION", STATUS_COMPLETED, "not json"))
		assert.Equal(t, "running", attempts(t, migrationID, cp.STEP_ASSESS_MIGRATION)[0].status)

		require.NoError(t, controlPlane.CloseStep(nil))
		got := attempts(t, migrationID, cp.STEP_ASSESS_MIGRATION)
		require.Len(t, got, 1)
		assert.Equal(t, "failed", got[0].status)
		assert.Contains(t, got[0].errorMessage.String,
			"recording the step's completion in the control plane failed: payload version of the assessment document")
		assert.NotContains(t, stampedEntries(t, migrationID), "assessment.completed")
	})

	t.Run("finalize's done event, not import schema's, can fail finalize-schema", func(t *testing.T) {
		migrationID := uuid.New()
		withOperation(t, plan(t, migrationID, cp.STEP_FINALIZE_SCHEMA))
		controlPlane := newControlPlane(t)
		require.NoError(t, controlPlane.claimStep(migrationID, cp.STEP_FINALIZE_SCHEMA, neverLost(t)))
		assert.Nil(t, controlPlane.stepExecutionOwningDoneEvent("IMPORT SCHEMA"))
		held := controlPlane.stepExecutionOwningDoneEvent("FINALIZE SCHEMA")
		require.NotNil(t, held)

		held.recordDoneErr(errors.New("writing schema.finalized failed"))
		require.NoError(t, controlPlane.CloseStep(nil))
		got := attempts(t, migrationID, cp.STEP_FINALIZE_SCHEMA)
		require.Len(t, got, 1)
		assert.Equal(t, "failed", got[0].status)
		assert.Contains(t, got[0].errorMessage.String, "writing schema.finalized failed")
	})

	t.Run("initiate cutover's done event fails initiate-cutover", func(t *testing.T) {
		migrationID := uuid.New()
		withOperation(t, plan(t, migrationID, cp.STEP_INITIATE_CUTOVER))
		controlPlane := newControlPlane(t)
		require.NoError(t, controlPlane.claimStep(migrationID, cp.STEP_INITIATE_CUTOVER, neverLost(t)))
		held := controlPlane.stepExecutionOwningDoneEvent("INITIATE CUTOVER")
		require.NotNil(t, held)

		held.recordDoneErr(errors.New("writing cutover.initiated failed"))
		require.NoError(t, controlPlane.CloseStep(nil))
		got := attempts(t, migrationID, cp.STEP_INITIATE_CUTOVER)
		require.Len(t, got, 1)
		assert.Equal(t, "failed", got[0].status)
		assert.Contains(t, got[0].errorMessage.String, "writing cutover.initiated failed")
	})

	t.Run("a command error wins over a failed done write", func(t *testing.T) {
		migrationID := uuid.New()
		withOperation(t, plan(t, migrationID, cp.STEP_ASSESS_MIGRATION))
		controlPlane := newControlPlane(t)
		require.NoError(t, controlPlane.claimStep(migrationID, cp.STEP_ASSESS_MIGRATION, neverLost(t)))
		require.Error(t, sendEvent(t, controlPlane, migrationID, "ASSESS MIGRATION", STATUS_COMPLETED, "not json"))

		require.NoError(t, controlPlane.CloseStep(errors.New("saving the assessment config failed")))
		got := attempts(t, migrationID, cp.STEP_ASSESS_MIGRATION)
		assert.Equal(t, "failed", got[0].status)
		assert.Equal(t, "saving the assessment config failed", got[0].errorMessage.String)
	})

	t.Run("another phase's failed done write does not fail the step", func(t *testing.T) {
		migrationID := uuid.New()
		withOperation(t, plan(t, migrationID, cp.STEP_EXPORT_SCHEMA))
		controlPlane := newControlPlane(t)
		require.NoError(t, controlPlane.claimStep(migrationID, cp.STEP_EXPORT_SCHEMA, neverLost(t)))
		require.Error(t, sendEvent(t, controlPlane, migrationID, "ASSESS MIGRATION", STATUS_COMPLETED, "not json"))

		require.NoError(t, controlPlane.CloseStep(nil))
		assert.Equal(t, "succeeded", attempts(t, migrationID, cp.STEP_EXPORT_SCHEMA)[0].status)
	})

	t.Run("claiming on with no step execution held writes nothing", func(t *testing.T) {
		migrationID := uuid.New()
		withOperation(t, plan(t, migrationID, cp.STEP_EXPORT_SCHEMA, cp.STEP_ASSESS_MIGRATION))
		controlPlane := newControlPlane(t)
		require.True(t, controlPlane.stepClaimingEnabled())
		require.Nil(t, controlPlane.activeStepExecutionID())

		assert.ErrorContains(t, sendEvent(t, controlPlane, migrationID, "EXPORT SCHEMA", STATUS_IN_PROGRESS, ""),
			"EXPORT SCHEMA not recorded: step claiming is on but no step execution is held")
		assert.ErrorContains(t, sendEvent(t, controlPlane, migrationID, "ASSESS MIGRATION", STATUS_COMPLETED, `{"PayloadVersion":"1.8"}`),
			"ASSESS MIGRATION not recorded: step claiming is on but no step execution is held")
		assert.Empty(t, stampedEntries(t, migrationID))
		var metadataRows int
		require.NoError(t, db.QueryRow(`SELECT count(*) FROM voyager_core.metadata WHERE migration_id = $1`, migrationID).Scan(&metadataRows))
		assert.Equal(t, 0, metadataRows)
	})

	t.Run("an attempt closed by the control plane is reported by the heartbeat", func(t *testing.T) {
		migrationID := uuid.New()
		withOperation(t, plan(t, migrationID, cp.STEP_EXPORT_SCHEMA))
		controlPlane := newControlPlane(t)
		lost := make(chan error, 1)
		require.NoError(t, controlPlane.claimStep(migrationID, cp.STEP_EXPORT_SCHEMA, func(err error) { lost <- err }))

		_, err := db.Exec(`UPDATE voyager_core.step_execution SET status = 'stopped', finished_at = now() WHERE migration_id = $1`, migrationID)
		require.NoError(t, err)
		select {
		case err := <-lost:
			assert.ErrorContains(t, err, "closed by the control plane")
		case <-time.After(15 * time.Second):
			t.Fatal("the heartbeat did not report the lost attempt")
		}

		assert.Equal(t, "stopped", attempts(t, migrationID, cp.STEP_EXPORT_SCHEMA)[0].status)
		// The exit path must not overwrite what closed it.
		assert.ErrorContains(t, controlPlane.CloseStep(errors.New("exit")), "it is no longer running")
		assert.Equal(t, "stopped", attempts(t, migrationID, cp.STEP_EXPORT_SCHEMA)[0].status)
	})

	t.Run("failing heartbeats do not stop the command", func(t *testing.T) {
		migrationID := uuid.New()
		withOperation(t, plan(t, migrationID, cp.STEP_EXPORT_SCHEMA))
		controlPlane := newControlPlane(t)
		controlPlane.heartbeatInterval = 50 * time.Millisecond
		lost := make(chan error, 1)
		require.NoError(t, controlPlane.claimStep(migrationID, cp.STEP_EXPORT_SCHEMA, func(err error) { lost <- err }))

		controlPlane.stepExecutionMu.Lock()
		execution := controlPlane.stepExecution
		controlPlane.stepExecutionMu.Unlock()
		execution.pool.Close()

		// A negative check: 20 failing ticks must not report the step as lost.
		select {
		case err := <-lost:
			t.Fatalf("failing heartbeats stopped the command: %v", err)
		case <-time.After(20 * controlPlane.heartbeatInterval):
		}
		assert.Equal(t, "running", attempts(t, migrationID, cp.STEP_EXPORT_SCHEMA)[0].status)
		assert.ErrorContains(t, controlPlane.CloseStep(nil), "close step execution")
	})

	t.Run("failure closes the attempt with the error", func(t *testing.T) {
		migrationID := uuid.New()
		withOperation(t, plan(t, migrationID, cp.STEP_IMPORT_DATA_TO_TARGET))
		controlPlane := newControlPlane(t)
		require.NoError(t, controlPlane.claimStep(migrationID, cp.STEP_IMPORT_DATA_TO_TARGET, neverLost(t)))

		require.NoError(t, controlPlane.CloseStep(errors.New("target unreachable")))
		got := attempts(t, migrationID, cp.STEP_IMPORT_DATA_TO_TARGET)
		require.Len(t, got, 1)
		assert.Equal(t, "failed", got[0].status)
		assert.Equal(t, "target unreachable", got[0].errorMessage.String)
		assert.True(t, got[0].finished)
		assert.False(t, got[0].executorRef.Valid)
	})

	t.Run("a step that never sent its done event closes succeeded", func(t *testing.T) {
		migrationID := uuid.New()
		withOperation(t, plan(t, migrationID, cp.STEP_END_MIGRATION))
		controlPlane := newControlPlane(t)
		require.NoError(t, controlPlane.claimStep(migrationID, cp.STEP_END_MIGRATION, neverLost(t)))
		require.NoError(t, controlPlane.CloseStep(nil))
		assert.Equal(t, "succeeded", attempts(t, migrationID, cp.STEP_END_MIGRATION)[0].status)
	})

	// leaveRunning inserts the attempt a killed process of operation leaves behind.
	leaveRunning := func(t *testing.T, migrationID, operation uuid.UUID, step string, heartbeatAge time.Duration) int64 {
		var id int64
		require.NoError(t, db.QueryRow(`INSERT INTO voyager_core.step_execution (migration_id, operation_step_id, step, last_heartbeat_at)
			SELECT $1, id, step, now() - $4::interval FROM voyager_core.operation_step WHERE operation_id = $2 AND step = $3
			RETURNING id`, migrationID, operation, step, heartbeatAge.String()).Scan(&id))
		return id
	}
	const fresh, stale = 30 * time.Second, 3 * time.Minute
	assertClosed := func(t *testing.T, got attemptRow, id int64, reason, errorMessage string) {
		assert.Equal(t, id, got.id)
		assert.Equal(t, "failed", got.status)
		assert.Equal(t, reason, got.reason.String)
		assert.Contains(t, got.errorMessage.String, errorMessage)
		assert.True(t, got.finished)
	}
	assertStillRunning := func(t *testing.T, got attemptRow, id int64) {
		assert.Equal(t, attemptRow{id: id, status: "running"}, got)
	}

	t.Run("this operation's stale attempt is closed and the step claimed", func(t *testing.T) {
		migrationID := uuid.New()
		operation := plan(t, migrationID, cp.STEP_EXPORT_SCHEMA)
		killed := leaveRunning(t, migrationID, operation, cp.STEP_EXPORT_SCHEMA, stale)

		withOperation(t, operation)
		controlPlane := newControlPlane(t)
		require.NoError(t, controlPlane.claimStep(migrationID, cp.STEP_EXPORT_SCHEMA, neverLost(t)))
		got := attempts(t, migrationID, cp.STEP_EXPORT_SCHEMA)
		require.Len(t, got, 2)
		assertClosed(t, got[0], killed, STEP_EXECUTION_REASON_LEASE_EXPIRED, "stopped heartbeating")
		assert.Equal(t, *controlPlane.activeStepExecutionID(), got[1].id)
		assert.Equal(t, "running", got[1].status)
		require.NoError(t, controlPlane.CloseStep(nil))
	})

	t.Run("this operation's fresh attempt makes the claim fail and is left unchanged", func(t *testing.T) {
		migrationID := uuid.New()
		operation := plan(t, migrationID, cp.STEP_EXPORT_SCHEMA)
		live := leaveRunning(t, migrationID, operation, cp.STEP_EXPORT_SCHEMA, fresh)

		withOperation(t, operation)
		assert.ErrorContains(t, newControlPlane(t).claimStep(migrationID, cp.STEP_EXPORT_SCHEMA, neverLost(t)), "is already running")
		got := attempts(t, migrationID, cp.STEP_EXPORT_SCHEMA)
		require.Len(t, got, 1)
		assertStillRunning(t, got[0], live)
	})

	t.Run("a replaced operation's attempt is closed however fresh, at the claimed step only", func(t *testing.T) {
		migrationID := uuid.New()
		replaced := plan(t, migrationID, cp.STEP_EXPORT_DATA_FROM_SOURCE, cp.STEP_IMPORT_DATA_TO_TARGET)
		neverClaimed := plan(t, migrationID, cp.STEP_EXPORT_DATA_FROM_SOURCE)
		exportLeft := leaveRunning(t, migrationID, replaced, cp.STEP_EXPORT_DATA_FROM_SOURCE, fresh)
		importLeft := leaveRunning(t, migrationID, replaced, cp.STEP_IMPORT_DATA_TO_TARGET, fresh)

		operation := plan(t, migrationID, cp.STEP_EXPORT_DATA_FROM_SOURCE)
		withOperation(t, operation)
		t.Setenv(REPLACED_OPERATION_IDS_ENV_VAR, neverClaimed.String()+","+replaced.String())
		controlPlane := newControlPlane(t)
		require.NoError(t, controlPlane.claimStep(migrationID, cp.STEP_EXPORT_DATA_FROM_SOURCE, neverLost(t)))

		exports := attempts(t, migrationID, cp.STEP_EXPORT_DATA_FROM_SOURCE)
		require.Len(t, exports, 2)
		assertClosed(t, exports[0], exportLeft, STEP_EXECUTION_REASON_OPERATION_REPLACED, "operation "+operation.String()+" replaced this one")
		assert.Equal(t, "running", exports[1].status)
		imports := attempts(t, migrationID, cp.STEP_IMPORT_DATA_TO_TARGET)
		require.Len(t, imports, 1)
		assertStillRunning(t, imports[0], importLeft)
		require.NoError(t, controlPlane.CloseStep(nil))
	})

	t.Run("an unlisted operation's attempt makes the claim fail even when stale", func(t *testing.T) {
		migrationID := uuid.New()
		unlisted := plan(t, migrationID, cp.STEP_EXPORT_SCHEMA)
		left := leaveRunning(t, migrationID, unlisted, cp.STEP_EXPORT_SCHEMA, stale)

		withOperation(t, plan(t, migrationID, cp.STEP_EXPORT_SCHEMA))
		t.Setenv(REPLACED_OPERATION_IDS_ENV_VAR, uuid.NewString())
		assert.ErrorContains(t, newControlPlane(t).claimStep(migrationID, cp.STEP_EXPORT_SCHEMA, neverLost(t)), "is already running")
		got := attempts(t, migrationID, cp.STEP_EXPORT_SCHEMA)
		require.Len(t, got, 1)
		assertStillRunning(t, got[0], left)
	})

	t.Run("a listed operation of another migration is left unchanged", func(t *testing.T) {
		migrationID, otherMigration := uuid.New(), uuid.New()
		foreign := plan(t, otherMigration, cp.STEP_EXPORT_SCHEMA)
		left := leaveRunning(t, otherMigration, foreign, cp.STEP_EXPORT_SCHEMA, stale)

		withOperation(t, plan(t, migrationID, cp.STEP_EXPORT_SCHEMA))
		t.Setenv(REPLACED_OPERATION_IDS_ENV_VAR, foreign.String())
		controlPlane := newControlPlane(t)
		require.NoError(t, controlPlane.claimStep(migrationID, cp.STEP_EXPORT_SCHEMA, neverLost(t)))
		assertStillRunning(t, attempts(t, otherMigration, cp.STEP_EXPORT_SCHEMA)[0], left)
		require.NoError(t, controlPlane.CloseStep(nil))
	})

	t.Run("a claim that fails closes nothing", func(t *testing.T) {
		migrationID := uuid.New()
		operation := plan(t, migrationID, cp.STEP_EXPORT_SCHEMA)
		left := leaveRunning(t, migrationID, operation, cp.STEP_EXPORT_SCHEMA, stale)
		withOperation(t, operation)
		controlPlane := newControlPlane(t)
		// The insert fails after the close: executor_ref is not JSON.
		controlPlane.claimingEnv.executorRef = lo.ToPtr("not json")

		require.ErrorContains(t, controlPlane.claimStep(migrationID, cp.STEP_EXPORT_SCHEMA, neverLost(t)), "insert step execution")
		got := attempts(t, migrationID, cp.STEP_EXPORT_SCHEMA)
		require.Len(t, got, 1)
		assertStillRunning(t, got[0], left)
	})

	t.Run("of two claims racing for a stale attempt, one succeeds", func(t *testing.T) {
		migrationID := uuid.New()
		operation := plan(t, migrationID, cp.STEP_EXPORT_SCHEMA)
		killed := leaveRunning(t, migrationID, operation, cp.STEP_EXPORT_SCHEMA, stale)
		withOperation(t, operation)
		racers := []*YugabyteDB{newControlPlane(t), newControlPlane(t)}
		errs := make([]error, len(racers))
		var wg sync.WaitGroup
		for i, racer := range racers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = racer.claimStep(migrationID, cp.STEP_EXPORT_SCHEMA, neverLost(t))
			}()
		}
		wg.Wait()

		assert.Len(t, lo.Compact(errs), 1, "claim errors: %v", errs)
		got := attempts(t, migrationID, cp.STEP_EXPORT_SCHEMA)
		require.Len(t, got, 2)
		assertClosed(t, got[0], killed, STEP_EXECUTION_REASON_LEASE_EXPIRED, "stopped heartbeating")
		assert.Equal(t, "running", got[1].status)
		for _, racer := range racers {
			require.NoError(t, racer.CloseStep(nil))
		}
	})

	t.Run("a process whose attempt a later claim closed is told to stop", func(t *testing.T) {
		migrationID := uuid.New()
		cutOff := plan(t, migrationID, cp.STEP_EXPORT_SCHEMA)
		withOperation(t, cutOff)
		lost := make(chan error, 1)
		require.NoError(t, newControlPlane(t).claimStep(migrationID, cp.STEP_EXPORT_SCHEMA, func(err error) { lost <- err }))

		withOperation(t, plan(t, migrationID, cp.STEP_EXPORT_SCHEMA))
		t.Setenv(REPLACED_OPERATION_IDS_ENV_VAR, cutOff.String())
		replacement := newControlPlane(t)
		require.NoError(t, replacement.claimStep(migrationID, cp.STEP_EXPORT_SCHEMA, neverLost(t)))
		select {
		case err := <-lost:
			assert.ErrorContains(t, err, "closed by the control plane")
		case <-time.After(15 * time.Second):
			t.Fatal("the heartbeat did not report the closed attempt")
		}
		require.NoError(t, replacement.CloseStep(nil))
	})

	t.Run("a live attempt makes a second claim fail", func(t *testing.T) {
		migrationID := uuid.New()
		withOperation(t, plan(t, migrationID, cp.STEP_EXPORT_SCHEMA))
		first := newControlPlane(t)
		require.NoError(t, first.claimStep(migrationID, cp.STEP_EXPORT_SCHEMA, neverLost(t)))

		second := newControlPlane(t)
		err := second.claimStep(migrationID, cp.STEP_EXPORT_SCHEMA, neverLost(t))
		assert.ErrorContains(t, err, "already running")
		got := attempts(t, migrationID, cp.STEP_EXPORT_SCHEMA)
		require.Len(t, got, 1)
		assert.Equal(t, "running", got[0].status)
		require.NoError(t, first.CloseStep(nil))
	})

	t.Run("an unplanned step or a foreign operation fails before any row", func(t *testing.T) {
		migrationID := uuid.New()
		withOperation(t, plan(t, migrationID, cp.STEP_ASSESS_MIGRATION))
		controlPlane := newControlPlane(t)
		assert.ErrorContains(t, controlPlane.claimStep(migrationID, cp.STEP_EXPORT_SCHEMA, neverLost(t)), "is not planned for operation")

		otherMigration := uuid.New()
		assert.ErrorContains(t, controlPlane.claimStep(otherMigration, cp.STEP_ASSESS_MIGRATION, neverLost(t)), "belongs to migration")

		var count int
		require.NoError(t, db.QueryRow(`SELECT count(*) FROM voyager_core.step_execution WHERE migration_id IN ($1, $2)`,
			migrationID, otherMigration).Scan(&count))
		assert.Equal(t, 0, count)
	})

	t.Run("a child joins the parent's step execution", func(t *testing.T) {
		migrationID := uuid.New()
		withOperation(t, plan(t, migrationID, cp.STEP_EXPORT_SCHEMA))
		parent := newControlPlane(t)
		require.NoError(t, parent.claimStep(migrationID, cp.STEP_EXPORT_SCHEMA, neverLost(t)))
		parentID := *parent.activeStepExecutionID()

		t.Setenv(OPERATION_ID_ENV_VAR, "")
		t.Setenv(STEP_EXECUTION_ID_ENV_VAR, strconv.FormatInt(parentID, 10))
		child := newControlPlane(t)
		require.True(t, child.stepClaimingEnabled())
		require.NoError(t, child.claimStep(migrationID, cp.STEP_ASSESS_MIGRATION, neverLost(t)))
		require.NotNil(t, child.activeStepExecutionID())
		assert.Equal(t, parentID, *child.activeStepExecutionID())

		require.NoError(t, sendEvent(t, child, migrationID, "ASSESS MIGRATION", STATUS_IN_PROGRESS, ""))
		require.NoError(t, sendEvent(t, child, migrationID, "ASSESS MIGRATION", STATUS_COMPLETED, `{"PayloadVersion":"1.8"}`))
		assert.Equal(t, map[string]sql.NullInt64{
			"assessment.started":   {Int64: parentID, Valid: true},
			"assessment.completed": {Int64: parentID, Valid: true},
		}, stampedEntries(t, migrationID))

		require.NoError(t, child.CloseStep(nil))
		got := attempts(t, migrationID, cp.STEP_EXPORT_SCHEMA)
		require.Len(t, got, 1)
		assert.Equal(t, "running", got[0].status)
		assert.False(t, got[0].finished)

		require.NoError(t, parent.CloseStep(nil))
		assert.Equal(t, "succeeded", attempts(t, migrationID, cp.STEP_EXPORT_SCHEMA)[0].status)
	})

	t.Run("joining fails for a closed, foreign or missing step execution", func(t *testing.T) {
		migrationID := uuid.New()
		withOperation(t, plan(t, migrationID, cp.STEP_EXPORT_SCHEMA))
		parent := newControlPlane(t)
		require.NoError(t, parent.claimStep(migrationID, cp.STEP_EXPORT_SCHEMA, neverLost(t)))
		parentID := *parent.activeStepExecutionID()

		join := func(t *testing.T, id int64, forMigration uuid.UUID) error {
			t.Setenv(OPERATION_ID_ENV_VAR, "")
			t.Setenv(STEP_EXECUTION_ID_ENV_VAR, strconv.FormatInt(id, 10))
			return newControlPlane(t).claimStep(forMigration, cp.STEP_ASSESS_MIGRATION, neverLost(t))
		}
		assert.ErrorContains(t, join(t, parentID, uuid.New()), "belongs to migration")
		assert.ErrorContains(t, join(t, parentID+1000000, migrationID), "does not exist")

		require.NoError(t, parent.CloseStep(nil))
		assert.ErrorContains(t, join(t, parentID, migrationID), "is succeeded, not running")
	})

	t.Run("both env vars set fails Init", func(t *testing.T) {
		withOperation(t, operationID)
		t.Setenv(STEP_EXECUTION_ID_ENV_VAR, "1")
		assert.ErrorContains(t, New(t.TempDir()).Init(), "must not both be set")
	})
}
