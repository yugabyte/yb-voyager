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
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/cp/noopcp"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/tgtdb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils/sqlname"
)

type cdcCountsRecorder struct {
	*noopcp.NoopControlPlane
	wants bool
	mu    sync.Mutex
	calls [][]cp.UpdateCDCEventCountsEvent
}

func (r *cdcCountsRecorder) UpdateCDCEventCounts(events []*cp.UpdateCDCEventCountsEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var call []cp.UpdateCDCEventCountsEvent
	for _, e := range events {
		call = append(call, *e)
	}
	sort.Slice(call, func(i, j int) bool { return call[i].TableName < call[j].TableName })
	r.calls = append(r.calls, call)
}

func (r *cdcCountsRecorder) WantsCDCEventCounts() bool {
	return r.wants
}

func (r *cdcCountsRecorder) recorded() [][]cp.UpdateCDCEventCountsEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]cp.UpdateCDCEventCountsEvent(nil), r.calls...)
}

func useCDCCountsRecorder(t *testing.T) *cdcCountsRecorder {
	savedControlPlane, savedMigrationUUID := controlPlane, migrationUUID
	t.Cleanup(func() { controlPlane, migrationUUID = savedControlPlane, savedMigrationUUID })
	recorder := &cdcCountsRecorder{NoopControlPlane: noopcp.New(), wants: true}
	controlPlane = recorder
	migrationUUID = uuid.New()
	return recorder
}

func cdcTestTable(schema, table string) sqlname.NameTuple {
	name := sqlname.NewObjectName(POSTGRESQL, "public", schema, table)
	return sqlname.NameTuple{SourceName: name, TargetName: name, CurrentName: name}
}

func cdcCounts(byTable map[sqlname.NameTuple]tgtdb.EventCounter) *utils.StructMap[sqlname.NameTuple, *tgtdb.EventCounter] {
	m := utils.NewStructMap[sqlname.NameTuple, *tgtdb.EventCounter]()
	for nt, ec := range byTable {
		c := ec
		m.Put(nt, &c)
	}
	return m
}

func TestCDCCountsReporterSendsCumulativeCountsAndAFinalUpdate(t *testing.T) {
	recorder := useCDCCountsRecorder(t)
	orders, items := cdcTestTable("public", "orders"), cdcTestTable("sales", "items")
	read := func() (*utils.StructMap[sqlname.NameTuple, *tgtdb.EventCounter], error) {
		return cdcCounts(map[sqlname.NameTuple]tgtdb.EventCounter{
			orders: {TotalEvents: 6, NumInserts: 3, NumUpdates: 2, NumDeletes: 1},
			items:  {TotalEvents: 1, NumInserts: 1},
		}), nil
	}
	r := startCDCCountsReporter("EXPORT CHANGES", read, 10*time.Millisecond)
	require.Eventually(t, func() bool { return len(recorder.recorded()) >= 1 }, 5*time.Second, 5*time.Millisecond)
	r.Stop()
	r.Stop() // idempotent
	calls := recorder.recorded()

	last := calls[len(calls)-1]
	for _, call := range calls[:len(calls)-1] {
		for _, e := range call {
			assert.False(t, e.Final)
		}
	}
	require.Len(t, last, 2)
	assert.Equal(t, cp.UpdateCDCEventCountsEvent{
		BaseEvent: cp.BaseEvent{EventType: "EXPORT CHANGES", MigrationUUID: migrationUUID, SchemaNames: []string{"public"}},
		TableName: "orders", Inserts: 3, Updates: 2, Deletes: 1, Final: true,
	}, last[1])
	assert.Equal(t, []string{"sales"}, last[0].SchemaNames)
	assert.Equal(t, "items", last[0].TableName)

	// stopped: no more ticks
	time.Sleep(30 * time.Millisecond)
	assert.Len(t, recorder.recorded(), len(calls))
}

func TestCDCCountsReporterSkipsAFailedRead(t *testing.T) {
	recorder := useCDCCountsRecorder(t)
	r := startCDCCountsReporter("IMPORT CHANGES", func() (*utils.StructMap[sqlname.NameTuple, *tgtdb.EventCounter], error) {
		return nil, errors.New("meta db locked")
	}, time.Hour)
	r.Stop()
	assert.Empty(t, recorder.recorded())
}

func TestCDCCountsReporterStopIsNilSafe(t *testing.T) {
	var r *cdcCountsReporter
	r.Stop()
	var a *appliedCDCCounts
	a.batchApplied(tgtdb.NewEventBatch([]*tgtdb.Event{{Op: "c", TableNameTup: cdcTestTable("public", "orders")}}, 0))
}

func TestAppliedCDCCountsAddsCommittedBatchesToTheSeed(t *testing.T) {
	orders, items := cdcTestTable("public", "orders"), cdcTestTable("public", "items")
	seed := cdcCounts(map[sqlname.NameTuple]tgtdb.EventCounter{
		orders: {TotalEvents: 10, NumInserts: 10},
		items:  {},
	})
	applied := newAppliedCDCCounts(seed)
	applied.batchApplied(tgtdb.NewEventBatch([]*tgtdb.Event{
		{Op: "c", TableNameTup: orders},
		{Op: "u", TableNameTup: orders},
		{Op: "d", TableNameTup: items},
	}, 0))
	applied.batchApplied(tgtdb.NewEventBatch([]*tgtdb.Event{{Op: "u", TableNameTup: orders}}, 1))

	got, err := applied.snapshot()
	require.NoError(t, err)
	ordersCount, _ := got.Get(orders)
	itemsCount, _ := got.Get(items)
	assert.Equal(t, tgtdb.EventCounter{TotalEvents: 13, NumInserts: 11, NumUpdates: 2}, *ordersCount)
	assert.Equal(t, tgtdb.EventCounter{TotalEvents: 1, NumDeletes: 1}, *itemsCount)

	// neither the seed nor an earlier snapshot moves with later batches
	applied.batchApplied(tgtdb.NewEventBatch([]*tgtdb.Event{{Op: "c", TableNameTup: orders}}, 0))
	assert.Equal(t, int64(11), ordersCount.NumInserts)
	seedOrders, _ := seed.Get(orders)
	assert.Equal(t, int64(10), seedOrders.NumInserts)
}

