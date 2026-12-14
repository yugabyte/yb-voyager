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
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/davecgh/go-spew/spew"
	"github.com/fatih/color"
	goerrors "github.com/go-errors/errors"
	"github.com/samber/lo"
	log "github.com/sirupsen/logrus"
	"github.com/sourcegraph/conc/pool"
	"github.com/spf13/cobra"
	"golang.org/x/exp/slices"
	"golang.org/x/sync/semaphore"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/adaptiveparallelism"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/callhome"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/constants"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/datafile"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/datastore"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/dbzm"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/importdata"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/metadb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/metrics"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/monitor"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/namereg"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/tgtdb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/types"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils/sqlname"
)

var metaInfoDirName = META_INFO_DIR_NAME
var batchSizeInNumRows = int64(0)
var batchImportPool *pool.Pool
var colocatedBatchImportPool *pool.Pool
var colocatedBatchImportQueue chan func()

var tablesProgressMetadata map[string]*utils.TableProgressMetadata
var importerRole string
var identityColumnsMetaDBKey string
var importPhase string

// stores the data files description in a struct
var dataFileDescriptor *datafile.Descriptor
var truncateSplits utils.BoolStr                                             // to truncate *.D splits after import
var TableToColumnNames = utils.NewStructMap[sqlname.NameTuple, []string]()   // map of table name to columnNames
var TableToIdentityColumnNames *utils.StructMap[sqlname.NameTuple, []string] // map of table name to generated always as identity column's names
var valueConverter dbzm.SnapshotPhaseValueConverter

var TableNameToSchema *utils.StructMap[sqlname.NameTuple, map[string]map[string]string]
var conflictDetectionCache *ConflictDetectionCache
var targetDBDetails *callhome.TargetDBDetails
var skipReplicationChecks utils.BoolStr
var skipNodeHealthChecks utils.BoolStr
var skipDiskUsageHealthChecks utils.BoolStr
var progressReporter *ImportDataProgressReporter
var callhomeMetricsCollector *callhome.ImportDataMetricsCollector

// ShutdownImportProgressBars stops the mpb progress container so that its
// rendering goroutine no longer writes to stdout. Must be called before
// printing any final messages on signal receipt to avoid the bars overwriting them.
func ShutdownImportProgressBars() {
	if progressReporter != nil {
		progressReporter.Shutdown()
	}
}

var importTableList []sqlname.NameTuple

// Error policy
var errorPolicySnapshotFlag importdata.ErrorPolicy = importdata.AbortErrorPolicy

// snapshot batch production
var enableRandomBatchProduction utils.BoolStr
var maxConcurrentBatchProductionsConfig int = 10

// live migration
var cdcPartitionKey string
var cdcPartitionKeyOverrides string

var importDataCmd = &cobra.Command{
	Use: "data",
	Short: "Import data from compatible source database to target database.\n" +
		"For more details and examples, visit https://docs.yugabyte.com/preview/yugabyte-voyager/reference/data-migration/import-data/",
	Long: `Import the data exported from the source database into the target database. Also import data(snapshot + changes from target) into source-replica/source in case of live migration with fall-back/fall-forward worflows.`,
	Args: cobra.NoArgs,
	PreRun: func(cmd *cobra.Command, args []string) {
		if tconf.TargetDBType == "" {
			tconf.TargetDBType = YUGABYTEDB
		}
		if importerRole == "" {
			importerRole = TARGET_DB_IMPORTER_ROLE
		}
		validateTargetDBTypeFlag()

		// Adaptive-parallelism default is per-target (Balanced for YugabyteDB,
		// Disabled for yugabytedb-amp, which has no YB cluster control API so
		// adaptive parallelism cannot work there). The explicit-flag guardrails
		// for amp live in validateParallelismFlags (invoked via validateImportFlags).
		if !cmd.Flags().Changed("adaptive-parallelism") {
			tconf.AdaptiveParallelismMode = defaultAdaptiveParallelismMode(tconf.TargetDBType)
		}

		err := retrieveMigrationUUID()
		if err != nil {
			utils.ErrExit("failed to get migration UUID: %w", err)
		}
		sourceDBType = GetSourceDBTypeFromMSR()
		// validateImportFlags runs the parallelism conflict check (validateParallelismFlags)
		// and the amp source-compat check; the adaptive-parallelism default above must be
		// resolved before this point.
		err = validateImportFlags(cmd, importerRole)
		if err != nil {
			utils.ErrExit("Error validating import flags: %s", err.Error())
		}

		err = validateImportDataFlags()
		if err != nil {
			utils.ErrExit("Error validating import data flags: %s", err.Error())
		}

		// Reject the import-data flags that are not applicable for a yugabytedb-amp target.
		// Run after validateImportDataFlags so --on-primary-key-conflict has been validated
		// (the generic validity check) before we report it as not applicable for amp.
		validateAmpUnsupportedFlags(cmd)

		err = validateImportUsePartitionRootFlag()
		if err != nil {
			utils.ErrExit("Error validating --use-partition-root flag: %s", err.Error())
		}
	},
	Run: importDataCommandFn,
}

var importDataToCmd = &cobra.Command{
	Use:   "to",
	Short: "Import data into various databases",
	Long:  `Import data into various databases`,
}

var importDataToTargetCmd = &cobra.Command{
	Use:   "target",
	Short: importDataCmd.Short,
	Long:  importDataCmd.Long,
	Args:  importDataCmd.Args,

	PreRun: importDataCmd.PreRun,

	Run: importDataCmd.Run,
}

// The previous run processed cutover but its done entries may not have been
// written. Re-send them before exiting. Finalize waits for them, since ErrExit
// exits without sending queued events.
func resendCutoverImportDoneEntries() {
	sendChangesImportCompletedEvent()
	sendCutoverImportProcessedEvent()
	controlPlane.Finalize()
}

func handleCutoverAlreadyProcessedForImportData() {
	//If cutover is already processed by this command and the cutover for the respective flow is completed then exit
	cutoverAlreadyProcessed := isCutoverAlreadyProcessed(importerRole)
	if !cutoverAlreadyProcessed {
		return
	}
	switch importerRole {
	case TARGET_DB_IMPORTER_ROLE:
		if GetCutoverStatus(metaDB) == COMPLETED {
			resendCutoverImportDoneEntries()
			utils.ErrExit("cutover to target already processed, exiting...")
		}
	case SOURCE_REPLICA_DB_IMPORTER_ROLE:
		if getCutoverToSourceReplicaStatus(metaDB) == COMPLETED {
			utils.ErrExit("cutover to source-replica already processed, exiting...")
		}
	case SOURCE_DB_IMPORTER_ROLE:
		if GetCutoverToSourceStatus(exportDir, metaDB) == COMPLETED {
			utils.ErrExit("cutover to source already processed, exiting...")
		}
	}
	//If cutover is not completed then start further commands after current import data
	startFurtherCommandsAfterCurrentImportData()
}

func importDataCommandFn(cmd *cobra.Command, args []string) {
	importPhase = dbzm.MODE_SNAPSHOT

	reportProgressInBytes = false
	tconf.ImportMode = true

	if err := setupImportDataObservability(); err != nil {
		utils.ErrExit("Failed to setup import data observability: %w", err)
	}

	err := setImportTypeAndIdentityColumnMetaDBKeyForImporterRole(importerRole)
	if err != nil {
		utils.ErrExit("error while setting import type or identity column metadb key: %w", err)
	}
	checkExportDataDoneOrStartedFlag()

	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		utils.ErrExit("failed to get migration status record: %w", err)
	}
	if importerRole == TARGET_DB_IMPORTER_ROLE && !msr.IsParentMigration() {
		//It this is not the parent migration, then use the target db conf stored in the migration
		password := tconf.Password
		tconf = *msr.TargetDBConf
		tconf.Password = password
	}
	/*
		Before this point MSR won't not be initialised in case of importDataFileCmd
		In case of importDataCmd, MSR would be initialised already by previous commands
	*/
	saveOnPrimaryKeyConflictActionInMSR()

	sourceDBType = GetSourceDBTypeFromMSR()
	sqlname.SourceDBType = sourceDBType

	//Schema validation is done in the Init step as of now
	// TODO: will handle it later with other task of completely supporting case sensitive schemas in target db schema for MysqL/oracle sources
	//TODO: also for the source-replica ORACLE case to validate the schemas on source-replica
	tconf.Schemas = sqlname.ParseIdentifiersFromString(tconf.TargetDBType, tconf.SchemaConfig, ",")
	tdb = tgtdb.NewTargetDB(&tconf)
	err = tdb.Init()
	if err != nil {
		utils.ErrExit("Failed to initialize the target DB: %w", err)
	}
	// Check if target DB has the required permissions
	if tconf.RunGuardrailsChecks {
		checkImportDataPermissions()
	}

	targetDBDetails = tdb.GetCallhomeTargetDBInfo()

	// we don't want to re-register in case import data to source/source-replica
	reregisterYBNames := shouldReregisterYBNames()
	err = InitNameRegistry(exportDir, importerRole, nil, nil, &tconf, tdb, reregisterYBNames)
	if err != nil {
		utils.ErrExit("initialize name registry: %w", err)
	}

	var importFileTasks []*ImportFileTask
	if importSnapshotRequired() {

		dataStore = datastore.NewDataStore(filepath.Join(exportDir, "data"))
		dataFileDescriptor = datafile.OpenDescriptor(exportDir)
		log.Infof("Parsed DataFileDescriptor: %v", spew.Sdump(dataFileDescriptor))
		// TODO: handle case-sensitive in table names with oracle ff-db
		// quoteTableNameIfRequired()
		importFileTasks = discoverFilesToImport()
		log.Debugf("Discovered import file tasks: %v", importFileTasks)
	}

	err = validateCdcPartitionKeyFlags(cmd)
	if err != nil {
		utils.ErrExit("error validating cdc partition key flags: %w", err)
	}

	msr, err = metaDB.GetMigrationStatusRecord()
	if err != nil {
		utils.ErrExit("could not fetch MigrationStatusRecord: %w", err)
	}

	//Starting table list
	importFileTasks, importTableList, err = initialiseImportTableList(importFileTasks, msr)
	if err != nil {
		utils.ErrExit("Failed to initialize import table list: %w", err)
	}

	if importerRole == TARGET_DB_IMPORTER_ROLE && tconf.EnableUpsert {
		if !utils.AskPrompt(color.RedString("WARNING: Ensure that tables on target YugabyteDB do not have secondary indexes. " +
			"If a table has secondary indexes, setting --enable-upsert to true may lead to corruption of the indexes. Are you sure you want to proceed?")) {
			utils.ErrExit("Aborting import.")
		}
	}

	handleCutoverAlreadyProcessedForImportData()

	importData(importFileTasks, errorPolicySnapshotFlag)
	tdb.Finalize()

	if furtherCommandsRequired() {
		startFurtherCommandsAfterCurrentImportData()
	} else {
		switch importerRole {
		case TARGET_DB_IMPORTER_ROLE:
			sendImportDataPayloadToCallhomeAndControlPlane()
		case SOURCE_REPLICA_DB_IMPORTER_ROLE:
			packAndSendImportDataToSrcReplicaPayload(COMPLETE, nil)
		case SOURCE_DB_IMPORTER_ROLE:
			packAndSendImportDataToSourcePayload(COMPLETE, nil)
		}
	}

}

func sendImportDataPayloadToCallhomeAndControlPlane() {
	//send callhome / control plane payload before starting export data from target
	// Offline: done only after post-snapshot processing. Live sent it when the
	// snapshot load finished.
	if !changeStreamingIsEnabled(importType) {
		sendSnapshotImportCompletedEvent()
	}
	packAndSendImportDataToTargetPayload(COMPLETE, nil)
}

func furtherCommandsRequired() bool {
	return isFallbackEnabledOrFallForwardEnabled() || isNextIterationRequired()
}
func startFurtherCommandsAfterCurrentImportData() {
	//Fallback export data from target commands
	startExportDataFromTargetIfRequired()

	//Start next iterations's export data from source
	startExportDataFromSourceOnNextIteration()
}

func isFallbackEnabledOrFallForwardEnabled() bool {
	if !changeStreamingIsEnabled(importType) {
		return false
	}
	if importerRole != TARGET_DB_IMPORTER_ROLE {
		return false
	}
	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		utils.ErrExit("could not fetch MigrationStatusRecord: %w", err)
	}
	if !msr.FallForwardEnabled && !msr.FallbackEnabled {
		utils.PrintAndLogf("No fall-forward/back enabled. Exiting.")
		return false
	}
	return true
}
func isNextIterationRequired() bool {
	if importerRole != SOURCE_DB_IMPORTER_ROLE {
		return false
	}
	currentMsr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		utils.ErrExit("failed to get migration status record: %w", err)
	}
	return currentMsr.RestartDataMigrationSourceTargetNextIteration

}
func startExportDataFromSourceOnNextIteration() {
	if !isNextIterationRequired() {
		return
	}

	injectBeforeInitializeNextIteration()

	err := initializeNextIteration()
	if err != nil {
		utils.ErrExit("failed to initialize next iteration: %w", err)
	}

	injectAfterInitializeNextIteration()

	currentMsr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		utils.ErrExit("failed to get migration status record: %w", err)
	}

	//Start export from source on next iteration

	lockFile.Unlock() // unlock export dir from import data cmd before switching current process to ff/fb sync cmd
	cmd := []string{"yb-voyager", "export", "data", "from", "source"}
	if cfgFile != "" {
		//If there are cli overrides for the command, pass them as cli overrides to the import data to source command
		//Only disable-pb and log-level are the common flags of both the commands
		for _, override := range resolvedConfig.fromCLI {
			if override.FlagName == "disable-pb" {
				//only for disable-pb flag common export/import flag, if it is overidden then pass it as CLI override also to this command
				cmd = append(cmd, "--"+override.FlagName, override.Value)
				continue
			}
			if override.FlagName == "export-dir" {
				//Do not do anything for export-dir as it should always be the current iteration export dir
				continue
			}
			if override.FlagName == "config-file" {
				//For config file, always pass the current config file
				cmd = append(cmd, "--"+override.FlagName, cfgFile)
				continue
			}
			if !slices.Contains(globalFlags, override.FlagName) {
				//if its not a global flag then skip passing it to the command as it will be command specific flag
				continue
			}
			cmd = append(cmd, "--"+override.FlagName, override.Value)
		}

	} else {
		cmd = append(cmd, "--export-dir", lo.Ternary(currentMsr.IsParentMigration(), exportDir, currentMsr.ParentExportDir))
		if bool(disablePb) {
			cmd = append(cmd, "--disable-pb=true")
		}
		cmd = append(cmd, fmt.Sprintf("--send-diagnostics=%t", callhome.SendDiagnostics))
		cmd = append(cmd, logSettingsCLIArgs()...)
		cmd = append(cmd, "--export-type", CHANGES_ONLY)
		//TODO: see if we can do better, but these params are required for import data to target cmd
		cmd = append(cmd, "--source-db-type", currentMsr.SourceDBConf.DBType)
		cmd = append(cmd, "--source-db-name", currentMsr.SourceDBConf.DBName)
		cmd = append(cmd, "--source-db-user", currentMsr.SourceDBConf.User)
		cmd = append(cmd, "--source-db-schema", currentMsr.SourceDBConf.SchemaConfig)
	}

	//TODO: somehow figure out that whether table list is overidden by CLI or not and then only pass it
	if currentMsr.SourceDBConf.TableList != "" {
		//If these are overridden by CLI/Config file then pass it to the command always
		cmd = append(cmd, "--table-list", currentMsr.SourceDBConf.TableList)
	}
	if currentMsr.SourceDBConf.ExcludeTableList != "" {
		//If these are overridden by CLI/Config file then pass it to the command always
		cmd = append(cmd, "--exclude-table-list", currentMsr.SourceDBConf.ExcludeTableList)
	}
	sourceExcluded, err := getSourceExporterExcludedColumns(metaDB)
	if err != nil {
		utils.ErrExit("%w", err)
	}
	if len(sourceExcluded) > 0 {
		cmd = append(cmd, "--exclude-column-list", formatExcludeColumnList(sourceExcluded))
	}

	iterationExportDir := GetIterationExportDir(currentMsr.GetIterationsDir(exportDir), currentMsr.IterationNo+1)
	utils.PrintAndLogfPhase("\nStarting export data from source on iteration %d at %s.", currentMsr.IterationNo+1, iterationExportDir)
	fmt.Println()

	cmdStr := "SOURCE_DB_PASSWORD=*** " + utils.ShellQuoteCommand(cmd)

	utils.PrintAndLogf("Starting export data from source with command:\n %s", color.GreenString(cmdStr))

	binary, lookErr := exec.LookPath(os.Args[0])
	if lookErr != nil {
		utils.ErrExit("could not find yb-voyager: %w", lookErr)
	}
	env := os.Environ()
	env = slices.Insert(env, 0, "SOURCE_DB_PASSWORD="+tconf.Password)

	packAndSendImportDataToSourcePayload(COMPLETE, nil)

	// Exec replaces the process, so events still queued would be lost.
	controlPlane.Finalize()
	execErr := syscall.Exec(binary, cmd, env)
	if execErr != nil {
		utils.ErrExit("failed to run yb-voyager export data from source: %w\n Please re-run with command :\n%s", execErr, cmdStr)
	}

}

