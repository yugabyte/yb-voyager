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
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fatih/color"
	goerrors "github.com/go-errors/errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/samber/lo"
	log "github.com/sirupsen/logrus"
	"golang.org/x/exp/slices"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/callhome"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/constants"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils/sqlname"
)

const MISSING = "MISSING"
const GRANTED = "GRANTED"
const NO_USAGE_PERMISSION = "NO USAGE PERMISSION"

type TargetPostgreSQL struct {
	sync.Mutex
	*AttributeNameRegistry
	tconf    *TargetConf
	db       *sql.DB
	conn_    *pgx.Conn
	connPool *ConnectionPool

	attrNames map[string][]string
}

func newTargetPostgreSQL(tconf *TargetConf) *TargetPostgreSQL {
	tdb := &TargetPostgreSQL{
		tconf:     tconf,
		attrNames: make(map[string][]string),
	}
	tdb.AttributeNameRegistry = NewAttributeNameRegistry(tdb, tconf)
	return tdb
}

func (pg *TargetPostgreSQL) Query(query string) (*sql.Rows, error) {
	return pg.db.Query(query)
}

func (pg *TargetPostgreSQL) QueryRow(query string) *sql.Row {
	return pg.db.QueryRow(query)
}

func (pg *TargetPostgreSQL) Exec(query string) (int64, error) {
	var rowsAffected int64

	res, err := pg.db.Exec(query)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			if pgErr.Hint != "" || pgErr.Detail != "" {
				return rowsAffected, fmt.Errorf("run query %q on target %q: %w \nHINT: %s\nDETAIL: %s", query, pg.tconf.Host, err, pgErr.Hint, pgErr.Detail)
			}
		}
		return rowsAffected, fmt.Errorf("run query %q on target %q: %w", query, pg.tconf.Host, err)
	}
	rowsAffected, err = res.RowsAffected()
	if err != nil {
		return rowsAffected, fmt.Errorf("rowsAffected on query %q on target %q: %w", query, pg.tconf.Host, err)
	}
	return rowsAffected, err
}

func (pg *TargetPostgreSQL) WithTx(fn func(tx *sql.Tx) error) error {
	tx, err := pg.db.Begin()
	if err != nil {
		return fmt.Errorf("begin transaction on target %q: %w", pg.tconf.Host, err)
	}
	defer tx.Rollback()
	err = fn(tx)
	if err != nil {
		return err
	}
	err = tx.Commit()
	if err != nil {
		return fmt.Errorf("commit transaction on target %q: %w", pg.tconf.Host, err)
	}
	return nil
}

func (pg *TargetPostgreSQL) Init() error {
	err := pg.connect()
	if err != nil {
		return err
	}
	if len(pg.tconf.SessionVars) == 0 {
		pg.tconf.SessionVars = getPGSessionInitScript(pg.tconf)
	}
	schemas := sqlname.ExtractIdentifiersUnquoted(pg.tconf.Schemas)
	schemaList := strings.Join(schemas, "','") // a','b','c
	checkSchemaExistsQuery := fmt.Sprintf(
		"SELECT nspname FROM pg_catalog.pg_namespace WHERE nspname IN ('%s');",
		schemaList)
	rows, err := pg.Query(checkSchemaExistsQuery)
	if err != nil {
		return goerrors.Errorf("run query %q on target %q to check schema exists: %w", checkSchemaExistsQuery, pg.tconf.Host, err)
	}
	var returnedSchemas []string
	defer rows.Close()
	for rows.Next() {
		var schemaName string
		err = rows.Scan(&schemaName)
		if err != nil {
			return fmt.Errorf("scan schema name: %w", err)
		}
		returnedSchemas = append(returnedSchemas, schemaName)
	}
	if len(returnedSchemas) != len(schemas) {
		notExistsSchemas := utils.SetDifference(schemas, returnedSchemas)
		return goerrors.Errorf("schema '%s' does not exist in target", strings.Join(notExistsSchemas, ","))
	}
	return err
}

func (pg *TargetPostgreSQL) Finalize() {
	pg.disconnect()
}

func (pg *TargetPostgreSQL) reconnect() error {
	pg.Mutex.Lock()
	defer pg.Mutex.Unlock()

	var err error
	pg.disconnect()
	for attempt := 1; attempt < 5; attempt++ {
		err = pg.connect()
		if err == nil {
			return nil
		}
		log.Infof("Failed to reconnect to the target database: %s", err)
		time.Sleep(time.Duration(attempt*2) * time.Second)
		// Retry.
	}
	return fmt.Errorf("reconnect to target db: %w", err)
}

func (pg *TargetPostgreSQL) connect() error {
	if pg.conn_ != nil {
		// Already connected.
		return nil
	}
	connStr := pg.tconf.GetConnectionUri()
	var err error
	pg.db, err = sql.Open("pgx", connStr)
	if err != nil {
		return fmt.Errorf("open connection to target db: %w", err)
	}
	// setting this to only 1, because this is used for adhoc queries.
	// We have a separate pool for importing data.
	pg.db.SetMaxOpenConns(1)
	conn, err := pgx.Connect(context.Background(), connStr)
	if err != nil {
		return fmt.Errorf("connect to target db: %w", err)
	}
	pg.setTargetSchema(conn)
	pg.conn_ = conn
	return nil
}

func (pg *TargetPostgreSQL) disconnect() {
	if pg.conn_ == nil {
		// Already disconnected.
		return
	}

	err := pg.conn_.Close(context.Background())
	if err != nil {
		log.Infof("Failed to close connection to the target database: %s", err)
	}
	pg.conn_ = nil
}

func (pg *TargetPostgreSQL) EnsureConnected() {
	err := pg.connect()
	if err != nil {
		utils.ErrExit("Failed to connect to the target DB: %w", err)
	}
}

func (pg *TargetPostgreSQL) GetVersion() string {
	if pg.tconf.DBVersion != "" {
		return pg.tconf.DBVersion
	}

	pg.EnsureConnected()
	pg.Mutex.Lock()
	defer pg.Mutex.Unlock()
	query := "SELECT setting FROM pg_settings WHERE name = 'server_version'"
	err := pg.QueryRow(query).Scan(&pg.tconf.DBVersion)
	if err != nil {
		utils.ErrExit("get target db version: %w", err)
	}
	return pg.tconf.DBVersion
}

func (pg *TargetPostgreSQL) PrepareForStreaming() {
	log.Infof("Preparing target DB for streaming - disable throttling")
	pg.connPool.DisableThrottling()
}

const PG_DEFAULT_PARALLELISM = 8 // default parallel jobs when core detection fails

func (pg *TargetPostgreSQL) fetchDefaultParallelJobs() int {
	totalCores, err := fetchCores([]*TargetConf{pg.tconf})
	if err != nil {
		log.Warnf("error fetching cores, using default parallelism of %d: %v",
			PG_DEFAULT_PARALLELISM, err)
		return PG_DEFAULT_PARALLELISM
	}
	if totalCores == 0 { //if target is running on MacOS, we are unable to determine totalCores
		return 3
	}
	return totalCores / 2
}

func (pg *TargetPostgreSQL) InitConnPool() error {
	targetUriList := []string{pg.tconf.Uri}
	log.Infof("targetUriList: %s", utils.GetRedactedURLs(targetUriList))

	if pg.tconf.Parallelism == 0 {
		pg.tconf.Parallelism = pg.fetchDefaultParallelJobs()
		log.Infof("Using %d parallel jobs by default. Use --parallel-jobs to specify a custom value", pg.tconf.Parallelism)
	}
	params := &ConnectionParams{
		NumConnections:    pg.tconf.Parallelism,
		NumMaxConnections: pg.tconf.Parallelism,
		ConnUriList:       targetUriList,
		SessionInitScript: pg.tconf.SessionVars,
		// works fine as we check the support of any session variable before using it in the script.
		// So upsert and disable transaction will never be used for PG
	}
	var err error
	pg.connPool, err = NewConnectionPool(params)
	if err != nil {
		return fmt.Errorf("creating connection pool: %w", err)
	}
	return nil
}

func (pg *TargetPostgreSQL) GetCallhomeTargetDBInfo() *callhome.TargetDBDetails {
	totalCores, _ := fetchCores([]*TargetConf{pg.tconf})
	return &callhome.TargetDBDetails{
		NodeCount: 1,
		Cores:     totalCores,
		DBVersion: pg.GetVersion(),
	}
}