func countingCDCReader(reads *atomic.Int64, counts map[sqlname.NameTuple]tgtdb.EventCounter) cdcCountsReader {
	return func() (*utils.StructMap[sqlname.NameTuple, *tgtdb.EventCounter], error) {
		reads.Add(1)
		return cdcCounts(counts), nil
	}
}

func TestCDCCountingIsOffWithoutTheCapability(t *testing.T) {
	recorder := useCDCCountsRecorder(t)
	recorder.wants = false
	orders := cdcTestTable("public", "orders")
	var exportReads, importReads atomic.Int64

	exportReporter := startExportCDCCountsReporter(countingCDCReader(&exportReads, map[sqlname.NameTuple]tgtdb.EventCounter{orders: {NumInserts: 1}}), time.Millisecond)
	importReporter, err := startImportCDCCountsReporter(countingCDCReader(&importReads, map[sqlname.NameTuple]tgtdb.EventCounter{orders: {NumInserts: 1}}), time.Millisecond)
	require.NoError(t, err)
	assert.Nil(t, exportReporter)
	assert.Nil(t, importReporter)
	assert.Nil(t, liveImportAppliedCounts)

	time.Sleep(20 * time.Millisecond)
	exportReporter.Stop()
	importReporter.Stop()
	liveImportAppliedCounts.batchApplied(tgtdb.NewEventBatch([]*tgtdb.Event{{Op: "c", TableNameTup: orders}}, 0))
	assert.Zero(t, exportReads.Load())
	assert.Zero(t, importReads.Load())
	assert.Empty(t, recorder.recorded())
}

func TestCDCCountingRunsWithTheCapability(t *testing.T) {
	recorder := useCDCCountsRecorder(t)
	t.Cleanup(func() { liveImportAppliedCounts = nil })
	orders := cdcTestTable("public", "orders")
	var exportReads, importReads atomic.Int64

	exportReporter := startExportCDCCountsReporter(countingCDCReader(&exportReads, map[sqlname.NameTuple]tgtdb.EventCounter{orders: {NumInserts: 4}}), time.Hour)
	importReporter, err := startImportCDCCountsReporter(countingCDCReader(&importReads, map[sqlname.NameTuple]tgtdb.EventCounter{orders: {NumInserts: 1}}), time.Hour)
	require.NoError(t, err)
	require.NotNil(t, exportReporter)
	require.NotNil(t, importReporter)
	require.NotNil(t, liveImportAppliedCounts)
	assert.Equal(t, int64(1), importReads.Load(), "the seed is read once")

	liveImportAppliedCounts.batchApplied(tgtdb.NewEventBatch([]*tgtdb.Event{{Op: "c", TableNameTup: orders}}, 0))
	exportReporter.Stop()
	importReporter.Stop()

	assert.Equal(t, int64(1), exportReads.Load())
	assert.Equal(t, int64(1), importReads.Load())
	calls := recorder.recorded()
	require.Len(t, calls, 2)
	assert.Equal(t, "EXPORT CHANGES", calls[0][0].EventType)
	assert.Equal(t, int64(4), calls[0][0].Inserts)
	assert.Equal(t, "IMPORT CHANGES", calls[1][0].EventType)
	assert.Equal(t, int64(2), calls[1][0].Inserts)
	assert.True(t, calls[1][0].Final)
}

func TestImportCDCCountsSeedReadErrorIsReturned(t *testing.T) {
	recorder := useCDCCountsRecorder(t)
	t.Cleanup(func() { liveImportAppliedCounts = nil })
	r, err := startImportCDCCountsReporter(func() (*utils.StructMap[sqlname.NameTuple, *tgtdb.EventCounter], error) {
		return nil, errors.New("target unreachable")
	}, time.Millisecond)

	assert.EqualError(t, err, "target unreachable")
	assert.Nil(t, r)
	assert.Nil(t, liveImportAppliedCounts)
	assert.Empty(t, recorder.recorded())
}

func TestWithZeroCountsForResetsQuietTables(t *testing.T) {
	orders, items, quiet := cdcTestTable("public", "orders"), cdcTestTable("sales", "items"), cdcTestTable("public", "QUIET_Table")
	stats := cdcCounts(map[sqlname.NameTuple]tgtdb.EventCounter{orders: {TotalEvents: 2, NumInserts: 2}})

	got := withZeroCountsFor(stats, []sqlname.NameTuple{orders, items, quiet})

	assert.ElementsMatch(t, []sqlname.NameTuple{orders, items, quiet}, got.ActualKeys())
	ordersCount, _ := got.Get(orders)
	itemsCount, _ := got.Get(items)
	quietCount, _ := got.Get(quiet)
	assert.Equal(t, tgtdb.EventCounter{TotalEvents: 2, NumInserts: 2}, *ordersCount)
	assert.Equal(t, tgtdb.EventCounter{}, *itemsCount)
	assert.Equal(t, tgtdb.EventCounter{}, *quietCount)
}