func importSnapshotRequired() bool {
	switch importerRole {
	case SOURCE_REPLICA_DB_IMPORTER_ROLE:
		return true
	case IMPORT_FILE_ROLE:
		return true
	case SOURCE_DB_IMPORTER_ROLE:
		return false
	case TARGET_DB_IMPORTER_ROLE:
		return importType == SNAPSHOT_ONLY || importType == SNAPSHOT_AND_CHANGES
	default:
		panic(fmt.Sprintf("invalid importer role: %s", importerRole))
	}
}
func checkTablesPresentInTarget(tablesToImport []sqlname.NameTuple) {
	if importerRole != TARGET_DB_IMPORTER_ROLE {
		return
	}
	tablesNotPresentInTarget := []sqlname.NameTuple{}
	for _, tableName := range tablesToImport {
		if !tableName.TargetTableAvailable() {
			tablesNotPresentInTarget = append(tablesNotPresentInTarget, tableName)
		}
	}
	if len(tablesNotPresentInTarget) > 0 {
		utils.PrintAndLogfInfo("\nFollowing source tables are not present in the target database:\n%v", strings.Join(lo.Map(tablesNotPresentInTarget, func(t sqlname.NameTuple, _ int) string {
			return t.ForKey()
		}), ", "))
		utils.ErrExit("Create these tables in the target database to continue with the import.")
	}
}

// checkPartitionConsistency verifies that partitions are the same between source and target
// when '--use-partition-root false' is used during import. This is required because CDC events
// will contain partition table names that must exist on the target.
func checkPartitionConsistency(msr *metadb.MigrationStatusRecord, importTableList []sqlname.NameTuple) {
	if importerRole != TARGET_DB_IMPORTER_ROLE {
		//TODO to have similar consistency check in source also later
		return
	}
	if msr.SourceRenameTablesMap == nil {
		// No partitions to check
		return
	}

	log.Infof("Checking partition consistency between source and target ('--use-partition-root false')")

	// Get list of partitions from MSR (source partitions)
	rootToLeafPartitions := utils.NewStructMap[sqlname.NameTuple, []string]()
	for leaf, root := range msr.SourceRenameTablesMap {
		rootTup, err := namereg.NameReg.LookupTableName(root)
		if err != nil {
			utils.ErrExit("failed to lookup root table %s: %w", root, err)
		}
		leaves, ok := rootToLeafPartitions.Get(rootTup)
		if !ok {
			leaves = []string{}
		}
		leaves = append(leaves, leaf)
		rootToLeafPartitions.Put(rootTup, leaves)
	}

	checkIfTableExistsOnTarget := func(table string) bool {
		// Try to lookup the partition in name registry
		tableTup, err := namereg.NameReg.LookupTableNameAndIgnoreIfTargetNotFoundBasedOnRole(table)
		if err != nil {
			log.Warnf("Partition %s from source not found in name registry: %v", table, err)
			return false
		}
		return tableTup.TargetTableAvailable()
	}
	// Check each source partition exists on target
	missingRootToLeafPartitions := utils.NewStructMap[sqlname.NameTuple, []string]()
	// the callback never returns an error
	_ = rootToLeafPartitions.IterKV(func(root sqlname.NameTuple, leaves []string) (bool, error) {
		if !lo.ContainsBy(importTableList, func(t sqlname.NameTuple) bool {
			return t.Equals(root)
		}) {
			//if the root table is not in the import table list, then skip the check
			//since its not being exported from source and this is really possible as we don't allow changing table-list in the middle of the migration
			log.Infof("Root table %s is not in the import table list, skipping check", root)
			return true, nil
		}
		for _, leaf := range leaves {
			if !checkIfTableExistsOnTarget(leaf) {
				leaves, ok := missingRootToLeafPartitions.Get(root)
				if !ok {
					leaves = []string{}
				}
				leaves = append(leaves, leaf)
				missingRootToLeafPartitions.Put(root, leaves)
			}
		}
		return true, nil
	})

	if len(missingRootToLeafPartitions.Keys()) > 0 {
		utils.PrintAndLogfInfo("\nWhen using '--use-partition-root false', CDC events will contain partition table names.")
		utils.PrintAndLogfInfo("The following root table partitions are not present on the target database:")
		printMissingRootToLeafPartitions(missingRootToLeafPartitions)
		utils.PrintAndLogfWarning("\nEnsure that all partitions from the source exist on the target, or use --use-partition-root true (default).")
		if !utils.AskPrompt("\nDo you want to continue anyway") {
			//ideally we should just exit but for now since this is a new feature, we will just give a prompt in case if we miss something
			utils.ErrExit("Aborting.")
		}
	}
	log.Infof("Partition consistency check passed: %v root-to-leaf partitions verified", rootToLeafPartitions)
}

func printMissingRootToLeafPartitions(missingRootToLeafPartitions *utils.StructMap[sqlname.NameTuple, []string]) {
	sortFn := func(a, b sqlname.NameTuple) bool { return a.AsQualifiedCatalogName() < b.AsQualifiedCatalogName() }
	// display-only iteration; the callback never returns an error
	_ = missingRootToLeafPartitions.IterKVSorted(sortFn, func(root sqlname.NameTuple, leaves []string) (bool, error) {
		utils.PrintAndLogfInfo("  - %s:", root.ForOutput())
		sort.Slice(leaves, func(i, j int) bool { return leaves[i] < leaves[j] })
		utils.PrintAndLogfInfo("    - %s", strings.Join(leaves, ", "))
		return true, nil
	})
}
func shouldReregisterYBNames() bool {
	actualDataImportStarted := false
	switch importerRole {
	case TARGET_DB_IMPORTER_ROLE:
		statusRecord, err := metaDB.GetImportDataStatusRecord()
		if err != nil {
			utils.ErrExit("failed to get import data status record: %w", err)
		}
		actualDataImportStarted = statusRecord.ImportDataStarted
	case IMPORT_FILE_ROLE:
		statusRecord, err := metaDB.GetImportDataFileStatusRecord()
		if err != nil {
			utils.ErrExit("failed to get import data status record: %w", err)
		}
		actualDataImportStarted = statusRecord.ImportDataStarted
	default:
		//for other importers we shouldn't re-register as this is for YB names and other importers are source-replica / source
		return false

	}
	return (bool(startClean) || !actualDataImportStarted)
}

func setImportTypeAndIdentityColumnMetaDBKeyForImporterRole(importerRole string) error {

	record, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		return goerrors.Errorf("Failed to get migration status record: %w", err)
	}

	switch importerRole {
	case TARGET_DB_IMPORTER_ROLE:
		importType = record.ExportTypeFromSource
		identityColumnsMetaDBKey = metadb.TARGET_DB_IDENTITY_COLUMNS_KEY
	case SOURCE_REPLICA_DB_IMPORTER_ROLE:
		if record.FallbackEnabled {
			return goerrors.Errorf("cannot import data to source-replica. Fall-back workflow is already enabled.")
		}
		if record.ExportTypeFromSource == CHANGES_ONLY {
			return goerrors.Errorf("cannot import data to source-replica. Export type is changes-only.")
		}
		updateFallForwardEnabledInMetaDB()
		identityColumnsMetaDBKey = metadb.FF_DB_IDENTITY_COLUMNS_KEY
	case SOURCE_DB_IMPORTER_ROLE:
		identityColumnsMetaDBKey = metadb.SOURCE_DB_IDENTITY_COLUMNS_KEY

	}
	return nil
}

func checkImportDataPermissions() {
	// If import to source on PG, check if triggers and FKs are disabled
	fkAndTriggersCheckFailed := false
	if importerRole == SOURCE_DB_IMPORTER_ROLE {
		enabledTriggers, enabledFks, err := tdb.GetEnabledTriggersAndFks()
		if err != nil {
			utils.ErrExit("Failed to check if triggers and FKs are enabled: %w", err)
		}
		if len(enabledTriggers) > 0 || len(enabledFks) > 0 {
			if len(enabledTriggers) > 0 {
				utils.PrintAndLogf("%s [%s]", color.RedString("\nEnabled Triggers:"), strings.Join(enabledTriggers, ", "))
			}
			if len(enabledFks) > 0 {
				utils.PrintAndLogf("%s [%s]", color.RedString("\nEnabled Foreign Keys:"), strings.Join(enabledFks, ", "))
			}
			fmt.Printf("\n%s", color.RedString("Disable the above triggers and FKs before importing data.\n"))
			fkAndTriggersCheckFailed = true
			fmt.Println("\nCheck the documentation to disable triggers and FKs:", color.BlueString("https://docs.yugabyte.com/preview/yugabyte-voyager/migrate/live-fall-back/#cutover-to-the-target"))
		}
	}

	missingPermissions, err := tdb.GetMissingImportDataPermissions(importerRole == SOURCE_REPLICA_DB_IMPORTER_ROLE)
	if err != nil {
		utils.ErrExit("Failed to get missing import data permissions: %w", err)
	}
	if len(missingPermissions) > 0 {
		// Not printing the target db is missing permissions message for YB
		// In YB we only check whether he user is a superuser and hence print only in the case where target db is not YB
		// In case of fall forward too we only run superuser checks and hence print only in the case where fallback is enabled
		if tconf.TargetDBType != YUGABYTEDB && !(importerRole == SOURCE_REPLICA_DB_IMPORTER_ROLE) {
			utils.PrintAndLog(color.RedString("\nPermissions and configurations missing in the target database for importing data:"))
		}
		output := strings.Join(missingPermissions, "\n")
		utils.PrintAndLog(output)

		var link string
		switch importerRole {
		case SOURCE_REPLICA_DB_IMPORTER_ROLE:
			link = "https://docs.yugabyte.com/preview/yugabyte-voyager/migrate/live-fall-forward/#prepare-source-replica-database"
		case SOURCE_DB_IMPORTER_ROLE:
			link = "https://docs.yugabyte.com/preview/yugabyte-voyager/migrate/live-fall-back/#prepare-the-source-database"
		default:
			if changeStreamingIsEnabled(importType) {
				link = "https://docs.yugabyte.com/preview/yugabyte-voyager/migrate/live-migrate/#prepare-the-target-database"
			} else {
				link = "https://docs.yugabyte.com/preview/yugabyte-voyager/migrate/migrate-steps/#prepare-the-target-database"
			}
		}
		fmt.Println("\nCheck the documentation to prepare the database for migration:", color.BlueString(link))

		// Prompt user to continue if missing permissions only if fk and triggers check did not fail
		if fkAndTriggersCheckFailed {
			utils.ErrExit("Please grant the required permissions and retry the import.")
		} else if !utils.AskPrompt("\nDo you want to continue anyway") {
			utils.ErrExit("Please grant the required permissions and retry the import.")
		}
	} else {
		// If only fk and triggers check failed just simply error out
		if fkAndTriggersCheckFailed {
			utils.ErrExit("")
		} else {
			log.Info("The target database has the required permissions for importing data.")
		}
	}
}

func startExportDataFromTargetIfRequired() {
	if !isFallbackEnabledOrFallForwardEnabled() {
		return
	}

	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		utils.ErrExit("could not fetch MigrationStatusRecord: %w", err)
	}

	lockFile.Unlock() // unlock export dir from import data cmd before switching current process to ff/fb sync cmd

	//for the main iteration we won't get any target excluded columns here so it will no op
	//but for the case where fallback is starting here for the iterations we will have it stored and hence it will fetch
	//and use that
	targetExcluded, err := getTargetExporterExcludedColumns(metaDB)
	if err != nil {
		utils.ErrExit("%w", err)
	}
	cmd := generateExportDataFromTargetCommand(msr, targetExcluded)

	cmdStr := "TARGET_DB_PASSWORD=*** " + utils.ShellQuoteCommand(cmd)

	msg := "Starting fallback flow from target to source"
	if msr.IterationNo > 0 {
		msg += fmt.Sprintf(" on iteration %d", msr.IterationNo)
	}
	utils.PrintfInfo("\n%s\n", msg)

	utils.PrintAndLogf("Starting export data from target with command:\n %s", color.GreenString(cmdStr))

	binary, lookErr := exec.LookPath(os.Args[0])
	if lookErr != nil {
		utils.ErrExit("could not find yb-voyager: %w", lookErr)
	}
	env := os.Environ()
	env = slices.Insert(env, 0, "TARGET_DB_PASSWORD="+tconf.Password)

	sendImportDataPayloadToCallhomeAndControlPlane()

	// Exec replaces the process, so events still queued would be lost.
	controlPlane.Finalize()
	execErr := syscall.Exec(binary, cmd, env)
	if execErr != nil {
		utils.ErrExit("failed to run yb-voyager export data from target: %w\n Please re-run with command :\n%s", execErr, cmdStr)
	}
}

