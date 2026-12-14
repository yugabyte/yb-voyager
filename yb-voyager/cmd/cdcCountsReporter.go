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
	"fmt"
	"sync"
	"time"

	goerrors "github.com/go-errors/errors"
	log "github.com/sirupsen/logrus"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/namereg"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/tgtdb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils/sqlname"
)

// The control plane throttles each table to one write per 5 s and skips
// unchanged counts, so ticking at that rate costs one read per tick.
const cdcCountsReportInterval = 5 * time.Second

type cdcCountsReader func() (*utils.StructMap[sqlname.NameTuple, *tgtdb.EventCounter], error)

// cdcCountsReporter sends cumulative per-table CDC counts to the control plane
// every interval while streaming, and once more on Stop. A failed read skips
// that report: reporting never fails the stream.
type cdcCountsReporter struct {
	eventType string
	read      cdcCountsReader
	stop      chan struct{}
	done      chan struct{}
	stopOnce  sync.Once
}

func startCDCCountsReporter(eventType string, read cdcCountsReader, interval time.Duration) *cdcCountsReporter {
	r := &cdcCountsReporter{
		eventType: eventType,
		read:      read,
		stop:      make(chan struct{}),
		done:      make(chan struct{}),
	}
	go r.run(interval)
	return r
}

func (r *cdcCountsReporter) run(interval time.Duration) {
	defer close(r.done)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-ticker.C:
			r.report(false)
		}
	}
}

// Stop sends the final counts from the caller's goroutine, after the ticker
// has stopped, so they are queued before the command finalizes the control
// plane. Nil-safe and idempotent.
func (r *cdcCountsReporter) Stop() {
	if r == nil {
		return
	}
	r.stopOnce.Do(func() {
		close(r.stop)
		<-r.done
		r.report(true)
	})
}

func (r *cdcCountsReporter) report(final bool) {
	counts, err := r.read()
	if err != nil {
		log.Warnf("reading CDC counts for the control plane: %v", err)
		return
	}
	events := cdcCountsEvents(r.eventType, counts, final)
	if len(events) > 0 {
		controlPlane.UpdateCDCEventCounts(events)
	}
}

func cdcCountsEvents(eventType string, counts *utils.StructMap[sqlname.NameTuple, *tgtdb.EventCounter], final bool) []*cp.UpdateCDCEventCountsEvent {
	var events []*cp.UpdateCDCEventCountsEvent
	// the callback never returns an error
	_ = counts.IterKV(func(nt sqlname.NameTuple, ec *tgtdb.EventCounter) (bool, error) {
		schemaName, tableName := nt.ForKeyTableSchema()
		events = append(events, &cp.UpdateCDCEventCountsEvent{
			BaseEvent: cp.BaseEvent{
				EventType:     eventType,
				MigrationUUID: migrationUUID,
				SchemaNames:   []string{schemaName},
			},
			TableName: tableName,
			Inserts:   ec.NumInserts,
			Updates:   ec.NumUpdates,
			Deletes:   ec.NumDeletes,
			Final:     final,
		})
		return true, nil
	})
	return events
}

// Set while a live source export streams; stopped when Debezium exits.
var liveExportCDCCounts *cdcCountsReporter

func startLiveExportCDCCounts() error {
	if !controlPlane.WantsCDCEventCounts() {
		return nil
	}
	tables, err := exportedTableNameTuples()
	if err != nil {
		return fmt.Errorf("resolve the exported tables for CDC counts: %w", err)
	}
	liveExportCDCCounts = startExportCDCCountsReporter(func() (*utils.StructMap[sqlname.NameTuple, *tgtdb.EventCounter], error) {
		stats, err := metaDB.GetExportedEventsStatsForExporterRole(SOURCE_DB_EXPORTER_ROLE)
		if err != nil {
			return nil, err
		}
		return withZeroCountsFor(stats, tables), nil
	}, cdcCountsReportInterval)
	return nil
}

func exportedTableNameTuples() ([]sqlname.NameTuple, error) {
	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		return nil, fmt.Errorf("get migration status record: %w", err)
	}
	if msr == nil {
		return nil, goerrors.Errorf("migration status record not found")
	}
	var tables []sqlname.NameTuple
	for _, name := range msr.TableListExportedFromSource {
		table, err := namereg.NameReg.LookupTableName(name)
		if err != nil {
			return nil, fmt.Errorf("lookup table %s in name registry: %w", name, err)
		}
		tables = append(tables, table)
	}
	return tables, nil
}

