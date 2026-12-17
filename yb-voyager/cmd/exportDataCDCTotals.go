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
	"time"

	goerrors "github.com/go-errors/errors"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/namereg"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/reporter/stats"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/tgtdb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils/sqlname"
)

const cdcTotalsReportInterval = 5 * time.Second

// exportCDCTotals reads the live source export's per-table totals from the
// metaDB, with a zero for every exported table that has no change yet.
func exportCDCTotals() (stats.CDCCountsReader, error) {
	tables, err := exportedTableNameTuples()
	if err != nil {
		return nil, fmt.Errorf("resolve the exported tables for CDC totals: %w", err)
	}
	return func() (*utils.StructMap[sqlname.NameTuple, *tgtdb.EventCounter], error) {
		exported, err := metaDB.GetExportedEventsStatsForExporterRole(SOURCE_DB_EXPORTER_ROLE)
		if err != nil {
			return nil, err
		}
		return withZeroCountsFor(exported, tables), nil
	}, nil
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
