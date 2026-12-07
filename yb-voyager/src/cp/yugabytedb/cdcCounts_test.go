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
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	controlPlane "github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
)

func cdcEvent(eventType, table string, inserts, updates, deletes int64, final bool) *controlPlane.UpdateCDCEventCountsEvent {
	return &controlPlane.UpdateCDCEventCountsEvent{
		BaseEvent: controlPlane.BaseEvent{EventType: eventType, SchemaNames: []string{"public"}},
		TableName: table, Inserts: inserts, Updates: updates, Deletes: deletes, Final: final,
	}
}

func TestCDCCountsDue(t *testing.T) {
	now := time.Now()
	sent := func(ago time.Duration, inserts int64) sentCDCCounts {
		return sentCDCCounts{at: now.Add(-ago), inserts: inserts}
	}
	key := cdcCountsKey(TableCDCCounts{EventType: "EXPORT CHANGES", SchemaName: "public", TableName: "orders"})
	for _, tc := range []struct {
		name  string
		last  map[string]sentCDCCounts
		event *controlPlane.UpdateCDCEventCountsEvent
		want  bool
	}{
		{"never written", map[string]sentCDCCounts{}, cdcEvent("EXPORT CHANGES", "orders", 0, 0, 0, false), true},
		{"changed, interval passed", map[string]sentCDCCounts{key: sent(6*time.Second, 1)}, cdcEvent("EXPORT CHANGES", "orders", 2, 0, 0, false), true},
		{"changed, within interval", map[string]sentCDCCounts{key: sent(2*time.Second, 1)}, cdcEvent("EXPORT CHANGES", "orders", 2, 0, 0, false), false},
		{"unchanged, interval passed", map[string]sentCDCCounts{key: sent(time.Minute, 1)}, cdcEvent("EXPORT CHANGES", "orders", 1, 0, 0, false), false},
		{"final, within interval and unchanged", map[string]sentCDCCounts{key: sent(time.Second, 1)}, cdcEvent("EXPORT CHANGES", "orders", 1, 0, 0, true), true},
		{"other stream not throttled", map[string]sentCDCCounts{key: sent(time.Second, 1)}, cdcEvent("IMPORT CHANGES", "orders", 2, 0, 0, false), true},
	} {
		due := cdcCountsDue(tc.last, []*controlPlane.UpdateCDCEventCountsEvent{tc.event}, now)
		assert.Equal(t, tc.want, len(due) == 1, tc.name)
	}
}

func TestCDCCountsDueWritesATableListedTwiceOnce(t *testing.T) {
	due := cdcCountsDue(map[string]sentCDCCounts{}, []*controlPlane.UpdateCDCEventCountsEvent{
		cdcEvent("EXPORT CHANGES", "orders", 1, 0, 0, false),
		cdcEvent("EXPORT CHANGES", "items", 5, 0, 0, false),
		cdcEvent("EXPORT CHANGES", "orders", 3, 2, 1, false),
	}, time.Now())
	require.Len(t, due, 2)
	assert.Equal(t, "orders", due[0].TableName)
	assert.Equal(t, []int64{3, 2, 1}, []int64{due[0].Inserts, due[0].Updates, due[0].Deletes})
	assert.Equal(t, "items", due[1].TableName)
}

func TestCDCCountsStatementSetsOnlyTheCDCColumns(t *testing.T) {
	id := uuid.New()
	cmd, args, err := cdcCountsStatement([]TableCDCCounts{
		{MigrationUUID: id, EventType: "EXPORT CHANGES", SchemaName: "public", TableName: "orders", Inserts: 3, Updates: 2, Deletes: 1},
		{MigrationUUID: id, EventType: "IMPORT CHANGES", SchemaName: "public", TableName: "orders", Inserts: 1},
	}, nil)
	require.NoError(t, err)
	assert.NotContains(t, cmd, STEP_EXECUTION_ID_COLUMN)

	insertColumns := regexp.MustCompile(`(?s)INSERT INTO \S+ \((.*?)\)`).FindStringSubmatch(cmd)
	require.Len(t, insertColumns, 2)
	assert.Equal(t, []string{"migration_id", "db_role", "direction", "schema_name", "table_name",
		"cdc_inserts", "cdc_updates", "cdc_deletes", "updated_at"}, splitColumns(insertColumns[1]))

	_, setClause, found := strings.Cut(cmd, "DO UPDATE SET")
	require.True(t, found)
	var assigned []string
	for _, assignment := range strings.Split(setClause, ",") {
		column, _, _ := strings.Cut(assignment, "=")
		assigned = append(assigned, strings.TrimSpace(column))
	}
	assert.Equal(t, []string{"cdc_inserts", "cdc_updates", "cdc_deletes", "updated_at"}, assigned)

	// names are bound, never spliced
	assert.NotContains(t, cmd, "orders")
	assert.Equal(t, []any{
		[]string{id.String(), id.String()},
		[]string{"source", "target"},
		[]string{"export", "import"},
		[]string{"public", "public"},
		[]string{"orders", "orders"},
		[]int64{3, 1},
		[]int64{2, 0},
		[]int64{1, 0},
	}, args)
}

func splitColumns(list string) []string {
	var columns []string
	for _, column := range strings.Split(list, ",") {
		columns = append(columns, strings.TrimSpace(column))
	}
	return columns
}

func TestCDCCountsStatementRejectsAnUnknownStream(t *testing.T) {
	_, _, err := cdcCountsStatement([]TableCDCCounts{{EventType: "EXPORT DATA", TableName: "orders"}}, nil)
	assert.ErrorContains(t, err, `unknown CDC counts event type "EXPORT DATA"`)
}

func TestUpdateCDCEventCountsThrottlesPerTable(t *testing.T) {
	ydb := &YugabyteDB{cdcCountsChan: make(chan []TableCDCCounts, 3), lastCDCCounts: map[string]sentCDCCounts{}}
	ydb.UpdateCDCEventCounts([]*controlPlane.UpdateCDCEventCountsEvent{cdcEvent("IMPORT CHANGES", "orders", 1, 0, 0, false)})
	// changed, but within the interval
	ydb.UpdateCDCEventCounts([]*controlPlane.UpdateCDCEventCountsEvent{cdcEvent("IMPORT CHANGES", "orders", 2, 0, 0, false)})
	ydb.UpdateCDCEventCounts([]*controlPlane.UpdateCDCEventCountsEvent{cdcEvent("IMPORT CHANGES", "orders", 2, 0, 0, true)})
	require.Len(t, ydb.cdcCountsChan, 2)
	first, final := <-ydb.cdcCountsChan, <-ydb.cdcCountsChan
	ydb.waitGroup.Add(-2)
	assert.Equal(t, int64(1), first[0].Inserts)
	assert.Equal(t, int64(2), final[0].Inserts)
}

func TestUpdateCDCEventCountsDroppedIsSentAgain(t *testing.T) {
	ydb := &YugabyteDB{cdcCountsChan: make(chan []TableCDCCounts), lastCDCCounts: map[string]sentCDCCounts{}}
	// no reader and no buffer: the publish is dropped, so nothing counts as sent
	ydb.UpdateCDCEventCounts([]*controlPlane.UpdateCDCEventCountsEvent{cdcEvent("EXPORT CHANGES", "orders", 1, 0, 0, false)})
	assert.Empty(t, ydb.lastCDCCounts)
	ydb.waitGroup.Wait()
}

func TestYugabyteDBWantsCDCEventCounts(t *testing.T) {
	assert.True(t, (&YugabyteDB{}).WantsCDCEventCounts())
}
