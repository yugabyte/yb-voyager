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
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/fatih/color"
	goerrors "github.com/go-errors/errors"
	"github.com/gosuri/uilive"
	"github.com/magiconair/properties"
	"github.com/samber/lo"
	log "github.com/sirupsen/logrus"
	"golang.org/x/exp/slices"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/config"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/datafile"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/dbzm"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/errs"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/metadb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/metrics"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/namereg"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/srcdb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils/sqlname"
)

var ybCDCClient *dbzm.YugabyteDBCDCClient
var totalEventCount, totalEventCountRun, throughputInLast3Min, throughputInLast10Min int64

func prepareDebeziumConfig(partitionsToRootTableMap map[string]string, tableList []sqlname.NameTuple, tablesColumnList *utils.StructMap[sqlname.NameTuple, []string], leafPartitions *utils.StructMap[sqlname.NameTuple, []sqlname.NameTuple]) (*dbzm.Config, map[string]int64, error) {
	runId = time.Now().String()
	absExportDir, err := filepath.Abs(exportDir)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get absolute path for export dir: %w", err)
	}

	var snapshotMode string
	switch exportType {
	case SNAPSHOT_AND_CHANGES:
		snapshotMode = "initial"
	case CHANGES_ONLY:
		snapshotMode = "never"
	case SNAPSHOT_ONLY:
		snapshotMode = "initial_only"
	default:
		return nil, nil, goerrors.Errorf("invalid export type %s", exportType)
	}
	tableNameToApproxRowCountMap := getTableNameToApproxRowCountMap(tableList)

	var dbzmTableList, dbzmColumnList []string
	for _, table := range tableList {
		_, ok := leafPartitions.Get(table)
		if ok {
			//In case of debezium offline migration of PG, tablelist should not have root and leaf both so not adding root table in table list
			continue
		}
		dbzmTableList = append(dbzmTableList, table.AsQualifiedCatalogName())
	}
	if exporterRole == SOURCE_DB_EXPORTER_ROLE {
		err = storeTableListInMSR(tableList)
		if err != nil {
			utils.ErrExit("error while storing the table-list in msr: %w", err)
		}
	}

	// column-list assembly for the Debezium config; the callback never returns an error
	_ = tablesColumnList.IterKV(func(k sqlname.NameTuple, v []string) (bool, error) {
		for _, column := range v {
			columnName := fmt.Sprintf("%s.%s", k.AsQualifiedCatalogName(), column)
			if column == "*" {
				dbzmColumnList = append(dbzmColumnList, columnName) //for all columns <schema>.<table>.*
				break
			}
			dbzmColumnList = append(dbzmColumnList, columnName) // if column is PK, then data for it will come from debezium
		}
		return true, nil
	})
	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get migration status record: %w", err)
	}
	colToSeqMap, err := fetchOrRetrieveColToSeqMap(msr, tableList)
	if err != nil {
		return nil, nil, fmt.Errorf("error fetching or retrieving the column to sequence mapping: %w", err)
	}
	columnSequenceMapping, err := getColumnToSequenceMapping(colToSeqMap)
	if err != nil {
		return nil, nil, goerrors.Errorf("getting column to sequence mapping %w", err)
	}

	debeziumSSLKey, err := prepareSSLParamsForDebezium(absExportDir)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to prepare ssl params for debezium: %w", err)
	}

	tableRenameMapping := strings.Join(lo.MapToSlice(partitionsToRootTableMap, func(k, v string) string {
		return fmt.Sprintf("%s:%s", k, v)
	}), ",")

	partitionToRootMapping := strings.Join(lo.MapToSlice(partitionsToRootTableMap, func(k, v string) string {
		return fmt.Sprintf("%s:%s", k, v)
	}), ",")

	dbzmLogLevel := config.LogLevel
	if config.IsLogLevelErrorOrAbove() {
		// dbzm does not support fatal/panic log levels
		dbzmLogLevel = config.ERROR
	}
	// Read before the local `config` variable below shadows the config package.
	dbzmLogMaxSizeMB, dbzmLogMaxBackups := config.LogMaxSizeMB, config.LogMaxBackups
	config := &dbzm.Config{
		LogLevel:           dbzmLogLevel,
		LogMaxSizeMB:       dbzmLogMaxSizeMB,
		LogMaxBackups:      dbzmLogMaxBackups,
		MigrationUUID:      migrationUUID,
		RunId:              runId,
		SourceDBType:       source.DBType,
		ExporterRole:       exporterRole,
		ExportDir:          absExportDir,
		MetadataDBPath:     metadb.GetMetaDBPath(absExportDir),
		UseYBgRPCConnector: msr.UseYBgRPCConnector,
		Host:               source.Host,
		Port:               source.Port,
		Username:           source.User,
		Password:           source.Password,

		DatabaseName:           source.DBName,
		SchemaNames:            sqlname.JoinIdentifiersUnquoted(source.Schemas, "|"),
		TableList:              dbzmTableList,
		ColumnList:             dbzmColumnList,
		ColumnSequenceMapping:  columnSequenceMapping,
		TableRenameMapping:     tableRenameMapping,
		PartitionToRootMapping: partitionToRootMapping,

		SSLMode:               source.SSLMode,
		SSLCertPath:           source.SSLCertPath,
		SSLKey:                debeziumSSLKey,
		SSLRootCert:           source.SSLRootCert,
		SSLKeyStore:           source.SSLKeyStore,
		SSLKeyStorePassword:   source.SSLKeyStorePassword,
		SSLTrustStore:         source.SSLTrustStore,
		SSLTrustStorePassword: source.SSLTrustStorePassword,
		SnapshotMode:          snapshotMode,
		TransactionOrdering:   transactionOrdering,
	}
	config.StringifyTypeOids, err = getStringifyTypeOids()
	if err != nil {
		return nil, nil, err
	}
	if source.DBType == ORACLE {
		jdbcConnectionStringPrefix := "jdbc:oracle:thin:@"
		if source.IsOracleCDBSetup() {
			// uri = cdb uri
			connectionString := srcdb.GetOracleConnectionString(source.Host, source.Port, source.CDBName, source.CDBSid, source.CDBTNSAlias)
			config.Uri = fmt.Sprintf("%s%s", jdbcConnectionStringPrefix, connectionString)
			config.PDBName = source.DBName
		} else {
			connectionString := srcdb.GetOracleConnectionString(source.Host, source.Port, source.DBName, source.DBSid, source.TNSAlias)
			config.Uri = fmt.Sprintf("%s%s", jdbcConnectionStringPrefix, connectionString)
		}

		config.TNSAdmin, err = source.GetTNSAdmin()
		if err != nil {
			return nil, nil, fmt.Errorf("failed to get tns admin: %w", err)
		}
		config.OracleJDBCWalletLocationSet, err = isOracleJDBCWalletLocationSet(source)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to determine if Oracle JDBC wallet location is set: %w", err)
		}
	} else if isTargetDBExporter(exporterRole) {
		if !msr.UseYBgRPCConnector {
			err = createYBReplicationSlotAndPublication(tableList, leafPartitions)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to create yb replication slot and publication: %w", err)
			}

			msr, err := metaDB.GetMigrationStatusRecord()
			if err != nil {
				return nil, nil, fmt.Errorf("failed to get migration status record: %w", err)
			}

			config.ReplicationSlotName = msr.YBReplicationSlotName
			config.PublicationName = msr.YBPublicationName
		} else {
			err = generateOrGetStreamIDForYugabyteCDCClient(config)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to generate or get stream id for yugabyte CDC client: %w", err)
			}
		}
	}

	return config, tableNameToApproxRowCountMap, nil
}