// withZeroCountsFor adds a zero counter for each table with no exported
// changes yet. After --start-clean the stats hold only tables changed since,
// so without it a quiet table would keep its counts from before the restart.
func withZeroCountsFor(stats *utils.StructMap[sqlname.NameTuple, *tgtdb.EventCounter], tables []sqlname.NameTuple) *utils.StructMap[sqlname.NameTuple, *tgtdb.EventCounter] {
	for _, table := range tables {
		if _, ok := stats.Get(table); !ok {
			stats.Put(table, &tgtdb.EventCounter{})
		}
	}
	return stats
}

// Returns nil, and never reads, when the control plane does not record CDC counts.
func startExportCDCCountsReporter(read cdcCountsReader, interval time.Duration) *cdcCountsReporter {
	if !controlPlane.WantsCDCEventCounts() {
		return nil
	}
	return startCDCCountsReporter("EXPORT CHANGES", read, interval)
}

// appliedCDCCounts holds the target importer's cumulative applied counts per
// table: seeded from the target's per-table stats when streaming starts, then
// advanced by each batch after it commits, as those stats are.
type appliedCDCCounts struct {
	mu     sync.Mutex
	counts *utils.StructMap[sqlname.NameTuple, *tgtdb.EventCounter]
}

func newAppliedCDCCounts(seed *utils.StructMap[sqlname.NameTuple, *tgtdb.EventCounter]) *appliedCDCCounts {
	a := &appliedCDCCounts{counts: utils.NewStructMap[sqlname.NameTuple, *tgtdb.EventCounter]()}
	_ = seed.IterKV(func(nt sqlname.NameTuple, ec *tgtdb.EventCounter) (bool, error) {
		copied := *ec
		a.counts.Put(nt, &copied)
		return true, nil
	})
	return a
}

// Nil-safe: nil when this importer does not report applied counts.
func (a *appliedCDCCounts) batchApplied(batch *tgtdb.EventBatch) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	_ = batch.EventCountsByTable.IterKV(func(nt sqlname.NameTuple, ec *tgtdb.EventCounter) (bool, error) {
		total, ok := a.counts.Get(nt)
		if !ok {
			total = &tgtdb.EventCounter{}
			a.counts.Put(nt, total)
		}
		total.Merge(ec)
		return true, nil
	})
}

func (a *appliedCDCCounts) snapshot() (*utils.StructMap[sqlname.NameTuple, *tgtdb.EventCounter], error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	copied := utils.NewStructMap[sqlname.NameTuple, *tgtdb.EventCounter]()
	_ = a.counts.IterKV(func(nt sqlname.NameTuple, ec *tgtdb.EventCounter) (bool, error) {
		c := *ec
		copied.Put(nt, &c)
		return true, nil
	})
	return copied, nil
}

// Set when the target importer starts streaming changes, before any
// processEvents goroutine starts; nil otherwise.
var liveImportAppliedCounts *appliedCDCCounts

func startLiveImportCDCCounts(state *ImportDataState, tableNames []sqlname.NameTuple) *cdcCountsReporter {
	return startImportCDCCountsReporter(func() (*utils.StructMap[sqlname.NameTuple, *tgtdb.EventCounter], error) {
		return state.GetImportedEventsStatsForTableList(tableNames, migrationUUID)
	}, cdcCountsReportInterval)
}

// startImportCDCCountsReporter starts reporting the target importer's applied
// counts. It returns nil, and leaves the per-batch accounting off, when the
// control plane does not record CDC counts (without reading the seed) or the
// seed cannot be read.
func startImportCDCCountsReporter(readSeed cdcCountsReader, interval time.Duration) *cdcCountsReporter {
	liveImportAppliedCounts = nil
	if !controlPlane.WantsCDCEventCounts() {
		return nil
	}
	seed, err := readSeed()
	if err != nil {
		log.Warnf("not reporting applied CDC counts to the control plane: %v", err)
		return nil
	}
	liveImportAppliedCounts = newAppliedCDCCounts(seed)
	return startCDCCountsReporter("IMPORT CHANGES", liveImportAppliedCounts.snapshot, interval)
}
