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
package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/metadb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/namereg"
	reporter "github.com/yugabyte/yb-voyager/yb-voyager/src/reporter/stats"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/tgtdb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils/sqlname"
)

type mockYugabyteDB struct {
	tgtdb.TargetYugabyteDB // to satisfy interface
	// tableAttrs lets unit tests stub GetListOfTableAttributes (keyed by NameTuple.ForKey())
	// so custom cdc-partition-key column validation/normalization can run without a live
	// target DB.
	tableAttrs map[string][]string
}

func (myb *mockYugabyteDB) ExecuteBatch(migrationUUID uuid.UUID, batch *tgtdb.EventBatch) error {
	return nil
}

func (myb *mockYugabyteDB) GetListOfTableAttributes(tableNameTup sqlname.NameTuple) ([]string, error) {
	if myb.tableAttrs == nil {
		return nil, nil
	}
	return myb.tableAttrs[tableNameTup.ForKey()], nil
}

func (myb *mockYugabyteDB) FindBestMatchingTargetColumnName(columnName string, targetTableColumns []string) (string, error) {
	return sqlname.FindBestMatchingColumnName(YUGABYTEDB, columnName, targetTableColumns)
}

func TestProcessEventsBasic(t *testing.T) {
	evChan := make(chan *tgtdb.Event, EVENT_CHANNEL_SIZE)
	lastAppliedVsn := int64(0)
	doneChan := make(chan bool, 1)
	statsReporter := &reporter.StreamImportStatsReporter{}
	state := NewImportDataState(exportDir)
	tdb = &mockYugabyteDB{}
	conflictDetectionCache = NewConflictDetectionCache(utils.NewStructMap[sqlname.NameTuple, []tgtdb.UniqueIndex](), []chan *tgtdb.Event{evChan}, POSTGRESQL, utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride](), TARGET_DB_IMPORTER_ROLE)

	oname := sqlname.NewObjectName(YUGABYTEDB, "public", "public", "users")
	evChan <- &tgtdb.Event{
		Vsn: 1,
		Op:  "i",
		TableNameTup: sqlname.NameTuple{
			CurrentName: oname,
			TargetName:  oname,
		},
		ExporterRole: SOURCE_DB_EXPORTER_ROLE,
	}
	evChan <- END_OF_QUEUE_SEGMENT_EVENT
	processEvents(1, evChan, lastAppliedVsn, doneChan, statsReporter, state)
}

// Test that the event is removed from the conflict detection cache after it is processed
// GIVEN: an event is added to to the conflict detection cache, and is added to the event channel
// WHEN: the event is processed, and successfully applied on the target
// THEN: the event should be removed from the conflict detection cache
func TestProcessEventsRemovesEventFromConflicDetectionCache(t *testing.T) {
	evChan := make(chan *tgtdb.Event, EVENT_CHANNEL_SIZE)
	lastAppliedVsn := int64(0)
	doneChan := make(chan bool, 1)
	statsReporter := &reporter.StreamImportStatsReporter{}
	state := NewImportDataState(exportDir)
	tdb = &mockYugabyteDB{}
	conflictDetectionCache = NewConflictDetectionCache(utils.NewStructMap[sqlname.NameTuple, []tgtdb.UniqueIndex](), []chan *tgtdb.Event{evChan}, POSTGRESQL, utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride](), TARGET_DB_IMPORTER_ROLE)

	oname := sqlname.NewObjectName(YUGABYTEDB, "public", "public", "users")
	e := &tgtdb.Event{
		Vsn: 1,
		Op:  "i",
		TableNameTup: sqlname.NameTuple{
			CurrentName: oname,
			TargetName:  oname,
		},
		ExporterRole: SOURCE_DB_EXPORTER_ROLE,
	}

	conflictDetectionCache.Put(e)
	evChan <- e
	evChan <- END_OF_QUEUE_SEGMENT_EVENT
	processEvents(1, evChan, lastAppliedVsn, doneChan, statsReporter, state)

	// Check that the event was removed from the cache
	if _, ok := conflictDetectionCache.vsnToBuckets[e.Vsn]; ok {
		t.Errorf("Event not removed from conflict detection cache")
	}
}

// Even if event is ignored,
// (because vsn is less than lastAppliedVsn or it is source_db_importer and event is not from target_db_importer_fb),
// it should be removed from conflict detection cache
func TestProcessEventsRemovesIgnoredEventFromConflicDetectionCache(t *testing.T) {
	// to simulate the case where source db importer ignores
	// all events that are not from the target db exporter.
	savedImporterRole := importerRole
	t.Cleanup(func() { importerRole = savedImporterRole })
	importerRole = SOURCE_DB_IMPORTER_ROLE
	evChan := make(chan *tgtdb.Event, EVENT_CHANNEL_SIZE)
	lastAppliedVsn := int64(100) // so that event with vsn 1 is ignored.
	doneChan := make(chan bool, 1)
	statsReporter := &reporter.StreamImportStatsReporter{}
	state := NewImportDataState(exportDir)
	tdb = &mockYugabyteDB{}
	conflictDetectionCache = NewConflictDetectionCache(utils.NewStructMap[sqlname.NameTuple, []tgtdb.UniqueIndex](), []chan *tgtdb.Event{evChan}, POSTGRESQL, utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride](), TARGET_DB_IMPORTER_ROLE)

	oname := sqlname.NewObjectName(YUGABYTEDB, "public", "public", "users")
	e1 := &tgtdb.Event{
		Vsn: 1, // so that it is less than lastAppliedVsn and ignored.
		Op:  "i",
		TableNameTup: sqlname.NameTuple{
			CurrentName: oname,
			TargetName:  oname,
		},
		ExporterRole: TARGET_DB_EXPORTER_FB_ROLE, // so that it is not ignored because importerRole is SOURCE_DB_IMPORTER_ROLE
	}

	e2 := &tgtdb.Event{
		Vsn: 200, // vsn greater than lastAppliedVSn so that is not ignored
		Op:  "i",
		TableNameTup: sqlname.NameTuple{
			CurrentName: oname,
			TargetName:  oname,
		},
		ExporterRole: SOURCE_DB_EXPORTER_ROLE, // not TARGET_DB_EXPORTER_FB_ROLE so that it is ignored.
	}

	conflictDetectionCache.Put(e1)
	conflictDetectionCache.Put(e2)
	evChan <- e1
	evChan <- e2
	evChan <- END_OF_QUEUE_SEGMENT_EVENT
	processEvents(1, evChan, lastAppliedVsn, doneChan, statsReporter, state)

	// Check that the event was removed from the cache
	if _, ok := conflictDetectionCache.vsnToBuckets[e1.Vsn]; ok {
		t.Errorf("Event %v not removed from conflict detection cache", e1)
	}
	if _, ok := conflictDetectionCache.vsnToBuckets[e2.Vsn]; ok {
		t.Errorf("Event %v not removed from conflict detection cache", e2)
	}
}

func TestIsCDCSavepointFixedInTargetDBVersion(t *testing.T) {
	tests := []struct {
		name               string
		dbVersionStr       string
		expectedFixed      bool
		expectedFixVersion string
	}{
		{name: "empty version string", dbVersionStr: "", expectedFixed: false, expectedFixVersion: ""},
		{name: "malformed version string", dbVersionStr: "not-a-version", expectedFixed: false, expectedFixVersion: ""},

		{name: "2024.2 series below fix", dbVersionStr: "11.2-YB-2024.2.7.0-b1", expectedFixed: false, expectedFixVersion: "2024.2.8.0"},
		{name: "2024.2 series exactly at fix", dbVersionStr: "11.2-YB-2024.2.8.0-b85", expectedFixed: true, expectedFixVersion: "2024.2.8.0"},
		{name: "2024.2 series above fix", dbVersionStr: "11.2-YB-2024.2.9.0-b1", expectedFixed: true, expectedFixVersion: "2024.2.8.0"},

		{name: "2025.1 series below fix", dbVersionStr: "11.2-YB-2025.1.3.0-b1", expectedFixed: false, expectedFixVersion: "2025.1.4.0"},
		{name: "2025.1 series exactly at fix", dbVersionStr: "11.2-YB-2025.1.4.0-b42", expectedFixed: true, expectedFixVersion: "2025.1.4.0"},
		{name: "2025.1 series above fix", dbVersionStr: "11.2-YB-2025.1.5.0-b1", expectedFixed: true, expectedFixVersion: "2025.1.4.0"},

		{name: "2025.2 series below fix", dbVersionStr: "11.2-YB-2025.2.1.0-b1", expectedFixed: false, expectedFixVersion: "2025.2.2.0"},
		{name: "2025.2 series exactly at fix", dbVersionStr: "11.2-YB-2025.2.2.0-b10", expectedFixed: true, expectedFixVersion: "2025.2.2.0"},
		{name: "2025.2 series above fix", dbVersionStr: "11.2-YB-2025.2.3.0-b1", expectedFixed: true, expectedFixVersion: "2025.2.2.0"},

		{name: "2024.1 series has no fix entry", dbVersionStr: "11.2-YB-2024.1.5.0-b1", expectedFixed: false, expectedFixVersion: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixed, fixVersion := isCDCSavepointFixedInTargetDBVersion(tt.dbVersionStr)
			assert.Equal(t, tt.expectedFixed, fixed)
			assert.Equal(t, tt.expectedFixVersion, fixVersion)
		})
	}
}

func TestShouldWarnServerSeriesNewerThanConnector(t *testing.T) {
	tests := []struct {
		name             string
		connectorVersion string
		serverYBVersion  string
		expectedWarn     bool
		wantErr          bool
	}{
		{"same release, server higher maintenance is NOT newer", "2025.2.3", "2025.2.9.0", false, false},
		{"same release, server higher connector-counter-equivalent is NOT newer", "2025.2.3", "2025.2.4.0", false, false},
		{"same release exact", "2025.2.3", "2025.2.0.0", false, false},
		{"server on newer release warns", "2024.2.5", "2025.1.0.0", true, false},
		{"server on older release does not warn", "2025.2.3", "2024.2.8.0", false, false},
		{"server on unrecognized (newer) release warns", "2025.2.3", "2026.1.0.0", true, false},
		{"connector 2-segment release tag, same release", "2025.2", "2025.2.9.0", false, false},
		{"preview server warns (connector not built for preview)", "2025.2.3", "2.25.1.0", true, false},
		{"stable-old server does not warn (connector is newer and backward-compatible)", "2025.2.3", "2.20.1.0", false, false},
		{"unparseable server version returns error", "2025.2.3", "not-a-version", false, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			warn, _, err := shouldWarnServerSeriesNewerThanConnector(tt.connectorVersion, tt.serverYBVersion)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedWarn, warn)
		})
	}
}