// getStringifyTypeOids looks up the types the exporter's converter must stringify. The converter
// matches a column by the OID at the root of its domain chain, which is the only way to recognise a
// domain over one of these types, and extension types like hstore have a different OID per database.
func getStringifyTypeOids() (map[string]int, error) {
	if source.DBType != POSTGRESQL && source.DBType != YUGABYTEDB {
		return nil, nil
	}
	typeNames := append(slices.Clone(dbzm.StringifiedBuiltInTypeNames), dbzm.StringifiedExtensionTypeNames...)
	typeToOid, err := source.DB().GetTypeToOid(typeNames)
	if err != nil {
		return nil, fmt.Errorf("getting the oids of types to stringify: %w", err)
	}

	for _, builtInType := range dbzm.StringifiedBuiltInTypeNames {
		if _, ok := typeToOid[builtInType]; !ok {
			return nil, goerrors.Errorf("built-in type %q not found in the %s database", builtInType, source.DBType)
		}
	}
	return typeToOid, nil
}

func generateOrGetStreamIDForYugabyteCDCClient(config *dbzm.Config) error {
	if exportType == CHANGES_ONLY {
		ybServers := source.DB().GetServers()
		masterPort := "7100"
		if os.Getenv("YB_MASTER_PORT") != "" {
			masterPort = os.Getenv("YB_MASTER_PORT")
		}
		ybServers = lo.Map(ybServers, (func(s string, _ int) string {
			return fmt.Sprintf("%s:%s", s, masterPort)
		}),
		)
		ybCDCClient = dbzm.NewYugabyteDBCDCClient(exportDir, strings.Join(ybServers, ","), config.SSLRootCert, config.DatabaseName, config.TableList[0], metaDB)
		err := ybCDCClient.Init()
		if err != nil {
			return fmt.Errorf("failed to initialize YugabyteDB CDC client: %w", err)
		}
		config.YBMasterNodes, err = ybCDCClient.ListMastersNodes()
		if err != nil {
			return fmt.Errorf("failed to list master nodes: %w", err)
		}
		if startClean {
			err = ybCDCClient.DeleteStreamID()
			if err != nil {
				return fmt.Errorf("failed to delete stream id: %w", err)
			}
			config.YBStreamID, err = ybCDCClient.GenerateAndStoreStreamID()
			if err != nil {
				return fmt.Errorf("failed to generate stream id: %w", err)
			}
			utils.PrintAndLogf("Generated new YugabyteDB CDC stream-id: %s", config.YBStreamID)
		} else {
			config.YBStreamID, err = ybCDCClient.GetStreamID()
			if err != nil {
				return fmt.Errorf("failed to get stream id: %w", err)
			}
		}
	}
	return nil
}