func generateExportDataFromTargetCommand(msr *metadb.MigrationStatusRecord, targetExcluded map[string][]string) []string {
	cmd := []string{"yb-voyager", "export", "data", "from", "target"}

	arguments := generateGlobalExportImportArguments()
	cmd = append(cmd, arguments...)

	if msr.UseYBgRPCConnector {
		//if using gRPC connector, set some overrides for the command like target ssl related
		if tconf.SSLMode == "prefer" || tconf.SSLMode == "allow" {
			utils.PrintAndLog(color.RedString("Warning: SSL mode '%s' is not supported for 'export data from target' yet. Downgrading it to 'disable'.\nIf you don't want these settings you can restart the 'export data from target' with a different value for --target-ssl-mode and --target-ssl-root-cert flag.", source.SSLMode))
			tconf.SSLMode = "disable"
		}
		cmd = append(cmd, "--target-ssl-mode", tconf.SSLMode)
		if tconf.SSLRootCert != "" {
			cmd = append(cmd, "--target-ssl-root-cert", tconf.SSLRootCert)
		}
	}
	// copyExcludedColumnsToNextIteration carries this set over, and the target exporter refuses a different set on resume.
	if len(targetExcluded) > 0 {
		cmd = append(cmd, "--exclude-column-list", formatExcludeColumnList(targetExcluded))
	}
	if utils.DoNotPrompt {
		cmd = append(cmd, "--yes")
	}
	return cmd
}

type ImportFileTask struct {
	ID           int
	FilePath     string
	TableNameTup sqlname.NameTuple
	RowCount     int64
	FileSize     int64
}

func (task *ImportFileTask) String() string {
	return fmt.Sprintf("{ID: %d, FilePath: %s, TableName: %s, RowCount: %d, FileSize: %d}", task.ID, task.FilePath, task.TableNameTup.ForOutput(), task.RowCount, task.FileSize)
}

// func quoteTableNameIfRequired() {
// 	if tconf.TargetDBType != ORACLE {
// 		return
// 	}
// 	for _, fileEntry := range dataFileDescriptor.DataFileList {
// 		if sqlname.IsQuoted(fileEntry.TableName) {
// 			continue
// 		}
// 		if sqlname.IsReservedKeywordOracle(fileEntry.TableName) ||
// 			(sqlname.IsCaseSensitive(fileEntry.TableName, ORACLE)) {
// 			newTableName := fmt.Sprintf(`"%s"`, fileEntry.TableName)
// 			if dataFileDescriptor.TableNameToExportedColumns != nil {
// 				dataFileDescriptor.TableNameToExportedColumns[newTableName] = dataFileDescriptor.TableNameToExportedColumns[fileEntry.TableName]
// 				delete(dataFileDescriptor.TableNameToExportedColumns, fileEntry.TableName)
// 			}
// 			fileEntry.TableName = newTableName
// 		}
// 	}
// }

func discoverFilesToImport() []*ImportFileTask {
	result := []*ImportFileTask{}
	if dataFileDescriptor.DataFileList == nil {
		utils.ErrExit("It looks like the data is exported using older version of Voyager. Please use matching version to import the data.")
	}

	for i, fileEntry := range dataFileDescriptor.DataFileList {
		if fileEntry.RowCount == 0 {
			// In case of PG Live migration  pg_dump and dbzm both are used and we don't skip empty tables
			// but pb hangs for empty so skipping empty tables in snapshot import
			continue
		}

		//using the LookupTableNameAndIgnoreIfTargetNotFound if there are tables in descriptor which are not present in the target
		//for such tables we will not get target table hence we will ask users to exclude them in table-list flags
		tableName, err := namereg.NameReg.LookupTableNameAndIgnoreIfTargetNotFoundBasedOnRole(fileEntry.TableName)
		if err != nil {
			utils.ErrExit("lookup table name from name registry: %w", err)
		}
		task := &ImportFileTask{
			ID:           i,
			FilePath:     fileEntry.FilePath,
			TableNameTup: tableName,
			RowCount:     fileEntry.RowCount,
			FileSize:     fileEntry.FileSize,
		}
		result = append(result, task)
	}
	return result
}

func applyTableListFilter(importFileTasks []*ImportFileTask) []*ImportFileTask {
	result := []*ImportFileTask{}

	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		utils.ErrExit("could not fetch migration status record: %w", err)
	}
	source = *msr.SourceDBConf
	_, noDefaultSchema := getDefaultSourceSchemaName()

	allTables := lo.Uniq(lo.Map(importFileTasks, func(task *ImportFileTask, _ int) sqlname.NameTuple {
		return task.TableNameTup
	}))
	slices.SortFunc(allTables, func(a, b sqlname.NameTuple) int {
		if a.ForKey() < b.ForKey() {
			return -1 // a is less than b
		} else if a.ForKey() > b.ForKey() {
			return 1 // a is greater than b
		}
		return 0 // a is equal to b
	})
	log.Infof("allTables: %v", allTables)

	findPatternMatchingTables := func(pattern string) []sqlname.NameTuple {
		result := lo.Filter(allTables, func(tableNameTup sqlname.NameTuple, _ int) bool {
			matched, err := tableNameTup.MatchesPattern(pattern)
			if err != nil {
				utils.ErrExit("Invalid table name pattern: %q: %w", pattern, err)
			}
			return matched
		})
		return result
	}

	extractTableList := func(flagTableList, listName string) ([]sqlname.NameTuple, []string) {
		tableList := utils.CsvStringToSlice(flagTableList)
		var result []sqlname.NameTuple
		var unqualifiedTables []string
		var unknownTables []string
		for _, table := range tableList {
			if noDefaultSchema && len(strings.Split(table, ".")) == 1 {
				unqualifiedTables = append(unqualifiedTables, table)
				continue
			}

			matchingTables := findPatternMatchingTables(table)
			if len(matchingTables) == 0 {
				unknownTables = append(unknownTables, table) //so that unknown check can be done later
			} else {
				result = append(result, matchingTables...)
			}
		}
		if len(unqualifiedTables) > 0 {
			utils.ErrExit("Qualify following table names in the %s list with schema-name: %v", listName, unqualifiedTables)
		}
		log.Infof("%s tableList: %v", listName, result)
		return result, unknownTables
	}

	includeList, unknownInclude := extractTableList(tconf.TableList, "include")
	excludeList, unknownExclude := extractTableList(tconf.ExcludeTableList, "exclude")
	allUnknown := append(unknownInclude, unknownExclude...)
	if len(allUnknown) > 0 {
		utils.PrintAndLogf("Unknown table names in the table-list: %v", allUnknown)
		tablesPresentInTarget := lo.Filter(allTables, func(t sqlname.NameTuple, _ int) bool {
			return t.TargetTableAvailable()
		})
		utils.PrintAndLogf("Valid table names are: %v", lo.Map(tablesPresentInTarget, func(t sqlname.NameTuple, _ int) string {
			//For the tables that are present in target, we will display the current table name (i.e. as per target table name) properly
			return t.ForOutput()
		}))
		utils.ErrExit("Please fix the table names in table-list and retry.")
	}

	tablesNotPresentInTarget := []sqlname.NameTuple{}

	for _, task := range importFileTasks {
		if len(includeList) > 0 && !slices.Contains(includeList, task.TableNameTup) {
			log.Infof("Skipping table %q (fileName: %s) as it is not in the include list", task.TableNameTup, task.FilePath)
			continue
		}
		if len(excludeList) > 0 && slices.Contains(excludeList, task.TableNameTup) {
			log.Infof("Skipping table %q (fileName: %s) as it is in the exclude list", task.TableNameTup, task.FilePath)
			continue
		}
		if !task.TableNameTup.TargetTableAvailable() && !changeStreamingIsEnabled(importType) {
			//If table not exclude and not present in target then we will ask users to exclude them in table-list flags
			//for offline migration only as for live we don't support table-list flags so this doesn't matter for that
			//and we can assume that all export side tables should be present in target
			tablesNotPresentInTarget = append(tablesNotPresentInTarget, task.TableNameTup)
			continue
		}
		result = append(result, task)
	}
	if len(tablesNotPresentInTarget) > 0 {
		utils.PrintAndLogfInfo("\nFollowing source tables are not present in the target database:\n%v", strings.Join(lo.Map(tablesNotPresentInTarget, func(t sqlname.NameTuple, _ int) string {
			return t.ForKey()
		}), ","))
		utils.ErrExit("Create these tables in the target database or exclude the tables in table-list flags if you don't want to import them.")
	}
	return result
}

func setupImportDataObservability() error {
	if err := startMetricsServer(importerRole, migrationUUID); err != nil {
		return goerrors.Errorf("Failed to start metrics server: %w", err)
	}
	if callhome.SendDiagnostics {
		callhomeMetricsCollector = callhome.NewImportDataMetricsCollector(anonymizer)
	}
	return nil
}

func updateImportDataStartedAndSomeConfigsInMetaDB() error {
	switch importerRole {
	case TARGET_DB_IMPORTER_ROLE:
		log.Infof("updating import data started in meta db with cdc-partition-key: %s, overrides: %q", cdcPartitionKey, cdcPartitionKeyOverrides)
		err := metaDB.UpdateImportDataStatusRecord(func(record *metadb.ImportDataStatusRecord) {
			record.ImportDataStarted = true
			record.CdcPartitioningStrategyConfig = cdcPartitionKey
			record.CdcPartitionKeyOverridesConfig = cdcPartitionKeyOverrides
		})
		if err != nil {
			return goerrors.Errorf("Failed to update import data status record: %w", err)
		}
		err = metaDB.UpdateMigrationStatusRecord(func(record *metadb.MigrationStatusRecord) {
			record.ImportDataToTargetStarted = true
		})
		if err != nil {
			return goerrors.Errorf("failed to update migration status record: %w", err)
		}

	case IMPORT_FILE_ROLE:
		err := metaDB.UpdateImportDataFileStatusRecord(func(record *metadb.ImportDataFileStatusRecord) {
			record.ImportDataStarted = true
		})
		if err != nil {
			return goerrors.Errorf("Failed to update import data file status record: %w", err)
		}
	case SOURCE_DB_IMPORTER_ROLE:
		err := metaDB.UpdateMigrationStatusRecord(func(record *metadb.MigrationStatusRecord) {
			record.ImportDataToSourceStarted = true
		})
		if err != nil {
			return goerrors.Errorf("failed to update migration status record: %w", err)
		}
	}
	return nil
}

func initialiseErrorHandler(errorPolicy importdata.ErrorPolicy) (importdata.ImportDataErrorHandler, error) {
	exportDirDataDir := filepath.Join(exportDir, "data")
	errorHandler, err := importdata.GetImportDataErrorHandler(errorPolicy, exportDirDataDir, importerRole)
	if err != nil {
		return nil, goerrors.Errorf("Failed to initialize error handler: %w", err)
	}
	err = updateErrorPolicyInMetaDB(errorPolicy)
	if err != nil {
		return nil, goerrors.Errorf("Failed to update error policy in meta DB: %w", err)
	}
	return errorHandler, nil
}

func updateTargetConfInMigrationStatus() error {
	err := metaDB.UpdateMigrationStatusRecord(func(record *metadb.MigrationStatusRecord) {
		switch importerRole {
		case TARGET_DB_IMPORTER_ROLE, IMPORT_FILE_ROLE:
			record.TargetDBConf = tconf.Clone()
			record.TargetDBConf.Password = ""
			record.TargetDBConf.Uri = ""
		case SOURCE_REPLICA_DB_IMPORTER_ROLE:
			record.SourceReplicaDBConf = tconf.Clone()
			record.SourceReplicaDBConf.Password = ""
			record.SourceReplicaDBConf.Uri = ""
		case SOURCE_DB_IMPORTER_ROLE:
			record.SourceDBAsTargetConf = tconf.Clone()
			record.SourceDBAsTargetConf.Password = ""
			record.SourceDBAsTargetConf.Uri = ""
		default:
			panic(fmt.Sprintf("unsupported importer role: %s", importerRole))
		}
	})
	if err != nil {
		return goerrors.Errorf("Failed to update target conf in migration status record: %w", err)
	}
	return nil
}

func prepareTargetDBForImport() error {
	//init target db connection pool
	err := tdb.InitConnPool()
	if err != nil {
		return goerrors.Errorf("Failed to initialize the target DB connection pool: %w", err)
	}

	//start adaptive parallelism
	var adaptiveParallelismStarted bool
	adaptiveParallelismStarted, err = startAdaptiveParallelism(tconf.AdaptiveParallelismMode, callhomeMetricsCollector)
	if err != nil {
		return goerrors.Errorf("Failed to start adaptive parallelism: %w", err)
	}
	//start monitoring target YB health
	err = startMonitoringTargetYBHealth()
	if err != nil {
		return goerrors.Errorf("Failed to start monitoring health: %w", err)
	}
	if adaptiveParallelismStarted {
		utils.PrintAndLogf("Using 1-%d parallel jobs (adaptive)", tconf.MaxParallelism)
	} else {
		utils.PrintAndLogf("Using %d parallel jobs.", tconf.Parallelism)
	}

	targetDBVersion := tdb.GetVersion()
	fmt.Printf("%s version: %s\n", tconf.TargetDBType, targetDBVersion)

	//create voyager metadata schema
	err = tdb.CreateVoyagerSchema()
	if err != nil {
		return goerrors.Errorf("Failed to create voyager metadata schema on target DB: %w", err)
	}
	return nil
}

func handleStartCleanForSnapshot(state *ImportDataState, importFileTasks []*ImportFileTask, errorHandler importdata.ImportDataErrorHandler) error {
	cleanImportState(state, importFileTasks)
	err := cleanStoredErrors(errorHandler, importFileTasks)
	if err != nil {
		return goerrors.Errorf("Failed to clean stored errors: %w", err)
	}
	return nil
}

func initialiseImportTableList(importFileTasks []*ImportFileTask, msr *metadb.MigrationStatusRecord) ([]*ImportFileTask, []sqlname.NameTuple, error) {
	var err error
	if changeStreamingIsEnabled(importType) {
		if tconf.TableList != "" || tconf.ExcludeTableList != "" {
			utils.ErrExit("--table-list and --exclude-table-list are not supported for live migration. Re-run the command without these flags.")
		}
		//For live migration we need to use the source table list to get the import table list
		//as we don't suport filtering tables in import data for live migration so it might be okay to use source side list
		//and one more reason of using that is empty tables which are not present in datafile descriptor but we need to have them in
		// import list for live migration as streaming changes will be done for them
		importTableList, err = getInitialImportTableListForLive(msr.TableListExportedFromSource)
		if err != nil {
			return nil, nil, goerrors.Errorf("Failed to get import table list: %w", err)
		}
		checkTablesPresentInTarget(importTableList) //to check whether tables exist or not we should use importTableList in live migration case as it includes all the tables being migration e.e.g mepty tables etc..

		// When '--use-partition-root false', verify that partitions are consistent between source and target
		if !importUsePartitionRoot {
			checkPartitionConsistency(msr, importTableList)
		}
		return importFileTasks, importTableList, nil
	}
	//for offline migration we need to use the import file tasks to get the import table list
	//as that is the one where we filter the tables via table-list flags
	//we don't need empty tables in offline case, data migration doesn't matter for them
	//Table list after applying table list filter
	importFileTasks = applyTableListFilter(importFileTasks)
	importTableList = importFileTasksToTableNameTuples(importFileTasks)

	return importFileTasks, importTableList, nil
}