func TestParseCdcPartitionKeyOverrides(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    map[string]cdcPartitionKeyOverride
		wantErr string
	}{
		{
			name:  "empty",
			input: "",
			want:  map[string]cdcPartitionKeyOverride{},
		},
		{
			name:  "whitespace only",
			input: "   ",
			want:  map[string]cdcPartitionKeyOverride{},
		},
		{
			name:  "single pk override",
			input: "public.orders:pk",
			want:  map[string]cdcPartitionKeyOverride{"public.orders": {Strategy: PARTITION_BY_PK}},
		},
		{
			name:  "multiple overrides with semicolon",
			input: "public.orders:table;sales.events:pk",
			want: map[string]cdcPartitionKeyOverride{
				"public.orders": {Strategy: PARTITION_BY_TABLE},
				"sales.events":  {Strategy: PARTITION_BY_PK},
			},
		},
		{
			name:  "trims whitespace around entries",
			input: " public.orders : table ; sales.events : pk ",
			want: map[string]cdcPartitionKeyOverride{
				"public.orders": {Strategy: PARTITION_BY_TABLE},
				"sales.events":  {Strategy: PARTITION_BY_PK},
			},
		},
		{
			name:  "trailing semicolon ignored",
			input: "public.orders:pk;",
			want:  map[string]cdcPartitionKeyOverride{"public.orders": {Strategy: PARTITION_BY_PK}},
		},
		{
			name:  "single custom column",
			input: "public.orders:(customer_id)",
			want: map[string]cdcPartitionKeyOverride{
				"public.orders": {Strategy: PARTITION_BY_CUSTOM, Columns: []string{"customer_id"}},
			},
		},
		{
			name:  "multi custom columns",
			input: "public.orders:(customer_id,region)",
			want: map[string]cdcPartitionKeyOverride{
				"public.orders": {Strategy: PARTITION_BY_CUSTOM, Columns: []string{"customer_id", "region"}},
			},
		},
		{
			name:  "custom columns trim inner whitespace and preserve order",
			input: "public.orders:( region , customer_id )",
			want: map[string]cdcPartitionKeyOverride{
				"public.orders": {Strategy: PARTITION_BY_CUSTOM, Columns: []string{"region", "customer_id"}},
			},
		},
		{
			name:  "custom mixed with pk override",
			input: "public.orders:(customer_id);sales.events:pk",
			want: map[string]cdcPartitionKeyOverride{
				"public.orders": {Strategy: PARTITION_BY_CUSTOM, Columns: []string{"customer_id"}},
				"sales.events":  {Strategy: PARTITION_BY_PK},
			},
		},
		{
			name:  "quoted names may contain separators",
			input: `"Sales"."Orders;2024":pk;public.orders:("Region:EU","a,b")`,
			want: map[string]cdcPartitionKeyOverride{
				`"Sales"."Orders;2024"`: {Strategy: PARTITION_BY_PK},
				"public.orders":         {Strategy: PARTITION_BY_CUSTOM, Columns: []string{`"Region:EU"`, `"a,b"`}},
			},
		},
		{
			name:    "rejects unbalanced quotes",
			input:   `"public.orders:pk`,
			wantErr: "unbalanced double quotes",
		},
		{
			name:    "rejects value with only separators",
			input:   " ; ;",
			wantErr: "no entries",
		},
		{
			name:    "rejects missing colon",
			input:   "public.orders",
			wantErr: "expected format",
		},
		{
			name:    "rejects empty strategy",
			input:   "public.orders:",
			wantErr: "non-empty",
		},
		{
			name:    "rejects custom column list without parentheses",
			input:   "public.orders:customer_id",
			wantErr: "parenthesized custom key column list",
		},
		{
			name:    "rejects empty parenthesized custom key",
			input:   "public.orders:()",
			wantErr: "custom key column list is empty",
		},
		{
			name:    "rejects empty column in custom key",
			input:   "public.orders:(customer_id,,region)",
			wantErr: "empty column name",
		},
		{
			name:    "rejects duplicate column in custom key",
			input:   "public.orders:(customer_id,customer_id)",
			wantErr: "duplicate column",
		},
		{
			name:    "rejects duplicate table with conflicting values",
			input:   "public.orders:pk;public.orders:table",
			wantErr: "duplicate table",
		},
		{
			name:    "rejects duplicate table even with same value",
			input:   "public.orders:(customer_id);public.orders:(customer_id)",
			wantErr: "duplicate table",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseCdcPartitionKeyOverrides(tc.input)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func testCdcPartitionNameTuple(schema, table string) sqlname.NameTuple {
	oname := sqlname.NewObjectName(POSTGRESQL, "public", schema, table)
	return sqlname.NameTuple{
		CurrentName: oname,
		SourceName:  oname,
		TargetName:  oname,
	}
}

func strategiesByTableName(m *utils.StructMap[sqlname.NameTuple, cdcPartitionKeyOverride]) map[string]string {
	out := make(map[string]string)
	_ = m.IterKV(func(k sqlname.NameTuple, v cdcPartitionKeyOverride) (bool, error) {
		_, table := k.ForCatalogQuery()
		out[table] = v.Strategy
		return true, nil
	})
	return out
}

func overrideSpecsByTableName(m *utils.StructMap[sqlname.NameTuple, cdcPartitionKeyOverride]) map[string]cdcPartitionKeyOverride {
	out := make(map[string]cdcPartitionKeyOverride)
	_ = m.IterKV(func(k sqlname.NameTuple, v cdcPartitionKeyOverride) (bool, error) {
		_, table := k.ForCatalogQuery()
		out[table] = v
		return true, nil
	})
	return out
}

func TestResolveEffectiveCdcPartitionKeys(t *testing.T) {
	orders := testCdcPartitionNameTuple("test_schema", "orders")
	events := testCdcPartitionNameTuple("test_schema", "events")
	audit := testCdcPartitionNameTuple("test_schema", "audit")
	tables := []sqlname.NameTuple{orders, events, audit}
	oldImporterRole := importerRole
	oldSourceDBType := sourceDBType
	defer func() {
		importerRole = oldImporterRole
		sourceDBType = oldSourceDBType
	}()
	importerRole = TARGET_DB_IMPORTER_ROLE
	sourceDBType = POSTGRESQL

	t.Run("global pk applies to all", func(t *testing.T) {
		got, err := resolveEffectiveCdcPartitionKeys(tables, PARTITION_BY_PK, nil, nil, nil, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"orders": PARTITION_BY_PK,
			"events": PARTITION_BY_PK,
			"audit":  PARTITION_BY_PK,
		}, strategiesByTableName(got))
	})

	t.Run("global table applies to all", func(t *testing.T) {
		got, err := resolveEffectiveCdcPartitionKeys(tables, PARTITION_BY_TABLE, nil, nil, nil, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"orders": PARTITION_BY_TABLE,
			"events": PARTITION_BY_TABLE,
			"audit":  PARTITION_BY_TABLE,
		}, strategiesByTableName(got))
	})

	t.Run("auto uses pk except expression-UK tables", func(t *testing.T) {
		exprUK := utils.NewStructMap[sqlname.NameTuple, bool]()
		exprUK.Put(audit, true)
		got, err := resolveEffectiveCdcPartitionKeys(tables, "auto", nil, exprUK, nil, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"orders": PARTITION_BY_PK,
			"events": PARTITION_BY_PK,
			"audit":  PARTITION_BY_TABLE,
		}, strategiesByTableName(got))
	})

	t.Run("overlay changes only listed tables", func(t *testing.T) {
		overrides := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
		overrides.Put(orders, cdcPartitionKeyOverride{Strategy: PARTITION_BY_TABLE})
		got, err := resolveEffectiveCdcPartitionKeys(tables, PARTITION_BY_PK, overrides, nil, nil, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"orders": PARTITION_BY_TABLE,
			"events": PARTITION_BY_PK,
			"audit":  PARTITION_BY_PK,
		}, strategiesByTableName(got), "unlisted tables must keep global strategy")
	})

	t.Run("auto plus override pk on normal table", func(t *testing.T) {
		overrides := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
		overrides.Put(events, cdcPartitionKeyOverride{Strategy: PARTITION_BY_PK})
		overrides.Put(orders, cdcPartitionKeyOverride{Strategy: PARTITION_BY_TABLE})
		got, err := resolveEffectiveCdcPartitionKeys(tables, "auto", overrides, nil, nil, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"orders": PARTITION_BY_TABLE,
			"events": PARTITION_BY_PK,
			"audit":  PARTITION_BY_PK,
		}, strategiesByTableName(got))
	})

	t.Run("rejects global pk on expression-UK table", func(t *testing.T) {
		exprUK := utils.NewStructMap[sqlname.NameTuple, bool]()
		exprUK.Put(audit, true)
		_, err := resolveAndValidateCdcPartitionKeysForTest(t, tables, PARTITION_BY_PK, nil, exprUK, nil, nil, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "expression-based unique index")
		assert.Contains(t, err.Error(), "audit")
	})

	t.Run("rejects override pk on expression-UK table", func(t *testing.T) {
		exprUK := utils.NewStructMap[sqlname.NameTuple, bool]()
		exprUK.Put(audit, true)
		overrides := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
		overrides.Put(audit, cdcPartitionKeyOverride{Strategy: PARTITION_BY_PK})
		_, err := resolveAndValidateCdcPartitionKeysForTest(t, tables, PARTITION_BY_TABLE, overrides, exprUK, nil, nil, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "expression-based unique index")
	})

	t.Run("rejects override custom on expression-UK table", func(t *testing.T) {
		exprUK := utils.NewStructMap[sqlname.NameTuple, bool]()
		exprUK.Put(audit, true)
		overrides := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
		overrides.Put(audit, cdcPartitionKeyOverride{Strategy: PARTITION_BY_CUSTOM, Columns: []string{"col1"}})
		_, err := resolveAndValidateCdcPartitionKeysForTest(t, tables, PARTITION_BY_TABLE, overrides, exprUK, nil, nil, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "expression-based unique index")
		assert.Contains(t, err.Error(), PARTITION_BY_CUSTOM)
	})

	t.Run("override table on expression-UK table is allowed", func(t *testing.T) {
		exprUK := utils.NewStructMap[sqlname.NameTuple, bool]()
		exprUK.Put(audit, true)
		overrides := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
		overrides.Put(audit, cdcPartitionKeyOverride{Strategy: PARTITION_BY_TABLE})
		got, err := resolveAndValidateCdcPartitionKeysForTest(t, tables, PARTITION_BY_PK, overrides, exprUK, nil, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, PARTITION_BY_TABLE, strategiesByTableName(got)["audit"])
		assert.Equal(t, PARTITION_BY_PK, strategiesByTableName(got)["orders"])
	})

	t.Run("rejects override custom (id column) on expression-UK table", func(t *testing.T) {
		exprUK := utils.NewStructMap[sqlname.NameTuple, bool]()
		exprUK.Put(audit, true)
		overrides := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
		overrides.Put(audit, cdcPartitionKeyOverride{Strategy: PARTITION_BY_CUSTOM, Columns: []string{"id"}})
		_, err := resolveAndValidateCdcPartitionKeysForTest(t, tables, PARTITION_BY_TABLE, overrides, exprUK, nil, nil, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "expression-based unique index")
		assert.Contains(t, err.Error(), "custom")
	})

	t.Run("generated column without UK: auto stays pk and global pk is allowed", func(t *testing.T) {
		generated := generatedStoredColMap(audit, GeneratedStoredColumn{Name: "amount", InUniqueIndex: false})
		got, err := resolveAndValidateCdcPartitionKeysForTest(t, tables, "auto", nil, nil, generated, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"orders": PARTITION_BY_PK,
			"events": PARTITION_BY_PK,
			"audit":  PARTITION_BY_PK,
		}, strategiesByTableName(got))

		got, err = resolveAndValidateCdcPartitionKeysForTest(t, tables, PARTITION_BY_PK, nil, nil, generated, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, PARTITION_BY_PK, strategiesByTableName(got)["audit"])
	})

	t.Run("UK on generated: auto uses table; pk and custom rejected; override table allowed", func(t *testing.T) {
		generated := generatedStoredColMap(audit, GeneratedStoredColumn{Name: "amount", InUniqueIndex: true})
		// auto force-tables the UK-on-generated table instead of rejecting.
		got, err := resolveAndValidateCdcPartitionKeysForTest(t, tables, "auto", nil, nil, generated, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"orders": PARTITION_BY_PK,
			"events": PARTITION_BY_PK,
			"audit":  PARTITION_BY_TABLE,
		}, strategiesByTableName(got))

		_, err = resolveAndValidateCdcPartitionKeysForTest(t, tables, PARTITION_BY_PK, nil, nil, generated, nil, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "has a unique index on a stored generated column")
		assert.Contains(t, err.Error(), "audit")

		overrides := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
		overrides.Put(audit, cdcPartitionKeyOverride{Strategy: PARTITION_BY_CUSTOM, Columns: []string{"id"}})
		_, err = resolveAndValidateCdcPartitionKeysForTest(t, tables, PARTITION_BY_TABLE, overrides, nil, generated, nil, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "has a unique index on a stored generated column")
		assert.Contains(t, err.Error(), "audit")

		overrides = utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
		overrides.Put(audit, cdcPartitionKeyOverride{Strategy: PARTITION_BY_TABLE})
		got, err = resolveAndValidateCdcPartitionKeysForTest(t, tables, PARTITION_BY_PK, overrides, nil, generated, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, PARTITION_BY_TABLE, strategiesByTableName(got)["audit"])
		assert.Equal(t, PARTITION_BY_PK, strategiesByTableName(got)["orders"])
	})

	t.Run("custom key is a generated column without UK: custom rejected; pk allowed", func(t *testing.T) {
		generated := generatedStoredColMap(audit, GeneratedStoredColumn{Name: "amount", InUniqueIndex: false})
		overrides := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
		overrides.Put(audit, cdcPartitionKeyOverride{Strategy: PARTITION_BY_CUSTOM, Columns: []string{"amount"}})
		_, err := resolveAndValidateCdcPartitionKeysForTest(t, tables, PARTITION_BY_PK, overrides, nil, generated, nil, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "custom key column(s) - [amount] are a stored generated column(s)")
		assert.Contains(t, err.Error(), "audit")

		got, err := resolveAndValidateCdcPartitionKeysForTest(t, tables, PARTITION_BY_PK, nil, nil, generated, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, PARTITION_BY_PK, strategiesByTableName(got)["audit"])
	})

	t.Run("custom key is a regular column and generated column unused by UK: custom allowed", func(t *testing.T) {
		generated := generatedStoredColMap(audit, GeneratedStoredColumn{Name: "amount", InUniqueIndex: false})
		overrides := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
		overrides.Put(audit, cdcPartitionKeyOverride{Strategy: PARTITION_BY_CUSTOM, Columns: []string{"id"}})
		got, err := resolveAndValidateCdcPartitionKeysForTest(t, tables, PARTITION_BY_PK, overrides, nil, generated, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, PARTITION_BY_CUSTOM, strategiesByTableName(got)["audit"])
		assert.Equal(t, PARTITION_BY_PK, strategiesByTableName(got)["orders"])
	})

	t.Run("custom key column missing on table is rejected", func(t *testing.T) {
		overrides := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
		overrides.Put(audit, cdcPartitionKeyOverride{Strategy: PARTITION_BY_CUSTOM, Columns: []string{"no_such_col"}})
		_, err := resolveAndValidateCdcPartitionKeysForTest(t, tables, PARTITION_BY_TABLE, overrides, nil, nil, nil, nil)
		require.Error(t, err)
		assert.Equal(t, "invalid --cdc-partition-key-overrides:\n  test_schema.audit: column \"no_such_col\" does not exist", err.Error())
	})

	t.Run("unique index on an excluded column: auto uses table; pk and custom rejected; override table allowed", func(t *testing.T) {
		excluded := excludedColumnsMap(map[sqlname.NameTuple][]string{audit: {"email"}})
		uniqueIndexes := uniqueIndexesMap(audit, tgtdb.UniqueIndex{IndexName: "audit_email_key", Columns: []string{"email"}})

		got, err := resolveAndValidateCdcPartitionKeysForTest(t, tables, "auto", nil, nil, nil, excluded, uniqueIndexes)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"orders": PARTITION_BY_PK,
			"events": PARTITION_BY_PK,
			"audit":  PARTITION_BY_TABLE,
		}, strategiesByTableName(got))

		_, err = resolveAndValidateCdcPartitionKeysForTest(t, tables, PARTITION_BY_PK, nil, nil, nil, excluded, uniqueIndexes)
		require.Error(t, err)
		assert.Equal(t, "cdc-partition-key pk is not allowed for table test_schema.audit because its unique index(es) audit_email_key [email] contain column(s) excluded via --exclude-column-list; "+
			"use table (via --cdc-partition-key or --cdc-partition-key-overrides)", err.Error())

		overrides := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
		overrides.Put(audit, cdcPartitionKeyOverride{Strategy: PARTITION_BY_CUSTOM, Columns: []string{"id"}})
		_, err = resolveAndValidateCdcPartitionKeysForTest(t, tables, PARTITION_BY_TABLE, overrides, nil, nil, excluded, uniqueIndexes)
		require.Error(t, err)
		assert.Equal(t, "cdc-partition-key custom is not allowed for table test_schema.audit because its unique index(es) audit_email_key [email] contain column(s) excluded via --exclude-column-list; "+
			"use table (via --cdc-partition-key or --cdc-partition-key-overrides)", err.Error())

		overrides = utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
		overrides.Put(audit, cdcPartitionKeyOverride{Strategy: PARTITION_BY_TABLE})
		got, err = resolveAndValidateCdcPartitionKeysForTest(t, tables, PARTITION_BY_PK, overrides, nil, nil, excluded, uniqueIndexes)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"orders": PARTITION_BY_PK,
			"events": PARTITION_BY_PK,
			"audit":  PARTITION_BY_TABLE,
		}, strategiesByTableName(got))
	})

	t.Run("composite unique index with one excluded column forces table under auto", func(t *testing.T) {
		excluded := excludedColumnsMap(map[sqlname.NameTuple][]string{audit: {"region"}})
		uniqueIndexes := uniqueIndexesMap(audit, tgtdb.UniqueIndex{IndexName: "audit_code_region_key", Columns: []string{"col1", "region"}})
		got, err := resolveAndValidateCdcPartitionKeysForTest(t, tables, "auto", nil, nil, nil, excluded, uniqueIndexes)
		require.NoError(t, err)
		assert.Equal(t, PARTITION_BY_TABLE, strategiesByTableName(got)["audit"])
	})

	t.Run("rejection lists every unique index with an excluded column, sorted by index name", func(t *testing.T) {
		excluded := excludedColumnsMap(map[sqlname.NameTuple][]string{audit: {"region", "email", "amount"}})
		uniqueIndexes := uniqueIndexesMap(audit,
			tgtdb.UniqueIndex{IndexName: "audit_region_email_key", Columns: []string{"col1", "region", "email"}},
			tgtdb.UniqueIndex{IndexName: "audit_col1_key", Columns: []string{"col1"}},
			tgtdb.UniqueIndex{IndexName: "audit_email_key", Columns: []string{"email"}},
		)
		_, err := resolveAndValidateCdcPartitionKeysForTest(t, tables, PARTITION_BY_PK, nil, nil, nil, excluded, uniqueIndexes)
		require.Error(t, err)
		assert.Equal(t, "cdc-partition-key pk is not allowed for table test_schema.audit because its unique index(es) "+
			"audit_email_key [email], audit_region_email_key [region, email] contain column(s) excluded via --exclude-column-list; "+
			"use table (via --cdc-partition-key or --cdc-partition-key-overrides)", err.Error())
	})

	t.Run("excluded column outside every unique index keeps pk", func(t *testing.T) {
		excluded := excludedColumnsMap(map[sqlname.NameTuple][]string{audit: {"amount"}})
		uniqueIndexes := uniqueIndexesMap(audit, tgtdb.UniqueIndex{IndexName: "audit_email_key", Columns: []string{"email"}})
		got, err := resolveAndValidateCdcPartitionKeysForTest(t, tables, "auto", nil, nil, nil, excluded, uniqueIndexes)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"orders": PARTITION_BY_PK,
			"events": PARTITION_BY_PK,
			"audit":  PARTITION_BY_PK,
		}, strategiesByTableName(got))
	})

	t.Run("case-sensitive column names: only the exact column counts as excluded", func(t *testing.T) {
		excluded := excludedColumnsMap(map[sqlname.NameTuple][]string{audit: {"Email"}})
		got, err := resolveAndValidateCdcPartitionKeysForTest(t, tables, "auto", nil, nil, nil, excluded,
			uniqueIndexesMap(audit, tgtdb.UniqueIndex{IndexName: "audit_email_key", Columns: []string{"email"}}))
		require.NoError(t, err)
		assert.Equal(t, PARTITION_BY_PK, strategiesByTableName(got)["audit"])

		got, err = resolveAndValidateCdcPartitionKeysForTest(t, tables, "auto", nil, nil, nil, excluded,
			uniqueIndexesMap(audit, tgtdb.UniqueIndex{IndexName: "audit_Email_key", Columns: []string{"Email"}}))
		require.NoError(t, err)
		assert.Equal(t, PARTITION_BY_TABLE, strategiesByTableName(got)["audit"])

		overrides := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
		overrides.Put(audit, cdcPartitionKeyOverride{Strategy: PARTITION_BY_CUSTOM, Columns: []string{"email"}})
		got, err = resolveAndValidateCdcPartitionKeysForTest(t, tables, PARTITION_BY_PK, overrides, nil, nil, excluded, nil)
		require.NoError(t, err)
		assert.Equal(t, PARTITION_BY_CUSTOM, strategiesByTableName(got)["audit"])
	})

	t.Run("custom key on an excluded column is rejected; custom key on other columns allowed", func(t *testing.T) {
		excluded := excludedColumnsMap(map[sqlname.NameTuple][]string{audit: {"Email", "region"}})
		overrides := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
		overrides.Put(audit, cdcPartitionKeyOverride{Strategy: PARTITION_BY_CUSTOM, Columns: []string{"customer_id", "region", "Email"}})
		_, err := resolveAndValidateCdcPartitionKeysForTest(t, tables, PARTITION_BY_PK, overrides, nil, nil, excluded, nil)
		require.Error(t, err)
		assert.Equal(t, "cdc-partition-key custom is not allowed for table test_schema.audit because custom key column(s) - [region, Email] are excluded columns; "+
			"use table (via --cdc-partition-key or --cdc-partition-key-overrides)", err.Error())

		overrides = utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
		overrides.Put(audit, cdcPartitionKeyOverride{Strategy: PARTITION_BY_CUSTOM, Columns: []string{"customer_id"}})
		got, err := resolveAndValidateCdcPartitionKeysForTest(t, tables, PARTITION_BY_PK, overrides, nil, nil, excluded, nil)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{
			"orders": PARTITION_BY_PK,
			"events": PARTITION_BY_PK,
			"audit":  PARTITION_BY_CUSTOM,
		}, strategiesByTableName(got))
	})
}