func fetchOrRetrieveColToSeqMap(msr *metadb.MigrationStatusRecord, tableList []sqlname.NameTuple) (map[string]string, error) {
	var storedColToSeqMap map[string]string
	//fetching the stored one in the MSR
	switch exporterRole {
	case SOURCE_DB_EXPORTER_ROLE:
		storedColToSeqMap = msr.SourceColumnToSequenceMapping
	case TARGET_DB_EXPORTER_FB_ROLE, TARGET_DB_EXPORTER_FF_ROLE:
		storedColToSeqMap = msr.TargetColumnToSequenceMapping
	}
	if storedColToSeqMap != nil && !bool(startClean) {
		return storedColToSeqMap, nil
	}
	colToSeqMap := source.DB().GetColumnToSequenceMap(tableList)
	//Storing this col-to-sequence mapping in the MSR as we want to avoid going to db in subsequent runs
	err := metaDB.UpdateMigrationStatusRecord(func(record *metadb.MigrationStatusRecord) {
		switch exporterRole {
		case SOURCE_DB_EXPORTER_ROLE:
			record.SourceColumnToSequenceMapping = colToSeqMap
		case TARGET_DB_EXPORTER_FB_ROLE, TARGET_DB_EXPORTER_FF_ROLE:
			record.TargetColumnToSequenceMapping = colToSeqMap
		}
	})
	if err != nil {
		return nil, fmt.Errorf("error in updating migration status record: %w", err)
	}
	return colToSeqMap, nil
}

// returns qualified column name to sequence name mapping for debezium
// <schema>.<table>.<column>:<sequnce_name_user_query_format> as the sequence max value mapping also has the userQuery format
func getColumnToSequenceMapping(colToSeqMap map[string]string) (string, error) {
	var colToSeqMapSlices []string

	for k, v := range colToSeqMap {
		seqTuple, err := namereg.NameReg.LookupTableName(v)
		if err != nil {
			return "", goerrors.Errorf("lookup failed for sequence %s", v)
		}
		parts := strings.Split(k, ".")
		leafTable := fmt.Sprintf("%s.%s", parts[0], parts[1])
		rootTable, isRenamed := renameTableIfRequired(leafTable)
		if isRenamed {
			rootTableTup, err := namereg.NameReg.LookupTableName(rootTable)
			if err != nil {
				return "", goerrors.Errorf("lookup failed for table %s", rootTable)
			}
			c := fmt.Sprintf("%s.%s:%s", rootTableTup.AsQualifiedCatalogName(), parts[2], seqTuple.ForKey())
			if !slices.Contains(colToSeqMapSlices, c) {
				colToSeqMapSlices = append(colToSeqMapSlices, c)
			}
		} else {
			colToSeqMapSlices = append(colToSeqMapSlices, fmt.Sprintf("%s:%s", k, seqTuple.ForKey()))
		}
	}

	return strings.Join(colToSeqMapSlices, ","), nil
}