func initialiseValueConverter(importTableList []sqlname.NameTuple, msr *metadb.MigrationStatusRecord) error {
	var err error
	if msr.IsSnapshotExportedViaDebezium() {
		valueConverter, err = dbzm.NewSnapshotPhaseValueConverter(exportDir, tdb, tconf, importerRole, msr.SourceDBConf.DBType, importTableList)
	} else {
		valueConverter, err = dbzm.NewSnapshotPhaseNoOpValueConverter()
	}
	if err != nil {
		return goerrors.Errorf("Failed to create value converter: %w", err)
	}

	TableNameToSchema, err = valueConverter.GetTableNameToSchema()
	if err != nil {
		return goerrors.Errorf("Failed to get table name to schema: %w", err)
	}
	return nil
}

func handleIdentityColumns(importTableList []sqlname.NameTuple) error {
	err := fetchAndStoreGeneratedAlwaysIdentityColumnsInMetadb(importTableList)
	if err != nil {
		return goerrors.Errorf("Failed to fetch and store generated always identity columns: %w", err)
	}
	err = disableGeneratedAlwaysAsIdentityColumns()
	if err != nil {
		return goerrors.Errorf("Failed to disable generated always identity columns: %w", err)
	}
	return nil
}

func importSnapshotData(msr *metadb.MigrationStatusRecord, errorHandler importdata.ImportDataErrorHandler,
	state *ImportDataState, importFileTasks []*ImportFileTask, importTableList []sqlname.NameTuple) error {
	var err error
	var pendingTasks, completedTasks []*ImportFileTask

	if startClean {
		pendingTasks = importFileTasks
	} else {
		pendingTasks, completedTasks, err = classifyTasksForImport(state, importFileTasks)
		if err != nil {
			utils.ErrExit("Failed to classify tasks: %w", err)
		}
	}
	log.Infof("pending tasks: %v", pendingTasks)
	log.Infof("completed tasks: %v", completedTasks)

	err = runPKConflictModeGuardrails(state, importFileTasks)
	if err != nil {
		utils.ErrExit("Error checking PK conflict mode on fresh start: %w", err)
	}

	err = initialiseValueConverter(importTableList, msr)
	if err != nil {
		utils.ErrExit("Failed to initialize value converter: %w", err)
	}

	utils.PrintAndLogf("Already imported tables: %v", importFileTasksToTableNames(completedTasks))
	if len(pendingTasks) == 0 {
		utils.PrintAndLogf("All the tables are already imported, nothing left to import\n")
		return nil
	}
	utils.PrintAndLogf("Tables to import: %v", importFileTasksToTableNames(pendingTasks))
	err = prepareTableToColumns(pendingTasks) //prepare the tableToColumns map
	if err != nil {
		utils.ErrExit("failed to prepare table to columns: %w", err)
	}
	maxParallelConns, err := getMaxParallelConnections()
	if err != nil {
		utils.ErrExit("Failed to get max parallel connections: %w", err)
	}
	if !tconf.AdaptiveParallelismMode.IsEnabled() {
		// Adaptive parallelism emits this gauge itself once it starts polling;
		// for a fixed --parallel-jobs run there's no such poller, so emit once here.
		metrics.Get().SetImportParallelism(importerRole, maxParallelConns)
	}
	importDataAllTableMetrics := createInitialImportDataTableMetrics(importFileTasks, pendingTasks)
	if importerRole == TARGET_DB_IMPORTER_ROLE {
		controlPlane.UpdateImportedRowCount(importDataAllTableMetrics)
	}

	useTaskPicker := utils.GetEnvAsBool("YBVOYAGER_USE_TASK_PICKER_FOR_IMPORT", true)
	if useTaskPicker {
		maxColocatedBatchesInProgress := utils.GetEnvAsInt("YBVOYAGER_MAX_COLOCATED_BATCHES_IN_PROGRESS", 3)
		err := importTasksViaTaskPicker(pendingTasks, state, progressReporter,
			maxParallelConns, maxParallelConns, maxColocatedBatchesInProgress, msr.IsSnapshotExportedViaDebezium(),
			maxConcurrentBatchProductionsConfig, bool(enableRandomBatchProduction),
			errorHandler, callhomeMetricsCollector)
		if err != nil {
			utils.ErrExit("Failed to import tasks via task picker. %w", err)
		}
	} else {
		poolSize := maxParallelConns * 2
		for _, task := range pendingTasks {
			// The code can produce `poolSize` number of batches at a time. But, it can consume only
			// `parallelism` number of batches at a time.
			batchImportPool = pool.New().WithMaxGoroutines(poolSize)
			log.Infof("created batch import pool of size: %d", poolSize)

			batchProducer, err := NewSequentialFileBatchProducer(task, state, msr.IsSnapshotExportedViaDebezium(), errorHandler, progressReporter)
			if err != nil {
				utils.ErrExit("Failed to create batch producer: %w", err)
			}

			taskImporter, err := NewFileTaskImporter(task, state, batchProducer, batchImportPool, progressReporter, nil, false, errorHandler, callhomeMetricsCollector)
			if err != nil {
				utils.ErrExit("Failed to create file task importer: %w", err)
			}

			for !taskImporter.AllBatchesSubmitted() {
				err := taskImporter.ProduceAndSubmitNextBatchToWorkerPool()
				if err != nil {
					utils.ErrExit("Failed to submit next batch: task:%v err: %w", task, err)
				}
			}

			batchImportPool.Wait() // wait for file import to finish
			taskImporter.PostProcess()
		}
		time.Sleep(time.Second * 2)
	}

	return nil
}

func importData(importFileTasks []*ImportFileTask, errorPolicy importdata.ErrorPolicy) {
	errorHandler, err := initialiseErrorHandler(errorPolicy)
	if err != nil {
		utils.ErrExit("Failed to initialize error policy and error handler: %w", err)
	}

	// Decided before the snapshot import changes the file states it reads.
	snapshotEvents := sendNoSnapshotImportEvents
	if importerRole == TARGET_DB_IMPORTER_ROLE {
		snapshotEvents = snapshotImportEventsToSend(importType, bool(startClean), importFileTasks, NewImportDataState(exportDir).GetFileImportState)
	}
	switch snapshotEvents {
	case sendSnapshotImportStartedAndDone:
		sendSnapshotImportStartedEvent()
	case sendSnapshotImportDoneOnly:
		sendSnapshotImportCompletedEvent()
	}
	err = updateTargetConfInMigrationStatus()
	if err != nil {
		utils.ErrExit("Failed to update target conf in migration status record: %w", err)
	}
	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		utils.ErrExit("Failed to get migration status record: %w", err)
	}
	//create progress reporter
	progressReporter = NewImportDataProgressReporter(bool(disablePb))

	err = prepareTargetDBForImport()
	if err != nil {
		utils.ErrExit("Failed to prepare target DB for import: %w", err)
	}
	// Fetch the primary-key columns of the import tables from the target (before snapshot) so
	// they can be passed to streamChanges and the conflict-detection cache without re-querying
	// during streaming. Also fails fast if any import table has no primary key.
	// Runs before start-clean so a refused run has not truncated tables or reset import state.
	importTableToPKColumns, err := getPrimaryKeyColumnsForImportTables(importTableList)
	if err != nil {
		utils.ErrExit("Failed to get primary key columns for import tables: %w", err)
	}

	state := NewImportDataState(exportDir)

	err = clearMigrationStateForImportDataStartClean(state, importFileTasks, errorHandler)
	if err != nil {
		utils.ErrExit("Failed to clean MigrationStatusRecord for import data start clean: %w", err)
	}

	var tableToUniqueIndexes *utils.StructMap[sqlname.NameTuple, []tgtdb.UniqueIndex]
	if changeStreamingIsEnabled(importType) {
		tableToUniqueIndexes, err = tdb.GetTableToUniqueIndexesMap(importTableList)
		if err != nil {
			utils.ErrExit("Failed to get table unique indexes map from target: %s", err)
		}
	}
	// Validate/resolve cdc-partition-key (+ overrides) and persist the per-table map
	// before snapshot so bad configs fail fast (not at streamChanges).
	// Runs after start-clean so a cleared map is recomputed for the new run.
	// Must run before updateImportDataStartedInMetaDB so a failed prepare does not
	// lock change-guard / ImportDataStarted for a config that never took effect.
	err = prepareCdcPartitionKey(importTableList, tableToUniqueIndexes)
	if err != nil {
		utils.ErrExit("Failed to prepare cdc-partition-key: %w", err)
	}

	//updating the metadb after the startclean clears any required metadb state
	err = updateImportDataStartedAndSomeConfigsInMetaDB()
	if err != nil {
		utils.ErrExit("Failed to update import data started in meta DB: %w", err)
	}

	if state.HasExistingState() {
		utils.PrintAndLogf("\nResuming import of data in %q database", tconf.DBName)
	} else {
		utils.PrintAndLogf("\nimport of data in %q database started", tconf.DBName)
	}

	if msr.SourceDBConf != nil {
		source = *msr.SourceDBConf
	}

	// Handle identity columns before snapshot import for Oracle targets (source-replica/source)
	// Oracle requires GENERATED ALWAYS columns to be converted to GENERATED BY DEFAULT for COPY to work
	if identityColumnsNeedHandlingForSnapshotImport() {
		err = handleIdentityColumns(importTableList)
		if err != nil {
			utils.ErrExit("Failed to handle identity columns: %w", err)
		}
	}

	// Import snapshots
	if importSnapshotRequired() {
		err = importSnapshotData(msr, errorHandler, state, importFileTasks, importTableList)
		if err != nil {
			utils.ErrExit("failed to import snapshot data: %w", err)
		}
		utils.PrintAndLogf("snapshot data import complete\n\n")
		// Live: the snapshot is done here; what follows is the changes phase.
		if snapshotEvents == sendSnapshotImportStartedAndDone && changeStreamingIsEnabled(importType) {
			sendSnapshotImportCompletedEvent()
		}
	}

	if changeStreamingIsEnabled(importType) {
		// For non-Oracle targets (YugabyteDB/PostgreSQL), handle identity columns before streaming phase
		// For Oracle targets, this was already done before snapshot import
		if !identityColumnsNeedHandlingForSnapshotImport() {
			err = handleIdentityColumns(importTableList)
			if err != nil {
				utils.ErrExit("Failed to handle identity columns: %w", err)
			}
		}
		if importSnapshotRequired() {
			displayImportedRowCountSnapshot(state, importFileTasks, errorHandler)
		}
		err = streamChanges(state, importTableList, importTableToPKColumns, tableToUniqueIndexes)
		if err != nil {
			utils.ErrExit("Failed to stream changes to %s: %w", tconf.TargetDBType, err)
		}
		err = postCutoverProcessing(importTableList)
		if err != nil {
			utils.ErrExit("failed to post cutover processing: %w", err)
		}
		utils.PrintAndLog("\nRun the following command to get the current report of the migration:\n" +
			color.CyanString("yb-voyager get data-migration-report --export-dir %q", exportDir))
	} else {
		err = postSnapshotImportProcessing(msr, importTableList)
		if err != nil {
			utils.ErrExit("failed to post snapshot import processing: %w", err)
		}
		displayImportedRowCountSnapshot(state, importFileTasks, errorHandler)
	}
	fmt.Printf("\nImport data complete.\n")
}

func postSnapshotImportProcessing(msr *metadb.MigrationStatusRecord, importTableList []sqlname.NameTuple) error {
	err := restoreSequencesInOfflineMigration(msr, importTableList)
	if err != nil {
		return goerrors.Errorf("failed to restore sequences: %w", err)
	}
	return nil
}

func postCutoverProcessing(importTableList []sqlname.NameTuple) error {
	utils.PrintAndLogfInfo("Processing cutover initiate request...\n")
	status, err := dbzm.ReadExportStatus(filepath.Join(exportDir, "data", "export_status.json"))
	if err != nil {
		return goerrors.Errorf("failed to read export status for restore sequences: %w", err)
	}

	// in case of live migration sequences are restored after cutover
	err = restoreSequencesInLiveMigration(status.Sequences)
	if err != nil {
		return goerrors.Errorf("failed to restore sequences: %w", err)
	}

	err = restoreGeneratedIdentityColumns(importTableList)
	if err != nil {
		return goerrors.Errorf("failed to restore generated columns: %w", err)
	}

	utils.PrintAndLogf("Completed streaming all relevant changes to %s", tconf.TargetDBType)

	switch importerRole {
	case TARGET_DB_IMPORTER_ROLE:
		injectCutoverToTargetImporterPreMarkProcessed()
	case SOURCE_DB_IMPORTER_ROLE:
		injectCutoverToSourceImporterPreMarkProcessed()
	}

	err = markCutoverProcessed(importerRole)
	if err != nil {
		return goerrors.Errorf("failed to mark cutover as processed: %w", err)
	}

	if importerRole == SOURCE_DB_IMPORTER_ROLE {
		injectCutoverToSourceImporterPostMarkProcessed()
	}
	if importerRole == TARGET_DB_IMPORTER_ROLE {
		sendCutoverImportProcessedEvent()
		injectCutoverToTargetImporterPostMarkProcessed()
	}

	//Waiting for the cutover of the export data from target to mark the cutover as processed for the importer role
	//so that we continue the anything required after post cutover processing only when the cutover for both the commands are completed
	//next step will be the initialise the next iteration and then mark the latest iteration number in the MSR. so this is required now to wait first
	err = waitUntilCutoverProcessedByCorrespondingExporterForImporter(importerRole)
	if err != nil {
		return goerrors.Errorf("failed to wait until cutover processed by exporter: %w", err)
	}
	return nil
}