func (pg *TargetPostgreSQL) CreateVoyagerSchema() error {
	cmds := []string{
		fmt.Sprintf(`CREATE SCHEMA IF NOT EXISTS %s;`, BATCH_METADATA_TABLE_SCHEMA),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			migration_uuid uuid,
			data_file_name TEXT,
			batch_number INT,
			schema_name TEXT,
			table_name TEXT,
			rows_imported BIGINT,
			PRIMARY KEY (migration_uuid, data_file_name, batch_number, schema_name, table_name)
		);`, BATCH_METADATA_TABLE_NAME),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			migration_uuid uuid,
			channel_no INT,
			last_applied_vsn BIGINT,
			num_inserts BIGINT,
			num_deletes BIGINT,
			num_updates BIGINT,
			PRIMARY KEY (migration_uuid, channel_no));`, EVENT_CHANNELS_METADATA_TABLE_NAME),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			migration_uuid uuid,
			table_name TEXT, 
			channel_no INT,
			total_events BIGINT,
			num_inserts BIGINT,
			num_deletes BIGINT,
			num_updates BIGINT,
			PRIMARY KEY (migration_uuid, table_name, channel_no));`, EVENTS_PER_TABLE_METADATA_TABLE_NAME),
	}

	maxAttempts := 12
	var err error
outer:
	for _, cmd := range cmds {
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			log.Infof("Executing on target: [%s]", cmd)
			_, err = pg.Exec(cmd)
			if err == nil {
				// No error. Move on to the next command.
				continue outer
			}
			log.Warnf("Error while running [%s] attempt %d: %s", cmd, attempt, err)
			time.Sleep(5 * time.Second)
			err2 := pg.reconnect()
			if err2 != nil {
				log.Warnf("Failed to reconnect to the target database: %s", err2)
				break
			}
		}
		if err != nil {
			return fmt.Errorf("create ybvoyager schema on target: %w", err)
		}
	}
	return nil
}

// pgQueryTmplPKColumnsForTables returns the PK columns of all tables matching the given
// schema/table filter lists.
// Only key columns are returned: indkey also holds INCLUDE (covering) columns
// (e.g. PRIMARY KEY (id) INCLUDE (region)), which are filtered out via indnkeyatts.
// ORDER BY array_position(indkey, attnum) is essential: (id, region) and (region, id) are
// different keys, and the PK column order is used to build conflict-bucket keys during
// live-migration conflict detection.
// The schema and table filters are applied independently (like pgQueryTmplForUniqIndexes),
// so a cross-schema over-match is possible; callers map results back via the
// partition->root catalog map and drop anything not under a requested root.
// It is used for both PostgreSQL and YugabyteDB targets since YugabyteDB is PG-compatible
// at the catalog level.
const pgQueryTmplPKColumnsForTables = `
SELECT n.nspname, c.relname, a.attname
FROM pg_index i
JOIN pg_class      c ON c.oid = i.indrelid
JOIN pg_namespace  n ON n.oid = c.relnamespace
JOIN pg_attribute  a ON a.attrelid = c.oid AND a.attnum = ANY(i.indkey)
WHERE (n.nspname || '.' || c.relname) IN ('%s')
  AND i.indisprimary
  AND array_position(i.indkey, a.attnum) + 1 <= i.indnkeyatts -- indkey is 0-indexed; exclude INCLUDE columns