// prepareSSLParamsForDebezium returns the client key path for the Debezium config. For PG/YB it is a DER
// copy that only Debezium needs: source.SSLKey stays the user's key, which pg_dump and pgx read later.
func prepareSSLParamsForDebezium(exportDir string) (string, error) {
	switch source.DBType {
	case "postgresql", "yugabytedb": //TODO test for yugabytedb
		if source.SSLKey != "" {
			targetSslKeyPath := filepath.Join(exportDir, "metainfo", "ssl", ".key.der")
			err := dbzm.WritePKCS8PrivateKeyPEMasDER(source.SSLKey, targetSslKeyPath)
			if err != nil {
				return "", fmt.Errorf("could not write private key PEM as DER: %w", err)
			}
			utils.PrintAndLogf("Converted SSL key from PEM to DER format. File saved at %s", targetSslKeyPath)
			return targetSslKeyPath, nil
		}
	case "mysql":
		switch source.SSLMode {
		case "disable":
			source.SSLMode = "disabled"
		case "prefer":
			source.SSLMode = "preferred"
		case "require":
			source.SSLMode = "required"
		case "verify-ca":
			source.SSLMode = "verify_ca"
		case "verify-full":
			source.SSLMode = "verify_identity"
		}
		if source.SSLKey != "" {
			keyStorePath := filepath.Join(exportDir, "metainfo", "ssl", ".keystore.jks")
			keyStorePassword := utils.GenerateRandomString(8)
			err := dbzm.WritePKCS8PrivateKeyCertAsJavaKeystore(source.SSLKey, source.SSLCertPath, "mysqlclient", keyStorePassword, keyStorePath)
			if err != nil {
				return "", fmt.Errorf("failed to write java keystore for debezium: %w", err)
			}
			utils.PrintAndLogf("Converted SSL key, cert to java keystore. File saved at %s", keyStorePath)
			source.SSLKeyStore = keyStorePath
			source.SSLKeyStorePassword = keyStorePassword
		}
		if source.SSLRootCert != "" {
			trustStorePath := filepath.Join(exportDir, "metainfo", "ssl", ".truststore.jks")
			trustStorePassword := utils.GenerateRandomString(8)
			err := dbzm.WriteRootCertAsJavaTrustStore(source.SSLRootCert, "MySQLCACert", trustStorePassword, trustStorePath)
			if err != nil {
				return "", fmt.Errorf("failed to write java truststore for debezium: %w", err)
			}
			utils.PrintAndLogf("Converted SSL root cert to java truststore. File saved at %s", trustStorePath)
			source.SSLTrustStore = trustStorePath
			source.SSLTrustStorePassword = trustStorePassword
		}
	case "oracle":
	}
	return source.SSLKey, nil
}

// oracle wallet location can be optionally set in $TNS_ADMIN/ojdbc.properties as
// oracle.net.wallet_location=<>
func isOracleJDBCWalletLocationSet(s srcdb.Source) (bool, error) {
	if s.DBType != "oracle" {
		return false, goerrors.Errorf("invalid source db type %s for checking jdbc wallet location", s.DBType)
	}
	tnsAdmin, err := s.GetTNSAdmin()
	if err != nil {
		return false, fmt.Errorf("failed to get tns admin: %w", err)
	}
	ojdbcPropertiesFilePath := filepath.Join(tnsAdmin, "ojdbc.properties")
	if _, err := os.Stat(ojdbcPropertiesFilePath); errors.Is(err, os.ErrNotExist) {
		// file does not exist
		return false, nil
	}
	ojdbcProperties := properties.MustLoadFile(ojdbcPropertiesFilePath, properties.UTF8)
	walletLocationKey := "oracle.net.wallet_location"
	_, present := ojdbcProperties.Get(walletLocationKey)
	return present, nil
}