func waitUntilCutoverProcessedByCorrespondingExporterForImporter(importerRole string) error {
	timeout := 2 * time.Minute
	startTime := time.Now()
	if importerRole == TARGET_DB_IMPORTER_ROLE {
		utils.PrintAndLogfInfo("\nWaiting for export data from source to complete...")
	} else {
		utils.PrintAndLogfInfo("\nWaiting for export data from target to complete...")
	}
	for {
		if time.Since(startTime) > timeout {
			if importerRole == TARGET_DB_IMPORTER_ROLE {
				return goerrors.Errorf("timeout waiting for cutover export data from source to complete. Ensure 'export data from source' is running, then re-run this command.")
			} else {
				return goerrors.Errorf("timeout waiting for cutover export data from target to complete. Ensure 'export data from target' is running, then re-run this command.")
			}
		}
		record, err := metaDB.GetMigrationStatusRecord()
		if err != nil {
			return fmt.Errorf("failed to get migration status record: %w", err)
		}
		switch importerRole {
		case SOURCE_DB_IMPORTER_ROLE:
			if record.CutoverToSourceProcessedByTargetExporter {
				return nil
			}
		case TARGET_DB_IMPORTER_ROLE:
			if record.CutoverProcessedBySourceExporter {
				return nil
			}
		case SOURCE_REPLICA_DB_IMPORTER_ROLE:
			if record.CutoverToSourceReplicaProcessedByTargetExporter {
				return nil
			}
		default:
			return goerrors.Errorf("invalid importer role: %s", importerRole)
		}
		time.Sleep(2 * time.Second)
	}
}

/*
getPrimaryKeyColumnsForImportTables fetches the primary-key columns of every import table
from the target DB (in one batched query) so they can be threaded into the streaming
conflict-detection cache.

It is called once near the start of importData (for the target PG→YB live path only; other
paths return an empty map since conflict detection does not run for them). Because importData
runs in the same process before streamChanges on both the first run and resume, the map does
not need to be persisted in metaDB.

It also fails fast, before the snapshot import, if any import table has no primary key on the
target, since conflict detection keys on it. For a table routed by a custom partition key this
is essential: custom routing adds the PK as a synthetic unique index for conflict detection (a
recycled PK across different custom keys must be serialized), so a custom-key table without a
PK cannot be made correct. With --use-partition-root true, events are applied on the root, so a
partitioned root without its own PK has no key: its leaves' PK is not unique across partitions
(#3834).
*/
func getPrimaryKeyColumnsForImportTables(tableNames []sqlname.NameTuple) (*utils.StructMap[sqlname.NameTuple, []string], error) {
	tableToPKColumns := utils.NewStructMap[sqlname.NameTuple, []string]()

	// Only the target PG→YB live streaming path runs conflict detection and needs primary keys.
	if importerRole != TARGET_DB_IMPORTER_ROLE || !changeStreamingIsEnabled(importType) || sourceDBType != POSTGRESQL {
		return tableToPKColumns, nil
	}

	// CDC applies events on the leaves only with --use-partition-root false; on the root a leaf's
	// PK is not unique across partitions, so it must not count as the root's key.
	tableToPKColumns, err := tdb.GetPrimaryKeyColumnsForTables(tableNames, !tconf.UsePartitionRoot)
	if err != nil {
		return nil, fmt.Errorf("error getting primary key columns for import tables: %w", err)
	}

	var tablesWithoutPK []string
	for _, t := range tableNames {
		if pkColumns, _ := tableToPKColumns.Get(t); len(pkColumns) == 0 {
			tablesWithoutPK = append(tablesWithoutPK, t.ForOutput())
		}
	}
	if len(tablesWithoutPK) > 0 {
		return nil, goerrors.Errorf("table(s) %s have no primary key on the target; live migration is not allowed for these tables. "+
			"If these are partitioned tables with a primary key only on their partitions, "+
			"re-run with '--use-partition-root false' (requires YugabyteDB 2025.2.3.0 or later)", strings.Join(tablesWithoutPK, ", "))
	}

	return tableToPKColumns, nil
}

// For a fresh start but non empty tables in tableList && OnPrimaryKeyConflict is set to IGNORE -> notify user
func runPKConflictModeGuardrails(state *ImportDataState, allTasks []*ImportFileTask) error {
	// in case of ERROR mode, no need to check for non-empty tables
	// but for IGNORE or UPDATE(in future), we need to prompt user
	if tconf.OnPrimaryKeyConflictAction == constants.PRIMARY_KEY_CONFLICT_ACTION_ERROR_POLICY {
		return nil
	}

	if !isTargetDBImporter(importerRole) {
		return nil
	}

	if !isFreshStart(state, allTasks) {
		log.Info("Not a fresh start, skipping primary key conflict mode check.")
		return nil
	}

	pendingTasks := getPendingTasks(state, allTasks)
	pendingTablesList := importFileTasksToTableNameTuples(pendingTasks)
	nonEmptyTables := tdb.GetNonEmptyTables(pendingTablesList)
	if len(nonEmptyTables) == 0 {
		log.Info("No non-empty tables found in the target DB, skipping primary key conflict mode check.")
		return nil
	}

	// Snapshot always imports into the root (--use-partition-root applies only to CDC), so only the
	// root's own PK makes conflicting rows get ignored.
	tableToPKColumns, err := tdb.GetPrimaryKeyColumnsForTables(nonEmptyTables, false)
	if err != nil {
		return fmt.Errorf("failed to get primary key columns for tables: %w", err)
	}
	var nonEmptyTablesWithPK []sqlname.NameTuple
	for _, table := range nonEmptyTables {
		colList, _ := tableToPKColumns.Get(table)
		if len(colList) > 0 { // table has PK
			nonEmptyTablesWithPK = append(nonEmptyTablesWithPK, table)
		}
	}

	// all nonEmptyTables have no primary key columns
	if len(nonEmptyTablesWithPK) == 0 {
		log.Infof("No non-empty tables with primary key found in %v, skipping primary key conflict mode check.",
			sqlname.NameTupleListToStrings(nonEmptyTables))
		return nil
	}

	utils.PrintAndLogf(
		"\nTarget tables with pre-existing data: %v\n"+
			"Note that because of the config on-primary-key-conflict as 'IGNORE', rows that have a primary key conflict "+
			"with an existing row in the above set of tables will be silently ignored.\n",
		sqlname.NameTupleListToStrings(nonEmptyTablesWithPK),
	)
	if !utils.AskPrompt("Please confirm whether to proceed") {
		utils.ErrExit("Aborting import.")
	}

	return nil
}

// A fresh start is when all tasks are pending(non-zero), no started or completed tasks.
func isFreshStart(state *ImportDataState, allTasks []*ImportFileTask) bool {
	inProgressTasks := getInProgressTasks(state, allTasks)
	notStartedTasks := getNotStartedTasks(state, allTasks)
	completedTasks := getCompletedTasks(state, allTasks)

	return len(inProgressTasks) == 0 && len(completedTasks) == 0 && len(notStartedTasks) == len(allTasks)
}

// restoreGeneratedIdentityColumns enables & restores generated identity columns
// 1. GENERATED ALWAYS: Re-enables(also restores the values) 'GENERATED ALWAYS' identity columns previously disabled before import data
// 2. GENERATED BY DEFAULT: Remaining columns were always 'generated by default'; just restore their values.
func restoreGeneratedIdentityColumns(importTableList []sqlname.NameTuple) error {
	if importTableList == nil {
		return nil
	}

	err := enableGeneratedAlwaysAsIdentityColumns()
	if err != nil {
		return err
	}

	// TODO: these sequences of all identity columns are also covered as part of the RestoreSequences as well so we don't need this ALTER
	// see if we should remove it.
	err = restoreGeneratedByDefaultAsIdentityColumns(importTableList)
	if err != nil {
		return err
	}

	return nil
}

func getMaxParallelConnections() (int, error) {
	maxParallelConns := tconf.Parallelism
	if tconf.AdaptiveParallelismMode.IsEnabled() {
		// in case of adaptive parallelism, we need to use maxParalllelism * 2
		yb, ok := tdb.(*tgtdb.TargetYugabyteDB)
		if !ok {
			return 0, goerrors.Errorf("adaptive parallelism is only supported if target DB is YugabyteDB")
		}
		maxParallelConns = yb.GetNumMaxConnectionsInPool()
	}
	return maxParallelConns, nil
}

func waitIfNoBatchAvailableForAllTasks(taskPicker FileTaskPicker, taskImporters map[int]*FileTaskImporter) {
	inProgressTasks := taskPicker.InProgressTasks()
	if len(inProgressTasks) == 0 {
		return
	}

	allTasksBatchNotAvailable := true

	for _, task := range inProgressTasks {
		importer, exists := taskImporters[task.ID]
		if !exists {
			// Importer not yet created for this task - the picker has picked a new task
			// that the main loop hasn't processed yet. Don't wait, let the loop create it.
			return
		}

		if importer.IsNextBatchAvailable() {
			allTasksBatchNotAvailable = false
			break
		}
	}

	if allTasksBatchNotAvailable {
		log.Infof("No batches available for all in-progress tasks. Waiting for batch production.")
		time.Sleep(100 * time.Millisecond)
	}
}

func waitIfAllBatchesSubmittedForAllTasks(taskPicker FileTaskPicker, taskImporters map[int]*FileTaskImporter) {
	inProgressTasks := taskPicker.InProgressTasks()
	if len(inProgressTasks) == 0 {
		return
	}

	allTasksAllBatchesSubmitted := true

	for _, task := range inProgressTasks {
		importer, exists := taskImporters[task.ID]
		if !exists {
			// Importer not yet created for this task - the picker has picked a new task
			// that the main loop hasn't processed yet. Don't wait, let the loop create it.
			return
		}
		if !importer.AllBatchesSubmitted() {
			allTasksAllBatchesSubmitted = false
			break
		}
	}

	if allTasksAllBatchesSubmitted {
		log.Infof("All batches submitted for all in-progress tasks. Waiting for import completion.")
		time.Sleep(100 * time.Millisecond)
	}
}

/*
1. Initialize a worker pool. In case of TARGET_DB_IMPORTER_ROLE  or IMPORT_FILE_ROLE, also create a colocated batch import pool and a corresponding queue.
2. Create a task picker which helps the importer choose which task to process in each iteration.
3. Loop until all tasks are done:
  - Pick a task from the task picker.
  - If the task is not already being processed, create a new FileTaskImporter for the task.
  - For the task that is picked, produce the next batch and submit it to the worker pool. Worker will asynchronously import the batch.
  - If task is done, mark it as done in the task picker.
*/
func importTasksViaTaskPicker(pendingTasks []*ImportFileTask, state *ImportDataState, progressReporter *ImportDataProgressReporter,
	maxParallelConns int, maxShardedTasksInProgress int, maxColocatedBatchesInProgress int,
	isRowTransformationRequired bool, maxConcurrentBatchProductions int, enableRandomBatchProduction bool,
	errorHandler importdata.ImportDataErrorHandler, callhomeMetricsCollector *callhome.ImportDataMetricsCollector) error {

	var err error
	setupWorkerPoolAndQueue(maxParallelConns, maxColocatedBatchesInProgress)
	taskImporters := map[int]*FileTaskImporter{}
	tableTypes, err := getTableTypes(pendingTasks)
	if err != nil {
		return fmt.Errorf("get table types: %w", err)
	}

	// Initialize semaphore to limit concurrent batch productions
	concurrentBatchProductionSem := semaphore.NewWeighted(int64(maxConcurrentBatchProductions))

	var taskPicker FileTaskPicker
	// The colocation-aware task picker only applies to a real YugabyteDB
	// target. yb-amp (PostgreSQL-compatible, no colocation/tablets) and the
	// PG fall-forward/back roles use the sequential picker instead.
	if (importerRole == TARGET_DB_IMPORTER_ROLE || importerRole == IMPORT_FILE_ROLE) && tconf.TargetDBType == YUGABYTEDB {
		yb, ok := tdb.(*tgtdb.TargetYugabyteDB)
		if !ok {
			return goerrors.Errorf("expected tdb to be of type TargetYugabyteDB, got: %T", tdb)
		}
		taskPicker, err = NewColocatedCappedRandomTaskPicker(maxShardedTasksInProgress, maxColocatedBatchesInProgress, pendingTasks, state, yb, colocatedBatchImportQueue, tableTypes)
		if err != nil {
			return fmt.Errorf("create colocated aware randmo task picker: %w", err)
		}
	} else {
		taskPicker, err = NewSequentialTaskPicker(pendingTasks, state)
		if err != nil {
			return fmt.Errorf("create sequential task picker: %w", err)
		}
	}

	for taskPicker.HasMoreTasks() {
		task, err := taskPicker.Pick()
		if err != nil {
			return fmt.Errorf("get next task: %w", err)
		}
		log.Debugf("Picked task for import: %s", task)
		var taskImporter *FileTaskImporter
		var ok bool
		taskImporter, ok = taskImporters[task.ID]
		if !ok {
			taskImporter, err = createFileTaskImporter(task, state, batchImportPool, progressReporter, colocatedBatchImportQueue, tableTypes, isRowTransformationRequired, enableRandomBatchProduction, concurrentBatchProductionSem, errorHandler, callhomeMetricsCollector)
			if err != nil {
				return fmt.Errorf("create file task importer: %w", err)
			}
			log.Infof("created file task importer for table: %s, task: %v", task.TableNameTup.ForOutput(), task)
			taskImporters[task.ID] = taskImporter
		}

		if taskImporter.AllBatchesSubmitted() {
			// All batches for this task have been submitted.
			// task could have been completed (all batches imported) OR still in progress
			// in case task is done, we should inform task picker so that we stop picking that task.
			log.Debugf("All batches submitted for task: %s", task)
			taskDone, err := state.AllBatchesImported(task.FilePath, task.TableNameTup)
			if err != nil {
				return fmt.Errorf("check if all batches are imported: task: %v err :%w", task, err)
			}
			if taskDone {
				taskImporter.PostProcess()
				err = taskPicker.MarkTaskAsDone(task)
				if err != nil {
					return fmt.Errorf("mark task as done: task: %v, err: %w", task, err)
				}
				state.UnregisterFileTaskImporter(taskImporter)
				log.Infof("Import of task done: %s", task)
				continue
			}
			// Batches still being imported by workers; continue with some other task.
			waitIfAllBatchesSubmittedForAllTasks(taskPicker, taskImporters)
			continue
		}

		if !taskImporter.IsNextBatchAvailable() {
			// Picked task has no batch ready. Small sleep to prevent tight spinning
			// in case picker keeps returning tasks without batches.
			log.Debugf("No next batch available for table: %s", task.TableNameTup.ForOutput())
			waitIfNoBatchAvailableForAllTasks(taskPicker, taskImporters)
			continue
		}

		log.Infof("Producing and submitting next batch for task: %s", task)

		err = taskImporter.ProduceAndSubmitNextBatchToWorkerPool()
		if err != nil {
			return goerrors.Errorf("submit next batch: task:%v err: %w", task, err)
		}
	}
	return nil
}