func uniqueIndexesMap(t sqlname.NameTuple, indexes ...tgtdb.UniqueIndex) *utils.StructMap[sqlname.NameTuple, []tgtdb.UniqueIndex] {
	m := utils.NewStructMap[sqlname.NameTuple, []tgtdb.UniqueIndex]()
	m.Put(t, indexes)
	return m
}

// mockTargetDBForCdcPartitionKeyValidation stubs the two target lookups that
// validateAndFinalizeCDCPartitionKeysPerTable performs for custom-key tables (column list +
// column-name casing resolution), so the guardrail rejections can be unit-tested
// without a live target DB.
type mockTargetDBForCdcPartitionKeyValidation struct {
	tgtdb.TargetYugabyteDB
	tableColumns                      []string
	expressionUniqueOrExclusionTables []sqlname.NameTuple
}

func (m *mockTargetDBForCdcPartitionKeyValidation) GetTablesHavingExpressionUniqueOrExclusionIndexes(_ []sqlname.NameTuple, _ bool) ([]sqlname.NameTuple, error) {
	return m.expressionUniqueOrExclusionTables, nil
}

func (m *mockTargetDBForCdcPartitionKeyValidation) GetListOfTableAttributes(_ sqlname.NameTuple) ([]string, error) {
	return m.tableColumns, nil
}

func (m *mockTargetDBForCdcPartitionKeyValidation) FindBestMatchingTargetColumnName(columnName string, targetTableColumns []string) (string, error) {
	// Exact match is sufficient for these tests; the full casing logic is covered by the
	// AttributeNameRegistry tests in tgtdb.
	for _, c := range targetTableColumns {
		if c == columnName {
			return c, nil
		}
	}
	return "", &tgtdb.ErrColumnNameNotFound{}
}

// resolveAndValidateCdcPartitionKeysForTest mirrors the production sequence in
// computeCdcPartitioningStrategyPerTable: resolveEffectiveCdcPartitionKeys (strategy
// resolution, never rejects) followed by validateAndFinalizeCDCPartitionKeysPerTable (where the
// expr-UK / generated-column guardrail rejections live). It installs a mock target DB
// for the custom-key column resolution and restores the original on cleanup.
func resolveAndValidateCdcPartitionKeysForTest(
	t *testing.T,
	tables []sqlname.NameTuple,
	globalKey string,
	overrides *utils.StructMap[sqlname.NameTuple, cdcPartitionKeyOverride],
	exprUK *utils.StructMap[sqlname.NameTuple, bool],
	generated *utils.StructMap[sqlname.NameTuple, []GeneratedStoredColumn],
	excludeColumnList *utils.StructMap[sqlname.NameTuple, []string],
	tableToUniqueIndexes *utils.StructMap[sqlname.NameTuple, []tgtdb.UniqueIndex],
) (*utils.StructMap[sqlname.NameTuple, cdcPartitionKeyOverride], error) {
	t.Helper()
	origTdb := tdb
	tdb = &mockTargetDBForCdcPartitionKeyValidation{tableColumns: []string{"id", "col1", "amount", "customer_id", "region", "email", "Email"}}
	t.Cleanup(func() { tdb = origTdb })

	resolved, err := resolveEffectiveCdcPartitionKeys(tables, globalKey, overrides, exprUK, generated, excludeColumnList, tableToUniqueIndexes)
	require.NoError(t, err, "resolveEffectiveCdcPartitionKeys should not reject; rejections live in validateAndFinalizeCDCPartitionKeysPerTable")

	// validateAndFinalizeCDCPartitionKeysPerTable does not nil-guard its map arguments (production
	// always passes non-nil maps), so mirror that here.
	if exprUK == nil {
		exprUK = utils.NewStructMap[sqlname.NameTuple, bool]()
	}
	if generated == nil {
		generated = utils.NewStructMap[sqlname.NameTuple, []GeneratedStoredColumn]()
	}
	if excludeColumnList == nil {
		excludeColumnList = utils.NewStructMap[sqlname.NameTuple, []string]()
	}
	if tableToUniqueIndexes == nil {
		tableToUniqueIndexes = utils.NewStructMap[sqlname.NameTuple, []tgtdb.UniqueIndex]()
	}
	return resolved, validateAndFinalizeCDCPartitionKeysPerTable(resolved, tables, exprUK, generated, excludeColumnList, tableToUniqueIndexes)
}

func generatedStoredColMap(t sqlname.NameTuple, cols ...GeneratedStoredColumn) *utils.StructMap[sqlname.NameTuple, []GeneratedStoredColumn] {
	m := utils.NewStructMap[sqlname.NameTuple, []GeneratedStoredColumn]()
	m.Put(t, cols)
	return m
}

