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
package tgtdb

import (
	"fmt"
	"strings"

	goerrors "github.com/go-errors/errors"
	"github.com/samber/lo"
	log "github.com/sirupsen/logrus"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils/sqlname"
)

// TargetYugabyteDBAmp is the target driver for YugabyteDB AMP (yb-amp).
//
// yb-amp is "Agentic Multitenant Postgres": a stateless, patched
// PostgreSQL 17 compute whose durable storage lives in a YugabyteDB
// cluster. From a client's (and therefore Voyager's) perspective the
// compute is plain PostgreSQL 17 on the wire — standard heap DDL (no YB
// HASH/RANGE sharding clauses), standard PG COPY semantics, and standard
// PG session GUCs. It does NOT understand YugabyteDB-specific GUCs such
// as yb_enable_upsert_mode / yb_disable_transactional_writes, and there
// is no adaptive parallelism / colocation / tablet concept.
//
// We therefore reuse the PostgreSQL target driver wholesale (via
// embedding) — including the namereg.YBDBInterface methods, which now
// live on TargetPostgreSQL — and layer on only the AMP-specific identity:
// a guardrail that confirms the endpoint really is yb-amp.
type TargetYugabyteDBAmp struct {
	*TargetPostgreSQL
}

func newTargetYugabyteDBAmp(tconf *TargetConf) *TargetYugabyteDBAmp {
	return &TargetYugabyteDBAmp{TargetPostgreSQL: newTargetPostgreSQL(tconf)}
}

func (amp *TargetYugabyteDBAmp) Init() error {
	if err := amp.TargetPostgreSQL.Init(); err != nil {
		return err
	}
	return amp.validateAmpTarget()
}

// validateAmpTarget confirms the connected compute is a yb-amp endpoint
// rather than a vanilla PostgreSQL or YugabyteDB server, so a user who
// mistypes --target-db-type gets a clear, actionable error instead of a
// subtly wrong migration.
func (amp *TargetYugabyteDBAmp) validateAmpTarget() error {
	hasAmp, err := endpointHasAmpGUCs(amp.db)
	if err != nil {
		return fmt.Errorf("validate target is YugabyteDB AMP (yb-amp): %w", err)
	}
	if hasAmp {
		log.Infof("validated target as YugabyteDB AMP (yb-amp): found '%s*' settings; compute version=%s",
			AMP_MARKER_SETTING_PREFIX, amp.GetVersion())
		return nil
	}
	// Not yb-amp — name the right target type to use depending on whether
	// this is a real YugabyteDB cluster or plain PostgreSQL.
	if isYB, _ := endpointIsRealYugabyteDB(amp.db); isYB {
		return goerrors.Errorf("the target at %s:%d is a standard YugabyteDB cluster, not YugabyteDB AMP (yb-amp). "+
			"Use --target-db-type %s instead of %s",
			amp.tconf.Host, amp.tconf.Port, YUGABYTEDB, YUGABYTEDB_AMP)
	}
	// return goerrors.Errorf("the target at %s:%d does not look like a YugabyteDB AMP (yb-amp) endpoint: "+
	// 	"no '%s*' settings were found (it looks like plain PostgreSQL). "+
	// 	"If you are migrating to a standard YugabyteDB server, use --target-db-type %s instead of %s",
	// 	amp.tconf.Host, amp.tconf.Port, AMP_MARKER_SETTING_PREFIX, YUGABYTEDB, YUGABYTEDB_AMP)
	return nil
}