ORDER BY n.nspname, c.relname, array_position(i.indkey, a.attnum);`

// queryPGPrimaryKeyColumnsByCatalog runs the PG/YB primary-key discovery query for the
// given tables and returns a map keyed by table to its primary-key columns in
// PK-definition order. Shared by the PostgreSQL and YugabyteDB target drivers (each passes
// its own Query function) so the query and scan logic live in exactly one place.
//
// A partitioned table's primary key can live only on its leaf partitions when the root has
// no primary key of its own. With attributeLeafPKToRoot true (CDC applied on the leaves,
// --use-partition-root false), we discover the PK of every leaf partition (and the
// root/normal tables themselves) and attribute it to the root. A root's own primary key is
// authoritative; a leaf's PK is used only when the root has none, and only if every leaf has
// the same PK (same columns, same order); otherwise it errors, since no single PK can be
// attributed. Intermediate partitions are not compared (as in export data's source-side check):
// a PK declared on one is propagated to its leaves. With attributeLeafPKToRoot false, a root gets only its
// own PK: a leaf's PK is not unique across partitions, so it is not a key of the root.
func queryPGPrimaryKeyColumnsByCatalog(queryFn func(query string) (*sql.Rows, error), tables []sqlname.NameTuple, attributeLeafPKToRoot bool) (*utils.StructMap[sqlname.NameTuple, []string], error) {
	result := utils.NewStructMap[sqlname.NameTuple, []string]()
	if len(tables) == 0 {
		return result, nil
	}

	// getPartitionTableToRootTableMap returns, for every table whose root is in tables, a
	// mapping of its catalog name ("schema.table") to its root's catalog name. This includes
	// each leaf partition -> root, and each root/normal table -> itself.
	//TODO: need to separate this out of this function
	var tableToRootMap map[string]string
	if attributeLeafPKToRoot {
		var err error
		tableToRootMap, err = getPartitionTableToRootTableMap(queryFn, tables, false)
		if err != nil {
			return nil, fmt.Errorf("error getting leaf table to root table map: %w", err)
		}
	}

	var fullTableList []string
	for _, table := range tables {
		fullTableList = append(fullTableList, table.AsQualifiedCatalogName())
	}

	for leaf := range tableToRootMap {
		fullTableList = append(fullTableList, leaf)
	}

	tableListStr := strings.Join(fullTableList, "','")

	query := fmt.Sprintf(pgQueryTmplPKColumnsForTables, tableListStr)
	rows, err := queryFn(query)
	if err != nil {
		return nil, fmt.Errorf("query PK columns for tables %v: %w", tables, err)
	}
	defer rows.Close()

	// PK columns per catalog table, in PK-definition order (query is ordered by array_position).
	catalogToPKColumns := make(map[string][]string)
	for rows.Next() {
		var schema, table, col string
		if err := rows.Scan(&schema, &table, &col); err != nil {
			return nil, fmt.Errorf("scan PK column row: %w", err)
		}
		catalogName := fmt.Sprintf("%s.%s", schema, table)
		catalogToPKColumns[catalogName] = append(catalogToPKColumns[catalogName], col)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate PK column rows: %w", err)
	}

	if !attributeLeafPKToRoot {
		for _, t := range tables {
			if pkColumns, ok := catalogToPKColumns[t.AsQualifiedCatalogName()]; ok {
				result.Put(t, pkColumns)
			}
		}
		return result, nil
	}

	rootCatalogToTuple := make(map[string]sqlname.NameTuple, len(tables))
	for _, t := range tables {
		rootCatalogToTuple[t.AsQualifiedCatalogName()] = t
	}

	// For each root, the distinct PKs of its leaf partitions, formatted for output.
	rootToLeafPKs := make(map[string]map[string][]string)
	for catalogName, rootCatalogName := range tableToRootMap {
		if catalogName == rootCatalogName {
			continue
		}
		if _, ok := rootCatalogToTuple[rootCatalogName]; !ok {
			return nil, goerrors.Errorf("root table %s not found in requested table list", rootCatalogName)
		}
		pkColumns := catalogToPKColumns[catalogName]
		pkForOutput := "(no primary key)"
		if len(pkColumns) > 0 {
			pkForOutput = "(" + strings.Join(pkColumns, ", ") + ")"
		}
		if rootToLeafPKs[rootCatalogName] == nil {
			rootToLeafPKs[rootCatalogName] = make(map[string][]string)
		}
		rootToLeafPKs[rootCatalogName][pkForOutput] = pkColumns
	}

	var mismatches []string
	for _, t := range tables {
		rootCatalogName := t.AsQualifiedCatalogName()
		// Root's own PK is authoritative; PG propagates it to every partition.
		if pkColumns, ok := catalogToPKColumns[rootCatalogName]; ok {
			result.Put(t, pkColumns)
			continue
		}
		leafPKs := rootToLeafPKs[rootCatalogName]
		switch len(leafPKs) {
		case 0:
			continue
		case 1:
			for _, pkColumns := range leafPKs {
				if len(pkColumns) > 0 {
					result.Put(t, pkColumns)
				}
			}
		default:
			pksForOutput := lo.Keys(leafPKs)
			sort.Strings(pksForOutput)
			mismatches = append(mismatches, fmt.Sprintf("%s: %s", t.ForOutput(), strings.Join(pksForOutput, ", ")))
		}
	}
	if len(mismatches) > 0 {
		sort.Strings(mismatches)
		return nil, goerrors.Errorf("partitioned table(s) whose leaf partitions have inconsistent primary keys on the target: %s",
			strings.Join(mismatches, "; "))
	}

	return result, nil
}

// GetPrimaryKeyColumnsForTables returns, for each requested table, its primary-key columns
// in PK-definition order.
// Implementing this for completion but not used in Postgres fall-forward/fall-back;
// this info is only used in fast path import of batches (Target YugabyteDB).
func (pg *TargetPostgreSQL) GetPrimaryKeyColumnsForTables(tables []sqlname.NameTuple, attributeLeafPKToRoot bool) (*utils.StructMap[sqlname.NameTuple, []string], error) {
	return queryPGPrimaryKeyColumnsByCatalog(pg.Query, tables, attributeLeafPKToRoot)
}

// No need to implement GetPrimaryKeyColumns for Postgres fall-forward/fall-back as fast path is not valid there
func (pg *TargetPostgreSQL) GetPrimaryKeyConstraintNames(table sqlname.NameTuple) ([]string, error) {
	return nil, nil
}

func (pg *TargetPostgreSQL) GetTableToUniqueIndexesMap(tableList []sqlname.NameTuple) (*utils.StructMap[sqlname.NameTuple, []UniqueIndex], error) {
	log.Infof("getting unique indexes from target Postgres for tables: %s", strings.Join(sqlname.NameTupleListToStrings(tableList), ", "))
	// Unique indexes on a partitioned table are often defined on its leaf partitions
	// rather than the root (e.g. CREATE UNIQUE INDEX ... ON <leaf> (...)). Since import
	// events only reference the root table, we discover the unique indexes of every leaf
	// partition (and the root/normal tables themselves) and merge them into the root.
	//
	// getPartitionTableToRootTableMap returns, for every table whose root is in tableList,
	// a mapping of its catalog name ("schema.table") to its root's catalog name. This
	// includes each leaf partition -> root, and each root/normal table -> itself.
	tableToRootMap, err := getPartitionTableToRootTableMap(pg.Query, tableList, true)
	if err != nil {
		return nil, fmt.Errorf("error getting leaf table to root table map: %w", err)
	}

	// Fetch unique indexes for all leaves + roots and key them by catalog name.
	querySchemaList, queryTableList := catalogNamesToSchemaAndTableLists(lo.Keys(tableToRootMap))
	catalogToIndexes, err := queryPGUniqueIndexesByCatalog(pg.Query, querySchemaList, queryTableList)
	if err != nil {
		return nil, err
	}

	rootCatalogToTuple := make(map[string]sqlname.NameTuple)
	for _, t := range tableList {
		rootCatalogToTuple[t.AsQualifiedCatalogName()] = t
	}

	result := utils.NewStructMap[sqlname.NameTuple, []UniqueIndex]()
	for catalogName, indexes := range catalogToIndexes {
		rootCatalogName, ok := tableToRootMap[catalogName]
		if !ok {
			// table not under any of the requested roots (possible cross-schema
			// over-match from the query filter); skip it.
			continue
		}
		rootTuple, ok := rootCatalogToTuple[rootCatalogName]
		if !ok {
			return nil, goerrors.Errorf("root table %s not found in requested table list", rootCatalogName)
		}
		existing, _ := result.Get(rootTuple)
		result.Put(rootTuple, mergeUniqueIndexes(existing, indexes))
	}

	log.Infof("unique indexes from postgres for tables: %s", formatTableToUniqueIndexesForLog(result))
	return result, nil
}

// pgQueryTmplForUniqIndexes returns, for the given schema/table lists, every unique
// constraint and unique index (excluding primary keys) with its ordered column list,
// its NULLS NOT DISTINCT flag and whether it is a partial index (has a WHERE predicate,
// i.e. pg_index.indpred IS NOT NULL). Unique constraints are included via their backing
// unique indexes in pg_index (contype 'u'); only primary-key indexes (contype 'p') are
// excluded. It is used for both PostgreSQL and YugabyteDB targets since YugabyteDB is
// PG-compatible at the catalog level.
// Note: this query doesn't include the key columns having expression in it.
const pgQueryTmplForUniqIndexes = `
WITH unique_indexes AS (
    SELECT
        n.nspname AS table_schema,
        t.relname AS table_name,
        i.relname AS index_key,
        a.attname AS column_name,
        MIN(array_position(ix.indkey, a.attnum) + 1) AS ordinal_position,
        -- UNIQUE constraints/indexes can be declared with NULLS NOT DISTINCT (PG 15+);
        -- the flag lives on pg_index.indnullsnotdistinct.
        bool_or(COALESCE((to_jsonb(ix) ->> 'indnullsnotdistinct')::boolean, false)) AS nulls_not_distinct,
        -- a partial unique index carries its WHERE predicate in pg_index.indpred
        bool_or(ix.indpred IS NOT NULL) AS is_partial_index
    FROM
        pg_index ix
    JOIN
        pg_class i ON i.oid = ix.indexrelid
    JOIN
        pg_class t ON t.oid = ix.indrelid
    JOIN
        pg_namespace n ON n.oid = t.relnamespace
    JOIN
        pg_attribute a ON a.attrelid = t.oid
        AND a.attnum = ANY(ix.indkey)
    LEFT JOIN
        pg_constraint c ON ix.indexrelid = c.conindid AND c.contype = 'p'
    WHERE
        ix.indisunique = TRUE
        AND c.contype IS NULL
        -- indkey (int2vector) is 0-indexed, so array_position returns a 0-based position
        -- (matching the "+ 1" used for ordinal_position above). Only the first indnkeyatts
        -- entries are key columns; the rest are INCLUDE (covering) columns, so exclude them.
        AND array_position(ix.indkey, a.attnum) + 1 <= ix.indnkeyatts
        AND n.nspname = ANY('{%s}')
        AND t.relname = ANY('{%s}')
    GROUP BY
        n.nspname, t.relname, i.relname, a.attname
)
SELECT
    table_schema,
    table_name,
    index_key,
    array_agg(column_name ORDER BY ordinal_position) AS columns,
    bool_or(nulls_not_distinct) AS nulls_not_distinct,
    bool_or(is_partial_index) AS is_partial_index
