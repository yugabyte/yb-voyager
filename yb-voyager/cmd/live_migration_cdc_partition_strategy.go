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
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	goerrors "github.com/go-errors/errors"
	"github.com/samber/lo"
	log "github.com/sirupsen/logrus"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/metadb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/namereg"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/tgtdb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils/sqlname"
)

/*
prepareCdcPartitionKey validates overrides against the import table list, resolves
per-table strategies (global --cdc-partition-key + --cdc-partition-key-overrides + the
table-partitioning rules in shouldForceTablePartitioningForTable), and persists TableToCDCPartitionKey.

It is intentionally called before snapshot import so bad configs fail fast.
On resume (map already in metaDB) it checks the persisted map instead of recomputing it.
*/
func prepareCdcPartitionKey(tableNames []sqlname.NameTuple, tableToUniqueIndexes *utils.StructMap[sqlname.NameTuple, []tgtdb.UniqueIndex]) error {
	if !changeStreamingIsEnabled(importType) {
		return nil
	}
	supported, err := cdcPartitionStrategiesSupportedForCurrentImport()
	if err != nil {
		return err
	}
	if !supported {
		return nil
	}
	if importerRole == SOURCE_DB_IMPORTER_ROLE {
		// Unlike the import data to target record, this one is not created with the migration project.
		err = metaDB.UpdateImportDataToSourceStatusRecord(func(*metadb.ImportDataStatusRecord) {})
		if err != nil {
			return fmt.Errorf("error initializing import data to source status record: %w", err)
		}
	}

	importDataStatus, err := getImportDataStatusRecordForImporterRole()
	if err != nil {
		return fmt.Errorf("error getting import data status record for cdc-partition-key: %w", err)
	}
	if importDataStatus == nil {
		return goerrors.Errorf("import data status record not found")
	}
	if importDataStatus.TableToCDCPartitionKey != nil {
		if err := validatePersistedCdcPartitionKeysForExcludedColumns(importDataStatus.TableToCDCPartitionKey, tableToUniqueIndexes); err != nil {
			return err
		}
		// On resume the per-table strategy map is already persisted. Rather than trusting
		// a raw string comparison of the flags (done for the global key in
		// validateCdcPartitionKeyFlags), re-resolve the effective per-table strategy from
		// the current flags — reusing the expression-UK/exclusion and generated-stored-column tables
		// captured on the first run so no target-DB re-query is needed — and reject if it
		// differs from what was persisted. This catches semantically-different overrides
		// that a plain string compare would miss (ordering, spelling/quoting, whitespace).
		if err := validateCdcPartitioningStrategyUnchanged(tableNames, importDataStatus, tableToUniqueIndexes); err != nil {
			return err
		}
		log.Infof("cdc partition key already prepared in metadb and unchanged; skipping recompute")
		return nil
	}

	_, err = computeAndPersistCdcPartitioningStrategyPerTable(tableNames, importDataStatus, tableToUniqueIndexes)
	return err
}

// validatePersistedCdcPartitionKeysForExcludedColumns runs on every resume, not only when the flags
// change, because the persisted map can predate the excluded-column guardrails: a migration started
// on an older voyager may have saved pk for a table that the first run now resolves to table (#3962).
// A changed override cannot fix it either, since diffCdcPartitioningStrategy rejects any change to a
// persisted strategy, so the error points at a fresh import.
func validatePersistedCdcPartitionKeysForExcludedColumns(persisted map[string]metadb.CDCPartitionKey, tableToUniqueIndexes *utils.StructMap[sqlname.NameTuple, []tgtdb.UniqueIndex]) error {
	excludeColumnList, err := getExportExcludeColumnList()
	if err != nil {
		return err
	}
	var problems []string
	for _, tableKey := range slices.Sorted(maps.Keys(persisted)) {
		partitionKey := persisted[tableKey]
		if partitionKey.Strategy == PARTITION_BY_TABLE {
			continue
		}
		table, err := namereg.NameReg.LookupTableName(tableKey)
		if err != nil {
			return fmt.Errorf("lookup table %s of the persisted cdc partition key: %w", tableKey, err)
		}
		if indexes := uniqueIndexesWithExcludedColumns(table, excludeColumnList, tableToUniqueIndexes); len(indexes) > 0 {
			problems = append(problems, fmt.Sprintf("%s uses %s, but its unique index(es) %s contain column(s) excluded via --exclude-column-list; use table",
				table.ForOutput(), partitionKey.Strategy, strings.Join(indexes, ", ")))
			continue
		}
		if partitionKey.Strategy != PARTITION_BY_CUSTOM {
			continue
		}
		if excludedCols := customKeyExcludedColumns(excludeColumnList, table, partitionKey.Columns); len(excludedCols) > 0 {
			problems = append(problems, fmt.Sprintf("%s uses custom key column(s) [%s] that are excluded via --exclude-column-list; use pk, table, or a custom key without them",
				table.ForOutput(), strings.Join(excludedCols, ", ")))
		}
	}
	if len(problems) > 0 {
		return goerrors.Errorf("the cdc-partition-key persisted when import data started cannot stream these tables:\n  %s\n"+
			"The cdc-partition-key cannot change after import data has started. %s", strings.Join(problems, "\n  "), cdcPartitionKeyChangeHint())
	}
	return nil
}