// setupCdcOverridesNameRegistry installs an in-memory PG->YB name registry (via a
// JSON file so no DB is needed) with tables test_schema.{orders,events,audit,"Shipments"}, and
// restores the previous global registry on cleanup.
func setupCdcOverridesNameRegistry(t *testing.T) {
	t.Helper()
	origNameReg := namereg.NameReg
	origSourceDBType := sqlname.SourceDBType
	t.Cleanup(func() {
		namereg.NameReg = origNameReg
		sqlname.SourceDBType = origSourceDBType
	})
	sqlname.SourceDBType = POSTGRESQL

	dir, err := os.MkdirTemp("", "cdcpk-namereg-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	regFile := filepath.Join(dir, "name_registry.json")
	content := `{
  "SourceDBType": "postgresql",
  "SourceDBSchemaNames": ["test_schema"],
  "DefaultSourceDBSchemaName": "test_schema",
  "SourceDBTableNames": {"test_schema": ["orders", "events", "audit", "Shipments"]},
  "YBSchemaNames": ["test_schema"],
  "DefaultYBSchemaName": "test_schema",
  "YBTableNames": {"test_schema": ["orders", "events", "audit", "Shipments"]}
}`
	require.NoError(t, os.WriteFile(regFile, []byte(content), 0644))
	require.NoError(t, namereg.InitNameRegistry(namereg.NameRegistryParams{
		FilePath: regFile,
		Role:     namereg.TARGET_DB_IMPORTER_ROLE,
	}))
}

func TestGetExportExcludeColumnList(t *testing.T) {
	setupCdcOverridesNameRegistry(t)
	savedMetaDB, savedImporterRole := metaDB, importerRole
	t.Cleanup(func() { metaDB, importerRole = savedMetaDB, savedImporterRole })
	metaDB = initMetaDB(t.TempDir())

	lookup := func(name string) sqlname.NameTuple {
		nt, err := namereg.NameReg.LookupTableName(name)
		require.NoError(t, err)
		return nt
	}
	orders := lookup("test_schema.orders")
	shipments := lookup(`test_schema."Shipments"`)
	excludedColumnsByTableName := func(m *utils.StructMap[sqlname.NameTuple, []string]) map[string][]string {
		result := map[string][]string{}
		require.NoError(t, m.IterKV(func(table sqlname.NameTuple, columns []string) (bool, error) {
			result[table.ForOutput()] = columns
			return true, nil
		}))
		return result
	}
	recordSourceExcluded := func(excluded map[string][]string) {
		require.NoError(t, metaDB.UpdateExportDataSourceDBExporterStatusRecord(func(r *metadb.ExportDataSourceDBExporterStatusRecord) {
			r.ExcludedColumns = excluded
		}))
	}

	t.Run("no exclusions recorded yet gives an empty map", func(t *testing.T) {
		importerRole = TARGET_DB_IMPORTER_ROLE
		got, err := getExportExcludeColumnList()
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{}, excludedColumnsByTableName(got))
	})

	t.Run("target importer resolves the source exporter's set, including case-sensitive tables", func(t *testing.T) {
		importerRole = TARGET_DB_IMPORTER_ROLE
		recordSourceExcluded(map[string][]string{
			orders.ForKey():    {"note"},
			shipments.ForKey(): {"Tracking", "eta"},
		})
		got, err := getExportExcludeColumnList()
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{
			orders.ForOutput():    {"note"},
			shipments.ForOutput(): {"Tracking", "eta"},
		}, excludedColumnsByTableName(got))
		columns, ok := got.Get(shipments)
		require.True(t, ok, "lookup by the importer's own NameTuple must find the case-sensitive table")
		assert.Equal(t, []string{"Tracking", "eta"}, columns)
	})

	t.Run("source importer resolves the target exporter's set", func(t *testing.T) {
		importerRole = SOURCE_DB_IMPORTER_ROLE
		require.NoError(t, metaDB.UpdateExportDataTargetDBExporterStatusRecord(func(r *metadb.ExportDataTargetDBExporterStatusRecord) {
			r.ExcludedColumns = map[string][]string{shipments.ForKey(): {"eta"}}
		}))
		got, err := getExportExcludeColumnList()
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{shipments.ForOutput(): {"eta"}}, excludedColumnsByTableName(got))
	})

	t.Run("other importers get an empty map", func(t *testing.T) {
		importerRole = SOURCE_REPLICA_DB_IMPORTER_ROLE
		got, err := getExportExcludeColumnList()
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{}, excludedColumnsByTableName(got))
	})

	t.Run("a recorded table missing from the name registry is an error", func(t *testing.T) {
		importerRole = TARGET_DB_IMPORTER_ROLE
		recordSourceExcluded(map[string][]string{`"test_schema"."missing"`: {"note"}})
		_, err := getExportExcludeColumnList()
		require.Error(t, err)
		assert.Contains(t, err.Error(), `lookup table "test_schema"."missing" of the excluded columns: `)
	})
}

func TestWaitForTargetExporterExcludedColumns(t *testing.T) {
	const pollInterval = 10 * time.Millisecond
	const timeout = 5 * pollInterval
	recordTargetExcluded := func(mdb *metadb.MetaDB, excluded map[string][]string) {
		require.NoError(t, mdb.UpdateExportDataTargetDBExporterStatusRecord(func(r *metadb.ExportDataTargetDBExporterStatusRecord) {
			r.ExcludedColumns = excluded
		}))
	}
	newMetaDB := func(updateMSR func(*metadb.MigrationStatusRecord)) *metadb.MetaDB {
		mdb := initMetaDB(t.TempDir())
		require.NoError(t, mdb.UpdateMigrationStatusRecord(updateMSR))
		// The record can exist before export data from target records its excluded columns.
		require.NoError(t, mdb.UpdateExportDataTargetDBExporterStatusRecord(func(*metadb.ExportDataTargetDBExporterStatusRecord) {}))
		return mdb
	}
	type result struct {
		excluded map[string][]string
		err      error
	}
	waitAsync := func(mdb *metadb.MetaDB) chan result {
		done := make(chan result, 1)
		go func() {
			excluded, err := waitForTargetExporterExcludedColumns(mdb, pollInterval, timeout)
			done <- result{excluded, err}
		}()
		return done
	}
	receive := func(done chan result) result {
		select {
		case got := <-done:
			return got
		case <-time.After(5 * time.Second):
			t.Fatal("waitForTargetExporterExcludedColumns did not return")
			return result{}
		}
	}

	t.Run("returns a recorded set without waiting", func(t *testing.T) {
		mdb := newMetaDB(func(*metadb.MigrationStatusRecord) {})
		recordTargetExcluded(mdb, map[string][]string{`"test_schema"."Shipments"`: {"Tracking", "eta"}})
		got, err := waitForTargetExporterExcludedColumns(mdb, pollInterval, timeout)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{`"test_schema"."Shipments"`: {"Tracking", "eta"}}, got)
	})

	t.Run("an empty recorded set means nothing is excluded, not that it is unrecorded", func(t *testing.T) {
		mdb := newMetaDB(func(*metadb.MigrationStatusRecord) {})
		recordTargetExcluded(mdb, map[string][]string{})
		got, err := waitForTargetExporterExcludedColumns(mdb, pollInterval, timeout)
		require.NoError(t, err)
		assert.Equal(t, map[string][]string{}, got)
	})

	t.Run("waits past the timeout until import data to target processes cutover", func(t *testing.T) {
		mdb := newMetaDB(func(*metadb.MigrationStatusRecord) {})
		done := waitAsync(mdb)
		assert.Never(t, func() bool { return len(done) > 0 }, 4*timeout, pollInterval,
			"export data from target cannot have started before cutover is processed, so there is no timeout yet")

		recordTargetExcluded(mdb, map[string][]string{"test_schema.orders": {"note"}})
		got := receive(done)
		require.NoError(t, got.err)
		assert.Equal(t, map[string][]string{"test_schema.orders": {"note"}}, got.excluded)
	})

	t.Run("times out once cutover is processed and the set is still not recorded", func(t *testing.T) {
		mdb := newMetaDB(func(r *metadb.MigrationStatusRecord) { r.CutoverProcessedByTargetImporter = true })
		got := receive(waitAsync(mdb))
		require.Error(t, got.err)
		assert.Equal(t, "timeout waiting for export data from target to record its excluded columns. "+
			"Ensure 'export data from target' is running, then re-run this command.", got.err.Error())
	})

	t.Run("a streaming export data from target without a recorded set is an error", func(t *testing.T) {
		mdb := newMetaDB(func(r *metadb.MigrationStatusRecord) {
			r.CutoverProcessedByTargetImporter = true
			r.ExportFromTargetFallBackStarted = true
		})
		_, err := waitForTargetExporterExcludedColumns(mdb, pollInterval, time.Hour)
		require.Error(t, err)
		assert.Equal(t, "export data from target started streaming without recording its excluded columns", err.Error())
	})
}

// TestPrepareCdcPartitionKeyResumeChecksPersistedStrategyAgainstExcludedColumns covers a resume
// with unchanged flags, which skips recomputing the strategy: a persisted pk/custom strategy that
// the excluded-column guardrails reject (e.g. saved by an older voyager) must fail before streaming.
func TestPrepareCdcPartitionKeyResumeChecksPersistedStrategyAgainstExcludedColumns(t *testing.T) {
	setupCdcOverridesNameRegistry(t)
	savedMetaDB, savedImporterRole, savedImportType, savedSourceDBType := metaDB, importerRole, importType, sourceDBType
	savedKey, savedOverrides := cdcPartitionKey, cdcPartitionKeyOverrides
	t.Cleanup(func() {
		metaDB, importerRole, importType, sourceDBType = savedMetaDB, savedImporterRole, savedImportType, savedSourceDBType
		cdcPartitionKey, cdcPartitionKeyOverrides = savedKey, savedOverrides
	})
	metaDB = initMetaDB(t.TempDir())
	importerRole, importType, sourceDBType = TARGET_DB_IMPORTER_ROLE, SNAPSHOT_AND_CHANGES, POSTGRESQL
	cdcPartitionKey, cdcPartitionKeyOverrides = "auto", ""

	lookup := func(name string) sqlname.NameTuple {
		nt, err := namereg.NameReg.LookupTableName(name)
		require.NoError(t, err)
		return nt
	}
	orders, events, audit := lookup("test_schema.orders"), lookup("test_schema.events"), lookup("test_schema.audit")
	tableNames := []sqlname.NameTuple{orders, events, audit}

	require.NoError(t, metaDB.UpdateExportDataSourceDBExporterStatusRecord(func(r *metadb.ExportDataSourceDBExporterStatusRecord) {
		r.ExcludedColumns = map[string][]string{
			orders.ForKey(): {"email"},
			audit.ForKey():  {"Email", "region"},
		}
	}))
	uniqueIndexes := utils.NewStructMap[sqlname.NameTuple, []tgtdb.UniqueIndex]()
	uniqueIndexes.Put(orders, []tgtdb.UniqueIndex{{IndexName: "orders_email_key", Columns: []string{"email"}}})
	persist := func(persisted map[string]metadb.CDCPartitionKey) {
		require.NoError(t, metaDB.UpdateImportDataStatusRecord(func(r *metadb.ImportDataStatusRecord) {
			r.ImportDataStarted = true
			r.CdcPartitioningStrategyConfig = "auto"
			r.CdcPartitionKeyOverridesConfig = ""
			r.TableToCDCPartitionKey = persisted
		}))
	}

	t.Run("persisted strategies the guardrails accept resume", func(t *testing.T) {
		persist(map[string]metadb.CDCPartitionKey{
			orders.ForKey(): {Strategy: PARTITION_BY_TABLE},
			events.ForKey(): {Strategy: PARTITION_BY_PK},
			audit.ForKey():  {Strategy: PARTITION_BY_CUSTOM, Columns: []string{"customer_id"}},
		})
		require.NoError(t, prepareCdcPartitionKey(tableNames, uniqueIndexes))
	})

	t.Run("persisted pk on an excluded unique-index column and a custom key on excluded columns are both reported", func(t *testing.T) {
		persist(map[string]metadb.CDCPartitionKey{
			orders.ForKey(): {Strategy: PARTITION_BY_PK},
			events.ForKey(): {Strategy: PARTITION_BY_PK},
			audit.ForKey():  {Strategy: PARTITION_BY_CUSTOM, Columns: []string{"customer_id", "region", "Email"}},
		})
		err := prepareCdcPartitionKey(tableNames, uniqueIndexes)
		require.Error(t, err)
		assert.Equal(t, "the cdc-partition-key persisted when import data started cannot stream these tables:\n"+
			"  test_schema.audit uses custom key column(s) [region, Email] that are excluded via --exclude-column-list; use pk, table, or a custom key without them\n"+
			"  test_schema.orders uses pk, but its unique index(es) orders_email_key [email] contain column(s) excluded via --exclude-column-list; use table\n"+
			"The cdc-partition-key cannot change after import data has started. "+
			"Use --start-clean to start a fresh import with the new configuration.", err.Error())
	})
}

func TestResolveCdcPartitionKeyOverrides(t *testing.T) {
	setupCdcOverridesNameRegistry(t)

	lookup := func(name string) sqlname.NameTuple {
		nt, err := namereg.NameReg.LookupTableName(name)
		require.NoError(t, err)
		return nt
	}
	orders := lookup("test_schema.orders")
	events := lookup("test_schema.events")
	importList := []sqlname.NameTuple{orders, events}

	t.Run("valid override resolves", func(t *testing.T) {
		got, err := resolveCdcPartitionKeyOverrides(
			map[string]cdcPartitionKeyOverride{"test_schema.orders": {Strategy: PARTITION_BY_TABLE}}, importList)
		require.NoError(t, err)
		assert.Equal(t, map[string]cdcPartitionKeyOverride{"orders": {Strategy: PARTITION_BY_TABLE}}, overrideSpecsByTableName(got))
	})

	t.Run("custom override resolves with columns", func(t *testing.T) {
		got, err := resolveCdcPartitionKeyOverrides(
			map[string]cdcPartitionKeyOverride{"test_schema.orders": {Strategy: PARTITION_BY_CUSTOM, Columns: []string{"customer_id"}}}, importList)
		require.NoError(t, err)
		assert.Equal(t, map[string]cdcPartitionKeyOverride{"orders": {Strategy: PARTITION_BY_CUSTOM, Columns: []string{"customer_id"}}}, overrideSpecsByTableName(got))
	})

	t.Run("empty overrides returns empty", func(t *testing.T) {
		got, err := resolveCdcPartitionKeyOverrides(map[string]cdcPartitionKeyOverride{}, importList)
		require.NoError(t, err)
		assert.Empty(t, overrideSpecsByTableName(got))
	})

	t.Run("rejects table not found in name registry", func(t *testing.T) {
		_, err := resolveCdcPartitionKeyOverrides(
			map[string]cdcPartitionKeyOverride{"test_schema.missing": {Strategy: PARTITION_BY_PK}}, importList)
		require.Error(t, err)
		assert.Equal(t, "invalid --cdc-partition-key-overrides:\n  test_schema.missing: table not found", err.Error())
	})

	t.Run("rejects table not in import table list", func(t *testing.T) {
		_, err := resolveCdcPartitionKeyOverrides(
			map[string]cdcPartitionKeyOverride{"test_schema.events": {Strategy: PARTITION_BY_PK}},
			[]sqlname.NameTuple{orders}) // events excluded from import list
		require.Error(t, err)
		assert.Equal(t, "invalid --cdc-partition-key-overrides:\n  test_schema.events: table is not in the import table list", err.Error())
	})

	t.Run("rejects conflicting values across different spellings", func(t *testing.T) {
		_, err := resolveCdcPartitionKeyOverrides(map[string]cdcPartitionKeyOverride{
			"test_schema.orders":     {Strategy: PARTITION_BY_PK},
			`"test_schema"."orders"`: {Strategy: PARTITION_BY_TABLE},
		}, importList)
		require.Error(t, err)
		assert.Equal(t, "invalid --cdc-partition-key-overrides:\n  test_schema.orders: table test_schema.orders is already listed as \"test_schema\".\"orders\"", err.Error())
	})

	t.Run("dedups same value across different spellings", func(t *testing.T) {
		_, err := resolveCdcPartitionKeyOverrides(map[string]cdcPartitionKeyOverride{
			"test_schema.orders": {Strategy: PARTITION_BY_PK},
			"orders":             {Strategy: PARTITION_BY_PK}, // unqualified resolves to default schema
		}, importList)
		require.Error(t, err)
		assert.Equal(t, "invalid --cdc-partition-key-overrides:\n  test_schema.orders: table test_schema.orders is already listed as orders", err.Error())
	})
}