FROM unique_indexes
GROUP BY table_schema, table_name, index_key
ORDER BY table_schema, table_name, index_key;
`

// dedupeUniqueIndexes removes duplicate index definitions, keyed by the ordered
// column signature. When the same column signature appears more than once (e.g.
// merged from multiple leaf partitions), the NullsNotDistinct flags are OR-ed so
// that a stricter (NULLS NOT DISTINCT) definition on any partition wins.
func dedupeUniqueIndexes(indexes []UniqueIndex) []UniqueIndex {
	indexByKey := make(map[string]int)
	result := make([]UniqueIndex, 0, len(indexes))
	for _, idx := range indexes {
		key := strings.Join(idx.Columns, ",")
		if pos, ok := indexByKey[key]; ok {
			result[pos].NullsNotDistinct = result[pos].NullsNotDistinct || idx.NullsNotDistinct
			result[pos].IsPartialIndex = result[pos].IsPartialIndex || idx.IsPartialIndex
			continue
		}
		indexByKey[key] = len(result)
		result = append(result, idx)
	}
	return result
}

// formatTableToUniqueIndexesForLog renders the unique indexes of each table as
// "table: index(col1, col2) [nulls not distinct]; table2: ...", sorted by table name.
func formatTableToUniqueIndexesForLog(tableToUniqueIndexes *utils.StructMap[sqlname.NameTuple, []UniqueIndex]) string {
	var tableEntries []string
	// the callback never returns an error, so IterKVSorted cannot fail here.
	_ = tableToUniqueIndexes.IterKVSorted(func(a, b sqlname.NameTuple) bool {
		return a.ForOutput() < b.ForOutput()
	}, func(table sqlname.NameTuple, indexes []UniqueIndex) (bool, error) {
		indexEntries := lo.Map(indexes, func(index UniqueIndex, _ int) string {
			return index.String()
		})
		tableEntries = append(tableEntries, fmt.Sprintf("%s: %s", table.ForOutput(), strings.Join(indexEntries, ", ")))
		return true, nil
	})
	if len(tableEntries) == 0 {
		return "none"
	}
	return strings.Join(tableEntries, "; ")
}

// mergeUniqueIndexes merges two index lists, deduplicating by column signature.
func mergeUniqueIndexes(existing, additional []UniqueIndex) []UniqueIndex {
	return dedupeUniqueIndexes(append(existing, additional...))
}

// catalogNamesToSchemaAndTableLists splits a list of "schema.table" catalog names
// into de-duplicated, parallel-usable schema and table lists suitable for the
// pgQueryTmplForUniqIndexes filter (which filters schema and table independently).
func catalogNamesToSchemaAndTableLists(catalogNames []string) (schemaList, tableList []string) {
	for _, catalogName := range catalogNames {
		parts := strings.SplitN(catalogName, ".", 2)
		if len(parts) != 2 {
			continue
		}
		schemaList = append(schemaList, parts[0])
		tableList = append(tableList, parts[1])
	}
	return lo.Uniq(schemaList), lo.Uniq(tableList)
}

// queryPGUniqueIndexesByCatalog runs the PG/YB unique-index discovery query for the
// given schema/table filter lists and returns a map keyed by "schema.table" catalog
// name to its list of unique indexes (each an ordered, de-duplicated column list).
func queryPGUniqueIndexesByCatalog(queryFn func(query string) (*sql.Rows, error), schemaList, tableList []string) (map[string][]UniqueIndex, error) {
	if len(schemaList) == 0 || len(tableList) == 0 {
		return map[string][]UniqueIndex{}, nil
	}

	query := fmt.Sprintf(pgQueryTmplForUniqIndexes,
		strings.Join(schemaList, ","), strings.Join(tableList, ","))
	rows, err := queryFn(query)
	if err != nil {
		return nil, fmt.Errorf("querying unique indexes: %w", err)
	}
	defer func() {
		closeErr := rows.Close()
		if closeErr != nil {
			log.Errorf("closing rows for unique indexes: %v", closeErr)
		}
	}()

	result := make(map[string][]UniqueIndex)
	typeMap := pgtype.NewMap()
	for rows.Next() {
		var schemaName, tableName, indexKey string
		var columnsPgTypeArray pgtype.Array[pgtype.Text]
		var nullsNotDistinct bool
		var isPartialIndex bool
		err := rows.Scan(&schemaName, &tableName, &indexKey, typeMap.SQLScanner(&columnsPgTypeArray), &nullsNotDistinct, &isPartialIndex)
		if err != nil {
			return nil, fmt.Errorf("scanning row for unique index: %w", err)
		}
		columns := utils.ConvertPgTextArrayToStringSlice(columnsPgTypeArray)
		if len(columns) == 0 {
			continue
		}
		catalogName := fmt.Sprintf("%s.%s", schemaName, tableName)
		result[catalogName] = append(result[catalogName], UniqueIndex{
			IndexName:        indexKey,
			Columns:          columns,
			NullsNotDistinct: nullsNotDistinct,
			IsPartialIndex:   isPartialIndex,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating rows for unique indexes: %w", err)
	}

	for catalogName, indexes := range result {
		result[catalogName] = dedupeUniqueIndexes(indexes)
	}
	return result, nil
}

func (pg *TargetPostgreSQL) GetNonEmptyTables(tables []sqlname.NameTuple) []sqlname.NameTuple {
	result := []sqlname.NameTuple{}

	for _, table := range tables {
		log.Infof("checking if table %q is empty.", table)
		tmp := false
		stmt := fmt.Sprintf("SELECT TRUE FROM %s LIMIT 1;", table.ForUserQuery())
		err := pg.QueryRow(stmt).Scan(&tmp)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			utils.ErrExit("failed to check whether table is empty: %q: %w", table, err)
		}
		result = append(result, table)
	}
	log.Infof("non empty tables: %v", result)
	return result
}

// GetTablesHavingExpressionUniqueOrExclusionIndexes is used by import data to source in a fall-back from yb-amp.
func (pg *TargetPostgreSQL) GetTablesHavingExpressionUniqueOrExclusionIndexes(tableNames []sqlname.NameTuple, returnPartitionRootTable bool) ([]sqlname.NameTuple, error) {
	return getTablesHavingExpressionUniqueOrExclusionIndexesForDB(tableNames, returnPartitionRootTable, pg.Query)
}

func (pg *TargetPostgreSQL) TruncateTables(tables []sqlname.NameTuple) error {
	tableNames := lo.Map(tables, func(nt sqlname.NameTuple, _ int) string {
		return nt.ForUserQuery()
	})
	commaSeparatedTableNames := strings.Join(tableNames, ", ")
	query := fmt.Sprintf("TRUNCATE TABLE %s", commaSeparatedTableNames)
	_, err := pg.Exec(query)
	if err != nil {
		return fmt.Errorf("truncate tables with query %q: %w", query, err)
	}
	return nil
}

func (pg *TargetPostgreSQL) ImportBatch(batch Batch, args *ImportBatchArgs, exportDir string, tableSchema map[string]map[string]string, isRecoveryCandidate bool) (int64, error, bool) {
	var rowsAffected int64
	var err error
	copyFn := func(conn *pgx.Conn) (bool, error) {
		rowsAffected, err = pg.importBatch(conn, batch, args)
		return false, err // Retries are now implemented in the caller.
	}
	err = pg.connPool.WithConn(copyFn)
	return rowsAffected, err, false
}

func (pg *TargetPostgreSQL) importBatch(conn *pgx.Conn, batch Batch, args *ImportBatchArgs) (rowsAffected int64, err error) {
	var file *os.File
	file, err = batch.Open()
	if err != nil {
		return 0, fmt.Errorf("open file %s: %w", batch.GetFilePath(), err)
	}
	defer utils.CloseAndLogOnError(batch.GetFilePath(), file)

	//setting the schema so that COPY command can acesss the table
	pg.setTargetSchema(conn)

	// NOTE: DO NOT DEFINE A NEW err VARIABLE IN THIS FUNCTION. ELSE, IT WILL MASK THE err FROM RETURN LIST.
	ctx := context.Background()
	var tx pgx.Tx
	tx, err = conn.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return 0, fmt.Errorf("begin transaction: %w", err)
	}
	defer func() {
		var err2 error
		if err != nil {
			err2 = tx.Rollback(ctx)
			if err2 != nil {
				rowsAffected = 0
				err = fmt.Errorf("rollback txn: %w (while processing %s)", err2, err)
			}
		} else {
			err2 = tx.Commit(ctx)
			if err2 != nil {
				rowsAffected = 0
				err = fmt.Errorf("commit txn: %w", err2)
			}
		}
	}()

	// Check if the split is already imported.
	var alreadyImported bool
	alreadyImported, rowsAffected, err = pg.isBatchAlreadyImported(tx, batch)
	if err != nil {
		return 0, err
	}
	if alreadyImported {
		return rowsAffected, nil
	}

	// Import the split using COPY command.
	var res pgconn.CommandTag
	copyCommand := args.GetPGCopyStatement()
	log.Infof("Importing %q using COPY command: [%s]", batch.GetFilePath(), copyCommand)
	res, err = tx.Conn().PgConn().CopyFrom(context.Background(), file, copyCommand)
	if err != nil {
		var pgerr *pgconn.PgError
		if errors.As(err, &pgerr) {
			err = fmt.Errorf("%w, %s in %s", err, pgerr.Where, batch.GetFilePath())
		}
		return res.RowsAffected(), err
	}

	err = pg.recordEntryInDB(tx, batch, res.RowsAffected())
	if err != nil {
		err = fmt.Errorf("record entry in DB for batch %q: %w", batch.GetFilePath(), err)
	}
	return res.RowsAffected(), err
}

func (pg *TargetPostgreSQL) GetListOfTableAttributes(nt sqlname.NameTuple) ([]string, error) {
	var result []string
	sname, tname := nt.ForCatalogQuery()
	query := fmt.Sprintf(
		`SELECT column_name FROM information_schema.columns WHERE table_schema = '%s' AND table_name ILIKE '%s'`,
		sname, tname)
	rows, err := pg.Query(query)
	if err != nil {
		return nil, fmt.Errorf("run [%s] on target: %w", query, err)
	}
	defer rows.Close()
	for rows.Next() {
		var colName string
		err = rows.Scan(&colName)
		if err != nil {
			return nil, fmt.Errorf("scan column name: %w", err)
		}
		result = append(result, colName)
	}
	return result, nil
}

func (pg *TargetPostgreSQL) FindBestMatchingTargetColumnName(columnName string, targetTableColumns []string) (string, error) {
	return pg.FindBestMatchingColumnName(columnName, targetTableColumns)
}

func (pg *TargetPostgreSQL) IsNonRetryableCopyError(err error) bool {
	if err == nil {
		return false
	}

	// SQLSTATE-based filtering for non-retryable errors
	// This should ideally cover all the non-retryable errors
	if IsPgErrorCodeNonRetryable(err) {
		return true
	}

	// String pattern matching for non-retryable errors
	// Kept this for safety so that we dont disrupt the already existing checks
	return utils.ContainsAnySubstringFromSlice(NonRetryCopyErrors, err.Error())
}

func (pg *TargetPostgreSQL) RestoreSequences(sequencesLastVal *utils.StructMap[sqlname.NameTuple, int64]) error {
	log.Infof("restoring sequences on target")
	batch := pgx.Batch{}
	restoreStmt := "SELECT pg_catalog.setval('%s', %d, true)"
	// batch assembly; the callback never returns an error
	_ = sequencesLastVal.IterKV(func(sequenceTuple sqlname.NameTuple, lastValue int64) (bool, error) {
		if lastValue == 0 {
			// TODO: can be valid for cases like cyclic sequences
			return true, nil
		}
		sequenceName := sequenceTuple.ForUserQuery()
		log.Infof("restore sequence %s to %d", sequenceName, lastValue)
		batch.Queue(fmt.Sprintf(restoreStmt, sequenceName, lastValue))
		return true, nil
	})

	err := pg.connPool.WithConn(func(conn *pgx.Conn) (retry bool, err error) {
		br := conn.SendBatch(context.Background(), &batch)
		for i := 0; i < batch.Len(); i++ {
			_, err := br.Exec()
			if err != nil {
				log.Errorf("error executing restore sequence stmt: %v", err)
				return false, fmt.Errorf("error executing restore sequence stmt: %w", err)
			}
		}
		if err := br.Close(); err != nil {
			log.Errorf("error closing batch: %v", err)
			return false, fmt.Errorf("error closing batch: %w", err)
		}
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("error restoring sequences: %w", err)
	}
	return err
}

/*
TODO(future): figure out the sql error codes for prepared statements which have become invalid
and needs to be prepared again
*/
func (pg *TargetPostgreSQL) ExecuteBatch(migrationUUID uuid.UUID, batch *EventBatch) error {
	log.Infof("executing batch(%s) of %d events", batch.ID(), len(batch.Events))
	ybBatch := pgx.Batch{}
	stmtToPrepare := make(map[string]string)
	// processing batch events to convert into prepared or unprepared statements based on Op type
	for i := 0; i < len(batch.Events); i++ {
		event := batch.Events[i]
		if event.Op == "u" {
			stmt, err := event.GetSQLStmt(pg, pg.tconf.UsePartitionRoot)
			if err != nil {
				return fmt.Errorf("get sql stmt: %w", err)
			}
			ybBatch.Queue(stmt)
			log.Debugf("SQL statement: Batch(%s): Event(%d): [%s]", batch.ID(), event.Vsn, stmt)
		} else {
			stmt, err := event.GetPreparedSQLStmt(pg, pg.tconf.TargetDBType, pg.tconf.UsePartitionRoot)
			if err != nil {
				return fmt.Errorf("get prepared sql stmt: %w", err)
			}
			params := event.GetParams()
			if _, ok := stmtToPrepare[stmt]; !ok {
				psName, err := event.GetPreparedStmtName(pg.tconf.UsePartitionRoot)
				if err != nil {
					return fmt.Errorf("get prepared stmt name: %w", err)
				}
				stmtToPrepare[psName] = stmt
			}
			ybBatch.Queue(stmt, params...)
			log.Debugf("SQL statement: Batch(%s): Event(%d): PREPARED STMT:[%s] PARAMS:[%s]", batch.ID(), event.Vsn, stmt, event.GetParamsString())
		}
	}

	err := pg.connPool.WithConn(func(conn *pgx.Conn) (retry bool, err error) {
		ctx := context.Background()
		tx, err := conn.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return false, fmt.Errorf("error creating tx: %w", err)
		}
		defer func() {
			errRollBack := tx.Rollback(ctx)
			if errRollBack != nil && !errors.Is(errRollBack, pgx.ErrTxClosed) {
				log.Errorf("error rolling back tx for batch id (%s): %v", batch.ID(), errRollBack)
			}
		}()

		for name, stmt := range stmtToPrepare {
			err := pg.connPool.PrepareStatement(conn, name, stmt)
			if err != nil {
				log.Errorf("error preparing stmt(%q): %v", stmt, err)
				return false, fmt.Errorf("error preparing stmt: %w", err)
			}
		}
		var rowsAffectedInserts, rowsAffectedDeletes, rowsAffectedUpdates int64
		br := tx.SendBatch(ctx, &ybBatch)
		closeBatch := func() error {
			if closeErr := br.Close(); closeErr != nil {
				log.Errorf("error closing batch(%s): %v", batch.ID(), closeErr)
				return closeErr
			}
			return nil
		}
		for i := 0; i < len(batch.Events); i++ {
			res, err := br.Exec()
			if err != nil {
				// When using pgx SendBatch, there can be two types of errors thrown:
				// 1. Error while preparing the statement - this is preprocessing (parsing, preparinng statements, etc)
				//	that pgx will do before sending the batch. Examples - syntax error.
				//  No matter which statement in the batch has an issue, the error will be thrown on calling br.Exec() for the first time.
				// 2. Error while executing the statement - this is the actual execution of the statement, and the error comes from the DB.
				// 	Examples - constraint violation, etc.
				//  In this case, we get the error on the appropriate br.Exec() call associated with the statement that failed.
				// Therefore, if error is thrown on the first br.Exec() call, it could be either of the above cases.
				// Reference - https://github.com/jackc/pgx/issues/872
				// This ideally needs to be fixed in pgx library.
				errorMsg := ""
				if i == 0 {
					errorMsg = fmt.Sprintf("error preparing statements for events in batch (%s) or when executing event with vsn(%d)", batch.ID(), batch.Events[i].Vsn)
				} else {
					errorMsg = fmt.Sprintf("error executing stmt for event with vsn(%d) in batch(%s)", batch.Events[i].Vsn, batch.ID())
				}
				log.Errorf("%s : %v", errorMsg, err)
				_ = closeBatch() // best-effort; the original error below takes precedence
				return false, fmt.Errorf("%s: %w", errorMsg, err)
			}
			switch true {
			case res.Insert():
				rowsAffectedInserts += res.RowsAffected()
			case res.Delete():
				rowsAffectedDeletes += res.RowsAffected()
			case res.Update():
				rowsAffectedUpdates += res.RowsAffected()
			}
			if res.RowsAffected() != 1 {
				log.Warnf("unexpected rows affected for event with vsn(%d) in batch(%s): %d", batch.Events[i].Vsn, batch.ID(), res.RowsAffected())
			}
		}
		err = closeBatch()
		if err != nil {
			return false, err
		}

		updateVsnQuery := batch.GetChannelMetadataUpdateQuery(migrationUUID)
		res, err := tx.Exec(context.Background(), updateVsnQuery)
		if err != nil || res.RowsAffected() == 0 {
			log.Errorf("error executing stmt for batch(%s): %v , rowsAffected: %v", batch.ID(), err, res.RowsAffected())
			return false, fmt.Errorf("failed to update vsn on target db via query-%s: %w, rowsAffected: %v",
				updateVsnQuery, err, res.RowsAffected())
		}
		log.Debugf("Updated event channel meta info with query = %s; rows Affected = %d", updateVsnQuery, res.RowsAffected())

		tableNames := batch.GetTableNames()
		for _, tableName := range tableNames {
			updateTableStatsQuery := batch.GetQueriesToUpdateEventStatsByTable(migrationUUID, tableName)
			res, err = tx.Exec(context.Background(), updateTableStatsQuery)
			if err != nil {
				log.Errorf("error executing stmt: %v, rowsAffected: %v", err, res.RowsAffected())
				return false, fmt.Errorf("failed to update table stats on target db via query-%s: %w, rowsAffected: %v",
					updateTableStatsQuery, err, res.RowsAffected())
			}
			if res.RowsAffected() == 0 {
				insertTableStatsQuery := batch.GetQueriesToInsertEventStatsByTable(migrationUUID, tableName)
				res, err = tx.Exec(context.Background(), insertTableStatsQuery)
				if err != nil {
					log.Errorf("error executing stmt: %v, rowsAffected: %v", err, res.RowsAffected())
					return false, fmt.Errorf("failed to insert table stats on target db via query-%s: %w, rowsAffected: %v",
						updateTableStatsQuery, err, res.RowsAffected())
				}
			}
			log.Debugf("Updated table stats meta info with query = %s; rows Affected = %d", updateTableStatsQuery, res.RowsAffected())
		}
		if err = tx.Commit(ctx); err != nil {
			return false, fmt.Errorf("failed to commit transaction : %w", err)
		}

		logDiscrepancyInEventBatchIfAny(batch, rowsAffectedInserts, rowsAffectedDeletes, rowsAffectedUpdates)

		return false, err
	})
	if err != nil {
		return fmt.Errorf("error executing batch: %w", err)
	}

	// Idempotency considerations:
	// Note: Assuming PK column value is not changed via UPDATEs
	// INSERT: The connPool sets `yb_enable_upsert_mode to true`. Hence the insert will be
	// successful even if the row already exists.
	// DELETE does NOT fail if the row does not exist. Rows affected will be 0.
	// UPDATE statement does not fail if the row does not exist. Rows affected will be 0.

	return nil
}

func (pg *TargetPostgreSQL) setTargetSchema(conn *pgx.Conn) {
	schemas := sqlname.JoinIdentifiersMinQuoted(pg.tconf.Schemas, ", ")
	setSchemaQuery := fmt.Sprintf("SET SEARCH_PATH TO %s", schemas)
	_, err := conn.Exec(context.Background(), setSchemaQuery)
	if err != nil {
		utils.ErrExit("run query: %q on target %q: %w", setSchemaQuery, pg.tconf.Host, err)
	}
}

func (pg *TargetPostgreSQL) isBatchAlreadyImported(tx pgx.Tx, batch Batch) (bool, int64, error) {
	var rowsImported int64
	query := batch.GetQueryIsBatchAlreadyImported()
	err := tx.QueryRow(context.Background(), query).Scan(&rowsImported)
	if err == nil {
		log.Infof("%v rows from %q are already imported", rowsImported, batch.GetFilePath())
		return true, rowsImported, nil
	}
	if err == pgx.ErrNoRows {
		log.Infof("%q is not imported yet", batch.GetFilePath())
		return false, 0, nil
	}
	return false, 0, fmt.Errorf("check if %s is already imported: %w", batch.GetFilePath(), err)
}

func (pg *TargetPostgreSQL) recordEntryInDB(tx pgx.Tx, batch Batch, rowsAffected int64) error {
	cmd := batch.GetQueryToRecordEntryInDB(rowsAffected)
	_, err := tx.Exec(context.Background(), cmd)
	if err != nil {
		return fmt.Errorf("insert into %s: %w", BATCH_METADATA_TABLE_NAME, err)
	}
	return nil
}

func (pg *TargetPostgreSQL) MaxBatchSizeInBytes() int64 {
	// if MAX_BATCH_SIZE is set in env then return that value
	return utils.GetEnvAsInt64("MAX_BATCH_SIZE_BYTES", 200*1024*1024) // default: 200 * 1024 * 1024 MB
}

func (pg *TargetPostgreSQL) GetIdentityColumnNamesForTables(tableNameTuples []sqlname.NameTuple, identityType string) (*utils.StructMap[sqlname.NameTuple, []string], error) {
	result := utils.NewStructMap[sqlname.NameTuple, []string]()
	if len(tableNameTuples) == 0 {
		return result, nil
	}

	// Build a single query to fetch identity columns for all tables at once
	// Example query:
	// SELECT table_schema, table_name, array_agg(column_name ORDER BY column_name) AS identity_columns
	// FROM information_schema.columns
	// WHERE (table_schema, table_name) IN (('public', 'users'), ('public', 'orders'), ('inventory', 'products'))
	//   AND is_identity = 'YES'
	//   AND identity_generation = 'ALWAYS'
	// GROUP BY table_schema, table_name

	var valuesClauses []string
	tableNameMap := make(map[string]sqlname.NameTuple) // map to lookup table name tuples by schema and table name

	for _, t := range tableNameTuples {
		schema, table := t.ForCatalogQuery()
		// Add to values for IN clause, e.g., "('my_schema','my_table')"
		valuesClauses = append(valuesClauses, fmt.Sprintf("('%s', '%s')", schema, table))
		tableNameMap[fmt.Sprintf("%s.%s", schema, table)] = t
	}

	query := fmt.Sprintf(`
		SELECT table_schema, table_name, array_agg(column_name ORDER BY column_name) AS identity_columns
		FROM information_schema.columns
		WHERE (table_schema, table_name) IN (%s)
		  AND is_identity = 'YES'
		  AND identity_generation = '%s'
		GROUP BY table_schema, table_name`,
		strings.Join(valuesClauses, ", "), identityType)

	log.Infof("Querying for identity columns for %d tables with type '%s'", len(tableNameTuples), identityType)
	log.Debugf("Identity column query: %s", query)

	rows, err := pg.Query(query)
	if err != nil {
		return nil, fmt.Errorf("error in getting identity(%s) columns for tables: %w", identityType, err)
	}
	defer rows.Close()

	typeMap := pgtype.NewMap()
	for rows.Next() {
		var schemaName, tableName string
		var identityColumnsPgTypeArray pgtype.Array[pgtype.Text]
		err = rows.Scan(&schemaName, &tableName, typeMap.SQLScanner(&identityColumnsPgTypeArray))
		if err != nil {
			return nil, fmt.Errorf("error in scanning row for identity(%s) columns: %w", identityType, err)
		}

		identityColumns := utils.ConvertPgTextArrayToStringSlice(identityColumnsPgTypeArray)

		key := fmt.Sprintf("%s.%s", schemaName, tableName)
		tableNameTuple, ok := tableNameMap[key]
		if !ok {
			// This should not happen if the query is correct.
			log.Warnf("Found identity columns for table '%s' which was not in the original request", key)
			continue
		}

		result.Put(tableNameTuple, identityColumns)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating over identity column results: %w", err)
	}
	return result, nil

}

func (pg *TargetPostgreSQL) DisableGeneratedAlwaysAsIdentityColumns(tableColumnsMap *utils.StructMap[sqlname.NameTuple, []string]) error {
	log.Infof("disabling generated always as identity columns")
	return pg.alterColumns(tableColumnsMap, constants.PG_SET_GENERATED_BY_DEFAULT)
}

func (pg *TargetPostgreSQL) EnableGeneratedAlwaysAsIdentityColumns(tableColumnsMap *utils.StructMap[sqlname.NameTuple, []string]) error {
	log.Infof("enabling generated always as identity columns")
	// pg automatically resumes the value for further inserts due to sequence attached
	return pg.alterColumns(tableColumnsMap, constants.PG_SET_GENERATED_ALWAYS)
}

func (pg *TargetPostgreSQL) EnableGeneratedByDefaultAsIdentityColumns(tableColumnsMap *utils.StructMap[sqlname.NameTuple, []string]) error {
	log.Infof("enabling generated by default as identity columns")
	return pg.alterColumns(tableColumnsMap, constants.PG_SET_GENERATED_BY_DEFAULT)
}

func (pg *TargetPostgreSQL) alterColumns(tableColumnsMap *utils.StructMap[sqlname.NameTuple, []string], alterAction string) error {
	log.Infof("altering columns for action %s", alterAction)
	return tableColumnsMap.IterKV(func(table sqlname.NameTuple, columns []string) (bool, error) {
		batch := pgx.Batch{}
		for _, column := range columns {
			query := fmt.Sprintf(`ALTER TABLE %s ALTER COLUMN %s %s`, table.ForUserQuery(), column, alterAction)
			batch.Queue(query)
		}

		err := pg.connPool.WithConn(func(conn *pgx.Conn) (bool, error) {
			br := conn.SendBatch(context.Background(), &batch)
			for i := 0; i < batch.Len(); i++ {
				_, err := br.Exec()
				if err != nil {
					log.Errorf("executing query to alter columns for table(%s): %v", table.ForUserQuery(), err)
					return false, fmt.Errorf("executing query to alter columns for table(%s): %w", table.ForUserQuery(), err)
				}
			}
			if err := br.Close(); err != nil {
				log.Errorf("closing batch of queries to alter columns for table(%s): %v", table.ForUserQuery(), err)
				return false, fmt.Errorf("closing batch of queries to alter columns for table(%s): %w", table.ForUserQuery(), err)
			}
			return false, nil
		})
		if err != nil {
			return false, err
		}
		return true, nil
	})
}

func (pg *TargetPostgreSQL) isSchemaExists(schema string) bool {
	query := fmt.Sprintf("SELECT true FROM information_schema.schemata WHERE schema_name = '%s'", schema)
	return pg.isQueryResultNonEmpty(query)
}

func (pg *TargetPostgreSQL) isTableExists(tableNameTup sqlname.NameTuple) bool {
	schema, table := tableNameTup.ForCatalogQuery()
	query := fmt.Sprintf("SELECT true FROM information_schema.tables WHERE table_schema = '%s' AND table_name = '%s'", schema, table)
	return pg.isQueryResultNonEmpty(query)
}

func (pg *TargetPostgreSQL) isQueryResultNonEmpty(query string) bool {
	rows, err := pg.Query(query)
	if err != nil {
		utils.ErrExit("error checking if query is empty: %q: %w", query, err)
	}
	defer rows.Close()

	return rows.Next()
}

func (pg *TargetPostgreSQL) ClearMigrationState(migrationUUID uuid.UUID, exportDir string) error {
	log.Infof("clearing migration state for migrationUUID: %s", migrationUUID)
	schema := BATCH_METADATA_TABLE_SCHEMA
	if !pg.isSchemaExists(schema) {
		log.Infof("schema %s does not exist, nothing to clear migration state", schema)
		return nil
	}

	// clean up all the tables in BATCH_METADATA_TABLE_SCHEMA for given migrationUUID
	tableNames := []string{BATCH_METADATA_TABLE_NAME, EVENT_CHANNELS_METADATA_TABLE_NAME, EVENTS_PER_TABLE_METADATA_TABLE_NAME} // replace with actual table names
	tables := []sqlname.NameTuple{}
	for _, tableName := range tableNames {
		parts := strings.Split(tableName, ".")
		objName := sqlname.NewObjectName(constants.POSTGRESQL, "", parts[0], parts[1])
		nt := sqlname.NameTuple{
			CurrentName: objName,
			SourceName:  objName,
			TargetName:  objName,
		}
		tables = append(tables, nt)
	}
	for _, table := range tables {
		if !pg.isTableExists(table) {
			log.Infof("table %s does not exist, nothing to clear migration state", table)
			continue
		}
		log.Infof("cleaning up table %s for migrationUUID=%s", table, migrationUUID)
		query := fmt.Sprintf("DELETE FROM %s WHERE migration_uuid = '%s'", table.ForUserQuery(), migrationUUID)
		_, err := pg.Exec(query)
		if err != nil {
			log.Errorf("error cleaning up table %s for migrationUUID=%s: %v", table, migrationUUID, err)
			return fmt.Errorf("error cleaning up table %s for migrationUUID=%s: %w", table, migrationUUID, err)
		}
	}

	nonEmptyTables := pg.GetNonEmptyTables(tables)
	if len(nonEmptyTables) != 0 {
		log.Infof("tables %v are not empty in schema %s", nonEmptyTables, schema)
		utils.PrintAndLogf("removed the current migration state from the target DB. "+
			"But could not remove the schema '%s' as it still contains state of other migrations in '%s' database", schema, pg.tconf.DBName)
		return nil
	}
	utils.PrintAndLogf("dropping schema %s", schema)
	query := fmt.Sprintf("DROP SCHEMA %s CASCADE", schema)
	_, err := pg.Exec(query)
	if err != nil {
		log.Errorf("error dropping schema %s: %v", schema, err)
		return fmt.Errorf("error dropping schema %s: %w", schema, err)
	}

	return nil
}

func (pg *TargetPostgreSQL) GetMissingImportDataPermissions(isFallForwardEnabled bool) ([]string, error) {
	if !isFallForwardEnabled {
		// In case of fall back we need to check usage permission on schemas and select, insert, delete, update permissions on tables
		var missingPermissionsList []string
		// Check if db_user has USAGE permission on schemas
		missingUsagePermissions, err := pg.listSchemasMissingUsagePermission()
		if err != nil {
			return nil, err
		}
		if len(missingUsagePermissions) > 0 {
			missingPermissionsList = append(missingPermissionsList, fmt.Sprintf("\n%s [%s]", color.RedString("Missing USAGE permission for user %s on Schemas:", pg.tconf.User), strings.Join(missingUsagePermissions, ", ")))
		}

		// Check if db_user has SELECT, INSERT, UPDATE, DELETE permissions on schemas tables
		missingPermissions, err := pg.listTablesMissingSelectInsertUpdateDeletePermissions()
		if err != nil {
			return nil, err
		}

		for permission, tables := range missingPermissions {
			if permission == "USAGE" {
				continue
			}
			missingPermissionsList = append(missingPermissionsList, fmt.Sprintf("\n%s [%s]", color.RedString("Missing %s permission for user %s on Tables: ", permission, pg.tconf.User), strings.Join(tables, ", ")))
		}
		return missingPermissionsList, nil
	} else {
		// In case of fall forward we need to check if user is a superuser
		isSuperUser, err := pg.isUserSuperUser()
		if err != nil {
			return nil, err
		}
		if !isSuperUser {
			return []string{fmt.Sprintf("\n%s", color.RedString("User %s is not a superuser", pg.tconf.User))}, nil
		} else {
			fmt.Println(color.GreenString("User %s is a superuser", pg.tconf.User))
		}
		return nil, nil
	}
}

func (pg *TargetPostgreSQL) isUserSuperUser() (bool, error) {
	query := `
	SELECT
		CASE
			WHEN EXISTS (SELECT 1 FROM pg_settings WHERE name = 'rds.extensions') THEN
				EXISTS (
					SELECT 1
					FROM pg_roles r
					JOIN pg_auth_members am ON r.oid = am.roleid
					JOIN pg_roles m ON am.member = m.oid
					WHERE r.rolname = 'rds_superuser'
					AND m.rolname = current_user
				)
			ELSE
				(SELECT rolsuper FROM pg_roles WHERE rolname = current_user)
		END AS is_superuser;`

	var isSuperUser bool
	err := pg.QueryRow(query).Scan(&isSuperUser)
	if err != nil {
		return false, fmt.Errorf("error in checking if migration user is a superuser: %w", err)
	}
	return isSuperUser, nil
}

func (pg *TargetPostgreSQL) listSchemasMissingUsagePermission() ([]string, error) {
	// Users need usage permissions on the schemas they want to export and the pg_catalog and information_schema schemas
	querySchemaArray := sqlname.ExtractIdentifiersUnquoted(pg.tconf.Schemas)
	querySchemaList := strings.Join(querySchemaArray, ",")
	chkSchemaUsagePermissionQuery := fmt.Sprintf(`
	SELECT 
		quote_ident(nspname) AS schema_name,
		CASE 
			WHEN has_schema_privilege('%s', quote_ident(nspname), 'USAGE') THEN '%s' 
			ELSE '%s' 
		END AS usage_permission_status
	FROM 
		pg_namespace
	WHERE 
		quote_ident(nspname) = ANY(string_to_array('%s', ','))
	`, pg.tconf.User, GRANTED, MISSING, querySchemaList)
	// Currently we don't support case sensitive schema names but in the future we might and hence using quote_ident to handle that case

	rows, err := pg.db.Query(chkSchemaUsagePermissionQuery)
	if err != nil {
		return nil, fmt.Errorf("error in querying(%q) source database for checking schema usage permission: %w", chkSchemaUsagePermissionQuery, err)
	}
	defer func() {
		closeErr := rows.Close()
		if closeErr != nil {
			log.Warnf("close rows for query %q: %v", chkSchemaUsagePermissionQuery, closeErr)
		}
	}()
	var schemasMissingUsagePermission []string
	var schemaName, usagePermissionStatus string

	for rows.Next() {
		err = rows.Scan(&schemaName, &usagePermissionStatus)
		if err != nil {
			return nil, fmt.Errorf("error in scanning query rows for schema names: %w", err)
		}
		if usagePermissionStatus == MISSING {
			schemasMissingUsagePermission = append(schemasMissingUsagePermission, schemaName)
		}
	}

	// Check for errors during row iteration
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating over query rows: %w", err)
	}

	return schemasMissingUsagePermission, nil
}

func (pg *TargetPostgreSQL) listTablesMissingSelectInsertUpdateDeletePermissions() (map[string][]string, error) {
	querySchemaArray := sqlname.ExtractIdentifiersUnquoted(pg.tconf.Schemas)
	querySchemaList := strings.Join(querySchemaArray, ",")

	query := fmt.Sprintf(`
	WITH table_privileges AS (
		SELECT
			quote_ident(schemaname) AS schema_name,
			quote_ident(tablename) AS table_name,
			CASE
				WHEN has_schema_privilege('%s', quote_ident(schemaname), 'USAGE') THEN
					CASE
						WHEN has_table_privilege('%s', quote_ident(schemaname) || '.' || quote_ident(tablename), 'SELECT') THEN '%s'
						ELSE '%s'
					END
				ELSE '%s'
			END AS select_status,
			CASE
				WHEN has_schema_privilege('%s', quote_ident(schemaname), 'USAGE') THEN
					CASE
						WHEN has_table_privilege('%s', quote_ident(schemaname) || '.' || quote_ident(tablename), 'INSERT') THEN '%s'
						ELSE '%s'
					END
				ELSE '%s'
			END AS insert_status,
			CASE
				WHEN has_schema_privilege('%s', quote_ident(schemaname), 'USAGE') THEN
					CASE
						WHEN has_table_privilege('%s', quote_ident(schemaname) || '.' || quote_ident(tablename), 'UPDATE') THEN '%s'
						ELSE '%s'
					END
				ELSE '%s'
			END AS update_status,
			CASE
				WHEN has_schema_privilege('%s', quote_ident(schemaname), 'USAGE') THEN
					CASE
						WHEN has_table_privilege('%s', quote_ident(schemaname) || '.' || quote_ident(tablename), 'DELETE') THEN '%s'
						ELSE '%s'
					END
				ELSE '%s'
			END AS delete_status
		FROM pg_tables
		WHERE quote_ident(schemaname) = ANY(string_to_array('%s', ','))
	)
	SELECT
		schema_name,
		table_name,
		select_status,
		insert_status,
		update_status,
		delete_status
	FROM table_privileges;`,
		pg.tconf.User, pg.tconf.User, GRANTED, MISSING, NO_USAGE_PERMISSION,
		pg.tconf.User, pg.tconf.User, GRANTED, MISSING, NO_USAGE_PERMISSION,
		pg.tconf.User, pg.tconf.User, GRANTED, MISSING, NO_USAGE_PERMISSION,
		pg.tconf.User, pg.tconf.User, GRANTED, MISSING, NO_USAGE_PERMISSION,
		querySchemaList)

	rows, err := pg.Query(query)
	if err != nil {
		return nil, fmt.Errorf("run query %q on target %q: %w", query, pg.tconf.Host, err)
	}
	defer rows.Close()
	missingPermissions := make(map[string][]string)
	for rows.Next() {
		var schemaName, tableName, selectStatus, insertStatus, updateStatus, deleteStatus string
		err = rows.Scan(&schemaName, &tableName, &selectStatus, &insertStatus, &updateStatus, &deleteStatus)
		if err != nil {
			return nil, fmt.Errorf("scan row: %w", err)
		}
		// status is 'Missing' then add to key missingSelect etc
		// status is 'No USAGE privilege on schema' then add to key missingUsage
		if selectStatus == MISSING {
			missingPermissions["SELECT"] = append(missingPermissions["SELECT"], fmt.Sprintf("%s.%s", schemaName, tableName))
		} else if selectStatus == NO_USAGE_PERMISSION {
			missingPermissions["USAGE"] = append(missingPermissions["USAGE"], fmt.Sprintf("%s.%s", schemaName, tableName))
		}
		if insertStatus == MISSING {
			missingPermissions["INSERT"] = append(missingPermissions["INSERT"], fmt.Sprintf("%s.%s", schemaName, tableName))
		} else if insertStatus == NO_USAGE_PERMISSION {
			missingPermissions["USAGE"] = append(missingPermissions["USAGE"], fmt.Sprintf("%s.%s", schemaName, tableName))
		}
		if updateStatus == MISSING {
			missingPermissions["UPDATE"] = append(missingPermissions["UPDATE"], fmt.Sprintf("%s.%s", schemaName, tableName))
		} else if updateStatus == NO_USAGE_PERMISSION {
			missingPermissions["USAGE"] = append(missingPermissions["USAGE"], fmt.Sprintf("%s.%s", schemaName, tableName))
		}
		if deleteStatus == MISSING {
			missingPermissions["DELETE"] = append(missingPermissions["DELETE"], fmt.Sprintf("%s.%s", schemaName, tableName))
		} else if deleteStatus == NO_USAGE_PERMISSION {
			missingPermissions["USAGE"] = append(missingPermissions["USAGE"], fmt.Sprintf("%s.%s", schemaName, tableName))
		}
	}
	return missingPermissions, nil
}

func (pg *TargetPostgreSQL) GetEnabledTriggersAndFks() (enabledTriggers []string, enabledFks []string, err error) {
	if slices.Contains(pg.tconf.SessionVars, SET_SESSION_REPLICATE_ROLE_TO_REPLICA) {
		//Not check for any triggers / FKs in case this session parameter is used
		return nil, nil, nil
	}
	querySchemaArray := sqlname.ExtractIdentifiersUnquoted(pg.tconf.Schemas)
	querySchemaList := strings.Join(querySchemaArray, ",")

	// Check the trigger status using the tgenabled column, which can have three possible values:
	// 'O' indicates that the trigger is enabled and will fire on the specified events (fully active).
	// 'D' indicates that the trigger is disabled and will not fire (inactive).
	// 'R' (replica) status on a trigger means it is enabled but will only fire during replication events, not during regular operations.
	// 'A' (always) status on a trigger in PostgreSQL means that the trigger is enabled and will fire for all operations, regardless of any session replication role settings.
	// This query returns only the triggers that are enabled (either 'O' or 'R' or 'A').
	query := fmt.Sprintf(`
	SELECT
		tgname AS trigger_name,
		tgrelid::regclass AS table_name,
		n.nspname AS schema_name
	FROM
		pg_trigger
	JOIN
		pg_class ON pg_trigger.tgrelid = pg_class.oid
	JOIN
		pg_namespace n ON pg_class.relnamespace = n.oid
	WHERE
		n.nspname = ANY(string_to_array('%s', ','))  -- schema list
		AND tgenabled NOT IN ('D')  -- exclude disabled triggers
		AND tgname NOT LIKE 'RI_%%'  -- exclude RI_ (system-generated) triggers
	ORDER BY
		table_name, trigger_name;`, querySchemaList)

	rows, err := pg.Query(query)
	if err != nil {
		return nil, nil, fmt.Errorf("run query %q on target %q: %w", query, pg.tconf.Host, err)
	}
	defer rows.Close()

	for rows.Next() {
		var triggerName, tableName, schemaName string
		err = rows.Scan(&triggerName, &tableName, &schemaName)
		if err != nil {
			return nil, nil, fmt.Errorf("scan row: %w", err)
		}
		enabledTriggers = append(enabledTriggers, fmt.Sprintf("%s on %s", triggerName, tableName))
	}

	query = fmt.Sprintf(`
	SELECT
		conname AS constraint_name,
		conrelid::regclass AS table_name,
		confrelid::regclass AS referenced_table,
		convalidated AS is_valid,
		nspname AS schema_name
	FROM
		pg_constraint
	JOIN pg_namespace ON pg_namespace.oid = pg_constraint.connamespace
	WHERE
		contype = 'f'          -- Only foreign key constraints
		AND convalidated = true     -- Only those that are VALID (enabled)
		AND nspname = ANY (string_to_array('%s', ','))  -- Replace with your schema list
		;`, querySchemaList)

	rows, err = pg.Query(query)
	if err != nil {
		return nil, nil, fmt.Errorf("run query %q on target %q: %w", query, pg.tconf.Host, err)
	}
	defer rows.Close()

	for rows.Next() {
		var fkName, tableName, referencedTable, isValid, schemaName string
		err = rows.Scan(&fkName, &tableName, &referencedTable, &isValid, &schemaName)
		if err != nil {
			return nil, nil, fmt.Errorf("scan row: %w", err)
		}
		enabledFks = append(enabledFks, fmt.Sprintf("%s on %s", fkName, tableName))
	}

	return enabledTriggers, enabledFks, nil
}

// The three methods below satisfy namereg.YBDBInterface, which the name
// registry requires of every import-to-target driver. They use standard
// PostgreSQL catalog queries, so they are valid for any PostgreSQL-compatible
// target — vanilla PostgreSQL and YugabyteDB AMP (which embeds this driver)
// alike. TargetYugabyteDB keeps its own equivalents.

func (pg *TargetPostgreSQL) GetAllSchemaNamesRaw() ([]string, error) {
	query := "SELECT schema_name FROM information_schema.schemata"
	rows, err := pg.Query(query)
	if err != nil {
		return nil, fmt.Errorf("querying target for schema names: %w", err)
	}
	defer rows.Close()

	var schemaNames []string
	for rows.Next() {
		var schemaName string
		if err = rows.Scan(&schemaName); err != nil {
			return nil, fmt.Errorf("scanning schema name: %w", err)
		}
		schemaNames = append(schemaNames, schemaName)
	}
	return schemaNames, rows.Err()
}

func (pg *TargetPostgreSQL) GetAllTableNamesRaw(schemaName string) ([]string, error) {
	query := fmt.Sprintf(`SELECT table_name
			  FROM information_schema.tables
			  WHERE table_type = 'BASE TABLE' AND
			        table_schema = '%s';`, schemaName)
	rows, err := pg.Query(query)
	if err != nil {
		return nil, fmt.Errorf("querying target (%q) for table names: %w", query, err)
	}
	defer rows.Close()

	var tableNames []string
	for rows.Next() {
		var tableName string
		if err = rows.Scan(&tableName); err != nil {
			return nil, fmt.Errorf("scanning table name: %w", err)
		}
		tableNames = append(tableNames, tableName)
	}
	return tableNames, rows.Err()
}

func (pg *TargetPostgreSQL) GetAllSequencesRaw(schemaName string) ([]string, error) {
	query := fmt.Sprintf(`SELECT sequencename FROM pg_sequences WHERE schemaname = '%s';`, schemaName)
	rows, err := pg.Query(query)
	if err != nil {
		return nil, fmt.Errorf("querying target (%q) for sequence names: %w", query, err)
	}
	defer rows.Close()

	var sequenceNames []string
	for rows.Next() {
		var sequenceName string
		if err = rows.Scan(&sequenceName); err != nil {
			return nil, fmt.Errorf("scanning sequence name: %w", err)
		}
		sequenceNames = append(sequenceNames, sequenceName)
	}
	return sequenceNames, rows.Err()
}