// ---------------------------------------------- Export Data ---------------------------------------//

func isCutoverInitiatedAndCutoverDetected(exporterRole string) (bool, error) {
	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		return false, fmt.Errorf("failed to get migration status record: %w", err)
	}

	switch exporterRole {
	case TARGET_DB_EXPORTER_FB_ROLE:
		return msr.CutoverDetectedByTargetFBExporter, nil
	case TARGET_DB_EXPORTER_FF_ROLE:
		return msr.CutoverDetectedByTargetFFExporter, nil
	case SOURCE_DB_EXPORTER_ROLE:
		return msr.CutoverDetectedBySourceExporter, nil
	}
	return false, nil
}

// Java exits with these on SIGINT and SIGTERM, and run.sh execs Java. Ctrl-C
// reaches Debezium too, since it is in Voyager's process group.
var debeziumInterruptExitCodes = []int{130, 143}

// The poll loop sleeps between reads, so Debezium can switch to streaming and die
// before the loop sees the switch. Its status file still records it.
func debeziumReachedStreaming(observed bool, readStatus func() (*dbzm.ExportStatus, error)) bool {
	if observed {
		return true
	}
	status, err := readStatus()
	if err != nil {
		log.Warnf("read the debezium export status after it failed: %v", err)
		return false
	}
	return status != nil && status.SnapshotExportIsComplete()
}

func debeziumFailure(err error, reachedStreaming bool) error {
	failure := fmt.Errorf("debezium failed with error: %w", err)
	var exitErr *exec.ExitError
	if !reachedStreaming || (errors.As(err, &exitErr) && lo.Contains(debeziumInterruptExitCodes, exitErr.ExitCode())) {
		return failure
	}
	return errs.NewDebeziumStreamingError(failure)
}

func debeziumExportData(config *dbzm.Config, tableNameToApproxRowCountMap map[string]int64) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Started once streaming begins; sends the final counts when Debezium exits.
	defer func() {
		liveExportCDCCounts.Stop()
		liveExportCDCCounts = nil
	}()
	if config.SnapshotMode != "never" {
		err := metaDB.UpdateMigrationStatusRecord(func(record *metadb.MigrationStatusRecord) {
			record.SnapshotMechanism = "debezium"
		})
		if err != nil {
			return goerrors.Errorf("update SnapshotMechanism: update migration status record: %w", err)
		}
	}

	progressTracker := NewProgressTracker(tableNameToApproxRowCountMap)
	// Decided before Start, from what the previous run left: a resumed export is
	// already streaming and Debezium does not snapshot again.
	reportSnapshotStart := liveSnapshotExportStartIsReported(exporterRole, exportType, config.SnapshotMode, snapshotAlreadyExported)
	debezium := dbzm.NewDebezium(config)
	err := debezium.Start()
	if err != nil {
		return fmt.Errorf("failed to start debezium: %w", err)
	}
	if reportSnapshotStart {
		sendLiveSnapshotExportStartedEvent()
	}

	err = metaDB.UpdateMigrationStatusRecord(func(record *metadb.MigrationStatusRecord) {
		if exporterRole == SOURCE_DB_EXPORTER_ROLE {
			record.ExportDataSourceDebeziumStarted = true
		} else {
			record.ExportDataTargetDebeziumStarted = true
		}
	})
	if err != nil {
		return fmt.Errorf("failed to update migration status record: %w", err)
	}

	var status *dbzm.ExportStatus
	snapshotComplete := false
	for debezium.IsRunning() {
		status, err = debezium.GetExportStatus()
		if err != nil {
			return fmt.Errorf("failed to read export status: %w", err)
		}
		if status == nil {
			time.Sleep(2 * time.Second)
			continue
		}
		progressTracker.UpdateProgress(status)
		if !snapshotComplete {
			snapshotComplete, err = checkAndHandleSnapshotComplete(config, status, progressTracker, ctx)
			if err != nil {
				return fmt.Errorf("failed to check if snapshot is complete: %w", err)
			}
		}
		time.Sleep(time.Millisecond * 500)
	}
	if err := debezium.Error(); err != nil {
		return debeziumFailure(err, debeziumReachedStreaming(snapshotComplete, debezium.GetExportStatus))
	}
	// handle case where debezium finished before snapshot completion
	// was handled in above loop
	if !snapshotComplete {
		status, err = debezium.GetExportStatus()
		if err != nil {
			return fmt.Errorf("failed to read export status: %w", err)
		}
		snapshotComplete, err = checkAndHandleSnapshotComplete(config, status, progressTracker, ctx)
		if !snapshotComplete || err != nil {
			return fmt.Errorf("snapshot was not completed: %w", err)
		}
	}

	log.Info("Debezium exited normally.")
	return nil
}

