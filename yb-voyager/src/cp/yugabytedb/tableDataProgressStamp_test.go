//go:build unit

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
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func stampedProgress() []TableProgress {
	return []TableProgress{{MigrationUUID: uuid.New(), EventType: "EXPORT DATA", SchemaName: "public",
		TableName: "orders", Status: STATUS_IN_PROGRESS, TotalRowCount: 10, CompletedRowCount: 3}}
}

func TestTableDataProgressStatementStampsOnlyWithAStepExecution(t *testing.T) {
	cmd, args, err := tableDataProgressStatement(stampedProgress(), nil)
	require.NoError(t, err)
	assert.NotContains(t, cmd, STEP_EXECUTION_ID_COLUMN)
	assert.NotContains(t, cmd, "$9")
	assert.Len(t, args, 8)

	id := int64(7)
	cmd, args, err = tableDataProgressStatement(stampedProgress(), &id)
	require.NoError(t, err)
	require.Len(t, args, 9)
	assert.Equal(t, int64(7), args[8])
	assert.Contains(t, cmd, "updated_at, "+STEP_EXECUTION_ID_COLUMN+"\n")
	assert.Contains(t, cmd, "now(), $9::bigint")
	assert.Contains(t, cmd, STEP_EXECUTION_ID_COLUMN+" = EXCLUDED."+STEP_EXECUTION_ID_COLUMN)
}

func TestCDCCountsStatementStampsOnlyWithAStepExecution(t *testing.T) {
	counts := []TableCDCCounts{{MigrationUUID: uuid.New(), EventType: "IMPORT CHANGES", SchemaName: "public", TableName: "orders", Inserts: 1}}
	cmd, args, err := cdcCountsStatement(counts, nil)
	require.NoError(t, err)
	assert.NotContains(t, cmd, STEP_EXECUTION_ID_COLUMN)
	assert.Len(t, args, 8)

	id := int64(7)
	cmd, args, err = cdcCountsStatement(counts, &id)
	require.NoError(t, err)
	require.Len(t, args, 9)
	assert.Equal(t, int64(7), args[8])
	assert.Contains(t, cmd, "now(), $9::bigint")
	assert.Contains(t, cmd, STEP_EXECUTION_ID_COLUMN+" = EXCLUDED."+STEP_EXECUTION_ID_COLUMN)
}

func TestProgressWritesAreRefusedWithoutAHeldStepExecution(t *testing.T) {
	ydb := &YugabyteDB{claimingEnv: stepClaimingEnv{mode: stepClaimingClaim, operationID: uuid.New()}}
	assert.ErrorContains(t, ydb.sendTableDataProgress(stampedProgress()),
		"table data progress not recorded: step claiming is on but no step execution is held")
	assert.ErrorContains(t, ydb.sendTableCDCCounts([]TableCDCCounts{{EventType: "EXPORT CHANGES", TableName: "orders"}}),
		"table CDC counts not recorded: step claiming is on but no step execution is held")

	// With claiming off nothing is refused and nothing is stamped.
	off := &YugabyteDB{}
	id, err := off.stepExecutionForProgress("table data progress")
	require.NoError(t, err)
	assert.Nil(t, id)
}
