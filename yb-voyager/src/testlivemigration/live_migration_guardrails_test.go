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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	testutils "github.com/yugabyte/yb-voyager/yb-voyager/test/utils"
)

// TestLiveMigrationRejectsChangedNumEventChannelsOnResume verifies that
// NUM_EVENT_CHANNELS cannot be changed once a live migration has started.
//
// During the streaming phase, voyager seeds per-channel resumption metadata with
// exactly one row per channel (0..NUM_EVENT_CHANNELS-1), and routes events by
// hash(table + key) % NUM_EVENT_CHANNELS. Resuming import data with a different
// NUM_EVENT_CHANNELS would read metadata written for a different channel count and
// route events differently, silently skipping or re-applying events. Voyager must
// fail fast instead.
//
// This reproduces the support-ticket scenario: import data first ran with one
// channel count, then was restarted with a different NUM_EVENT_CHANNELS.
//
// Flow: export data -> import data (NUM_EVENT_CHANNELS=4) -> snapshot -> stream a
// few CDC events (so the channel metadata is seeded and committed) -> stop import
// -> resume import with NUM_EVENT_CHANNELS=1 and assert the command fails with the
// channel-count guard error.
func TestLiveMigrationRejectsChangedNumEventChannelsOnResume(t *testing.T) {
	t.Parallel()
	lm := NewLiveMigrationTest(t, &TestConfig{
		SourceDB: ContainerConfig{
			Type:         "postgresql",
			ForLive:      true,
			DatabaseName: "test_num_event_channels_guard",
		},
		TargetDB: ContainerConfig{
			Type:         "yugabytedb",
			DatabaseName: "test_num_event_channels_guard",
		},
		SchemaNames: []string{"test_schema"},
		SchemaSQL: []string{
			`CREATE SCHEMA IF NOT EXISTS test_schema;
			CREATE TABLE test_schema.test_live (
				id SERIAL PRIMARY KEY,
				name TEXT,
				email TEXT,
				description TEXT
			);`,
		},
		SourceSetupSchemaSQL: []string{
			`ALTER TABLE test_schema.test_live REPLICA IDENTITY FULL;`,
		},
		InitialDataSQL: []string{
			`INSERT INTO test_schema.test_live (name, email, description)
SELECT
	md5(random()::text),                                      -- name
	md5(random()::text) || '@example.com',                    -- email
	repeat(md5(random()::text), 10)                           -- description (~320 chars)
FROM generate_series(1, 10);`,
		},
		SourceDeltaSQL: []string{
			`INSERT INTO test_schema.test_live (name, email, description)
SELECT
	md5(random()::text),                                      -- name
	md5(random()::text) || '@example.com',                    -- email
	repeat(md5(random()::text), 10)                           -- description (~320 chars)
FROM generate_series(1, 5);`,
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

	err = lm.StartExportData(true, nil)
	testutils.FatalIfError(t, err, "failed to start export data")

	// First import run: 4 event channels. The streaming phase seeds one metadata
	// row per channel in the target's import metadata tables.
	err = lm.StartImportDataWithEnv(true, nil, []string{"NUM_EVENT_CHANNELS=4"})
	testutils.FatalIfError(t, err, "failed to start import data")

	err = lm.WaitForSnapshotComplete(map[string]int64{
		`"test_schema"."test_live"`: 10,
	}, 60)
	testutils.FatalIfError(t, err, "failed to wait for snapshot complete")

	// Stream a few CDC events so the streaming phase actually runs and commits the
	// per-channel metadata before we stop and attempt to resume.
	err = lm.ExecuteSourceDelta()
	testutils.FatalIfError(t, err, "failed to execute source delta")

	err = lm.WaitForForwardStreamingComplete(map[string]ChangesCount{
		`"test_schema"."test_live"`: {
			Inserts: 5,
			Updates: 0,
			Deletes: 0,
		},
	}, 90, 1)
	testutils.FatalIfError(t, err, "failed to wait for forward streaming complete")

	err = lm.StopImportData()
	testutils.FatalIfError(t, err, "failed to stop import data")

	// Resume import data with a different NUM_EVENT_CHANNELS. This must fail fast:
	// the stored metadata was seeded for 4 channels, so resuming with 1 is rejected
	// instead of silently resuming from an inconsistent position.
	err = lm.StartImportDataWithEnv(false, nil, []string{"NUM_EVENT_CHANNELS=1"})
	assert.Error(t, err, "resuming with a changed NUM_EVENT_CHANNELS must fail")
	assert.Contains(t, lm.GetImportCommandStderr(), "NUM_EVENT_CHANNELS cannot be changed",
		"import should fail with the channel-count guard error; stderr=%s", lm.GetImportCommandStderr())

	// End the migration to clean up (drops the source replication slot; also stops
	// the still-running export data command).
	err = lm.EndMigration(nil, false)
	testutils.FatalIfError(t, err, "failed to end migration")
}

// TestLiveMigrationSkipDeferrableConstraintsGuardrail verifies that
// --skip-guardrail-checks deferrable_constraints lets a live migration run for a table
// whose UNIQUE constraint is DEFERRABLE on the source, and that the data matches after cutover.
//
// The source constraint is DEFERRABLE INITIALLY DEFERRED and the target table has no unique
// constraint on that column, as when the constraint is left out of the target schema. The
// source delta swaps and rotates unique values inside transactions, which only commit on the
// source because the check is deferred. Voyager applies these as separate updates on the
// target; with no unique index there, they must apply without error and end in the same state.
//
// Flow: export data without the flag fails with the guardrail error -> export data with the
// flag -> import data -> snapshot -> stream swaps -> cutover -> validate source vs target.
func TestLiveMigrationSkipDeferrableConstraintsGuardrail(t *testing.T) {
	t.Parallel()
	lm := NewLiveMigrationTest(t, &TestConfig{
		SourceDB: ContainerConfig{
			Type:         "postgresql",
			ForLive:      true,
			DatabaseName: "test_skip_deferrable_guardrail",
		},
		TargetDB: ContainerConfig{
			Type:         "yugabytedb",
			DatabaseName: "test_skip_deferrable_guardrail",
		},
		SchemaNames: []string{"test_schema"},
		SchemaSQL: []string{
			`CREATE SCHEMA IF NOT EXISTS test_schema;
			CREATE TABLE test_schema.swap_codes (
				id INT PRIMARY KEY,
				code INT NOT NULL,
				name TEXT
			);`,
		},
		SourceSetupSchemaSQL: []string{
			`ALTER TABLE test_schema.swap_codes ADD CONSTRAINT swap_codes_code_key UNIQUE (code) DEFERRABLE INITIALLY DEFERRED;`,
			`ALTER TABLE test_schema.swap_codes REPLICA IDENTITY FULL;`,
		},
		InitialDataSQL: []string{
			`INSERT INTO test_schema.swap_codes (id, code, name)
SELECT i, i, 'row_' || i FROM generate_series(1, 10) AS i;`,
		},
		SourceDeltaSQL: []string{
			`INSERT INTO test_schema.swap_codes (id, code, name)
SELECT i, i, 'row_' || i FROM generate_series(11, 15) AS i;`,
			// Swap codes of ids 1 and 2: the first update duplicates code 2 until the second runs.
			`BEGIN;
UPDATE test_schema.swap_codes SET code = 2 WHERE id = 1;
UPDATE test_schema.swap_codes SET code = 1 WHERE id = 2;
COMMIT;`,
			`BEGIN;
UPDATE test_schema.swap_codes SET code = 4 WHERE id = 3;
UPDATE test_schema.swap_codes SET code = 3 WHERE id = 4;
COMMIT;`,
			// Rotate codes of ids 5, 6, 7 -> 6, 7, 5.
			`BEGIN;
UPDATE test_schema.swap_codes SET code = 6 WHERE id = 5;
UPDATE test_schema.swap_codes SET code = 7 WHERE id = 6;
UPDATE test_schema.swap_codes SET code = 5 WHERE id = 7;
COMMIT;`,
			`DELETE FROM test_schema.swap_codes WHERE id = 8;`,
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

	// Pin the scenario: deferrable UNIQUE on the source, no unique index on code on the target.
	err = lm.WithSourceConn(func(source *sql.DB) error {
		var deferrable, deferred bool
		err := source.QueryRow(`SELECT condeferrable, condeferred FROM pg_constraint WHERE conname = 'swap_codes_code_key'`).Scan(&deferrable, &deferred)
		require.NoError(t, err)
		assert.True(t, deferrable, "source constraint must be DEFERRABLE")
		assert.True(t, deferred, "source constraint must be INITIALLY DEFERRED")
		return nil
	})
	testutils.FatalIfError(t, err, "failed to check source constraint")
	err = lm.WithTargetConn(func(target *sql.DB) error {
		var uniqueIndexes int
		err := target.QueryRow(`SELECT count(*) FROM pg_index WHERE indrelid = 'test_schema.swap_codes'::regclass AND indisunique AND NOT indisprimary`).Scan(&uniqueIndexes)
		require.NoError(t, err)
		assert.Equal(t, 0, uniqueIndexes, "target must have no unique index other than the primary key")
		return nil
	})
	testutils.FatalIfError(t, err, "failed to check target unique indexes")

	err = lm.StartExportData(false, nil)
	require.Error(t, err, "export data must fail on a DEFERRABLE UNIQUE constraint without the skip flag")
	assert.Contains(t, lm.GetExportCommandStderr(),
		"The following tables have UNIQUE and PRIMARY KEY constraints that are DEFERRABLE: test_schema.swap_codes")

	err = lm.StartExportData(true, map[string]string{"--skip-guardrail-checks": "deferrable_constraints"})
	testutils.FatalIfError(t, err, "failed to start export data")

	err = lm.StartImportData(true, nil)
	testutils.FatalIfError(t, err, "failed to start import data")

	err = lm.WaitForSnapshotComplete(map[string]int64{
		`"test_schema"."swap_codes"`: 10,
	}, 60)
	testutils.FatalIfError(t, err, "failed to wait for snapshot complete")

	err = lm.ValidateDataConsistency([]string{`"test_schema"."swap_codes"`}, "id")
	testutils.FatalIfError(t, err, "failed to validate snapshot data consistency")

	err = lm.ExecuteSourceDelta()
	testutils.FatalIfError(t, err, "failed to execute source delta")

	err = lm.WaitForForwardStreamingComplete(map[string]ChangesCount{
		`"test_schema"."swap_codes"`: {
			Inserts: 5,
			Updates: 7,
			Deletes: 1,
		},
	}, 90, 1)
	testutils.FatalIfError(t, err, "failed to wait for forward streaming complete")

	err = lm.InitiateCutoverToTarget(false, nil)
	testutils.FatalIfError(t, err, "failed to initiate cutover")

	err = lm.WaitForCutoverComplete(0, 90)
	testutils.FatalIfError(t, err, "failed to wait for cutover complete")

	err = lm.ValidateDataConsistency([]string{`"test_schema"."swap_codes"`}, "id")
	testutils.FatalIfError(t, err, "failed to validate data consistency after cutover")

	testutils.FatalIfError(t, err, "failed to validate swapped codes on target")
}