func reportStreamingProgress(ctx context.Context) {
	tableWriter := uilive.New()
	headerWriter := tableWriter.Newline()
	separatorWriter := tableWriter.Newline()
	row1Writer := tableWriter.Newline()
	row2Writer := tableWriter.Newline()
	row3Writer := tableWriter.Newline()
	row4Writer := tableWriter.Newline()
	footerWriter := tableWriter.Newline()
	tableWriter.Start()
	for {
		fmt.Fprint(tableWriter, color.GreenString("| %-40s | %30s |\n", "---------------------------------------", "-----------------------------"))
		fmt.Fprint(headerWriter, color.GreenString("| %-40s | %30s |\n", "Metric", "Value"))
		fmt.Fprint(separatorWriter, color.GreenString("| %-40s | %30s |\n", "---------------------------------------", "-----------------------------"))
		fmt.Fprint(row1Writer, color.GreenString("| %-40s | %30s |\n", "Total Exported Events", strconv.FormatInt(totalEventCount, 10)))
		fmt.Fprint(row2Writer, color.GreenString("| %-40s | %30s |\n", "Total Exported Events (Current Run)", strconv.FormatInt(totalEventCountRun, 10)))
		fmt.Fprint(row3Writer, color.GreenString("| %-40s | %30s |\n", "Export Rate(Last 3 min)", strconv.FormatInt(throughputInLast3Min, 10)+"/sec"))
		fmt.Fprint(row4Writer, color.GreenString("| %-40s | %30s |\n", "Export Rate(Last 10 min)", strconv.FormatInt(throughputInLast10Min, 10)+"/sec"))
		fmt.Fprint(footerWriter, color.GreenString("| %-40s | %30s |\n", "---------------------------------------", "-----------------------------"))
		// console status table redraw; nothing actionable on a flush error
		_ = tableWriter.Flush()
		select {
		case <-ctx.Done():
			tableWriter.Stop()
			return
		case <-time.After(10 * time.Second):
		}
	}
}

func calculateStreamingProgress(ctx context.Context) {
	var err error
	var lastRecordedEventCount int64
	for {
		totalEventCount, totalEventCountRun, err = metaDB.GetTotalExportedEventsByExporterRole(exporterRole, runId)
		if err != nil {
			utils.ErrExit("failed to get total exported count from metadb: %w", err)
		}
		if delta := totalEventCountRun - lastRecordedEventCount; delta > 0 {
			metrics.Get().RecordExportCDCEvents(exporterRole, delta)
			lastRecordedEventCount = totalEventCountRun
		}

		throughputInLast3Min, err = metaDB.GetExportedEventsRateInLastNMinutes(runId, 3)
		if err != nil {
			utils.ErrExit("failed to get export rate from metadb: %w", err)
		}
		throughputInLast10Min, err = metaDB.GetExportedEventsRateInLastNMinutes(runId, 10)
		if err != nil {
			utils.ErrExit("failed to get export rate from metadb: %w", err)
		}
		select {
		case <-ctx.Done():
			return
		default:
			time.Sleep(10 * time.Second)
		}
	}

}