/*
getCdcPartitioningStrategyPerTable loads the per-table CDC partition strategy for streaming.

When cdcPartitionStrategiesSupported allows strategies, the map is prepared before snapshot via
prepareCdcPartitionKey. Every other import forces PARTITION_BY_TABLE in-memory (not persisted).

TODO: handle upgrade scenario for PG/Oracle pk->table change
*/
func getCdcPartitioningStrategyPerTable(tableNames []sqlname.NameTuple) (*utils.StructMap[sqlname.NameTuple, cdcPartitionKeyOverride], error) {
	tablePartitionKeyMap := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()

	supported, err := cdcPartitionStrategiesSupportedForCurrentImport()
	if err != nil {
		return nil, err
	}
	if !supported {
		for _, t := range tableNames {
			tablePartitionKeyMap.Put(t, cdcPartitionKeyOverride{Strategy: PARTITION_BY_TABLE})
		}
		return tablePartitionKeyMap, nil
	}

	importDataStatus, err := getImportDataStatusRecordForImporterRole()
	if err != nil {
		return nil, fmt.Errorf("error getting cdc partitioning strategy: %w", err)
	}
	if importDataStatus == nil {
		return nil, goerrors.Errorf("import data status record not found")
	}
	if importDataStatus.TableToCDCPartitionKey == nil {
		return nil, goerrors.Errorf("cdc partitioning strategy per table not found in metadb")
	}

	log.Infof("cdc partition key found in metadb: %v, value: %v", metadb.IMPORT_DATA_STATUS_KEY, importDataStatus.TableToCDCPartitionKey)
	for tableName, partitionKey := range importDataStatus.TableToCDCPartitionKey {
		tuple, err := namereg.NameReg.LookupTableName(tableName)
		if err != nil {
			return nil, fmt.Errorf("error looking up table name: %w", err)
		}
		tablePartitionKeyMap.Put(tuple, cdcPartitionKeyOverride{Strategy: partitionKey.Strategy, Columns: partitionKey.Columns})
	}
	for _, t := range tableNames {
		partitionKey, ok := tablePartitionKeyMap.Get(t)
		if !ok {
			return nil, goerrors.Errorf("cdc partitioning strategy not found for table: %s", t.ForKey())
		}
		if partitionKey.Strategy == PARTITION_BY_CUSTOM && len(partitionKey.Columns) == 0 {
			return nil, goerrors.Errorf("cdc custom partition key columns not found for table: %s", t.ForKey())
		}
	}
	return tablePartitionKeyMap, nil
}

// cdcPartitionStrategiesSupported reports whether an import can route CDC events by pk or a custom
// key. Both rely on conflict detection, which needs the full old row in every update and delete
// event, so every other import streams with PARTITION_BY_TABLE.
func cdcPartitionStrategiesSupported(importerRole string, sourceDBType string, migrationTargetDBType string) bool {
	switch importerRole {
	case TARGET_DB_IMPORTER_ROLE:
		// The PostgreSQL connector exports the full old row. Conflict detection does not support Oracle.
		return sourceDBType == POSTGRESQL
	case SOURCE_DB_IMPORTER_ROLE:
		// Fall-back from yb-amp streams with the PostgreSQL connector too. The YugabyteDB connector,
		// used for fall-back from YugabyteDB, exports no old row.
		return migrationTargetDBType == YUGABYTEDB_AMP
	default:
		// import data to source-replica streams from YugabyteDB, and import data file has no CDC.
		return false
	}
}

// cdcPartitionStrategiesSupportedForCurrentImport applies cdcPartitionStrategiesSupported to this
// import. An import data to source started by an older voyager streamed with PARTITION_BY_TABLE and
// recorded no cdc-partition-key, and the strategy cannot change once events are applied, so it keeps table.
func cdcPartitionStrategiesSupportedForCurrentImport() (bool, error) {
	if importerRole != SOURCE_DB_IMPORTER_ROLE {
		return cdcPartitionStrategiesSupported(importerRole, sourceDBType, tconf.TargetDBType), nil
	}
	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		return false, fmt.Errorf("error getting migration status record: %w", err)
	}
	if msr == nil || msr.TargetDBConf == nil {
		return false, goerrors.Errorf("target database config not found in the migration status record")
	}
	if !cdcPartitionStrategiesSupported(importerRole, sourceDBType, msr.TargetDBConf.TargetDBType) {
		return false, nil
	}
	if !msr.ImportDataToSourceStarted {
		return true, nil
	}
	importDataStatus, err := metaDB.GetImportDataToSourceStatusRecord()
	if err != nil {
		return false, err
	}
	return importDataStatus != nil && importDataStatus.CdcPartitioningStrategyConfig != "", nil
}

// cdcPartitionKeyChangeHint is the way out of a rejected cdc-partition-key change. Import data to source
// has no --start-clean: it cannot reapply the changes it already applied to the source.
func cdcPartitionKeyChangeHint() string {
	if importerRole == SOURCE_DB_IMPORTER_ROLE {
		return "Re-run import data to source with the cdc-partition-key, cdc-partition-key-overrides and table list it started with."
	}
	return "Use --start-clean to start a fresh import with the new configuration."
}

func getImportDataStatusRecordForImporterRole() (*metadb.ImportDataStatusRecord, error) {
	if importerRole == SOURCE_DB_IMPORTER_ROLE {
		return metaDB.GetImportDataToSourceStatusRecord()
	}
	return metaDB.GetImportDataStatusRecord()
}

func updateImportDataStatusRecordForImporterRole(updateFn func(*metadb.ImportDataStatusRecord)) error {
	if importerRole == SOURCE_DB_IMPORTER_ROLE {
		return metaDB.UpdateImportDataToSourceStatusRecord(updateFn)
	}
	return metaDB.UpdateImportDataStatusRecord(updateFn)
}