func setupWorkerPoolAndQueue(maxParallelConns int, maxColocatedBatchesInProgress int) {
	shardedPoolSize := maxParallelConns * 2
	batchImportPool = pool.New().WithMaxGoroutines(shardedPoolSize)
	log.Infof("created batch import pool of size: %d", shardedPoolSize)

	if importerRole == TARGET_DB_IMPORTER_ROLE || importerRole == IMPORT_FILE_ROLE {
		colocatedBatchImportPool = pool.New().WithMaxGoroutines(maxColocatedBatchesInProgress)
		log.Infof("created colocated batch import pool of size: %d", maxColocatedBatchesInProgress)

		colocatedBatchImportQueue = make(chan func(), maxColocatedBatchesInProgress*2)

		colocatedBatchImportQueueConsumer := func() {
			// just read from channel and submit to the worker pool.
			// worker pool has a max size of maxColocatedBatchesInProgress, so it will block if all workers are busy.
			for f := range colocatedBatchImportQueue {
				colocatedBatchImportPool.Go(f)
			}
		}
		go colocatedBatchImportQueueConsumer()
	}
}

// getTableTypes returns a map of table name to table type (sharded/colocated) for all tables in the tasks.
func getTableTypes(tasks []*ImportFileTask) (*utils.StructMap[sqlname.NameTuple, string], error) {
	if !slices.Contains([]string{TARGET_DB_IMPORTER_ROLE, IMPORT_FILE_ROLE}, importerRole) {
		return nil, nil
	}
	// Colocation is a YugabyteDB-only concept; table types are only meaningful
	// for a real YugabyteDB target. Non-YB targets (yb-amp, etc.) use plain heap
	// storage and the sequential task picker, which does not consult table types.
	if tconf.TargetDBType != YUGABYTEDB {
		return nil, nil
	}

	tableTypes := utils.NewStructMap[sqlname.NameTuple, string]()
	yb, ok := tdb.(YbTargetDBColocatedChecker)
	if !ok {
		return nil, goerrors.Errorf("expected tdb to be of type TargetYugabyteDB, got: %T", tdb)
	}
	isDBColocated, err := yb.IsDBColocated()
	if err != nil {
		return nil, fmt.Errorf("checking if db is colocated: %w", err)
	}
	for _, task := range tasks {
		if _, ok := tableTypes.Get(task.TableNameTup); !ok {
			var tableType string
			if !isDBColocated {
				tableType = SHARDED
			} else {
				isColocated, err := yb.IsTableColocated(task.TableNameTup)
				if err != nil {
					return nil, fmt.Errorf("checking if table is colocated: table: %v: %w", task.TableNameTup.ForOutput(), err)
				}
				tableType = lo.Ternary(isColocated, COLOCATED, SHARDED)
			}
			tableTypes.Put(task.TableNameTup, tableType)
		}
	}
	return tableTypes, nil

}

/*
when TARGET_DB_IMPORTER_ROLE or IMPORT_FILE_ROLE, we pass on
the batchImportPool and the colocatedBatchImportQueue to the FileTaskImporter
so that it can submit sharded table batches to the batchImportPool,
and colocated table batches to the colocatedBatchImportQueue.

Otherwise, we simply pass the batchImportPool to the FileTaskImporter.
*/
func createFileTaskImporter(task *ImportFileTask, state *ImportDataState, batchImportPool *pool.Pool, progressReporter *ImportDataProgressReporter, colocatedBatchImportQueue chan func(),
	tableTypes *utils.StructMap[sqlname.NameTuple, string], isRowTransformationRequired bool, enableRandomBatchProduction bool, concurrentBatchProductionSem *semaphore.Weighted, errorHandler importdata.ImportDataErrorHandler, callhomeMetricsCollector *callhome.ImportDataMetricsCollector) (*FileTaskImporter, error) {
	var taskImporter *FileTaskImporter
	var err error
	var batchProducer FileBatchProducer

	// tableTypes (the colocation map) is only populated for a real YugabyteDB
	// target. For yb-amp (PostgreSQL-compatible, no colocation) and the PG
	// fall-forward/back roles it is nil, so they take the plain sequential
	// importer path below.
	// The colocation-aware importer applies only to a real YugabyteDB target;
	// tableTypes is populated (non-nil) exactly for that case (see getTableTypes).
	// Non-YB targets (yb-amp, etc.) take the plain sequential importer below.
	if (importerRole == TARGET_DB_IMPORTER_ROLE || importerRole == IMPORT_FILE_ROLE) && tconf.TargetDBType == YUGABYTEDB {
		tableType, ok := tableTypes.Get(task.TableNameTup)
		if !ok {
			return nil, goerrors.Errorf("table type not found for table: %s", task.TableNameTup.ForOutput())
		}

		if enableRandomBatchProduction {
			batchProducer, err = NewRandomFileBatchProducer(task, state, isRowTransformationRequired, errorHandler, progressReporter, concurrentBatchProductionSem)
			if err != nil {
				return nil, fmt.Errorf("creating random batch producer: %w", err)
			}
		} else {
			batchProducer, err = NewSequentialFileBatchProducer(task, state, isRowTransformationRequired, errorHandler, progressReporter)
			if err != nil {
				return nil, fmt.Errorf("creating sequential batch producer: %w", err)
			}
		}
		taskImporter, err = NewFileTaskImporter(task, state, batchProducer, batchImportPool, progressReporter, colocatedBatchImportQueue, tableType == COLOCATED, errorHandler, callhomeMetricsCollector)

		if err != nil {
			return nil, fmt.Errorf("create file task importer: %w", err)
		}
	} else {
		batchProducer, err = NewSequentialFileBatchProducer(task, state, isRowTransformationRequired, errorHandler, progressReporter)
		if err != nil {
			return nil, fmt.Errorf("creating sequential batch producer: %w", err)
		}

		taskImporter, err = NewFileTaskImporter(task, state, batchProducer, batchImportPool, progressReporter, nil, false, errorHandler, callhomeMetricsCollector)
		if err != nil {
			return nil, fmt.Errorf("create file task importer: %w", err)
		}
	}
	return taskImporter, nil
}

func startMonitoringTargetYBHealth() error {
	if !slices.Contains([]string{TARGET_DB_IMPORTER_ROLE, IMPORT_FILE_ROLE}, importerRole) {
		return nil
	}
	// Target health monitoring (node / disk-usage / replication metrics) is a
	// YugabyteDB-cluster concept. Non-YB targets (yb-amp's stateless PG17 compute,
	// etc.) expose no such API, so it does not apply.
	if tconf.TargetDBType != YUGABYTEDB {
		return nil
	}
	if skipNodeHealthChecks && skipDiskUsageHealthChecks && skipReplicationChecks {
		return nil
	}
	yb, ok := tdb.(*tgtdb.TargetYugabyteDB)
	if !ok {
		return goerrors.Errorf("monitoring health is only supported if target DB is YugabyteDB")
	}

	go func() {
		//for now not sending any other parameters as not required for monitor usage
		ybClient := dbzm.NewYugabyteDBCDCClient(exportDir, "", tconf.SSLRootCert, tconf.DBName, "", nil)
		err := ybClient.Init()
		if err != nil {
			log.Errorf("error intialising the yb client : %v", err)
		}
		monitorTDBHealth := monitor.NewMonitorTargetYBHealth(yb, bool(skipDiskUsageHealthChecks), bool(skipReplicationChecks), bool(skipNodeHealthChecks), ybClient, func(info string) {
			displayMonitoringInformationOnTheConsole(info)
		})

		// SA4023: StartMonitoring currently only returns on error; keep the conventional check anyway.
		err = monitorTDBHealth.StartMonitoring() //nolint:staticcheck
		if err != nil {                          //nolint:staticcheck
			log.Errorf("error monitoring the target health: %v", err)
		}
	}()
	return nil
}

func displayMonitoringInformationOnTheConsole(info string) {
	if info == "" {
		return
	}
	if disablePb {
		utils.PrintAndLog(info)
	} else {
		log.Warnf("monitoring: %v", info)
		if importPhase == dbzm.MODE_SNAPSHOT || importerRole == IMPORT_FILE_ROLE {
			progressReporter.DisplayInformation(info)
		} else {
			statsReporter.DisplayInformation(info)

		}
	}
}

func startAdaptiveParallelism(mode types.AdaptiveParallelismMode, callhomeMetricsCollector *callhome.ImportDataMetricsCollector) (bool, error) {
	if !mode.IsEnabled() {
		return false, nil
	}
	yb, ok := tdb.(*tgtdb.TargetYugabyteDB)
	if !ok {
		return false, goerrors.Errorf("adaptive parallelism is only supported if target DB is YugabyteDB")
	}

	if !yb.IsAdaptiveParallelismSupported() {
		utils.PrintAndLog(color.YellowString("Note: Continuing without adaptive parallelism as it is not supported in this version of YugabyteDB."))
		return false, nil
	}

	go func() {
		err := adaptiveparallelism.AdaptParallelism(yb, mode, callhomeMetricsCollector)
		if err != nil {
			log.Errorf("adaptive parallelism error: %v", err)
		}
	}()
	return true, nil
}

func waitForDebeziumStartIfRequired() error {
	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		return fmt.Errorf("failed to get migration status record: %w", err)
	}
	if msr.SnapshotMechanism == "debezium" {
		// we already wait for snapshot to have completed by debezium
		// so no need to wait again here.
		return nil
	}

	// in case pg_dump was used to export snapshot data,
	// we need to wait for export-data to have started debezium in cdc phase
	// in order to avoid any race conditions.
	fmt.Println("Initializing streaming phase...")
	log.Infof("waiting for export-data to have started debezium in cdc phase")
	for {
		msr, err = metaDB.GetMigrationStatusRecord()
		if err != nil {
			return fmt.Errorf("failed to get migration status record: %w", err)
		}
		if lo.Contains([]string{TARGET_DB_IMPORTER_ROLE, SOURCE_REPLICA_DB_IMPORTER_ROLE}, importerRole) &&
			msr.ExportDataSourceDebeziumStarted {
			break
		}
		if importerRole == SOURCE_DB_IMPORTER_ROLE && msr.ExportDataTargetDebeziumStarted {
			break
		}
		time.Sleep(2 * time.Second)
	}

	return nil
}

func packAndSendImportDataToTargetPayload(status string, errorMsg error) {

	if !shouldSendCallhome() {
		return
	}

	//basic payload details
	payload := createCallhomePayload(migrationUUID)
	switch importType {
	case SNAPSHOT_ONLY:
		payload.MigrationType = OFFLINE
	case SNAPSHOT_AND_CHANGES:
		payload.MigrationType = LIVE_MIGRATION
	}
	payload.TargetDBDetails = callhome.MarshalledJsonString(targetDBDetails)
	payload.MigrationPhase = IMPORT_DATA_PHASE

	dataMetrics := callhome.ImportDataMetrics{}
	if callhomeMetricsCollector != nil {
		dataMetrics.SnapshotTotalRows = callhomeMetricsCollector.GetSnapshotTotalRows()
		dataMetrics.SnapshotTotalBytes = callhomeMetricsCollector.GetSnapshotTotalBytes()
		dataMetrics.CurrentParallelConnections = callhomeMetricsCollector.GetCurrentParallelConnections()
		dataMetrics.CdcConflictCountPerTable = callhomeMetricsCollector.GetCdcConflictCountPerTable()
	}

	// Get phase-related metrics from existing logic
	// TODO: fix: pass proper error handler here.
	importRowsMap, err := getImportedSnapshotRowsMap("target", importTableList, nil)
	if err != nil {
		log.Infof("callhome: error in getting the import data: %v", err)
	} else {
		// callhome payload assembly; the callback never returns an error
		_ = importRowsMap.IterKV(func(key sqlname.NameTuple, value RowCountPair) (bool, error) {
			dataMetrics.MigrationSnapshotTotalRows += value.Imported
			if value.Imported > dataMetrics.MigrationSnapshotLargestTableRows {
				dataMetrics.MigrationSnapshotLargestTableRows = value.Imported
			}
			return true, nil
		})
	}

	// Set live migration metrics if applicable
	if importPhase != dbzm.MODE_SNAPSHOT && statsReporter != nil {
		dataMetrics.MigrationCdcTotalImportedEvents = statsReporter.TotalEventsImported
		dataMetrics.CdcEventsImportRate3min = statsReporter.EventsImportRateLast3Min
	}

	// Set table list count
	dataMetrics.TableListCount = len(importTableList)

	importDataStatusRecord, err := metaDB.GetImportDataStatusRecord()
	if err != nil {
		log.Warnf("callhome: error getting import data status record for cdc partition key map: %v", err)
	}

	// A nil record means import data never started, and a nil collector means diagnostics are
	// off, so in both cases the map stays empty rather than nil (the field has no omitempty).
	cdcPartitionKeyMap := make(map[string]string)
	if importDataStatusRecord != nil && callhomeMetricsCollector != nil {
		tables := lo.Keys(importDataStatusRecord.TableToCDCPartitionKey)
		sort.Strings(tables) // the payload must not change shape run to run
		for i, table := range tables {
			nameTuple, err := namereg.NameReg.LookupTableName(table)
			if err != nil {
				log.Warnf("callhome: lookup for table %q in name registry: %v", table, err)
				continue
			}
			anonymized, ok, err := callhomeMetricsCollector.AnonymizedTableName(nameTuple)
			if err != nil {
				log.Warnf("callhome: %v", err)
			}
			if !ok {
				log.Warnf("callhome: no anonymized table name for %s; reporting it under a %s bucket", nameTuple.ForOutput(), constants.OBFUSCATE_STRING)
				anonymized = fmt.Sprintf("%s_%d", constants.OBFUSCATE_STRING, i)
			}
			cdcPartitionKeyMap[anonymized] = importDataStatusRecord.TableToCDCPartitionKey[table].Strategy
		}
	}
	importDataPayload := callhome.ImportDataPhasePayload{
		PayloadVersion:             callhome.IMPORT_DATA_CALLHOME_PAYLOAD_VERSION,
		ParallelJobs:               int64(tconf.Parallelism),
		StartClean:                 bool(startClean),
		EnableUpsert:               bool(tconf.EnableUpsert),
		Error:                      callhome.SanitizeErrorMsg(errorMsg, anonymizer),
		ControlPlaneType:           getControlPlaneType(),
		BatchSize:                  batchSizeInNumRows,
		OnPrimaryKeyConflictAction: tconf.OnPrimaryKeyConflictAction,
		// TODO: store the mode properly
		EnableYBAdaptiveParallelism: tconf.AdaptiveParallelismMode.IsEnabled(),
		AdaptiveParallelismMax:      int64(tconf.MaxParallelism),
		ErrorPolicySnapshot:         errorPolicySnapshotFlag.String(),
		DataMetrics:                 dataMetrics,
		Phase:                       importPhase,
		CdcPartitionKeyMap:          cdcPartitionKeyMap,
	}

	var err2 error
	importDataPayload.YBClusterMetrics, err2 = BuildCallhomeYBClusterMetrics()
	if err2 != nil {
		log.Infof("callhome: error in getting the YB cluster metrics: %v", err2)
	}

	// Below adds cutover timings if applicable
	msr, err := metaDB.GetMigrationStatusRecord()
	if err == nil {
		importDataPayload.CutoverTimings = CalculateCutoverTimingsForTarget(msr)
	} else {
		log.Infof("callhome: error getting MSR for cutover timings: %v", err)
	}

	payload.PhasePayload = callhome.MarshalledJsonString(importDataPayload)
	payload.Status = status

	err = callhome.SendPayload(&payload)
	if err == nil && (status == COMPLETE || status == ERROR) {
		callHomeErrorOrCompletePayloadSent = true
	}
}