func checkAndHandleSnapshotComplete(config *dbzm.Config, status *dbzm.ExportStatus, progressTracker *ProgressTracker, ctx context.Context) (bool, error) {
	if !status.SnapshotExportIsComplete() {
		return false, nil
	}
	if triggered, fpErr := injectSnapshotToCDCTransitionError(); triggered {
		return false, fpErr
	}
	exportPhase = dbzm.MODE_STREAMING
	if config.SnapshotMode != "never" {
		progressTracker.Done(status)
		setDataIsExported()
		err := writeDataFileDescriptor(exportDir, status)
		if err != nil {
			return false, fmt.Errorf("failed to write data file descriptor: %w", err)
		}
		log.Infof("snapshot export is complete.")
		displayExportedRowCountSnapshot(true)
	}

	if changeStreamingIsEnabled(exportType) {
		if isTargetDBExporter(exporterRole) {
			msr, err := metaDB.GetMigrationStatusRecord()
			if err != nil {
				return false, fmt.Errorf("failed to get migration status record: %w", err)
			}
			if !(msr.ExportFromTargetFallBackStarted || msr.ExportFromTargetFallForwardStarted) {
				// In case of the logical replication connector, we don't need to wait for the log message.
				// The moment a replication slot is created, we are guaranteed that we will receive events.
				// In the case of the old connector, there is no such explicit operation to 'start' CDC.
				// It used to happen implicitly, which is why we have to wait for a log message.
				if msr.UseYBgRPCConnector {
					utils.PrintAndLogf("Waiting to initialize export of change data from target DB...")
					logFilePath := filepath.Join(exportDir, "logs", fmt.Sprintf("debezium-%s.log", exporterRole))
					pollingMessage := "Beginning to poll the changes from the server"
					err := utils.WaitForLineInLogFile(logFilePath, pollingMessage, 3*time.Minute)
					if err != nil {
						return false, fmt.Errorf("failed to poll for message in log file: %w", err)
					}
				}

				if triggered, fpErr := injectExportFromTargetStartupError(); triggered {
					return false, fpErr
				}

				err = metaDB.UpdateMigrationStatusRecord(func(record *metadb.MigrationStatusRecord) {
					if exporterRole == TARGET_DB_EXPORTER_FB_ROLE {
						record.ExportFromTargetFallBackStarted = true
						record.CutoverTimings.ExportFromTargetFallBackStartedAt = utils.GetCurrentTimestamp()
					} else {
						record.ExportFromTargetFallForwardStarted = true
						record.CutoverTimings.ExportFromTargetFallForwardStartedAt = utils.GetCurrentTimestamp()
					}

				})
				if err != nil {
					utils.ErrExit("failed to update migration status record for export data from target start: %w", err)
				}
			}
		} else if exporterRole == SOURCE_DB_EXPORTER_ROLE {

			err := metaDB.UpdateMigrationStatusRecord(func(record *metadb.MigrationStatusRecord) {
				record.ExportDataFromSourceStarted = true
			})
			if err != nil {
				utils.ErrExit("failed to update migration status record: %w", err)
			}
			sendChangesExportStartedEvent(config.SnapshotMode != "never")
			startLiveExportCDCCounts()
		}

		utils.PrintAndLogfInfo("streaming changes to a local queue file...")
		go calculateStreamingProgress(ctx)
		if !disablePb {
			go reportStreamingProgress(ctx)
		}
	}
	return true, nil
}

// Only a live source export whose snapshot Debezium takes reports its start; a
// pg_dump snapshot reports it from exportDataOffline.
func liveSnapshotExportStartIsReported(role, exportType, snapshotMode string, snapshotAlreadyExported func() (bool, error)) bool {
	if role != SOURCE_DB_EXPORTER_ROLE || !changeStreamingIsEnabled(exportType) || snapshotMode == "never" {
		return false
	}
	exported, err := snapshotAlreadyExported()
	if err != nil {
		log.Warnf("not reporting the snapshot export start to the control plane: %v", err)
		return false
	}
	return !exported
}

// Reports errors instead of exiting, unlike dataIsExported and
// dbzm.IsMigrationInStreamingMode: reporting must not fail the export.
func snapshotAlreadyExported() (bool, error) {
	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		return false, fmt.Errorf("get migration status record: %w", err)
	}
	if msr.ExportDataDone {
		return true, nil
	}
	// The status file says STREAMING before ExportDataDone is set.
	status, err := dbzm.ReadExportStatus(filepath.Join(exportDir, "data", "export_status.json"))
	if err != nil {
		return false, fmt.Errorf("read debezium export status: %w", err)
	}
	return status != nil && status.SnapshotExportIsComplete(), nil
}

func sendLiveSnapshotExportStartedEvent() {
	event := cp.LiveSnapshotExportStartedEvent{}
	initBaseSourceEvent(&event.BaseEvent, "EXPORT DATA")
	controlPlane.LiveSnapshotExportStarted(&event)
}