// resolveEffectiveCdcPartitionKeys applies global strategy, then per-table overlays,
func resolveEffectiveCdcPartitionKeys(
	tableNames []sqlname.NameTuple,
	globalKey string,
	overrides *utils.StructMap[sqlname.NameTuple, cdcPartitionKeyOverride],
	exprUKOrExclusionSet *utils.StructMap[sqlname.NameTuple, bool],
	generatedStoredCols *utils.StructMap[sqlname.NameTuple, []GeneratedStoredColumn],
	excludeColumnList *utils.StructMap[sqlname.NameTuple, []string],
	tableToUniqueIndexes *utils.StructMap[sqlname.NameTuple, []tgtdb.UniqueIndex],
) (*utils.StructMap[sqlname.NameTuple, cdcPartitionKeyOverride], error) {
	result := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
	if overrides == nil {
		overrides = utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
	}
	if exprUKOrExclusionSet == nil {
		exprUKOrExclusionSet = utils.NewStructMap[sqlname.NameTuple, bool]()
	}
	if generatedStoredCols == nil {
		generatedStoredCols = utils.NewStructMap[sqlname.NameTuple, []GeneratedStoredColumn]()
	}
	if excludeColumnList == nil {
		excludeColumnList = utils.NewStructMap[sqlname.NameTuple, []string]()
	}
	if tableToUniqueIndexes == nil {
		tableToUniqueIndexes = utils.NewStructMap[sqlname.NameTuple, []tgtdb.UniqueIndex]()
	}

	switch globalKey {
	case "auto":
		for _, t := range tableNames {
			if ok, _ := shouldForceTablePartitioningForTable(t, exprUKOrExclusionSet, generatedStoredCols, excludeColumnList, tableToUniqueIndexes); ok {
				result.Put(t, cdcPartitionKeyOverride{Strategy: PARTITION_BY_TABLE})
			} else {
				result.Put(t, cdcPartitionKeyOverride{Strategy: PARTITION_BY_PK})
			}
		}
	default:
		for _, t := range tableNames {
			result.Put(t, cdcPartitionKeyOverride{Strategy: globalKey})
		}
	}
	err := overrides.IterKV(func(t sqlname.NameTuple, override cdcPartitionKeyOverride) (bool, error) {
		result.Put(t, override)
		return true, nil
	})
	if err != nil {
		return nil, fmt.Errorf("error applying cdc-partition-key-overrides: %w", err)
	}
	return result, nil
}

func tableHasUniqueIndexOnGenerated(generatedStoredCols *utils.StructMap[sqlname.NameTuple, []GeneratedStoredColumn], t sqlname.NameTuple) bool {
	cols, ok := generatedStoredCols.Get(t)
	if !ok {
		return false
	}
	for _, col := range cols {
		if col.InUniqueIndex {
			return true
		}
	}
	return false
}

// Generated cols and override Columns are Unquoted cased names with proper casing
func tableHasGeneratedColumn(generatedStoredCols *utils.StructMap[sqlname.NameTuple, []GeneratedStoredColumn], t sqlname.NameTuple, overrideColumns []string) ([]string, bool) {
	cols, ok := generatedStoredCols.Get(t)
	if !ok {
		return nil, false
	}
	generatedCustomCols := make([]string, 0)
	for _, col := range overrideColumns {
		if lo.ContainsBy(cols, func(c GeneratedStoredColumn) bool {
			return c.Name == col
		}) {
			generatedCustomCols = append(generatedCustomCols, col)
		}
	}
	return generatedCustomCols, len(generatedCustomCols) > 0
}

// customKeyExcludedColumns returns the custom key columns that are excluded, in key order:
// lo.Intersect keeps the order of its second argument, and the recorded excluded set is sorted.
func customKeyExcludedColumns(excludeColumnList *utils.StructMap[sqlname.NameTuple, []string], t sqlname.NameTuple, keyColumns []string) []string {
	excludedCols, _ := excludeColumnList.Get(t)
	return lo.Intersect(excludedCols, keyColumns)
}

// resolveCdcPartitionKeyOverrides looks up override table names in namereg and
// validates each is present in importTableList. Returns a map keyed by NameTuple.
func resolveCdcPartitionKeyOverrides(rawOverrides map[string]cdcPartitionKeyOverride, importTableList []sqlname.NameTuple) (*utils.StructMap[sqlname.NameTuple, cdcPartitionKeyOverride], error) {
	resolved := utils.NewStructMap[sqlname.NameTuple, cdcPartitionKeyOverride]()
	if len(rawOverrides) == 0 {
		return resolved, nil
	}

	tableSpecs := slices.Sorted(maps.Keys(rawOverrides))
	tables, problems := lookupPerTableFlagTables(tableSpecs, namereg.NameReg.LookupTableName)
	for _, tableSpec := range tableSpecs {
		table, ok := tables[tableSpec]
		if !ok {
			continue
		}
		if !slices.ContainsFunc(importTableList, func(t sqlname.NameTuple) bool { return t.Key() == table.Key() }) {
			problems = append(problems, fmt.Sprintf("%s: table is not in the import table list", tableSpec))
			continue
		}
		resolved.Put(table, rawOverrides[tableSpec])
	}
	if len(problems) > 0 {
		return nil, perTableFlagProblemsError(cdcPartitionKeyOverridesFlagName, problems)
	}
	return resolved, nil
}

