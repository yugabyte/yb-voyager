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

package stats

import (
	"errors"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/constants"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/tgtdb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils/sqlname"
)

type cdcTotalsRecorder struct {
	mu    sync.Mutex
	calls [][]cp.UpdateCDCEventCountsEvent
	ch    chan struct{}
}

func newCDCTotalsRecorder() *cdcTotalsRecorder {
	return &cdcTotalsRecorder{ch: make(chan struct{}, 100)}
}

func (r *cdcTotalsRecorder) publish(events []*cp.UpdateCDCEventCountsEvent) {
	r.mu.Lock()
	var call []cp.UpdateCDCEventCountsEvent
	for _, e := range events {
		call = append(call, *e)
	}
	sort.Slice(call, func(i, j int) bool { return call[i].TableName < call[j].TableName })
	r.calls = append(r.calls, call)
	r.mu.Unlock()
	r.ch <- struct{}{}
}

func (r *cdcTotalsRecorder) recorded() [][]cp.UpdateCDCEventCountsEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]cp.UpdateCDCEventCountsEvent(nil), r.calls...)
}

func (r *cdcTotalsRecorder) waitForCalls(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case <-r.ch:
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for publish %d of %d", i+1, n)
		}
	}
}

func cdcTestTable(schema, table string) sqlname.NameTuple {
	name := sqlname.NewObjectName(constants.POSTGRESQL, "public", schema, table)
	return sqlname.NameTuple{SourceName: name, TargetName: name, CurrentName: name}
}

func cdcTotals(byTable map[sqlname.NameTuple]tgtdb.EventCounter) *utils.StructMap[sqlname.NameTuple, *tgtdb.EventCounter] {
	m := utils.NewStructMap[sqlname.NameTuple, *tgtdb.EventCounter]()
	for nt, ec := range byTable {
		c := ec
		m.Put(nt, &c)
	}
	return m
}

func fixedCDCTotals(orders, items sqlname.NameTuple) CDCCountsReader {
	return func() (*utils.StructMap[sqlname.NameTuple, *tgtdb.EventCounter], error) {
		return cdcTotals(map[sqlname.NameTuple]tgtdb.EventCounter{
			orders: {NumInserts: 3, NumUpdates: 2, NumDeletes: 1},
			items:  {},
		}), nil
	}
}

func TestCDCCountsControlPlaneReporterPublishesEveryTableEachTick(t *testing.T) {
	orders, items := cdcTestTable("public", "orders"), cdcTestTable("sales", "items")
	recorder := newCDCTotalsRecorder()
	id := uuid.New()

	r := StartCDCCountsControlPlaneReporter("EXPORT CHANGES", id, fixedCDCTotals(orders, items), recorder.publish, time.Millisecond)
	recorder.waitForCalls(t, 3)
	r.Stop()

	calls := recorder.recorded()
	require.GreaterOrEqual(t, len(calls), 3)
	for _, call := range calls {
		require.Len(t, call, 2)
		assert.Equal(t, cp.UpdateCDCEventCountsEvent{
			BaseEvent: cp.BaseEvent{EventType: "EXPORT CHANGES", MigrationUUID: id, SchemaNames: []string{"sales"}},
			TableName: "items",
		}, call[0])
		assert.Equal(t, cp.UpdateCDCEventCountsEvent{
			BaseEvent: cp.BaseEvent{EventType: "EXPORT CHANGES", MigrationUUID: id, SchemaNames: []string{"public"}},
			TableName: "orders", Inserts: 3, Updates: 2, Deletes: 1,
		}, call[1])
	}
}

func TestCDCCountsControlPlaneReporterStopPublishesOnceMoreExactlyOnce(t *testing.T) {
	orders, items := cdcTestTable("public", "orders"), cdcTestTable("sales", "items")
	recorder := newCDCTotalsRecorder()

	r := StartCDCCountsControlPlaneReporter("IMPORT CHANGES", uuid.New(), fixedCDCTotals(orders, items), recorder.publish, time.Hour)
	r.Stop()
	r.Stop()

	assert.Len(t, recorder.recorded(), 1)
}

func TestCDCCountsControlPlaneReporterStopIsNilSafe(t *testing.T) {
	var r *CDCCountsControlPlaneReporter
	assert.NotPanics(t, r.Stop)
}

func TestCDCCountsControlPlaneReporterSkipsATickWhoseReadFails(t *testing.T) {
	recorder := newCDCTotalsRecorder()
	r := StartCDCCountsControlPlaneReporter("IMPORT CHANGES", uuid.New(), func() (*utils.StructMap[sqlname.NameTuple, *tgtdb.EventCounter], error) {
		return nil, errors.New("target unreachable")
	}, recorder.publish, time.Hour)
	r.Stop()

	assert.Empty(t, recorder.recorded())
}
