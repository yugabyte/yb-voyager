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
package srcdb

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils/sqlname"
	testutils "github.com/yugabyte/yb-voyager/yb-voyager/test/utils"
)

// TestYugabyteCreateOrGetReplicationSlotAndPublication pins the create-or-get contract that a restarted
// export data from target relies on: a second call with the same names succeeds and keeps the slot and
// publication, and the publication lists exactly the given tables, case-sensitive names included.
func TestYugabyteCreateOrGetReplicationSlotAndPublication(t *testing.T) {
	const slotName = "voyager_test_slot"
	const publicationName = "voyager_test_publication"
	testYugabyteDBSource.TestContainer.ExecuteSqls(
		`CREATE SCHEMA test_slot_pub;`,
		`CREATE TABLE test_slot_pub."Orders" (id INT PRIMARY KEY, note TEXT);`,
		`CREATE TABLE test_slot_pub.items (id INT PRIMARY KEY, note TEXT);`,
	)
	db, err := testYugabyteDBSource.TestContainer.GetConnection()
	require.NoError(t, err)
	defer db.Close()
	defer func() {
		// YugabyteDB reports a new slot as active for about 60s after the creating connection closes.
		assert.Eventually(t, func() bool {
			_, err := db.Exec(`SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = $1`, slotName)
			return err == nil
		}, 3*time.Minute, 5*time.Second, "drop replication slot %s", slotName)
		testYugabyteDBSource.TestContainer.ExecuteSqls(
			`DROP PUBLICATION IF EXISTS voyager_test_publication;`,
			`DROP SCHEMA test_slot_pub CASCADE;`,
		)
	}()

	slotManager, ok := testYugabyteDBSource.DB().(LogicalReplicationSlotManager)
	require.True(t, ok, "%T does not implement LogicalReplicationSlotManager", testYugabyteDBSource.DB())
	tableList := []sqlname.NameTuple{
		testutils.CreateNameTupleWithSourceName(`test_slot_pub."Orders"`, "public", testYugabyteDBSource.DBType),
		testutils.CreateNameTupleWithSourceName("test_slot_pub.items", "public", testYugabyteDBSource.DBType),
	}

	require.NoError(t, slotManager.CreateOrGetReplicationSlotAndPublication(slotName, publicationName, tableList))
	require.NoError(t, slotManager.CreateOrGetReplicationSlotAndPublication(slotName, publicationName, tableList))

	var slotCount int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM pg_replication_slots WHERE slot_name = $1`, slotName).Scan(&slotCount))
	assert.Equal(t, 1, slotCount)

	rows, err := db.Query(`SELECT schemaname || '.' || tablename FROM pg_publication_tables WHERE pubname = $1`, publicationName)
	require.NoError(t, err)
	defer rows.Close()
	var publishedTables []string
	for rows.Next() {
		var table string
		require.NoError(t, rows.Scan(&table))
		publishedTables = append(publishedTables, table)
	}
	require.NoError(t, rows.Err())
	assert.ElementsMatch(t, []string{"test_slot_pub.Orders", "test_slot_pub.items"}, publishedTables)

	assert.NoError(t, slotManager.DropReplicationSlotAndPublication("", ""))
}