// Handling identity columns for resumable import data
// Background: A previous incomplete import run may have disabled "GENERATED ALWAYS AS IDENTITY" columns.
// Two scenarios:
//  1. Columns are disabled: Restore TableToIdentityColumnNames map from metaDB
//  2. Columns are enabled: Fetch identity columns from database and persist to metaDB for import data resumability
func fetchAndStoreGeneratedAlwaysIdentityColumnsInMetadb(tables []sqlname.NameTuple) error {
	tableKeyToIdentityColumnNames := make(map[string][]string)

	// Fetch the table to identity columns information from metadb if present
	found, err := metaDB.GetJsonObject(nil, identityColumnsMetaDBKey, &tableKeyToIdentityColumnNames)
	if err != nil {
		return goerrors.Errorf("failed to get identity columns from meta db: %w", err)
	}
	if found {
		// Using retrieved identity columns from metaDB to populate TableToIdentityColumns
		TableToIdentityColumnNames = utils.NewStructMap[sqlname.NameTuple, []string]()
		for key, columns := range tableKeyToIdentityColumnNames {
			nameTuple, err := namereg.NameReg.LookupTableName(key)
			if err != nil {
				return goerrors.Errorf("lookup for table name in name reg: %v with: %w", key, err)
			}
			TableToIdentityColumnNames.Put(nameTuple, columns)
		}
		return nil
	}

	// If not found, fetch it from target db and populate TableToIdentityColumnNames and persist it to metaDB
	TableToIdentityColumnNames, err = tdb.GetIdentityColumnNamesForTables(tables, constants.IDENTITY_GENERATION_ALWAYS)
	if err != nil {
		return fmt.Errorf("failed to get identity(%s) columns for tables: %w", constants.IDENTITY_GENERATION_ALWAYS, err)
	}

	err = TableToIdentityColumnNames.IterKV(func(key sqlname.NameTuple, value []string) (bool, error) {
		tableKeyToIdentityColumnNames[key.ForKey()] = value
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("failed to iterate identity column names: %w", err)
	}
	err = metaDB.InsertJsonObject(nil, identityColumnsMetaDBKey, tableKeyToIdentityColumnNames)
	if err != nil {
		return goerrors.Errorf("failed to insert into the key '%s': %w", identityColumnsMetaDBKey, err)
	}
	return nil
}
func disableGeneratedAlwaysAsIdentityColumns() error {
	err := tdb.DisableGeneratedAlwaysAsIdentityColumns(TableToIdentityColumnNames)
	if err != nil {
		return goerrors.Errorf("failed to disable generated always as identity columns: %w", err)
	}
	return nil
}

// identityColumnsNeedHandlingForSnapshotImport checks if identity columns need to be handled
// (disabled before snapshot import) for Oracle targets in live migration.
// This is required because Oracle's SQL*Loader/COPY fails for GENERATED ALWAYS columns,
// so we need to temporarily convert them to GENERATED BY DEFAULT for snapshot import.
// The restoration is handled in postCutoverProcessing() for live migrations.
// For PostgreSQL/YugabyteDB targets, COPY works with GENERATED ALWAYS columns, so no handling is needed.
// Note: SOURCE_DB_IMPORTER_ROLE (fallback) doesn't import snapshots, so not included here.
func identityColumnsNeedHandlingForSnapshotImport() bool {
	// Only source-replica import has Oracle as target and requires snapshot import
	return tconf.TargetDBType == ORACLE && importerRole == SOURCE_REPLICA_DB_IMPORTER_ROLE
}

func enableGeneratedAlwaysAsIdentityColumns() error {
	err := tdb.EnableGeneratedAlwaysAsIdentityColumns(TableToIdentityColumnNames)
	if err != nil {
		return goerrors.Errorf("failed to enable generated always as identity columns: %w", err)
	}
	return nil
}

func restoreGeneratedByDefaultAsIdentityColumns(tables []sqlname.NameTuple) error {
	log.Infof("restoring generated by default as identity columns for tables: %v", tables)
	tablesToIdentityColumnNames, err := tdb.GetIdentityColumnNamesForTables(tables, constants.IDENTITY_GENERATION_BY_DEFAULT)
	if err != nil {
		return fmt.Errorf("failed to get identity(%s) columns for tables: %w", constants.IDENTITY_GENERATION_BY_DEFAULT, err)
	}
	err = tdb.EnableGeneratedByDefaultAsIdentityColumns(tablesToIdentityColumnNames)
	if err != nil {
		return fmt.Errorf("failed to enable generated by default as identity columns: %w", err)
	}
	return nil
}

func importFileTasksToTableNames(tasks []*ImportFileTask) []string {
	tableNames := []string{}
	for _, t := range tasks {
		tableNames = append(tableNames, t.TableNameTup.ForKey())
	}
	return lo.Uniq(tableNames)
}

func importFileTasksToTableNameTuples(tasks []*ImportFileTask) []sqlname.NameTuple {
	tableNames := []sqlname.NameTuple{}
	for _, t := range tasks {
		tableNames = append(tableNames, t.TableNameTup)
	}
	return lo.UniqBy(tableNames, func(t sqlname.NameTuple) string {
		return t.ForKey()
	})
}

func classifyTasksForImport(state *ImportDataState, tasks []*ImportFileTask) (pendingTasks, completedTasks []*ImportFileTask, err error) {
	inProgressTasks := []*ImportFileTask{}
	notStartedTasks := []*ImportFileTask{}
	for _, task := range tasks {
		fileImportState, err := state.GetFileImportState(task.FilePath, task.TableNameTup)
		if err != nil {
			return nil, nil, fmt.Errorf("get table import state: %w", err)
		}
		switch fileImportState {
		case FILE_IMPORT_COMPLETED, FILE_IMPORT_COMPLETED_WITH_ERRORS:
			completedTasks = append(completedTasks, task)
		case FILE_IMPORT_IN_PROGRESS:
			inProgressTasks = append(inProgressTasks, task)
		case FILE_IMPORT_NOT_STARTED:
			notStartedTasks = append(notStartedTasks, task)
		default:
			return nil, nil, goerrors.Errorf("invalid table import state: %s", fileImportState)
		}
	}
	// Start with in-progress tasks, followed by not-started tasks.
	return append(inProgressTasks, notStartedTasks...), completedTasks, nil
}

func getNotStartedTasks(state *ImportDataState, tasks []*ImportFileTask) []*ImportFileTask {
	notStartedTasks := []*ImportFileTask{}
	for _, task := range tasks {
		fileImportState, err := state.GetFileImportState(task.FilePath, task.TableNameTup)
		if err != nil {
			utils.ErrExit("get table import state: %s: %w", task.TableNameTup, err)
		}
		if fileImportState == FILE_IMPORT_NOT_STARTED {
			notStartedTasks = append(notStartedTasks, task)
		}
	}
	return notStartedTasks
}

func getInProgressTasks(state *ImportDataState, tasks []*ImportFileTask) []*ImportFileTask {
	inProgressTasks := []*ImportFileTask{}
	for _, task := range tasks {
		fileImportState, err := state.GetFileImportState(task.FilePath, task.TableNameTup)
		if err != nil {
			utils.ErrExit("get table import state: %s: %w", task.TableNameTup, err)
		}
		if fileImportState == FILE_IMPORT_IN_PROGRESS {
			inProgressTasks = append(inProgressTasks, task)
		}
	}
	return inProgressTasks
}

func getPendingTasks(state *ImportDataState, tasks []*ImportFileTask) []*ImportFileTask {
	return append(getInProgressTasks(state, tasks), getNotStartedTasks(state, tasks)...)
}

func getCompletedTasks(state *ImportDataState, tasks []*ImportFileTask) []*ImportFileTask {
	completedTasks := []*ImportFileTask{}
	for _, task := range tasks {
		fileImportState, err := state.GetFileImportState(task.FilePath, task.TableNameTup)
		if err != nil {
			utils.ErrExit("get table import state: %s: %w", task.TableNameTup, err)
		}
		if fileImportState == FILE_IMPORT_COMPLETED || fileImportState == FILE_IMPORT_COMPLETED_WITH_ERRORS {
			completedTasks = append(completedTasks, task)
		}
	}
	return completedTasks
}

func cleanImportState(state *ImportDataState, tasks []*ImportFileTask) {
	tableNames := importFileTasksToTableNameTuples(tasks)
	nonEmptyNts := tdb.GetNonEmptyTables(tableNames)
	if len(nonEmptyNts) > 0 {
		nonEmptyTableNames := lo.Map(nonEmptyNts, func(nt sqlname.NameTuple, _ int) string {
			return nt.ForOutput()
		})
		if truncateTables {
			// truncate tables only supported for import-data-to-target.
			utils.PrintAndLogf("Non-empty tables on DB: %v", nonEmptyTableNames)
			utils.PrintAndLogf("Truncating all tables in import scope on DB to keep FK-dependents consistent")
			err := tdb.TruncateTables(tableNames)
			if err != nil {
				utils.ErrExit("failed to truncate tables: %w", err)
			}
		} else {
			utils.PrintAndLogf("Non-Empty tables: [%s]", strings.Join(nonEmptyTableNames, ", "))
			utils.PrintAndLogf("The above list of tables on DB are not empty.")
			utils.PrintAndLogf("If you wish to truncate them, re-run the import command with --truncate-tables true")
			yes := utils.AskPrompt("Do you want to start afresh without truncating tables")
			if !yes {
				utils.ErrExit("Aborting import.")
			}
		}

	}

	for _, task := range tasks {
		err := state.Clean(task.FilePath, task.TableNameTup)
		if err != nil {
			utils.ErrExit("failed to clean import data state for table: %q: %w", task.TableNameTup, err)
		}
	}

	sqlldrDir := filepath.Join(exportDir, "sqlldr")
	if utils.FileOrFolderExists(sqlldrDir) {
		err := os.RemoveAll(sqlldrDir)
		if err != nil {
			utils.ErrExit("failed to remove sqlldr directory: %q: %w", sqlldrDir, err)
		}
	}
}

func getIndexName(sqlQuery string, indexName string) (string, error) {
	// Return the index name itself if it is aleady qualified with schema name
	if len(strings.Split(indexName, ".")) == 2 {
		return indexName, nil
	}

	parts := strings.FieldsFunc(sqlQuery, func(c rune) bool { return unicode.IsSpace(c) || c == '(' || c == ')' })
	for index, part := range parts {
		if strings.EqualFold(part, "ON") {
			tableName := parts[index+1]
			schemaName := getTargetSchemaName(tableName)
			return fmt.Sprintf("%s.%s", schemaName, indexName), nil
		}
	}
	return "", goerrors.Errorf("could not find `ON` keyword in the CREATE INDEX statement")
}

// TODO: This function is a duplicate of the one in tgtdb/yb.go. Consolidate the two.
func getTargetSchemaName(tableName string) string {
	parts := strings.Split(tableName, ".")
	if len(parts) == 2 {
		return parts[0]
	}
	if tconf.TargetDBType == POSTGRESQL || tconf.TargetDBType == YUGABYTEDB_AMP {
		defaultSchema, noDefaultSchema := GetDefaultPGSchema(tconf.Schemas)
		if noDefaultSchema {
			utils.ErrExit("no default schema for table: %q ", tableName)
		}
		return defaultSchema
	}
	return YUGABYTEDB_DEFAULT_SCHEMA // default set to "public"
}

func prepareTableToColumns(tasks []*ImportFileTask) error {
	for _, task := range tasks {
		var columns []string
		dfdTableToExportedColumns, err := getDfdTableNameToExportedColumns(tasks, dataFileDescriptor)
		if err != nil {
			return goerrors.Errorf("failed to get dfd table to exported columns: %w", err)
		}
		if dfdTableToExportedColumns != nil {
			columns, _ = dfdTableToExportedColumns.Get(task.TableNameTup)
		} else if dataFileDescriptor.HasHeader {
			// File is either exported from debezium OR this is `import data file` case.
			reader, err := dataStore.Open(task.FilePath)
			if err != nil {
				return goerrors.Errorf("datastore.Open: %q: %w", task.FilePath, err)
			}
			df, err := datafile.NewDataFile(task.FilePath, reader, dataFileDescriptor, 0)
			if err != nil {
				return goerrors.Errorf("opening datafile: %q: %w", task.FilePath, err)
			}
			header := df.GetHeader()
			columns = strings.Split(header, dataFileDescriptor.Delimiter)
			log.Infof("read header from file %q: %s", task.FilePath, header)
			log.Infof("header row split using delimiter %q: %v\n", dataFileDescriptor.Delimiter, columns)
			df.Close()
		}
		TableToColumnNames.Put(task.TableNameTup, columns)
	}
	return nil
}

func getDfdTableNameToExportedColumns(tasks []*ImportFileTask, dataFileDescriptor *datafile.Descriptor) (*utils.StructMap[sqlname.NameTuple, []string], error) {
	if dataFileDescriptor.TableNameToExportedColumns == nil {
		return nil, nil
	}
	tableTupleToexportedColumns := utils.NewStructMap[sqlname.NameTuple, []string]()
	for tableName, columnList := range dataFileDescriptor.TableNameToExportedColumns {
		//Using lookup with ignoring if target not found as we are creating tuple for tables in datafile descriptor which are tables exported
		tuple, err := namereg.NameReg.LookupTableNameAndIgnoreIfTargetNotFoundBasedOnRole(tableName)
		if err != nil {
			return nil, goerrors.Errorf("failed to lookup table name: %w", err)
		}
		tableTupleToexportedColumns.Put(tuple, columnList)
	}

	result := utils.NewStructMap[sqlname.NameTuple, []string]()
	// checking columns for all tables in the datafile descriptor by using the file tasks
	//as this is used only for import batch which is snapshot
	for _, task := range tasks {
		columnList, ok := tableTupleToexportedColumns.Get(task.TableNameTup)
		if ok {
			result.Put(task.TableNameTup, columnList)
		} else {
			return nil, goerrors.Errorf("table %q not found in data file descriptor", task.TableNameTup.ForKey())
		}
	}
	return result, nil
}

func checkExportDataDoneOrStartedFlag() {
	metaInfoDir := filepath.Join(exportDir, metaInfoDirName)
	_, err := os.Stat(metaInfoDir)
	if err != nil {
		utils.ErrExit("metainfo dir is missing. Exiting.")
	}

	if dataIsExported() {
		return
	}

	if importType == CHANGES_ONLY {
		//For changes only the data exported is marked done once the slot is created
		msg := lo.Ternary(importerRole == TARGET_DB_IMPORTER_ROLE, "Waiting for export data from source to start...", "Waiting for export data from target to start...")
		utils.PrintAndLog(msg)
	} else {
		//for snapshot it is marked done once the snapshot is complete
		utils.PrintAndLogf("Waiting for snapshot data export to complete...")

	}
	for !dataIsExported() {
		time.Sleep(time.Second * 2)
	}
	if importType == CHANGES_ONLY {
		utils.PrintAndLogf("Export data from source is started.")
	} else {
		utils.PrintAndLogf("Snapshot data export is complete.")
	}
}

func init() {
	// adding child commands to parent import commands
	importCmd.AddCommand(importDataCmd)
	importDataCmd.AddCommand(importDataToCmd)
	importDataToCmd.AddCommand(importDataToTargetCmd)

	// adding flags to the `import data` and `import data to target` commands
	registerFlagsForTarget(importDataCmd)
	registerFlagsForTarget(importDataToTargetCmd)
	registerCommonGlobalFlags(importDataCmd)
	registerCommonGlobalFlags(importDataToTargetCmd)
	registerCommonImportFlags(importDataCmd)
	registerCommonImportFlags(importDataToTargetCmd)
	mustMarkFlagHidden(importDataCmd, "continue-on-error")
	mustMarkFlagHidden(importDataToTargetCmd, "continue-on-error")
	registerTargetDBConnFlags(importDataCmd)
	registerTargetDBConnFlags(importDataToTargetCmd)
	registerTargetDBTypeFlag(importDataCmd)
	registerTargetDBTypeFlag(importDataToTargetCmd)
	registerImportDataCommonFlags(importDataCmd)
	registerImportDataCommonFlags(importDataToTargetCmd)
	registerImportUsePartitionRootFlagToTarget(importDataCmd)
	registerImportUsePartitionRootFlagToTarget(importDataToTargetCmd)
	registerImportDataToTargetFlags(importDataCmd)
	registerImportDataToTargetFlags(importDataToTargetCmd)
}

func createSnapshotImportStartedEvent() cp.SnapshotImportStartedEvent {
	result := cp.SnapshotImportStartedEvent{}
	initBaseTargetEvent(&result.BaseEvent, "IMPORT DATA")
	return result
}

func createSnapshotImportCompletedEvent() cp.SnapshotImportCompletedEvent {
	result := cp.SnapshotImportCompletedEvent{}
	initBaseTargetEvent(&result.BaseEvent, "IMPORT DATA")
	return result
}

func sendSnapshotImportStartedEvent() {
	event := createSnapshotImportStartedEvent()
	controlPlane.SnapshotImportStarted(&event)
}

func sendSnapshotImportCompletedEvent() {
	event := createSnapshotImportCompletedEvent()
	controlPlane.SnapshotImportCompleted(&event)
}

type snapshotImportEvents int

const (
	sendNoSnapshotImportEvents snapshotImportEvents = iota
	sendSnapshotImportStartedAndDone
	sendSnapshotImportDoneOnly
)

// A live import with no snapshot to import this run sends none (changes only),
// or, on a resume without --start-clean whose every task is already completed
// (importSnapshotData classifies the tasks the same way), only the done entry:
// that repairs a lost first write, and re-sending started would unset it.
// Offline imports, and a state that can't be read, send both.
func snapshotImportEventsToSend(importType string, startClean bool, tasks []*ImportFileTask,
	fileImportState func(filePath string, tableNameTup sqlname.NameTuple) (FileImportState, error)) snapshotImportEvents {
	if !changeStreamingIsEnabled(importType) {
		return sendSnapshotImportStartedAndDone
	}
	if importType == CHANGES_ONLY {
		return sendNoSnapshotImportEvents
	}
	if startClean || len(tasks) == 0 {
		return sendSnapshotImportStartedAndDone
	}
	for _, task := range tasks {
		state, err := fileImportState(task.FilePath, task.TableNameTup)
		if err != nil {
			log.Warnf("reporting the snapshot import start to the control plane: %v", err)
			return sendSnapshotImportStartedAndDone
		}
		if state != FILE_IMPORT_COMPLETED && state != FILE_IMPORT_COMPLETED_WITH_ERRORS {
			return sendSnapshotImportStartedAndDone
		}
	}
	return sendSnapshotImportDoneOnly
}

// Sent each time a live import to target starts streaming, a resume included, so
// a resume restores data.changes_import_started if the first run's write was lost.
func sendChangesImportStartedEvent() {
	event := cp.ChangesImportStartedEvent{}
	initBaseTargetEvent(&event.BaseEvent, "IMPORT CHANGES")
	controlPlane.ChangesImportStarted(&event)
}

// Sent when a resumed import finds cutover to target already processed, which
// repairs a first write that was lost. Normally data.changes_imported is
// written by sendCutoverImportProcessingStartedEvent.
func sendChangesImportCompletedEvent() {
	event := cp.ChangesImportCompletedEvent{}
	initBaseTargetEvent(&event.BaseEvent, "IMPORT CHANGES")
	controlPlane.ChangesImportCompleted(&event)
}

// Sent when the target importer detects cutover to target, and again on a
// resume that finds it detected but not processed.
func sendCutoverImportProcessingStartedEvent() {
	event := cp.CutoverImportProcessingStartedEvent{}
	initBaseTargetEvent(&event.BaseEvent, "IMPORT CUTOVER")
	controlPlane.CutoverImportProcessingStarted(&event)
}

// Sent after the target importer marks cutover to target processed, and again
// when a resumed import finds it already processed.
func sendCutoverImportProcessedEvent() {
	event := cp.CutoverImportProcessedEvent{}
	initBaseTargetEvent(&event.BaseEvent, "IMPORT CUTOVER")
	controlPlane.CutoverImportProcessed(&event)
}

// createInitialImportDataTableMetrics sets table-scope metrics (totals, expected
// rows, pre-registered per-table series) from allTasks so they stay accurate on
// resume, when pendingTasks alone would under-report tables already completed in
// a prior run. The control-plane event list is still built from pendingTasks only
// (unchanged behaviour: the control plane only expects updates for tables being
// worked on in this run).
func createInitialImportDataTableMetrics(allTasks, pendingTasks []*ImportFileTask) []*cp.UpdateImportedRowCountEvent {
	metrics.Get().SetImportSnapshotTablesTotal(importerRole, len(allTasks))
	for _, task := range allTasks {
		metrics.Get().SetImportSnapshotTableExpectedRows(importerRole, task.TableNameTup, task.RowCount)
		metrics.Get().InitImportSnapshotTable(importerRole, task.TableNameTup)
	}

	result := []*cp.UpdateImportedRowCountEvent{}
	for _, task := range pendingTasks {
		schemaName, tableName := task.TableNameTup.ForKeyTableSchema()
		tableMetrics := cp.UpdateImportedRowCountEvent{
			BaseUpdateRowCountEvent: cp.BaseUpdateRowCountEvent{
				BaseEvent: cp.BaseEvent{
					EventType:     "IMPORT DATA",
					MigrationUUID: migrationUUID,
					SchemaNames:   []string{schemaName},
				},
				TableName:         tableName,
				Status:            cp.EXPORT_OR_IMPORT_DATA_STATUS_INT_TO_STR[ROW_UPDATE_STATUS_NOT_STARTED],
				TotalRowCount:     getTotalProgressAmount(task),
				CompletedRowCount: 0,
			},
		}
		result = append(result, &tableMetrics)
	}

	return result
}

func saveOnPrimaryKeyConflictActionInMSR() {
	if !isPrimaryKeyConflictModeValid() {
		return
	}

	err := metaDB.UpdateMigrationStatusRecord(func(record *metadb.MigrationStatusRecord) {
		record.OnPrimaryKeyConflictAction = tconf.OnPrimaryKeyConflictAction
	})
	if err != nil {
		utils.ErrExit("failed to save on-primary-key-conflict action in migration status record: %w", err)
	}
}

func clearMigrationStateForImportDataStartClean(state *ImportDataState, importFileTasks []*ImportFileTask, errorHandler importdata.ImportDataErrorHandler) error {
	if !startClean {
		log.Infof("skipping cleaning migration status record for import data command start clean")
		return nil
	}

	if importType == CHANGES_ONLY {
		utils.ErrExit("start-clean flag is not supported for changes-only import type")
	}

	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		return goerrors.Errorf("failed to get migration status record: %w", err)
	}

	if msr == nil {
		return goerrors.Errorf("migration status record not found.")
	}

	// Guardrail: for change-streaming imports, start-clean resets the per-importer
	// imported_by flags and re-streams the queue from the earliest segment. If that
	// segment has already been archived/deleted by `archive changes`, the queue can
	// no longer be re-streamed from the beginning. Detect this and fail before
	// mutating any metaDB state.
	if changeStreamingIsEnabled(importType) {
		resumeSegmentDeleted, err := metaDB.AnySegmentsDeletedOrArchived()
		if err != nil {
			return goerrors.Errorf("failed to check for archived/deleted queue segments: %w", err)
		}
		if resumeSegmentDeleted {
			return goerrors.Errorf("cannot perform import data with --start-clean: some queue segments have already been archived/deleted by 'archive changes'. The change-event queue can no longer be re-streamed from the beginning, so a clean restart is not possible.")
		}
	}

	err = metaDB.UpdateMigrationStatusRecord(func(record *metadb.MigrationStatusRecord) {
		record.OnPrimaryKeyConflictAction = ""
	})
	if err != nil {
		return goerrors.Errorf("failed to update migration status record: %w", err)
	}
	err = metaDB.UpdateImportDataStatusRecord(func(record *metadb.ImportDataStatusRecord) {
		record.TableToCDCPartitionKey = nil
	})
	if err != nil {
		return goerrors.Errorf("failed to update import data status record: %w", err)
	}

	err = handleStartCleanForSnapshot(state, importFileTasks, errorHandler)
	if err != nil {
		utils.ErrExit("Failed to handle fresh start: %w", err)
	}

	if changeStreamingIsEnabled(importType) {
		// clearing state from metaDB based on importerRole
		err := metaDB.ResetQueueSegmentMeta(importerRole)
		if err != nil {
			utils.ErrExit("failed to reset queue segment meta: %w", err)
		}
		err = metaDB.DeleteJsonObject(identityColumnsMetaDBKey)
		if err != nil {
			utils.ErrExit("failed to reset identity columns meta: %w", err)
		}
	}
	return nil
}