// TestValidateCdcPartitioningStrategyUnchanged covers the semantic resume guard: the
// current flags are re-resolved into an effective per-table strategy and compared against
// the map persisted on the first run. Semantically-equivalent overrides (different
// spelling/quoting/ordering/whitespace) must pass, while any change to the effective
// per-table strategy must be rejected.
func TestValidateCdcPartitioningStrategyUnchanged(t *testing.T) {
	setupCdcOverridesNameRegistry(t)
	savedImporterRole := importerRole
	t.Cleanup(func() { importerRole = savedImporterRole })
	importerRole = TARGET_DB_IMPORTER_ROLE

	// The resume path recomputes the strategy (including generated-stored columns) from the
	// source-captured metaDB record on every run. Provide an empty (captured) record so it
	// resolves to no generated columns instead of falling back to the target-based path.
	metaExportDir, err := os.MkdirTemp("", "cdcpk-metadb-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(metaExportDir) })
	origMetaDB := metaDB
	metaDB = initMetaDB(metaExportDir)
	t.Cleanup(func() { metaDB = origMetaDB })
	require.NoError(t, metaDB.UpdateExportDataSourceDBExporterStatusRecord(func(r *metadb.ExportDataSourceDBExporterStatusRecord) {
		r.TableToGeneratedStoredColumns = map[string][]string{}
	}))

	// Target unique indexes are passed in by the caller; these tables have no generated
	// columns, so an empty map is sufficient for the resume-recompute in this test.
	emptyUK := utils.NewStructMap[sqlname.NameTuple, []tgtdb.UniqueIndex]()

	origKey := cdcPartitionKey
	origOverrides := cdcPartitionKeyOverrides
	origTargetDBType := tconf.TargetDBType
	origTdb := tdb
	t.Cleanup(func() {
		cdcPartitionKey = origKey
		cdcPartitionKeyOverrides = origOverrides
		tconf.TargetDBType = origTargetDBType
		tdb = origTdb
	})
	tconf.TargetDBType = YUGABYTEDB

	lookup := func(name string) sqlname.NameTuple {
		nt, err := namereg.NameReg.LookupTableName(name)
		require.NoError(t, err)
		return nt
	}
	orders := lookup("test_schema.orders")
	events := lookup("test_schema.events")
	tableNames := []sqlname.NameTuple{orders, events}

	// validateCustomPartitionKeyTables (invoked on both first-run and resume) resolves custom
	// key columns against the target table's attributes, so stub them for the custom-key
	// resume-guard subtests below. Only "orders" is ever routed by a custom key here.
	tdb = &mockYugabyteDB{
		tableAttrs: map[string][]string{
			orders.ForKey(): {"id", "customer_id", "region"},
		},
	}

	// First-run config: global pk with an override putting orders on table. No
	// expression-UK tables (captured as a non-nil empty slice on the first run).
	firstRun, err := resolveEffectiveCdcPartitionKeys(
		tableNames, PARTITION_BY_PK,
		mustResolveOverrides(t, "test_schema.orders:table", tableNames),
		utils.NewStructMap[sqlname.NameTuple, bool](), nil, nil, nil)
	require.NoError(t, err)

	storedMap := make(map[string]metadb.CDCPartitionKey)
	require.NoError(t, firstRun.IterKV(func(k sqlname.NameTuple, v cdcPartitionKeyOverride) (bool, error) {
		storedMap[k.ForKey()] = metadb.CDCPartitionKey{Strategy: v.Strategy, Columns: v.Columns}
		return true, nil
	}))
	importDataStatus := &metadb.ImportDataStatusRecord{
		ImportDataStarted:              true,
		CdcPartitioningStrategyConfig:  PARTITION_BY_PK,
		CdcPartitionKeyOverridesConfig: "test_schema.orders:table",
		TableToCDCPartitionKey:         storedMap,
		CdcExpressionUniqueIndexTables: []string{}, // captured, none
	}

	t.Run("same config passes", func(t *testing.T) {
		cdcPartitionKey = PARTITION_BY_PK
		cdcPartitionKeyOverrides = "test_schema.orders:table"
		require.NoError(t, validateCdcPartitioningStrategyUnchanged(tableNames, importDataStatus, emptyUK))
	})

	t.Run("semantically-equivalent overrides (quoting) pass", func(t *testing.T) {
		cdcPartitionKey = PARTITION_BY_PK
		cdcPartitionKeyOverrides = `"test_schema"."orders":table`
		require.NoError(t, validateCdcPartitioningStrategyUnchanged(tableNames, importDataStatus, emptyUK))
	})

	t.Run("semantically-equivalent overrides (whitespace) pass", func(t *testing.T) {
		cdcPartitionKey = PARTITION_BY_PK
		cdcPartitionKeyOverrides = "  test_schema.orders:table ; "
		require.NoError(t, validateCdcPartitioningStrategyUnchanged(tableNames, importDataStatus, emptyUK))
	})

	t.Run("changed override target table is rejected", func(t *testing.T) {
		cdcPartitionKey = PARTITION_BY_PK
		cdcPartitionKeyOverrides = "test_schema.events:table"
		err := validateCdcPartitioningStrategyUnchanged(tableNames, importDataStatus, emptyUK)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "changing cdc-partition-key")
		assert.Contains(t, err.Error(), "events")
	})

	t.Run("removed override is rejected", func(t *testing.T) {
		cdcPartitionKey = PARTITION_BY_PK
		cdcPartitionKeyOverrides = ""
		err := validateCdcPartitioningStrategyUnchanged(tableNames, importDataStatus, emptyUK)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "changing cdc-partition-key")
		assert.Contains(t, err.Error(), "orders")
	})

	// Custom-key resume guard: the strategy string ("custom") is unchanged across these
	// cases, so the guard must compare the persisted vs new custom key column lists.
	customStatus := func(columns ...string) *metadb.ImportDataStatusRecord {
		return &metadb.ImportDataStatusRecord{
			ImportDataStarted:              true,
			CdcPartitioningStrategyConfig:  PARTITION_BY_PK,
			CdcPartitionKeyOverridesConfig: "test_schema.orders:(" + strings.Join(columns, ",") + ")",
			TableToCDCPartitionKey: map[string]metadb.CDCPartitionKey{
				orders.ForKey(): {Strategy: PARTITION_BY_CUSTOM, Columns: columns},
				events.ForKey(): {Strategy: PARTITION_BY_PK},
			},
			CdcExpressionUniqueIndexTables: []string{},
		}
	}

	t.Run("custom key: same columns (equivalent spelling) pass", func(t *testing.T) {
		cdcPartitionKey = PARTITION_BY_PK
		cdcPartitionKeyOverrides = `"test_schema"."orders":(customer_id)`
		require.NoError(t, validateCdcPartitioningStrategyUnchanged(tableNames, customStatus("customer_id"), emptyUK))
	})

	t.Run("custom key: changed column is rejected", func(t *testing.T) {
		cdcPartitionKey = PARTITION_BY_PK
		cdcPartitionKeyOverrides = "test_schema.orders:(region)"
		err := validateCdcPartitioningStrategyUnchanged(tableNames, customStatus("customer_id"), emptyUK)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "changing cdc-partition-key")
		assert.Contains(t, err.Error(), "custom key columns")
		assert.Contains(t, err.Error(), "orders")
	})

	t.Run("custom key: reordered multi-columns are rejected (order is significant)", func(t *testing.T) {
		cdcPartitionKey = PARTITION_BY_PK
		cdcPartitionKeyOverrides = "test_schema.orders:(region,customer_id)"
		err := validateCdcPartitioningStrategyUnchanged(tableNames, customStatus("customer_id", "region"), emptyUK)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "custom key columns")
	})

	t.Run("custom key: added column is rejected", func(t *testing.T) {
		cdcPartitionKey = PARTITION_BY_PK
		cdcPartitionKeyOverrides = "test_schema.orders:(customer_id,region)"
		err := validateCdcPartitioningStrategyUnchanged(tableNames, customStatus("customer_id"), emptyUK)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "custom key columns")
	})
}

func mustResolveOverrides(t *testing.T, raw string, tableNames []sqlname.NameTuple) *utils.StructMap[sqlname.NameTuple, cdcPartitionKeyOverride] {
	t.Helper()
	parsed, err := parseCdcPartitionKeyOverrides(raw)
	require.NoError(t, err)
	resolved, err := resolveCdcPartitionKeyOverrides(parsed, tableNames)
	require.NoError(t, err)
	return resolved
}