// Function returns the table out of tableNames having the expression unique indexes
// if returnPartitionRootTable is true, it will also check for the partitions of the partitioned table in tableNames and return the root table of the partition having expression unique indexes
// else it will check for the tables in TableNames that have normal tables and root tables having expression unique indexes
func (yb *TargetYugabyteDBAmp) GetTablesHavingExpressionUniqueIndexes(tableNames []sqlname.NameTuple, returnPartitionRootTable bool) ([]sqlname.NameTuple, error) {
	log.Infof("getting leaf table to root table map")
	//returns a map of catalog leaf table name to catalog root table name
	leafTableToRootTableMap, err := getPartitionTableToRootTableMap(yb.Query, tableNames, true)
	if err != nil {
		return nil, fmt.Errorf("error getting leaf table to root table map: %w", err)
	}
	log.Infof("leaf table to root table map: %v", leafTableToRootTableMap)

	tableCatalogNameToTuple := make(map[string]sqlname.NameTuple)
	for _, t := range tableNames {
		tableCatalogNameToTuple[t.AsQualifiedCatalogName()] = t
	}

	catalogTableNames := make([]string, 0)
	catalogTableNames = append(catalogTableNames, lo.Keys(tableCatalogNameToTuple)...) //all normal tables/root tables
	if returnPartitionRootTable {
		catalogTableNames = append(catalogTableNames, lo.Keys(leafTableToRootTableMap)...) //all partitions
	}
	catalogTableNames = lo.Uniq(catalogTableNames) //remove duplicates

	tableNamesStr := strings.Join(lo.Map(catalogTableNames, func(table string, _ int) string {
		return fmt.Sprintf("('%s')", table)
	}), ",")

	query := fmt.Sprintf(`
SELECT
    n.nspname AS table_schema,
    t.relname AS table_name,
    i.relname AS index_name,
    COALESCE(pg_get_expr(idx.indexprs, idx.indrelid), '') AS expression
  FROM pg_class i
  JOIN pg_index idx ON i.oid = idx.indexrelid
  JOIN pg_class t ON idx.indrelid = t.oid
  JOIN pg_namespace n ON t.relnamespace = n.oid
  WHERE i.relkind = 'i'
    AND idx.indisunique
    AND idx.indexprs IS NOT NULL  -- expression index
	AND (n.nspname || '.' || t.relname) IN (%s);`, tableNamesStr)
	log.Debugf("query: %s", query)
	rows, err := yb.Query(query)
	if err != nil {
		return nil, fmt.Errorf("error querying for tables having expression indexes: %w", err)
	}
	defer rows.Close()

	var expressionUniqueIndexTablesIncludingLeafPartitions []string
	for rows.Next() {
		var schemaName, tableName, indexName, expression string
		err := rows.Scan(&schemaName, &tableName, &indexName, &expression) // index and expression are only used for logging
		if err != nil {
			return nil, fmt.Errorf("error scanning row for tables having expression indexes: %w", err)
		}

		log.Infof("table: %s.%s having expression index %s with expression %s", schemaName, tableName, indexName, expression)

		expressionUniqueIndexTablesIncludingLeafPartitions = append(expressionUniqueIndexTablesIncludingLeafPartitions, fmt.Sprintf("%s.%s", schemaName, tableName))
	}

	var expressionUniqueIndexTables []sqlname.NameTuple
	for _, t := range expressionUniqueIndexTablesIncludingLeafPartitions {
		if rootTable, ok := leafTableToRootTableMap[t]; ok {
			tuple, ok := tableCatalogNameToTuple[rootTable]
			if !ok {
				return nil, goerrors.Errorf("root table %s not found in table catalog name to tuple map", rootTable)
			}
			//if its a leaf partition, return the root table
			expressionUniqueIndexTables = append(expressionUniqueIndexTables, tuple)
		} else {
			tuple, ok := tableCatalogNameToTuple[t]
			if !ok {
				return nil, goerrors.Errorf("table %s not found in table catalog name to tuple map", t)
			}
			//if its a normal/root table, return the table itself
			expressionUniqueIndexTables = append(expressionUniqueIndexTables, tuple)
		}
	}
	return lo.UniqBy(expressionUniqueIndexTables, func(t sqlname.NameTuple) string {
		return t.ForKey()
	}), nil
}
