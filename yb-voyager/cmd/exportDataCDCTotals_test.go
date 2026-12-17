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
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/tgtdb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils/sqlname"
)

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