// TestValidateCdcPartitionKeyFlags covers the flag-level guardrails in
// validateCdcPartitionKeyFlags: context restrictions (target/YB/PG/streaming),
// value validation, and the resume change-guards (including the positive
// same-config and start-clean bypass paths).
func TestValidateCdcPartitionKeyFlags(t *testing.T) {
	origImporterRole := importerRole
	origTargetDBType := tconf.TargetDBType
	origSourceDBType := sourceDBType
	origImportType := importType
	origKey := cdcPartitionKey
	origOverrides := cdcPartitionKeyOverrides
	origStartClean := startClean
	origMetaDB := metaDB
	t.Cleanup(func() {
		importerRole = origImporterRole
		tconf.TargetDBType = origTargetDBType
		sourceDBType = origSourceDBType
		importType = origImportType
		cdcPartitionKey = origKey
		cdcPartitionKeyOverrides = origOverrides
		startClean = origStartClean
		metaDB = origMetaDB
	})

	// newCmd registers the two flags bound to the package globals. StringVar resets
	// the globals to their defaults, so callers must set globals AFTER calling this.
	newCmd := func() *cobra.Command {
		c := &cobra.Command{Use: "import-data-test"}
		c.Flags().StringVar(&cdcPartitionKey, "cdc-partition-key", "auto", "")
		c.Flags().StringVar(&cdcPartitionKeyOverrides, "cdc-partition-key-overrides", "", "")
		return c
	}
	setValidContext := func() {
		importerRole = TARGET_DB_IMPORTER_ROLE
		tconf.TargetDBType = YUGABYTEDB
		sourceDBType = POSTGRESQL
		importType = SNAPSHOT_AND_CHANGES
		startClean = false
	}
	seedMetaDB := func(t *testing.T, mutate func(*metadb.ImportDataStatusRecord)) {
		dir, err := os.MkdirTemp("", "cdcpk-metadb-*")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		metaDB = CreateMigrationProjectIfNotExists(POSTGRESQL, dir)
		if mutate != nil {
			require.NoError(t, metaDB.UpdateImportDataStatusRecord(mutate))
		}
	}

	t.Run("rejected for non-target importer role", func(t *testing.T) {
		setValidContext()
		importerRole = SOURCE_REPLICA_DB_IMPORTER_ROLE
		cmd := newCmd()
		require.NoError(t, cmd.Flags().Set("cdc-partition-key", "pk"))
		err := validateCdcPartitionKeyFlags(cmd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "only supported for import data to target")
	})

	t.Run("allowed for yugabytedb-amp target", func(t *testing.T) {
		setValidContext()
		tconf.TargetDBType = YUGABYTEDB_AMP
		seedMetaDB(t, nil)
		cmd := newCmd()
		require.NoError(t, cmd.Flags().Set("cdc-partition-key", "pk"))
		require.NoError(t, validateCdcPartitionKeyFlags(cmd))
	})

	t.Run("allowed (no-op) for non-target when no flags passed", func(t *testing.T) {
		setValidContext()
		importerRole = SOURCE_REPLICA_DB_IMPORTER_ROLE
		cmd := newCmd() // no flags Set -> not passed
		require.NoError(t, validateCdcPartitionKeyFlags(cmd))
	})

	t.Run("rejected for offline migration", func(t *testing.T) {
		setValidContext()
		importType = SNAPSHOT_ONLY
		cmd := newCmd()
		require.NoError(t, cmd.Flags().Set("cdc-partition-key", "pk"))
		err := validateCdcPartitionKeyFlags(cmd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not supported for offline migration")
	})

	t.Run("rejected for non-postgres source", func(t *testing.T) {
		setValidContext()
		sourceDBType = ORACLE
		cmd := newCmd()
		require.NoError(t, cmd.Flags().Set("cdc-partition-key", "pk"))
		err := validateCdcPartitionKeyFlags(cmd)
		require.Error(t, err)
		assert.Equal(t, "--cdc-partition-key / --cdc-partition-key-overrides are only supported for import data to target from a PostgreSQL source, "+
			"and for import data to source after a cutover from --target-db-type yugabytedb-amp", err.Error())
	})

	t.Run("import data to source: allowed after a cutover from yugabytedb-amp, rejected from yugabytedb", func(t *testing.T) {
		setValidContext()
		seedMetaDB(t, nil)
		importerRole = SOURCE_DB_IMPORTER_ROLE
		setMigrationTargetDBType(t, YUGABYTEDB_AMP)
		cmd := newCmd()
		require.NoError(t, cmd.Flags().Set("cdc-partition-key", "pk"))
		require.NoError(t, validateCdcPartitionKeyFlags(cmd))

		setMigrationTargetDBType(t, YUGABYTEDB)
		err := validateCdcPartitionKeyFlags(cmd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "are only supported for import data to target from a PostgreSQL source")
	})

	t.Run("import data to source: change of cdc-partition-key on resume is rejected against its own record", func(t *testing.T) {
		setValidContext()
		seedMetaDB(t, nil)
		importerRole = SOURCE_DB_IMPORTER_ROLE
		setMigrationTargetDBType(t, YUGABYTEDB_AMP)
		require.NoError(t, metaDB.UpdateMigrationStatusRecord(func(r *metadb.MigrationStatusRecord) { r.ImportDataToSourceStarted = true }))
		require.NoError(t, metaDB.UpdateImportDataToSourceStatusRecord(func(r *metadb.ImportDataStatusRecord) {
			r.ImportDataStarted = true
			r.CdcPartitioningStrategyConfig = PARTITION_BY_PK
		}))
		cmd := newCmd()
		require.NoError(t, cmd.Flags().Set("cdc-partition-key", PARTITION_BY_TABLE))
		err := validateCdcPartitionKeyFlags(cmd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "changing cdc-partition-key is not allowed after the import data has started. Current: pk, new: table")
	})

	t.Run("rejects empty cdc-partition-key", func(t *testing.T) {
		setValidContext()
		seedMetaDB(t, nil)
		cmd := newCmd()
		cdcPartitionKey = ""
		err := validateCdcPartitionKeyFlags(cmd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cdc-partition-key is required")
	})

	t.Run("rejects invalid cdc-partition-key value", func(t *testing.T) {
		setValidContext()
		seedMetaDB(t, nil)
		cmd := newCmd()
		cdcPartitionKey = "foo"
		err := validateCdcPartitionKeyFlags(cmd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid cdc-partition-key")
	})

	t.Run("valid fresh start passes", func(t *testing.T) {
		setValidContext()
		seedMetaDB(t, nil) // no import started yet
		cmd := newCmd()
		cdcPartitionKey = "pk"
		require.NoError(t, validateCdcPartitionKeyFlags(cmd))
	})

	t.Run("resume with same config passes", func(t *testing.T) {
		setValidContext()
		seedMetaDB(t, func(r *metadb.ImportDataStatusRecord) {
			r.ImportDataStarted = true
			r.CdcPartitioningStrategyConfig = PARTITION_BY_PK
			r.CdcPartitionKeyOverridesConfig = "test_schema.orders:table"
		})
		cmd := newCmd()
		cdcPartitionKey = PARTITION_BY_PK
		cdcPartitionKeyOverrides = "test_schema.orders:table"
		require.NoError(t, validateCdcPartitionKeyFlags(cmd))
	})

	t.Run("resume rejects changed global key", func(t *testing.T) {
		setValidContext()
		seedMetaDB(t, func(r *metadb.ImportDataStatusRecord) {
			r.ImportDataStarted = true
			r.CdcPartitioningStrategyConfig = "auto"
		})
		cmd := newCmd()
		cdcPartitionKey = PARTITION_BY_PK
		err := validateCdcPartitionKeyFlags(cmd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "changing cdc-partition-key is not allowed")
	})

	// NOTE: changed cdc-partition-key-overrides is no longer rejected here by a raw string
	// compare; the semantic per-table comparison is covered by
	// TestValidateCdcPartitioningStrategyUnchanged.

	t.Run("resume from older version without stored strategy is rejected", func(t *testing.T) {
		setValidContext()
		seedMetaDB(t, func(r *metadb.ImportDataStatusRecord) {
			r.ImportDataStarted = true
			r.CdcPartitioningStrategyConfig = ""
		})
		cmd := newCmd()
		cdcPartitionKey = PARTITION_BY_PK
		err := validateCdcPartitionKeyFlags(cmd)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Resuming from an earlier version")
	})

	t.Run("start-clean bypasses resume change-guards", func(t *testing.T) {
		setValidContext()
		startClean = true
		seedMetaDB(t, func(r *metadb.ImportDataStatusRecord) {
			r.ImportDataStarted = true
			r.CdcPartitioningStrategyConfig = "auto"
		})
		cmd := newCmd()
		cdcPartitionKey = PARTITION_BY_PK
		require.NoError(t, validateCdcPartitionKeyFlags(cmd))
	})
}

// TestHashEventCustomKey covers PARTITION_BY_CUSTOM routing in hashEvent: events of the
// same row (insert/update/delete) route to the same channel via the immutable custom key
// (read from BeforeFields for update/delete, Fields for insert), multi-column ordering is
// respected, NULLs are handled deterministically, and a missing key column errors.
func TestHashEventCustomKey(t *testing.T) {
	sp := func(s string) *string { return &s }

	orders := testCdcPartitionNameTuple("test_schema", "orders")
	singleColMap := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
	singleColMap.Put(orders, cdcPartitionKeyOverride{Strategy: PARTITION_BY_CUSTOM, Columns: []string{"customer_id"}})

	// insert: key value in Fields (BeforeFields nil)
	insertEvent := &tgtdb.Event{
		Vsn: 1, Op: "c", TableNameTup: orders,
		Key:    map[string]*string{"id": sp("1")},
		Fields: map[string]*string{"id": sp("1"), "customer_id": sp("C1"), "amount": sp("10")},
	}
	// update on the same row: key value only in BeforeFields (immutable key not in Fields)
	updateEvent := &tgtdb.Event{
		Vsn: 2, Op: "u", TableNameTup: orders,
		Key:          map[string]*string{"id": sp("1")},
		Fields:       map[string]*string{"id": sp("1"), "amount": sp("20")},
		BeforeFields: map[string]*string{"id": sp("1"), "customer_id": sp("C1"), "amount": sp("10")},
	}
	// delete on the same row: Fields carries PK only, BeforeFields has the full row
	deleteEvent := &tgtdb.Event{
		Vsn: 3, Op: "d", TableNameTup: orders,
		Key:          map[string]*string{"id": sp("1")},
		Fields:       map[string]*string{"id": sp("1")},
		BeforeFields: map[string]*string{"id": sp("1"), "customer_id": sp("C1"), "amount": sp("10")},
	}

	insertHash, err := hashEvent(insertEvent, singleColMap)
	require.NoError(t, err)
	updateHash, err := hashEvent(updateEvent, singleColMap)
	require.NoError(t, err)
	deleteHash, err := hashEvent(deleteEvent, singleColMap)
	require.NoError(t, err)

	assert.Equal(t, insertHash, updateHash, "same custom key value must route to same channel (insert vs update)")
	assert.Equal(t, insertHash, deleteHash, "same custom key value must route to same channel (insert vs delete)")
	assert.GreaterOrEqual(t, insertHash, 0)
	assert.Less(t, insertHash, NUM_EVENT_CHANNELS)

	t.Run("multi-column order is respected", func(t *testing.T) {
		multiColMap := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
		multiColMap.Put(orders, cdcPartitionKeyOverride{Strategy: PARTITION_BY_CUSTOM, Columns: []string{"customer_id", "region"}})

		ev := &tgtdb.Event{
			Vsn: 10, Op: "c", TableNameTup: orders,
			Fields: map[string]*string{"customer_id": sp("C1"), "region": sp("US")},
		}
		h1, err := hashEvent(ev, multiColMap)
		require.NoError(t, err)
		// deterministic for the same input
		h2, err := hashEvent(ev, multiColMap)
		require.NoError(t, err)
		assert.Equal(t, h1, h2)

		// reversed column order is a different key ordering; usually a different channel.
		reversedColMap := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
		reversedColMap.Put(orders, cdcPartitionKeyOverride{Strategy: PARTITION_BY_CUSTOM, Columns: []string{"region", "customer_id"}})
		hRev, err := hashEvent(ev, reversedColMap)
		require.NoError(t, err)
		_ = hRev // no strict inequality assertion to avoid rare hash collisions
	})

	t.Run("null key value is handled deterministically", func(t *testing.T) {
		ev := &tgtdb.Event{
			Vsn: 20, Op: "c", TableNameTup: orders,
			Fields: map[string]*string{"customer_id": nil, "amount": sp("5")},
		}
		h1, err := hashEvent(ev, singleColMap)
		require.NoError(t, err)
		h2, err := hashEvent(ev, singleColMap)
		require.NoError(t, err)
		assert.Equal(t, h1, h2)
	})

	t.Run("missing custom key column errors", func(t *testing.T) {
		ev := &tgtdb.Event{
			Vsn: 30, Op: "c", TableNameTup: orders,
			Fields: map[string]*string{"id": sp("1"), "amount": sp("5")}, // no customer_id anywhere
		}
		_, err := hashEvent(ev, singleColMap)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "customer_id")
	})

	t.Run("missing custom columns map entry errors", func(t *testing.T) {
		emptyColMap := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
		emptyColMap.Put(orders, cdcPartitionKeyOverride{Strategy: PARTITION_BY_CUSTOM})
		_, err := hashEvent(insertEvent, emptyColMap)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "custom partition key columns not found")
	})
}

func TestGetEventPartitionKey(t *testing.T) {
	sp := func(s string) *string { return &s }
	orders := testCdcPartitionNameTuple("test_schema", "orders")

	pkMap := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
	pkMap.Put(orders, cdcPartitionKeyOverride{Strategy: PARTITION_BY_PK})
	tableMap := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
	tableMap.Put(orders, cdcPartitionKeyOverride{Strategy: PARTITION_BY_TABLE})
	customMap := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
	customMap.Put(orders, cdcPartitionKeyOverride{Strategy: PARTITION_BY_CUSTOM, Columns: []string{"customer_id"}})

	t.Run("pk: same PK -> same key, different PK -> different key", func(t *testing.T) {
		e1 := &tgtdb.Event{Vsn: 1, Op: "u", TableNameTup: orders, Key: map[string]*string{"id": sp("1")}}
		e2 := &tgtdb.Event{Vsn: 2, Op: "u", TableNameTup: orders, Key: map[string]*string{"id": sp("1")}}
		e3 := &tgtdb.Event{Vsn: 3, Op: "u", TableNameTup: orders, Key: map[string]*string{"id": sp("2")}}
		k1, err := GetEventPartitionKey(e1, pkMap)
		require.NoError(t, err)
		k2, err := GetEventPartitionKey(e2, pkMap)
		require.NoError(t, err)
		k3, err := GetEventPartitionKey(e3, pkMap)
		require.NoError(t, err)
		assert.Equal(t, k1, k2)
		assert.NotEqual(t, k1, k3)
	})

	t.Run("table: all events share one key", func(t *testing.T) {
		e1 := &tgtdb.Event{Vsn: 1, Op: "u", TableNameTup: orders, Key: map[string]*string{"id": sp("1")}}
		e2 := &tgtdb.Event{Vsn: 2, Op: "u", TableNameTup: orders, Key: map[string]*string{"id": sp("999")}}
		k1, err := GetEventPartitionKey(e1, tableMap)
		require.NoError(t, err)
		k2, err := GetEventPartitionKey(e2, tableMap)
		require.NoError(t, err)
		assert.Equal(t, k1, k2)
	})

	t.Run("custom: same custom value -> same key regardless of PK/op", func(t *testing.T) {
		insert := &tgtdb.Event{Vsn: 1, Op: "c", TableNameTup: orders,
			Key:    map[string]*string{"id": sp("1")},
			Fields: map[string]*string{"id": sp("1"), "customer_id": sp("C1")}}
		update := &tgtdb.Event{Vsn: 2, Op: "u", TableNameTup: orders,
			Key:          map[string]*string{"id": sp("2")},
			Fields:       map[string]*string{"id": sp("2"), "amount": sp("5")},
			BeforeFields: map[string]*string{"id": sp("2"), "customer_id": sp("C1")}}
		different := &tgtdb.Event{Vsn: 3, Op: "c", TableNameTup: orders,
			Key:    map[string]*string{"id": sp("3")},
			Fields: map[string]*string{"id": sp("3"), "customer_id": sp("C2")}}
		kInsert, err := GetEventPartitionKey(insert, customMap)
		require.NoError(t, err)
		kUpdate, err := GetEventPartitionKey(update, customMap)
		require.NoError(t, err)
		kDifferent, err := GetEventPartitionKey(different, customMap)
		require.NoError(t, err)
		assert.Equal(t, kInsert, kUpdate, "same custom key value must yield the same partition key")
		assert.NotEqual(t, kInsert, kDifferent)
	})

	t.Run("custom: missing column errors", func(t *testing.T) {
		ev := &tgtdb.Event{Vsn: 1, Op: "c", TableNameTup: orders,
			Fields: map[string]*string{"id": sp("1")}}
		_, err := GetEventPartitionKey(ev, customMap)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "customer_id")
	})

	t.Run("hashEvent routes identically to partition key equality", func(t *testing.T) {
		e1 := &tgtdb.Event{Vsn: 1, Op: "c", TableNameTup: orders,
			Key: map[string]*string{"id": sp("1")}, Fields: map[string]*string{"customer_id": sp("C1")}}
		e2 := &tgtdb.Event{Vsn: 2, Op: "u", TableNameTup: orders,
			Key: map[string]*string{"id": sp("2")}, BeforeFields: map[string]*string{"customer_id": sp("C1")}}
		h1, err := hashEvent(e1, customMap)
		require.NoError(t, err)
		h2, err := hashEvent(e2, customMap)
		require.NoError(t, err)
		assert.Equal(t, h1, h2, "same custom partition key must route to the same channel")
	})
}