func isPrimaryKeyConflictModeValid() bool {
	return importerRole == IMPORT_FILE_ROLE || importerRole == TARGET_DB_IMPORTER_ROLE
}

func cleanStoredErrors(errorHandler importdata.ImportDataErrorHandler, tasks []*ImportFileTask) error {
	// clean stored errors for all tasks
	for _, task := range tasks {
		err := errorHandler.CleanUpStoredErrors(task.TableNameTup, task.FilePath)
		if err != nil {
			return fmt.Errorf("failed to clean up stored errors for task %s: %w", task.TableNameTup.ForOutput(), err)
		}
	}
	return nil
}

func isTargetDBImporter(importerRole string) bool {
	return importerRole == TARGET_DB_IMPORTER_ROLE || importerRole == IMPORT_FILE_ROLE
}

func updateErrorPolicyInMetaDB(errorPolicy importdata.ErrorPolicy) error {

	switch importerRole {
	case IMPORT_FILE_ROLE:
		err := metaDB.UpdateImportDataFileStatusRecord(func(record *metadb.ImportDataFileStatusRecord) {
			record.ErrorPolicy = errorPolicy.String()
		})
		if err != nil {
			return fmt.Errorf("failed to update error policy in import data file status record: %w", err)
		}
	case TARGET_DB_IMPORTER_ROLE:
		err := metaDB.UpdateImportDataStatusRecord(func(record *metadb.ImportDataStatusRecord) {
			record.ErrorPolicySnapshot = errorPolicy.String()
		})
		if err != nil {
			return fmt.Errorf("failed to update error policy in import data status record: %w", err)
		}
		// Not applicable for other roles
	}
	return nil
}

func BuildCallhomeYBClusterMetrics() (callhome.YBClusterMetrics, error) {
	// YB cluster metrics only exist for a real YugabyteDB target. Non-YB targets
	// (yb-amp's single-node PG-compatible compute, PG fall-back/forward roles)
	// have no such API — return empty rather than a misleading type-assertion error.
	if tconf.TargetDBType != YUGABYTEDB {
		return callhome.YBClusterMetrics{}, nil
	}
	yb, ok := tdb.(*tgtdb.TargetYugabyteDB)
	if !ok {
		return callhome.YBClusterMetrics{}, goerrors.Errorf("importData: expected tdb to be of type TargetYugabyteDB, got: %T", tdb)
	}

	clusterMetrics, err := yb.GetClusterMetrics()
	if err != nil {
		return callhome.YBClusterMetrics{}, err
	}

	now := time.Now().UTC()
	nodes := make([]callhome.NodeMetric, 0)
	var totalCpuPct, maxCpuPct float64
	for _, nodeMetrics := range clusterMetrics {
		// in case of err value will be -1
		cpuPct, err := nodeMetrics.GetCPUPercent()
		if err != nil {
			// ignore and not error out - getter function can fail for a node but we would still like to collect metrics for other nodes
			log.Warnf("callhome: error getting CPU percent for node %s: %v", nodeMetrics.UUID, err)
		}
		memPct, err := nodeMetrics.GetMemPercent()
		if err != nil {
			log.Warnf("callhome: error getting Mem percent for node %s: %v", nodeMetrics.UUID, err)
		}

		// in case of err value will be -1
		memoryFree, err := nodeMetrics.GetMemoryFree()
		if err != nil {
			log.Warnf("callhome: error getting Memory Free for node %s: %v", nodeMetrics.UUID, err)
		}
		memoryAvailable, err := nodeMetrics.GetMemoryAvailable()
		if err != nil {
			log.Warnf("callhome: error getting Memory Available for node %s: %v", nodeMetrics.UUID, err)
		}
		memoryTotal, err := nodeMetrics.GetMemoryTotal()
		if err != nil {
			log.Warnf("callhome: error getting Memory Total for node %s: %v", nodeMetrics.UUID, err)
		}

		nodes = append(nodes, callhome.NodeMetric{
			UUID:                   nodeMetrics.UUID,
			TotalCPUPct:            cpuPct,
			TserverMemSoftLimitPct: memPct,
			MemoryFree:             memoryFree,
			MemoryAvailable:        memoryAvailable,
			MemoryTotal:            memoryTotal,
			Status:                 nodeMetrics.Status,
			Error:                  nodeMetrics.Error,
		})

		totalCpuPct += cpuPct
		if cpuPct > maxCpuPct {
			maxCpuPct = cpuPct
		}
	}

	if len(nodes) == 0 {
		return callhome.YBClusterMetrics{}, goerrors.Errorf("no nodes found in cluster metrics")
	}

	avgCpuPct := totalCpuPct / float64(len(nodes))
	return callhome.YBClusterMetrics{
		Timestamp: now,
		AvgCpuPct: avgCpuPct,
		MaxCpuPct: maxCpuPct,
		Nodes:     nodes,
	}, nil
}