func needsNonTablePartitionKeyChecks(cdcPartitionKey string, overrides *utils.StructMap[sqlname.NameTuple, cdcPartitionKeyOverride]) (bool, error) {
	// Collect expression-UK/exclusion / generated-stored-column tables whenever we need them for
	// auto resolution or pk/custom validation.
	if cdcPartitionKey != PARTITION_BY_TABLE {
		return true, nil
	}
	var validationsNeeded bool
	err := overrides.IterKV(func(_ sqlname.NameTuple, override cdcPartitionKeyOverride) (bool, error) {
		if override.Strategy != PARTITION_BY_TABLE {
			validationsNeeded = true
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return false, err
	}
	return validationsNeeded, nil
}

// shouldForceTablePartitioningForTable returns whether the table must use PARTITION_BY_TABLE and,
// if so, the reason, worded to follow "because" in an error message.
func shouldForceTablePartitioningForTable(table sqlname.NameTuple, exprUKOrExclusionSet *utils.StructMap[sqlname.NameTuple, bool], generatedStoredCols *utils.StructMap[sqlname.NameTuple, []GeneratedStoredColumn], excludeColumnList *utils.StructMap[sqlname.NameTuple, []string], tableToUniqueIndexes *utils.StructMap[sqlname.NameTuple, []tgtdb.UniqueIndex]) (bool, string) {
	if _, ok := exprUKOrExclusionSet.Get(table); ok {
		return true, "it has an expression-based unique index or an exclusion constraint"
	}
	if tableHasUniqueIndexOnGenerated(generatedStoredCols, table) {
		return true, "it has a unique index on a stored generated column"
	}
	if indexes := uniqueIndexesWithExcludedColumns(table, excludeColumnList, tableToUniqueIndexes); len(indexes) > 0 {
		return true, fmt.Sprintf("its unique index(es) %s contain column(s) excluded via --exclude-column-list", strings.Join(indexes, ", "))
	}
	return false, ""
}

// uniqueIndexesWithExcludedColumns returns each unique index of the table that contains an excluded
// column, formatted as "<index> [<excluded columns>]" and sorted by index name, since the index
// order from GetTableToUniqueIndexesMap's leaf-to-root merge is not stable across runs. For a
// partitioned table the name may be the root's index or any leaf's copy of it.
func uniqueIndexesWithExcludedColumns(table sqlname.NameTuple, excludeColumnList *utils.StructMap[sqlname.NameTuple, []string], tableToUniqueIndexes *utils.StructMap[sqlname.NameTuple, []tgtdb.UniqueIndex]) []string {
	excludedColumns, ok := excludeColumnList.Get(table)
	if !ok {
		return nil
	}
	indexes, ok := tableToUniqueIndexes.Get(table)
	if !ok {
		return nil
	}
	indexes = slices.SortedFunc(slices.Values(indexes), func(a, b tgtdb.UniqueIndex) int {
		return strings.Compare(a.IndexName, b.IndexName)
	})
	var result []string
	for _, index := range indexes {
		indexExcludedColumns := lo.Intersect(excludedColumns, index.Columns)
		if len(indexExcludedColumns) > 0 {
			result = append(result, fmt.Sprintf("%s [%s]", index.IndexName, strings.Join(indexExcludedColumns, ", ")))
		}
	}
	return result
}

// computeAndPersistCdcPartitioningStrategyPerTable resolves global + overrides + the
// table-partitioning rules in shouldForceTablePartitioningForTable and writes TableToCDCPartitionKey to metaDB.
func computeAndPersistCdcPartitioningStrategyPerTable(tableNames []sqlname.NameTuple, importDataStatus *metadb.ImportDataStatusRecord, tableToUniqueIndexes *utils.StructMap[sqlname.NameTuple, []tgtdb.UniqueIndex]) (*utils.StructMap[sqlname.NameTuple, cdcPartitionKeyOverride], error) {
	tableToPartitionKeyOverrideMap, exprUKOrExclusionKeysForStorage, err := computeCdcPartitioningStrategyPerTable(tableNames, true, importDataStatus, tableToUniqueIndexes)
	if err != nil {
		return nil, fmt.Errorf("error computing cdc partitioning strategy per table: %w", err)
	}

	// Combine strategy + custom key columns into the single persisted per-table map.
	metadbMap := make(map[string]metadb.CDCPartitionKey)
	err = tableToPartitionKeyOverrideMap.IterKV(func(key sqlname.NameTuple, override cdcPartitionKeyOverride) (bool, error) {
		metadbMap[key.ForKey()] = metadb.CDCPartitionKey{Strategy: override.Strategy, Columns: override.Columns}
		return true, nil
	})
	if err != nil {
		return nil, fmt.Errorf("error building cdc partition key map: %w", err)
	}

	err = updateImportDataStatusRecordForImporterRole(func(obj *metadb.ImportDataStatusRecord) {
		obj.TableToCDCPartitionKey = metadbMap
		obj.CdcExpressionUniqueIndexTables = exprUKOrExclusionKeysForStorage
	})
	if err != nil {
		return nil, fmt.Errorf("error updating cdc partition key in metadb: %w", err)
	}
	log.Infof("updated cdc partition key in metadb: %v with values: %v", metadb.IMPORT_DATA_STATUS_KEY, metadbMap)
	return tableToPartitionKeyOverrideMap, nil
}

func computeCdcPartitioningStrategyPerTable(tableNames []sqlname.NameTuple, isFirstRun bool, importDataStatus *metadb.ImportDataStatusRecord, tableToUniqueIndexes *utils.StructMap[sqlname.NameTuple, []tgtdb.UniqueIndex]) (*utils.StructMap[sqlname.NameTuple, cdcPartitionKeyOverride], []string, error) {
	rawOverrides, err := parseCdcPartitionKeyOverrides(cdcPartitionKeyOverrides)
	if err != nil {
		return nil, nil, err
	}
	overrides, err := resolveCdcPartitionKeyOverrides(rawOverrides, tableNames)
	if err != nil {
		return nil, nil, err
	}

	excludeColumnList, err := getExportExcludeColumnList()
	if err != nil {
		return nil, nil, err
	}

	exprUKOrExclusionSet, err := getExpressionUniqueOrExclusionIndexTablesIfRequired(tableNames, overrides, cdcPartitionKey, isFirstRun, importDataStatus)
	if err != nil {
		return nil, nil, err
	}
	// Generated stored columns are recomputed from the source-captured metaDB record on every
	// run (not persisted in the import status record), so this is independent of isFirstRun.
	generatedStoredCols, err := getGeneratedStoredColumnsIfRequired(tableNames, overrides, cdcPartitionKey, tableToUniqueIndexes)
	if err != nil {
		return nil, nil, err
	}
	tableToPartitionKeyOverrideMap, err := resolveEffectiveCdcPartitionKeys(tableNames, cdcPartitionKey, overrides, exprUKOrExclusionSet, generatedStoredCols, excludeColumnList, tableToUniqueIndexes)

	if err != nil {
		return nil, nil, err
	}

	err = validateAndFinalizeCDCPartitionKeysPerTable(tableToPartitionKeyOverrideMap, tableNames, exprUKOrExclusionSet, generatedStoredCols, excludeColumnList, tableToUniqueIndexes)
	if err != nil {
		return nil, nil, err
	}

	exprUKOrExclusionKeysForStorage := make([]string, 0, len(exprUKOrExclusionSet.Keys()))
	exprUKOrExclusionKeysForStorage = append(exprUKOrExclusionKeysForStorage, exprUKOrExclusionSet.Keys()...)
	return tableToPartitionKeyOverrideMap, exprUKOrExclusionKeysForStorage, nil
}

// getExportExcludeColumnList returns the columns left out by the exporter whose events this import applies.
func getExportExcludeColumnList() (*utils.StructMap[sqlname.NameTuple, []string], error) {
	excludeColumnList := utils.NewStructMap[sqlname.NameTuple, []string]()
	var exportExcluded map[string][]string
	var err error
	switch importerRole {
	case TARGET_DB_IMPORTER_ROLE:
		exportExcluded, err = getSourceExporterExcludedColumns(metaDB)
	case SOURCE_DB_IMPORTER_ROLE:
		exportExcluded, err = waitForTargetExporterExcludedColumns(metaDB, targetExporterExcludedColumnsPollInterval, targetExporterExcludedColumnsTimeout)
	default:
		return excludeColumnList, nil
	}
	if err != nil {
		return nil, err
	}
	for table, columns := range exportExcluded {
		tuple, err := namereg.NameReg.LookupTableName(table)
		if err != nil {
			return nil, fmt.Errorf("lookup table %s of the excluded columns: %w", table, err)
		}
		excludeColumnList.Put(tuple, columns)
	}
	return excludeColumnList, nil
}

const (
	targetExporterExcludedColumnsPollInterval = 2 * time.Second
	targetExporterExcludedColumnsTimeout      = 5 * time.Minute
)

// waitForTargetExporterExcludedColumns waits for export data from target to record its excluded columns.
// Unlike import data to target, which waits for ExportDataDone, import data to source starts first, and that
// exporter starts only once import data to target has processed cutover, so the timeout counts from then.
// Nil means not recorded yet: an exporter that excludes nothing records an empty map.
func waitForTargetExporterExcludedColumns(mdb *metadb.MetaDB, pollInterval time.Duration, timeout time.Duration) (map[string][]string, error) {
	waitingMessagePrinted := false
	var waitedSinceCutoverProcessed time.Duration
	for {
		excluded, err := getTargetExporterExcludedColumns(mdb)
		if err != nil {
			return nil, err
		}
		if excluded != nil {
			if waitingMessagePrinted {
				log.Infof("export data from target recorded its excluded columns: %v", excluded)
			}
			return excluded, nil
		}
		msr, err := mdb.GetMigrationStatusRecord()
		if err != nil {
			return nil, fmt.Errorf("get migration status record: %w", err)
		}
		if msr == nil {
			return nil, goerrors.Errorf("migration status record not found")
		}
		if msr.ExportFromTargetFallBackStarted {
			return nil, goerrors.Errorf("export data from target started streaming without recording its excluded columns")
		}
		if msr.CutoverProcessedByTargetImporter {
			if waitedSinceCutoverProcessed > timeout {
				return nil, goerrors.Errorf("timeout waiting for export data from target to record its excluded columns. " +
					"Ensure 'export data from target' is running, then re-run this command.")
			}
			waitedSinceCutoverProcessed += pollInterval
		}
		if !waitingMessagePrinted {
			utils.PrintAndLogf("Waiting for export data from target to start...")
			waitingMessagePrinted = true
		}
		time.Sleep(pollInterval)
	}
}

func getExpressionUniqueOrExclusionIndexTablesIfRequired(tableNames []sqlname.NameTuple, overrides *utils.StructMap[sqlname.NameTuple, cdcPartitionKeyOverride], cdcPartitionKey string, isFirstRun bool, importDataStatus *metadb.ImportDataStatusRecord) (*utils.StructMap[sqlname.NameTuple, bool], error) {
	// Always return a non-nil map: callers call exprUKOrExclusionSet.Keys()/pass it to
	// resolveEffectiveCdcPartitionKeys, and a nil *StructMap panics on Keys().
	exprUKOrExclusionSet := utils.NewStructMap[sqlname.NameTuple, bool]()

	needsExprUKCheck, err := needsNonTablePartitionKeyChecks(cdcPartitionKey, overrides)
	if err != nil {
		return nil, err
	}
	if !needsExprUKCheck {
		return exprUKOrExclusionSet, nil
	}

	var expressionUniqueOrExclusionTables []sqlname.NameTuple
	if isFirstRun {
		// First run: query the target DB for the authoritative set of expression-UK/exclusion tables.
		expressionUniqueOrExclusionTables, err = getExpressionUniqueOrExclusionIndexTables(tableNames)
		if err != nil {
			return nil, fmt.Errorf("error getting expression unique or exclusion index tables: %w", err)
		}
	} else {
		// Resume: reuse the set captured on the first run (persisted in metaDB) so we do not
		// re-query the target DB.
		if importDataStatus == nil {
			return nil, goerrors.Errorf("import data status record not found")
		}
		if importDataStatus.CdcExpressionUniqueIndexTables == nil {
			return nil, goerrors.Errorf("cdc expression unique or exclusion index tables not found in import data status record")
		}
		for _, key := range importDataStatus.CdcExpressionUniqueIndexTables {
			tuple, err := namereg.NameReg.LookupTableName(key)
			if err != nil {
				return nil, fmt.Errorf("error looking up expression-unique-or-exclusion-index table %q: %w", key, err)
			}
			expressionUniqueOrExclusionTables = append(expressionUniqueOrExclusionTables, tuple)
		}
	}

	for _, t := range expressionUniqueOrExclusionTables {
		exprUKOrExclusionSet.Put(t, true)
	}
	return exprUKOrExclusionSet, nil
}

// getGeneratedStoredColumnsIfRequired resolves the per-table STORED generated columns needed
// for the CDC partitioning decision. It is intentionally NOT persisted in the import status
// record: it is recomputed from the source-captured metaDB record (+ target UK/PK) on every
// run (first run and resume alike) via getGeneratedStoredColumnsHybrid.
func getGeneratedStoredColumnsIfRequired(tableNames []sqlname.NameTuple, overrides *utils.StructMap[sqlname.NameTuple, cdcPartitionKeyOverride], cdcPartitionKey string, tableToUniqueIndexes *utils.StructMap[sqlname.NameTuple, []tgtdb.UniqueIndex]) (*utils.StructMap[sqlname.NameTuple, []GeneratedStoredColumn], error) {
	needsCheck, err := needsNonTablePartitionKeyChecks(cdcPartitionKey, overrides)
	if err != nil {
		return nil, err
	}
	if !needsCheck {
		return utils.NewStructMap[sqlname.NameTuple, []GeneratedStoredColumn](), nil
	}
	return getGeneratedStoredColumnsHybrid(tableNames, tableToUniqueIndexes)
}

// validateCdcPartitioningStrategyUnchanged re-resolves the effective per-table CDC
// partitioning strategy from the current flags and fails if it differs from the map
// persisted on the first run. It reuses the expression-UK/exclusion and generated-stored-column
// tables captured on the first run (treating a missing generated-stored set as empty for
// older records) so resume never silently applies a changed cdc-partition-key /
// cdc-partition-key-overrides.
func validateCdcPartitioningStrategyUnchanged(tableNames []sqlname.NameTuple, importDataStatus *metadb.ImportDataStatusRecord, tableToUniqueIndexes *utils.StructMap[sqlname.NameTuple, []tgtdb.UniqueIndex]) error {

	cdcPartitionKeyOverridesStored := importDataStatus.CdcPartitionKeyOverridesConfig
	if cdcPartitionKeyOverridesStored == cdcPartitionKeyOverrides {
		//No changes in the overrides so we can continue
		return nil
	}

	resolvedTableToPartitionKeyOverrideMap, _, err := computeCdcPartitioningStrategyPerTable(tableNames, false, importDataStatus, tableToUniqueIndexes)
	if err != nil {
		return fmt.Errorf("error computing cdc partitioning strategy per table: %w", err)
	}
	return diffCdcPartitioningStrategy(resolvedTableToPartitionKeyOverrideMap, importDataStatus.TableToCDCPartitionKey)
}

// diffCdcPartitioningStrategy compares a freshly-resolved per-table strategy map against
// the one persisted on the first run and returns an actionable error listing the tables
// whose effective strategy changed.
//
// For PARTITION_BY_CUSTOM tables the strategy string ("custom") stays the same even when
// the routing columns change, so the custom key column lists are compared explicitly.
// Column order is significant because hashEvent hashes the values in that order, so a
// reordering is treated as a change. resolvedCustomColumns are the resolved custom key
// columns; stored is the persisted per-table CDC partition key (strategy + columns).
func diffCdcPartitioningStrategy(
	resolved *utils.StructMap[sqlname.NameTuple, cdcPartitionKeyOverride],
	stored map[string]metadb.CDCPartitionKey,
) error {
	var changed []string
	var missingInStored []string
	err := resolved.IterKV(func(t sqlname.NameTuple, override cdcPartitionKeyOverride) (bool, error) {
		storedPartitionKey, ok := stored[t.ForKey()]
		if !ok {
			missingInStored = append(missingInStored, t.ForKey())
		} else if storedPartitionKey.Strategy != override.Strategy {
			changed = append(changed, fmt.Sprintf("%s (persisted: %q, new: %q)", t.ForOutput(), storedPartitionKey.Strategy, override.Strategy))
			return true, nil
		}
		// Strategy is unchanged. For a custom key the strategy string alone cannot capture
		// a change in the routing columns, so compare the column lists (order-sensitive).
		if override.Strategy == PARTITION_BY_CUSTOM {
			var newColumns []string
			if override.Columns != nil {
				newColumns = override.Columns
			}
			oldColumns := storedPartitionKey.Columns
			if !slices.Equal(oldColumns, newColumns) {
				changed = append(changed, fmt.Sprintf("%s (persisted custom key columns: %v, new: %v)", t.ForOutput(), oldColumns, newColumns))
			}
		}
		return true, nil
	})
	if err != nil {
		return err
	}
	var missingInResolved []string
	storedTables := lo.Keys(stored)
	for _, storedTable := range storedTables {
		tuple, err := namereg.NameReg.LookupTableName(storedTable)
		if err != nil {
			return fmt.Errorf("error looking up table name: %w", err)
		}
		if _, ok := resolved.Get(tuple); !ok {
			missingInResolved = append(missingInResolved, storedTable)
		}
	}
	errorMsg := ""
	if len(missingInStored) > 0 {
		sort.Strings(missingInStored)
		errorMsg += fmt.Sprintf("cdc-partition-key-overrides: table %s is in the current import table list but was not part of the original import. %s\n", strings.Join(missingInStored, ", "), cdcPartitionKeyChangeHint())
	}
	if len(missingInResolved) > 0 {
		sort.Strings(missingInResolved)
		errorMsg += fmt.Sprintf("cdc-partition-key-overrides: table %s was part of the original import but is missing from the current import table list. %s\n", strings.Join(missingInResolved, ", "), cdcPartitionKeyChangeHint())
	}
	if len(changed) > 0 {
		sort.Strings(changed)
		errorMsg += fmt.Sprintf("changing cdc-partition-key / cdc-partition-key-overrides is not allowed after the import data has started; effective strategy changed for: %s.\n%s", strings.Join(changed, "; "), cdcPartitionKeyChangeHint())
	}
	if errorMsg != "" {
		return goerrors.Errorf("change in cdc-partition-key-overrides in between runs detected: %s", errorMsg)
	}
	return nil
}

func getExpressionUniqueOrExclusionIndexTables(tableNames []sqlname.NameTuple) ([]sqlname.NameTuple, error) {
	//returns a list of catalog table names, in case partitions it return catalog leaf partitions names and root table names
	expressionUniqueOrExclusionTables, err := tdb.GetTablesHavingExpressionUniqueOrExclusionIndexes(tableNames, true)
	if err != nil {
		return nil, fmt.Errorf("error getting tables having expression unique indexes or exclusion constraints: %w", err)
	}

	return expressionUniqueOrExclusionTables, nil
}

// getGeneratedStoredColumnsHybrid resolves per-table STORED generated columns for the CDC
// partitioning decision using the hybrid model:
//   - which columns are generated: authoritative SOURCE facts captured at export
//     (metaDB export_data_source_db_exporter_status; generated column values are absent from
//     the change events), and
//   - which of those columns participate in a unique index (so a collision would throw 23505
//     under pk/custom routing): the TARGET catalog (the same UK set conflict detection uses,
//     GetTableToUniqueIndexesMap).
//
// InUniqueIndex is set when a source-generated column is in that target unique-index set.
//
// NOTE: the primary key is intentionally NOT considered here. A primary key that includes a
// STORED generated column is a broader, unsupported case for live migration (the event's
// routing key itself is missing the generated value), which must be handled separately - not
// papered over by forcing PARTITION_BY_TABLE. See the caveat documented at the capture site
// (captureSourceGeneratedStoredColumns in exportData.go).
//
// If the source capture is absent (export written by an older voyager, or capture not yet
// persisted).
func getGeneratedStoredColumnsHybrid(tableNames []sqlname.NameTuple, tableToUniqueIndexes *utils.StructMap[sqlname.NameTuple, []tgtdb.UniqueIndex]) (*utils.StructMap[sqlname.NameTuple, []GeneratedStoredColumn], error) {
	result := utils.NewStructMap[sqlname.NameTuple, []GeneratedStoredColumn]()

	exportStatus, err := metaDB.GetExportDataSourceDBExporterStatusRecord()
	if err != nil {
		return nil, fmt.Errorf("error getting export data source db exporter status record: %w", err)
	}
	if exportStatus == nil {
		// Export dir written by a voyager that predates source capture: we cannot know the
		// generated columns. Resolve to empty (no forced table) — or fail/force-table if
		// under-protection is unacceptable.
		log.Warnf("source generated stored columns not captured at export (older voyager export dir); generated-column guardrails are skipped")
		return result, nil
	}

	// Restrict to the tables that actually have source generated columns. When none do
	// (the common case), skip the target UK/PK queries entirely.
	tablesWithGeneratedCols := lo.Filter(tableNames, func(t sqlname.NameTuple, _ int) bool {
		return len(exportStatus.TableToGeneratedStoredColumns[t.ForKey()]) > 0
	})
	if len(tablesWithGeneratedCols) == 0 {
		return result, nil
	}

	for _, t := range tablesWithGeneratedCols {
		sourceGenCols := exportStatus.TableToGeneratedStoredColumns[t.ForKey()]

		// Columns whose collision matters for routing/conflict detection: the target's
		// unique-index columns (the primary key is excluded from this set and is handled
		// separately - see the function-level NOTE and captureSourceGeneratedStoredColumns).
		hasUniqueIndexOnTarget := make(map[string]bool)
		if uniqueIndexes, ok := tableToUniqueIndexes.Get(t); ok {
			for _, idx := range uniqueIndexes {
				for _, col := range idx.Columns {
					hasUniqueIndexOnTarget[col] = true
				}
			}
		}

		cols := buildGeneratedStoredColumns(sourceGenCols, hasUniqueIndexOnTarget)
		result.Put(t, cols)
		log.Infof("table %s: source generated columns %v resolved to %v (target unique-index protected set)", t.ForOutput(), sourceGenCols, cols)
	}
	return result, nil
}

// buildGeneratedStoredColumns marks each source-generated column with whether it is
// "protected" on the target (a member of hasUniqueIndexOnTarget). A protected generated
// column forces PARTITION_BY_TABLE; a non-protected one is still tracked so a custom key
// naming it can be rejected.
func buildGeneratedStoredColumns(sourceGenCols []string, hasUniqueIndexOnTarget map[string]bool) []GeneratedStoredColumn {
	cols := make([]GeneratedStoredColumn, 0, len(sourceGenCols))
	for _, name := range sourceGenCols {
		cols = append(cols, GeneratedStoredColumn{
			Name:          name,
			InUniqueIndex: hasUniqueIndexOnTarget[name],
		})
	}
	return cols
}

type GeneratedStoredColumn struct {
	Name          string
	InUniqueIndex bool
}

// validateAndFinalizeCDCPartitionKeysPerTable runs the import-start guardrails for tables routed by
// pk or a custom partition key (see cdc_partition_key_followups.md, Follow-up 1):
//   - rejects pk/custom on a table that shouldForceTablePartitioningForTable requires to use table.
//   - hard-fail if any custom key column does not exist on the table, so misconfiguration is
//     caught up front instead of erroring per-event in hashEvent.
//   - rejects custom key columns that are stored generated columns or excluded columns.
//   - mutates the tableToPartitionKeyOverrideMap to include the finalized custom key column casing
//
// It queries the target DB, so callers should only invoke it on the first import (not resume).
// (Primary-key existence for custom-key tables is validated separately in
// validatePrimaryKeysForConflictDetection, which fetches the PK columns for the whole import
// table list once in importData.)
func validateAndFinalizeCDCPartitionKeysPerTable(tableToPartitionKeyOverrideMap *utils.StructMap[sqlname.NameTuple, cdcPartitionKeyOverride], tableNames []sqlname.NameTuple, exprUKOrExclusionSet *utils.StructMap[sqlname.NameTuple, bool], generatedStoredCols *utils.StructMap[sqlname.NameTuple, []GeneratedStoredColumn], excludeColumnList *utils.StructMap[sqlname.NameTuple, []string], tableToUniqueIndexes *utils.StructMap[sqlname.NameTuple, []tgtdb.UniqueIndex]) error {
	var customTables []sqlname.NameTuple
	err := tableToPartitionKeyOverrideMap.IterKV(func(t sqlname.NameTuple, override cdcPartitionKeyOverride) (bool, error) {
		if override.Strategy == PARTITION_BY_CUSTOM {
			customTables = append(customTables, t)
		}
		return true, nil
	})
	if err != nil {
		return err
	}
	slices.SortFunc(customTables, func(a, b sqlname.NameTuple) int { return strings.Compare(a.ForOutput(), b.ForOutput()) })
	var problems []string
	for _, t := range customTables {
		override, _ := tableToPartitionKeyOverrideMap.Get(t)
		tableColumns, err := tdb.GetListOfTableAttributes(t)
		if err != nil {
			return fmt.Errorf("error getting columns of table %s for custom cdc-partition-key validation: %w", t.ForOutput(), err)
		}
		overrideColumns, columnProblems, err := resolveTableColumns(tconf.TargetDBType, t, override.Columns, tableColumns)
		if err != nil {
			return err
		}
		if len(columnProblems) > 0 {
			problems = append(problems, columnProblems...)
			continue
		}
		override.Columns = overrideColumns
		tableToPartitionKeyOverrideMap.Put(t, override)
	}
	if len(problems) > 0 {
		return perTableFlagProblemsError(cdcPartitionKeyOverridesFlagName, problems)
	}

	//once we have finalized the custom key column casing, now we can do the validation where custom/partition keys can't be used
	for _, t := range tableNames {
		override, _ := tableToPartitionKeyOverrideMap.Get(t)
		if override.Strategy == PARTITION_BY_TABLE {
			continue
		}

		if ok, reason := shouldForceTablePartitioningForTable(t, exprUKOrExclusionSet, generatedStoredCols, excludeColumnList, tableToUniqueIndexes); ok {
			return goerrors.Errorf("cdc-partition-key %s is not allowed for table %s because %s; use table (via --cdc-partition-key or --cdc-partition-key-overrides)", override.Strategy, t.ForOutput(), reason)
		}
		if override.Strategy == PARTITION_BY_CUSTOM {
			//For CUSTOM, we need to also check if the custom key column(s) are a stored generated column(s)
			//and if so, we need to reject the strategy
			cols, ok := tableHasGeneratedColumn(generatedStoredCols, t, override.Columns)
			if ok {
				return goerrors.Errorf("cdc-partition-key %s is not allowed for table %s because custom key column(s) - [%s] are a stored generated column(s); use table (via --cdc-partition-key or --cdc-partition-key-overrides)", override.Strategy, t.ForOutput(), strings.Join(cols, ", "))
			}
			if excludedCols := customKeyExcludedColumns(excludeColumnList, t, override.Columns); len(excludedCols) > 0 {
				return goerrors.Errorf("cdc-partition-key %s is not allowed for table %s because custom key column(s) - [%s] are excluded columns; use table (via --cdc-partition-key or --cdc-partition-key-overrides)", override.Strategy, t.ForOutput(), strings.Join(excludedCols, ", "))
			}
		}

	}
	return nil
}