// Sent each time a live source export starts streaming, including on resume:
// the entries it sets are already true then, and re-setting them restores any
// write a crash lost.
func sendChangesExportStartedEvent(snapshotExported bool) {
	event := cp.ChangesExportStartedEvent{SnapshotExported: snapshotExported}
	initBaseSourceEvent(&event.BaseEvent, "EXPORT CHANGES")
	controlPlane.ChangesExportStarted(&event)
}

func isTargetDBExporter(exporterRole string) bool {
	return exporterRole == TARGET_DB_EXPORTER_FF_ROLE || exporterRole == TARGET_DB_EXPORTER_FB_ROLE
}

func writeDataFileDescriptor(exportDir string, status *dbzm.ExportStatus) error {
	dataFileList := make([]*datafile.FileEntry, 0)
	for _, table := range status.Tables {
		// TODO: TableName and FilePath must be quoted by debezium plugin.
		tableNameTup, err := namereg.NameReg.LookupTableName(fmt.Sprintf("%s.%s", table.SchemaName, table.TableName))
		if err != nil {
			return fmt.Errorf("lookup for table name %s: %w", table.TableName, err)
		}
		fileEntry := &datafile.FileEntry{
			TableName: tableNameTup.ForKey(),
			FilePath:  table.FileName,
			RowCount:  table.ExportedRowCountSnapshot,
			FileSize:  -1, // Not available.
		}
		dataFileList = append(dataFileList, fileEntry)
	}
	dfd := datafile.Descriptor{
		FileFormat:   datafile.CSV,
		Delimiter:    ",",
		HasHeader:    true,
		NullString:   utils.YB_VOYAGER_NULL_STRING,
		ExportDir:    exportDir,
		DataFileList: dataFileList,
	}
	dfd.Save()
	return nil
}

func createYBReplicationSlotAndPublication(tableList []sqlname.NameTuple, leafPartitions *utils.StructMap[sqlname.NameTuple, []sqlname.NameTuple]) error {
	ybDB, ok := source.DB().(*srcdb.YugabyteDB)
	if !ok {
		return errors.New("unable to cast source DB to YugabyteDB")
	}
	replicationConn, err := ybDB.GetReplicationConnection()
	if err != nil {
		return fmt.Errorf("export snapshot: failed to create replication connection: %w", err)
	}

	defer func() {
		err := replicationConn.Close(context.Background())
		if err != nil {
			log.Errorf("close replication connection: %v", err)
		}
	}()
	var finalTableList []string
	for _, table := range tableList {
		_, ok := leafPartitions.Get(table)
		if ok {
			// tablelist should not have root and leaf both so not adding root table in table list
			continue
		}
		// for case sensitive tables in yugabytedb, we need to use the quoted table name
		finalTableList = append(finalTableList, table.ForUserQuery())
	}

	publicationName := "voyager_dbz_publication_" + strings.ReplaceAll(migrationUUID.String(), "-", "_")
	err = ybDB.CreatePublication(replicationConn, publicationName, finalTableList)
	if err != nil {
		return fmt.Errorf("create publication: %w", err)
	}
	replicationSlotName := fmt.Sprintf("voyager_%s", strings.ReplaceAll(migrationUUID.String(), "-", "_"))
	slotName, err := ybDB.CreateOrGetLogicalReplicationSlot(replicationConn, replicationSlotName)
	if err != nil {
		return fmt.Errorf("export snapshot: failed to create replication slot: %w", err)
	}
	yellowBold := color.New(color.FgYellow, color.Bold)
	utils.PrintAndLog(yellowBold.Sprintf("Created replication slot '%s' on source YugabyteDB database. "+
		"Be sure to run either 'initiate cutover to source', 'initiate cutover to source-replica' or 'end migration' command after completing/aborting this migration to drop the replication slot. "+
		"This is important to avoid filling up disk space.", replicationSlotName))

	// save replication slot, publication name in MSR
	err = metaDB.UpdateMigrationStatusRecord(func(record *metadb.MigrationStatusRecord) {
		record.YBReplicationSlotName = slotName
		record.YBPublicationName = publicationName
	})
	if err != nil {
		return goerrors.Errorf("update YBReplicationSlotName: update migration status record: %w", err)
	}
	return nil
}
