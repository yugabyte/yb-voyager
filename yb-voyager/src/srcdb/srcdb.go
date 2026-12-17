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
package srcdb

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils/sqlname"
)

// LogicalReplicationSlotManager creates and drops a logical replication slot together with its publication.
// Creation keeps an existing slot and publication so that a restarted exporter resumes from them;
// on drop, an empty name skips that object.
type LogicalReplicationSlotManager interface {
	CreateOrGetReplicationSlotAndPublication(replicationSlotName string, publicationName string, tableList []sqlname.NameTuple) error
	DropReplicationSlotAndPublication(replicationSlotName string, publicationName string) error
}

type SourceDB interface {
	Connect() error
	Disconnect()
	GetConnectionUriWithoutPassword() string
	GetTableRowCount(tableName sqlname.NameTuple) (int64, error)
	GetTableApproxRowCount(tableName sqlname.NameTuple) int64
	GetVersion() string
	FetchDBID() error
	// FetchTLSCertDomainName sets source.TLSCertDomain (callhome only) to the instance-qualified
	// domain from the TLS certificate the server presented, or leaves it empty when there is none.
	FetchTLSCertDomainName() error
	FetchSchemaOids() error
	GetAllSchemaNamesIdentifiers() ([]sqlname.Identifier, error)
	GetAllTableNames() []*sqlname.SourceName
	GetAllTableNamesRaw(schemaName string) ([]string, error)
	GetAllSequencesRaw(schemaName string) ([]string, error)
	ExportSchema(exportDir string, schemaDir string)
	GetIndexesInfo() []utils.IndexInfo
	ExportData(ctx context.Context, exportDir string, tableList []sqlname.NameTuple, quitChan chan bool, exportDataStart chan bool, exportSuccessChan chan bool, tablesColumnList *utils.StructMap[sqlname.NameTuple, []string], snapshotName string)
	ExportDataPostProcessing(exportDir string, tablesProgressMetadata map[string]*utils.TableProgressMetadata)
	GetCharset() (string, error)
	FilterUnsupportedTables(migrationUUID uuid.UUID, tableList []sqlname.NameTuple, useDebezium bool) ([]sqlname.NameTuple, []sqlname.NameTuple)
	FilterEmptyTables(tableList []sqlname.NameTuple) ([]sqlname.NameTuple, []sqlname.NameTuple)
	GetColumnsWithSupportedTypes(tableList []sqlname.NameTuple, useDebezium bool, isStreamingEnabled bool) (*utils.StructMap[sqlname.NameTuple, []string], *utils.StructMap[sqlname.NameTuple, []string], error)
	// Only for PostgreSQL and YugabyteDB, whose live migration exports apply --exclude-column-list.
	GetTableToColumns(tableList []sqlname.NameTuple) (*utils.StructMap[sqlname.NameTuple, []string], error)
	// GetTypeToOid maps each of typeNames to the OID of the built-in or extension type with that name,
	// leaving out types that do not exist. Only PostgreSQL and YugabyteDB implement it.
	GetTypeToOid(typeNames []string) (map[string]int, error)
	ParentTableOfPartition(table sqlname.NameTuple) string
	GetColumnToSequenceMap(tableList []sqlname.NameTuple) map[string]string
	GetSequencesLastValues(sequencesList []sqlname.NameTuple) (*utils.StructMap[sqlname.ObjectName, int64], error)
	GetServers() []string
	GetPartitions(table sqlname.NameTuple) []string
	ClearMigrationState(migrationUUID uuid.UUID, exportDir string) error
	GetNonPKTables() ([]string, error)
	GetPrimaryKeyColumns(tables []sqlname.NameTuple) (*utils.StructMap[sqlname.NameTuple, []string], error)
	// GetGeneratedStoredColumns returns, per table, the names of its STORED generated
	// columns on the source. Used during live migration to decide the CDC partitioning
	// strategy: a table whose unique index / primary key covers a generated column must be
	// PARTITION_BY_TABLE, because generated column values are absent from the change events.
	GetGeneratedStoredColumns(tableList []sqlname.NameTuple) (*utils.StructMap[sqlname.NameTuple, []string], error)
	GetDatabaseSize() (int64, error)
	CheckSourceDBVersion(exportType string) error
	GetMissingExportSchemaPermissions(queryTableList string) ([]string, error)
	GetMissingExportDataPermissions(exportType string, finalTableList []sqlname.NameTuple) ([]string, bool, error)
	GetMissingAssessMigrationPermissions() ([]string, error)
	CheckIfReplicationSlotsAreAvailable() (isAvailable bool, usedCount int, maxCount int, err error)
	GetSchemasMissingUsagePermissions() ([]string, error)
	GetTablesHavingUniqueAndPKDeferrableConstraint(tableList []sqlname.NameTuple) ([]sqlname.NameTuple, error)
	GetTablesInvolvedInInheritance(tableList []sqlname.NameTuple) ([]sqlname.NameTuple, error)
	Query(query string) (*sql.Rows, error)
	QueryRow(query string) *sql.Row
}

func newSourceDB(source *Source) SourceDB {
	switch source.DBType {
	case "postgresql":
		return newPostgreSQL(source)
	case "yugabytedb":
		return newYugabyteDB(source)
	case "yugabytedb-amp":
		return newYugabyteDBAmp(source)
	case "mysql":
		return newMySQL(source)
	case "oracle":
		return newOracle(source)
	default:
		panic(fmt.Sprintf("unknown source database type %q", source.DBType))
	}
}

func IsTableEmpty(db *sql.DB, query string) bool {
	var rowsExist int
	err := db.QueryRow(query).Scan(&rowsExist)
	if err == sql.ErrNoRows {
		return true
	}
	if err != nil {
		utils.ErrExit("Failed to query: %q to check table is empty: %w", query, err)
	}
	return false
}

func checkReplicationSlotsForPGAndYB(db *sql.DB) (isAvailable bool, usedCount int, maxCount int, err error) {
	query := "SHOW max_replication_slots;"
	err = db.QueryRow(query).Scan(&maxCount)
	if err != nil {
		return false, 0, 0, fmt.Errorf("failed to query max replication slots: %w", err)
	}

	query = "SELECT COUNT(*) AS current_replication_slots FROM pg_replication_slots;"
	err = db.QueryRow(query).Scan(&usedCount)
	if err != nil {
		return false, 0, 0, fmt.Errorf("failed to query current replication slots: %w", err)
	}

	if usedCount >= maxCount {
		return false, usedCount, maxCount, nil
	}

	return true, usedCount, maxCount, nil
}