func TestBuildGeneratedStoredColumns(t *testing.T) {
	t.Run("protected via unique index or primary key -> InUniqueIndex true", func(t *testing.T) {
		// protected = UK columns ∪ PK columns
		protected := map[string]bool{"email": true, "id": true}
		got := buildGeneratedStoredColumns([]string{"email", "id", "full_name"}, protected)
		assert.ElementsMatch(t, []GeneratedStoredColumn{
			{Name: "email", InUniqueIndex: true},      // in a unique index
			{Name: "id", InUniqueIndex: true},         // in the primary key
			{Name: "full_name", InUniqueIndex: false}, // generated but not protected
		}, got)
	})

	t.Run("no protected columns -> all InUniqueIndex false", func(t *testing.T) {
		got := buildGeneratedStoredColumns([]string{"a", "b"}, map[string]bool{})
		assert.Equal(t, []GeneratedStoredColumn{
			{Name: "a", InUniqueIndex: false},
			{Name: "b", InUniqueIndex: false},
		}, got)
	})

	t.Run("empty source generated columns -> empty result", func(t *testing.T) {
		got := buildGeneratedStoredColumns(nil, map[string]bool{"x": true})
		assert.Empty(t, got)
	})

	t.Run("membership is exact (case-sensitive) match", func(t *testing.T) {
		got := buildGeneratedStoredColumns([]string{"Email"}, map[string]bool{"email": true})
		assert.Equal(t, []GeneratedStoredColumn{{Name: "Email", InUniqueIndex: false}}, got)
	})
}

// TestCustomKeyResumeGuardChangeCases is a single consolidated exercise of the CDC
// custom-partition-key resume guardrails. It drives the two real guard entry points and covers
// the full matrix of ways the effective per-table strategy (or the import table list) can change
// on a resume:
//
//   - validateCdcPartitionKeyFlags (import.go): the flag-level guard that raw-string compares the
//     global --cdc-partition-key. It rejects a global change even when an override is present and
//     even when the change is semantically a no-op (auto -> pk), and it does NOT string-compare
//     the overrides.
//   - validateCdcPartitioningStrategyUnchanged (live_migration_cdc_partition_strategy.go): the
//     semantic guard that re-resolves the current flags into an effective per-table map and diffs
//     it against the persisted map, catching override-driven strategy/column changes and import
//     table list changes, while accepting equivalent spellings and no-op override changes.
func TestCustomKeyResumeGuardChangeCases(t *testing.T) {
	// Name registry: two plain tables plus a partitioned root and its leaf partition.
	origNameReg := namereg.NameReg
	origNameRegSourceDBType := sqlname.SourceDBType
	t.Cleanup(func() {
		namereg.NameReg = origNameReg
		sqlname.SourceDBType = origNameRegSourceDBType
	})
	sqlname.SourceDBType = POSTGRESQL

	regDir, err := os.MkdirTemp("", "cdcpk-guard-namereg-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(regDir) })
	regFile := filepath.Join(regDir, "name_registry.json")
	require.NoError(t, os.WriteFile(regFile, []byte(`{
  "SourceDBType": "postgresql",
  "SourceDBSchemaNames": ["test_schema"],
  "DefaultSourceDBSchemaName": "test_schema",
  "SourceDBTableNames": {"test_schema": ["orders", "events", "orders_part", "orders_part_r1"]},
  "YBSchemaNames": ["test_schema"],
  "DefaultYBSchemaName": "test_schema",
  "YBTableNames": {"test_schema": ["orders", "events", "orders_part", "orders_part_r1"]}
}`), 0644))
	require.NoError(t, namereg.InitNameRegistry(namereg.NameRegistryParams{
		FilePath: regFile,
		Role:     namereg.TARGET_DB_IMPORTER_ROLE,
	}))

	lookup := func(name string) sqlname.NameTuple {
		nt, err := namereg.NameReg.LookupTableName(name)
		require.NoError(t, err)
		return nt
	}
	orders := lookup("test_schema.orders")
	events := lookup("test_schema.events")
	ordersPart := lookup("test_schema.orders_part")
	// Import table list is root tables only; the leaf partition is intentionally excluded.
	tableNames := []sqlname.NameTuple{orders, events, ordersPart}

	// metaDB with an empty source generated-stored-column capture, so the resume recompute
	// resolves to no generated columns (a captured record, not the older-export fallback).
	metaExportDir, err := os.MkdirTemp("", "cdcpk-guard-metadb-*")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(metaExportDir) })
	origMetaDB := metaDB
	metaDB = initMetaDB(metaExportDir)
	t.Cleanup(func() { metaDB = origMetaDB })
	require.NoError(t, metaDB.UpdateExportDataSourceDBExporterStatusRecord(func(r *metadb.ExportDataSourceDBExporterStatusRecord) {
		r.TableToGeneratedStoredColumns = map[string][]string{}
	}))

	// Globals + a mock target DB that answers the custom-key column lookups.
	origKey := cdcPartitionKey
	origOverrides := cdcPartitionKeyOverrides
	origTargetDBType := tconf.TargetDBType
	origTdb := tdb
	origImporterRole := importerRole
	origSourceDBType := sourceDBType
	origImportType := importType
	origStartClean := startClean
	t.Cleanup(func() {
		cdcPartitionKey = origKey
		cdcPartitionKeyOverrides = origOverrides
		tconf.TargetDBType = origTargetDBType
		tdb = origTdb
		importerRole = origImporterRole
		sourceDBType = origSourceDBType
		importType = origImportType
		startClean = origStartClean
	})
	tconf.TargetDBType = YUGABYTEDB
	importerRole = TARGET_DB_IMPORTER_ROLE
	sourceDBType = POSTGRESQL
	importType = SNAPSHOT_AND_CHANGES
	startClean = false
	tdb = &mockYugabyteDB{tableAttrs: map[string][]string{
		orders.ForKey():     {"id", "customer_id", "region"},
		ordersPart.ForKey(): {"id", "region", "customer_id"},
	}}

	emptyUK := utils.NewStructMap[sqlname.NameTuple, []tgtdb.UniqueIndex]()

	// storedFor builds a persisted first-run record with the given orders strategy (events and
	// orders_part stay on the global pk). For custom, pass the routing columns.
	storedFor := func(ordersStrategy, ordersOverrideStr string, ordersCols ...string) *metadb.ImportDataStatusRecord {
		return &metadb.ImportDataStatusRecord{
			ImportDataStarted:              true,
			CdcPartitioningStrategyConfig:  PARTITION_BY_PK,
			CdcPartitionKeyOverridesConfig: ordersOverrideStr,
			TableToCDCPartitionKey: map[string]metadb.CDCPartitionKey{
				orders.ForKey():     {Strategy: ordersStrategy, Columns: ordersCols},
				events.ForKey():     {Strategy: PARTITION_BY_PK},
				ordersPart.ForKey(): {Strategy: PARTITION_BY_PK},
			},
			CdcExpressionUniqueIndexTables: []string{},
		}
	}
	customStored := func(cols ...string) *metadb.ImportDataStatusRecord {
		return storedFor(PARTITION_BY_CUSTOM, "test_schema.orders:("+strings.Join(cols, ",")+")", cols...)
	}

	strategyChangedErr := func(perTableDetail string) string {
		return "change in cdc-partition-key-overrides in between runs detected: " +
			"changing cdc-partition-key / cdc-partition-key-overrides is not allowed after the import data has started; " +
			"effective strategy changed for: " + perTableDetail +
			".\nUse --start-clean to start a fresh import with the new configuration."
	}

	// --- custom key column / strategy transitions (semantic guard) ---

	t.Run("changed custom key column list is rejected", func(t *testing.T) {
		cdcPartitionKey = PARTITION_BY_PK
		cdcPartitionKeyOverrides = "test_schema.orders:(region)"
		err := validateCdcPartitioningStrategyUnchanged(tableNames, customStored("customer_id"), emptyUK)
		assert.EqualError(t, err, strategyChangedErr(`test_schema.orders (persisted custom key columns: [customer_id], new: [region])`))
	})

	t.Run("custom to pk is rejected", func(t *testing.T) {
		cdcPartitionKey = PARTITION_BY_PK
		cdcPartitionKeyOverrides = "" // drop the override -> orders falls back to global pk
		err := validateCdcPartitioningStrategyUnchanged(tableNames, customStored("customer_id"), emptyUK)
		assert.EqualError(t, err, strategyChangedErr(`test_schema.orders (persisted: "custom", new: "pk")`))
	})

	t.Run("pk to custom is rejected", func(t *testing.T) {
		cdcPartitionKey = PARTITION_BY_PK
		cdcPartitionKeyOverrides = "test_schema.orders:(customer_id)"
		err := validateCdcPartitioningStrategyUnchanged(tableNames, storedFor(PARTITION_BY_PK, ""), emptyUK)
		assert.EqualError(t, err, strategyChangedErr(`test_schema.orders (persisted: "pk", new: "custom")`))
	})

	t.Run("a change rejected for import data to source does not point at --start-clean", func(t *testing.T) {
		savedImporterRole := importerRole
		t.Cleanup(func() { importerRole = savedImporterRole })
		importerRole = SOURCE_DB_IMPORTER_ROLE
		resolved := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
		for _, table := range tableNames {
			resolved.Put(table, cdcPartitionKeyOverride{Strategy: PARTITION_BY_PK})
		}
		err := diffCdcPartitioningStrategy(resolved, customStored("customer_id").TableToCDCPartitionKey)
		assert.EqualError(t, err, "change in cdc-partition-key-overrides in between runs detected: "+
			"changing cdc-partition-key / cdc-partition-key-overrides is not allowed after the import data has started; "+
			`effective strategy changed for: test_schema.orders (persisted: "custom", new: "pk").`+
			"\nRe-run import data to source with the cdc-partition-key, cdc-partition-key-overrides and table list it started with.")
	})

	t.Run("table to custom is rejected", func(t *testing.T) {
		cdcPartitionKey = PARTITION_BY_PK
		cdcPartitionKeyOverrides = "test_schema.orders:(customer_id)"
		err := validateCdcPartitioningStrategyUnchanged(tableNames, storedFor(PARTITION_BY_TABLE, "test_schema.orders:table"), emptyUK)
		assert.EqualError(t, err, strategyChangedErr(`test_schema.orders (persisted: "table", new: "custom")`))
	})

	t.Run("custom to table is rejected", func(t *testing.T) {
		cdcPartitionKey = PARTITION_BY_PK
		cdcPartitionKeyOverrides = "test_schema.orders:table"
		err := validateCdcPartitioningStrategyUnchanged(tableNames, customStored("customer_id"), emptyUK)
		assert.EqualError(t, err, strategyChangedErr(`test_schema.orders (persisted: "custom", new: "table")`))
	})

	t.Run("override on a leaf partition name is rejected", func(t *testing.T) {
		// The leaf partition is registered but not in the import table list (only the root is),
		// so an override targeting it is rejected during resolution, before any diff.
		cdcPartitionKey = PARTITION_BY_PK
		cdcPartitionKeyOverrides = "test_schema.orders_part_r1:table"
		err := validateCdcPartitioningStrategyUnchanged(tableNames, customStored("customer_id"), emptyUK)
		assert.EqualError(t, err, "error computing cdc partitioning strategy per table: invalid --cdc-partition-key-overrides:\n  test_schema.orders_part_r1: table is not in the import table list")
	})

	// --- global key change (flag-level guard) ---

	// validateCdcPartitionKeyFlags reads the persisted global strategy from metaDB, so seed it
	// and drive the flag-level guard via a cobra command (StringVar resets the bound globals to
	// their defaults, so set them after registering).
	runFlagGuard := func(t *testing.T, storedGlobal, newGlobal, overrides string) error {
		t.Helper()
		require.NoError(t, metaDB.UpdateImportDataStatusRecord(func(r *metadb.ImportDataStatusRecord) {
			r.ImportDataStarted = true
			r.CdcPartitioningStrategyConfig = storedGlobal
			r.CdcPartitionKeyOverridesConfig = overrides
		}))
		c := &cobra.Command{Use: "import-data-test"}
		c.Flags().StringVar(&cdcPartitionKey, "cdc-partition-key", "auto", "")
		c.Flags().StringVar(&cdcPartitionKeyOverrides, "cdc-partition-key-overrides", "", "")
		require.NoError(t, c.Flags().Set("cdc-partition-key", newGlobal))
		require.NoError(t, c.Flags().Set("cdc-partition-key-overrides", overrides))
		cdcPartitionKey = newGlobal
		cdcPartitionKeyOverrides = overrides
		return validateCdcPartitionKeyFlags(c)
	}

	t.Run("global key change with an override present is rejected", func(t *testing.T) {
		// The semantic guard short-circuits when the overrides string is unchanged, so the global
		// pk->table change (override still present) is caught by the flag-level raw compare.
		err := runFlagGuard(t, PARTITION_BY_PK, PARTITION_BY_TABLE, "test_schema.orders:table")
		assert.EqualError(t, err, "changing cdc-partition-key is not allowed after the import data has started. Current: pk, new: table\n Use --start-clean to start a fresh import with the new configuration.")
	})

	t.Run("global auto to pk is rejected even when effectively equivalent", func(t *testing.T) {
		// Asymmetry pin: the global key is raw-string compared, so auto->pk is rejected even
		// though, with no expression-UK tables, auto resolves to pk everywhere. (Overrides, by
		// contrast, are compared semantically.) If this ever becomes accepted, update this test.
		err := runFlagGuard(t, "auto", PARTITION_BY_PK, "")
		assert.EqualError(t, err, "changing cdc-partition-key is not allowed after the import data has started. Current: auto, new: pk\n Use --start-clean to start a fresh import with the new configuration.")
	})

	// --- accepted (no-op) changes ---

	t.Run("equivalent spelling of the same custom key is accepted", func(t *testing.T) {
		cdcPartitionKey = PARTITION_BY_PK
		cdcPartitionKeyOverrides = `  "test_schema"."orders":(customer_id) ; `
		require.NoError(t, validateCdcPartitioningStrategyUnchanged(tableNames, customStored("customer_id"), emptyUK))
	})

	t.Run("redundant override dropped with unchanged effective map is accepted", func(t *testing.T) {
		// Stored has a redundant orders:pk override (orders would be pk under the global anyway).
		// Dropping it changes the overrides string but not the effective per-table map, so the
		// semantic guard must accept it (proving it is not a raw string compare).
		cdcPartitionKey = PARTITION_BY_PK
		cdcPartitionKeyOverrides = ""
		require.NoError(t, validateCdcPartitioningStrategyUnchanged(tableNames, storedFor(PARTITION_BY_PK, "test_schema.orders:pk"), emptyUK))
	})

	// --- import table list changes (semantic guard: missingInStored / missingInResolved) ---

	t.Run("import table list grown on resume is rejected", func(t *testing.T) {
		// The original import had only orders + events; orders_part is new in the current list.
		// The overrides string is changed (whitespace) so the guard recomputes rather than
		// short-circuiting, and the newly-added table is then flagged.
		storedTwoTables := &metadb.ImportDataStatusRecord{
			ImportDataStarted:              true,
			CdcPartitioningStrategyConfig:  PARTITION_BY_PK,
			CdcPartitionKeyOverridesConfig: "test_schema.orders:(customer_id)",
			TableToCDCPartitionKey: map[string]metadb.CDCPartitionKey{
				orders.ForKey(): {Strategy: PARTITION_BY_CUSTOM, Columns: []string{"customer_id"}},
				events.ForKey(): {Strategy: PARTITION_BY_PK},
			},
			CdcExpressionUniqueIndexTables: []string{},
		}
		cdcPartitionKey = PARTITION_BY_PK
		cdcPartitionKeyOverrides = "test_schema.orders:(customer_id) " // whitespace-differ to force recompute
		err := validateCdcPartitioningStrategyUnchanged(tableNames, storedTwoTables, emptyUK)
		assert.EqualError(t, err, "change in cdc-partition-key-overrides in between runs detected: "+
			"cdc-partition-key-overrides: table \"test_schema\".\"orders_part\" is in the current import table list but was not part of the original import. "+
			"Use --start-clean to start a fresh import with the new configuration.\n")
	})

	t.Run("import table list shrunk on resume is rejected", func(t *testing.T) {
		// The original import had orders + events + orders_part; the current list drops orders_part.
		cdcPartitionKey = PARTITION_BY_PK
		cdcPartitionKeyOverrides = "test_schema.orders:(customer_id) " // whitespace-differ to force recompute
		err := validateCdcPartitioningStrategyUnchanged([]sqlname.NameTuple{orders, events}, customStored("customer_id"), emptyUK)
		assert.EqualError(t, err, "change in cdc-partition-key-overrides in between runs detected: "+
			"cdc-partition-key-overrides: table \"test_schema\".\"orders_part\" was part of the original import but is missing from the current import table list. "+
			"Use --start-clean to start a fresh import with the new configuration.\n")
	})

	// --- custom key equal to the primary key columns is accepted ---

	t.Run("custom key equal to the primary key columns is accepted", func(t *testing.T) {
		// A custom key naming exactly the table's PK column(s) must be accepted and routed as
		// custom: the columns exist and are not stored-generated, so nothing rejects it and it is
		// not coerced to pk.
		overrides := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
		overrides.Put(orders, cdcPartitionKeyOverride{Strategy: PARTITION_BY_CUSTOM, Columns: []string{"id"}})
		resolved, err := resolveAndValidateCdcPartitionKeysForTest(t, tableNames, PARTITION_BY_PK, overrides, nil, nil, nil, nil)
		require.NoError(t, err)
		got, ok := resolved.Get(orders)
		require.True(t, ok)
		assert.Equal(t, PARTITION_BY_CUSTOM, got.Strategy)
		assert.Equal(t, []string{"id"}, got.Columns)
	})
}

func setMigrationTargetDBType(t *testing.T, targetDBType string) {
	t.Helper()
	require.NoError(t, metaDB.UpdateMigrationStatusRecord(func(r *metadb.MigrationStatusRecord) {
		r.TargetDBConf = &tgtdb.TargetConf{TargetDBType: targetDBType}
	}))
}

func TestCdcPartitionStrategiesSupported(t *testing.T) {
	tests := []struct {
		importerRole          string
		sourceDBType          string
		migrationTargetDBType string
		supported             bool
	}{
		{TARGET_DB_IMPORTER_ROLE, POSTGRESQL, YUGABYTEDB, true},
		{TARGET_DB_IMPORTER_ROLE, POSTGRESQL, YUGABYTEDB_AMP, true},
		{TARGET_DB_IMPORTER_ROLE, ORACLE, YUGABYTEDB, false},
		{SOURCE_DB_IMPORTER_ROLE, POSTGRESQL, YUGABYTEDB_AMP, true},
		{SOURCE_DB_IMPORTER_ROLE, POSTGRESQL, YUGABYTEDB, false},
		{SOURCE_DB_IMPORTER_ROLE, ORACLE, YUGABYTEDB, false},
		{SOURCE_REPLICA_DB_IMPORTER_ROLE, POSTGRESQL, YUGABYTEDB, false},
		{IMPORT_FILE_ROLE, "", YUGABYTEDB, false},
	}
	for _, tt := range tests {
		t.Run(tt.importerRole+"/"+tt.sourceDBType+"/"+tt.migrationTargetDBType, func(t *testing.T) {
			assert.Equal(t, tt.supported, cdcPartitionStrategiesSupported(tt.importerRole, tt.sourceDBType, tt.migrationTargetDBType))
		})
	}
}

func TestCdcPartitionStrategiesSupportedForImportDataToSource(t *testing.T) {
	savedMetaDB, savedImporterRole, savedSourceDBType := metaDB, importerRole, sourceDBType
	t.Cleanup(func() { metaDB, importerRole, sourceDBType = savedMetaDB, savedImporterRole, savedSourceDBType })
	importerRole, sourceDBType = SOURCE_DB_IMPORTER_ROLE, POSTGRESQL

	t.Run("missing target config is an error", func(t *testing.T) {
		metaDB = initMetaDB(t.TempDir())
		_, err := cdcPartitionStrategiesSupportedForCurrentImport()
		require.Error(t, err)
		assert.Equal(t, "target database config not found in the migration status record", err.Error())
	})

	t.Run("fall-back from yugabytedb-amp before import data to source starts", func(t *testing.T) {
		metaDB = initMetaDB(t.TempDir())
		setMigrationTargetDBType(t, YUGABYTEDB_AMP)
		supported, err := cdcPartitionStrategiesSupportedForCurrentImport()
		require.NoError(t, err)
		assert.True(t, supported)
	})

	t.Run("fall-back from yugabytedb", func(t *testing.T) {
		metaDB = initMetaDB(t.TempDir())
		setMigrationTargetDBType(t, YUGABYTEDB)
		supported, err := cdcPartitionStrategiesSupportedForCurrentImport()
		require.NoError(t, err)
		assert.False(t, supported)
	})

	t.Run("resume of an import data to source started by an older voyager keeps table", func(t *testing.T) {
		metaDB = initMetaDB(t.TempDir())
		setMigrationTargetDBType(t, YUGABYTEDB_AMP)
		require.NoError(t, metaDB.UpdateMigrationStatusRecord(func(r *metadb.MigrationStatusRecord) { r.ImportDataToSourceStarted = true }))
		supported, err := cdcPartitionStrategiesSupportedForCurrentImport()
		require.NoError(t, err)
		assert.False(t, supported)

		strategies, err := getCdcPartitioningStrategyPerTable([]sqlname.NameTuple{testCdcPartitionNameTuple("test_schema", "orders")})
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"orders": PARTITION_BY_TABLE}, strategiesByTableName(strategies))
	})
}

// TestPrepareCdcPartitionKeyForImportDataToSource covers fall-back from yugabytedb-amp: the strategy is
// resolved like for import data to target, but kept in the import data to source record so that it
// does not overwrite the target importer's.
func TestPrepareCdcPartitionKeyForImportDataToSource(t *testing.T) {
	setupCdcOverridesNameRegistry(t)
	savedMetaDB, savedImporterRole, savedImportType, savedSourceDBType, savedTdb := metaDB, importerRole, importType, sourceDBType, tdb
	savedKey, savedOverrides := cdcPartitionKey, cdcPartitionKeyOverrides
	t.Cleanup(func() {
		metaDB, importerRole, importType, sourceDBType, tdb = savedMetaDB, savedImporterRole, savedImportType, savedSourceDBType, savedTdb
		cdcPartitionKey, cdcPartitionKeyOverrides = savedKey, savedOverrides
	})
	metaDB = initMetaDB(t.TempDir())
	importerRole, importType, sourceDBType = SOURCE_DB_IMPORTER_ROLE, SNAPSHOT_AND_CHANGES, POSTGRESQL
	cdcPartitionKey, cdcPartitionKeyOverrides = "auto", ""
	setMigrationTargetDBType(t, YUGABYTEDB_AMP)

	lookup := func(name string) sqlname.NameTuple {
		nt, err := namereg.NameReg.LookupTableName(name)
		require.NoError(t, err)
		return nt
	}
	orders, events, audit := lookup("test_schema.orders"), lookup("test_schema.events"), lookup("test_schema.audit")
	tableNames := []sqlname.NameTuple{orders, events, audit}
	tdb = &mockTargetDBForCdcPartitionKeyValidation{expressionUniqueOrExclusionTables: []sqlname.NameTuple{audit}}
	targetImporterStrategies := map[string]metadb.CDCPartitionKey{orders.ForKey(): {Strategy: PARTITION_BY_TABLE}}
	require.NoError(t, metaDB.UpdateImportDataStatusRecord(func(r *metadb.ImportDataStatusRecord) {
		r.TableToCDCPartitionKey = targetImporterStrategies
	}))
	require.NoError(t, metaDB.UpdateExportDataTargetDBExporterStatusRecord(func(r *metadb.ExportDataTargetDBExporterStatusRecord) {
		r.ExcludedColumns = map[string][]string{}
	}))

	require.NoError(t, prepareCdcPartitionKey(tableNames, utils.NewStructMap[sqlname.NameTuple, []tgtdb.UniqueIndex]()))
	require.NoError(t, updateImportDataStartedAndSomeConfigsInMetaDB())

	sourceRecord, err := metaDB.GetImportDataToSourceStatusRecord()
	require.NoError(t, err)
	require.NotNil(t, sourceRecord)
	assert.True(t, sourceRecord.ImportDataStarted)
	assert.Equal(t, "auto", sourceRecord.CdcPartitioningStrategyConfig)
	assert.Equal(t, map[string]metadb.CDCPartitionKey{
		orders.ForKey(): {Strategy: PARTITION_BY_PK},
		events.ForKey(): {Strategy: PARTITION_BY_PK},
		audit.ForKey():  {Strategy: PARTITION_BY_TABLE},
	}, sourceRecord.TableToCDCPartitionKey)
	assert.Equal(t, []string{audit.ForKey()}, sourceRecord.CdcExpressionUniqueIndexTables)

	targetRecord, err := metaDB.GetImportDataStatusRecord()
	require.NoError(t, err)
	assert.Equal(t, targetImporterStrategies, targetRecord.TableToCDCPartitionKey)
	assert.False(t, targetRecord.ImportDataStarted)

	strategies, err := getCdcPartitioningStrategyPerTable(tableNames)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"orders": PARTITION_BY_PK,
		"events": PARTITION_BY_PK,
		"audit":  PARTITION_BY_TABLE,
	}, strategiesByTableName(strategies))

	// A resume with unchanged flags re-validates against the persisted map instead of recomputing it.
	require.NoError(t, prepareCdcPartitionKey(tableNames, utils.NewStructMap[sqlname.NameTuple, []tgtdb.UniqueIndex]()))
}
