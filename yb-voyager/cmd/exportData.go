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
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/davecgh/go-spew/spew"
	"github.com/fatih/color"
	goerrors "github.com/go-errors/errors"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/samber/lo"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"github.com/tebeka/atexit"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/callhome"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/constants"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/datafile"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/dbzm"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/errs"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/export"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/metadb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/metrics"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/namereg"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/schemasnapshot"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/srcdb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils/jsonfile"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils/sqlname"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/ybversion"
)

var exporterRole string = SOURCE_DB_EXPORTER_ROLE
var exportPhase string

var exportDataCmd = &cobra.Command{
	Use: "data",
	Short: "Export tables' data (either snapshot-only or snapshot-and-changes) from source database to export-dir. \nNote: For Oracle and MySQL, there is a beta feature to speed up the data export of snapshot, set the environment variable BETA_FAST_DATA_EXPORT=1 to try it out. You can refer to YB Voyager Documentation (https://docs.yugabyte.com/preview/yugabyte-voyager/migrate/migrate-steps/#accelerate-data-export-for-mysql-and-oracle) for more details on this feature.\n" +
		"For more details and examples, visit https://docs.yugabyte.com/preview/yugabyte-voyager/reference/data-migration/export-data/\n" +
		"Also export data(changes) from target Yugabyte DB in the fall-back/fall-forward workflows.",
	Long: ``,
	Args: cobra.NoArgs,

	PreRun: exportDataCommandPreRun,

	Run: exportDataCommandFn,
}

var exportDataFromCmd = &cobra.Command{
	Use:   "from",
	Short: `Export data from various databases`,
	Long:  ``,
}

var exportDataFromSrcCmd = &cobra.Command{
	Use:   "source",
	Short: exportDataCmd.Short,
	Long:  exportDataCmd.Long,
	Args:  exportDataCmd.Args,

	PreRun: exportDataCmd.PreRun,

	Run: exportDataCmd.Run,
}

func init() {
	exportCmd.AddCommand(exportDataCmd)
	exportDataCmd.AddCommand(exportDataFromCmd)
	exportDataFromCmd.AddCommand(exportDataFromSrcCmd)

	registerCommonGlobalFlags(exportDataCmd)
	registerCommonGlobalFlags(exportDataFromSrcCmd)
	registerCommonExportFlags(exportDataCmd)
	registerCommonExportFlags(exportDataFromSrcCmd)
	registerSourceDBConnFlags(exportDataCmd, true, true)
	registerSourceDBConnFlags(exportDataFromSrcCmd, true, true)
	registerExportDataFlags(exportDataCmd)
	registerExportDataFlags(exportDataFromSrcCmd)
	// Source-side only; see registerSchemaSnapshotIntervalFlag.
	registerSchemaSnapshotIntervalFlag(exportDataCmd)
	registerSchemaSnapshotIntervalFlag(exportDataFromSrcCmd)
}

func exportDataCommandPreRun(cmd *cobra.Command, args []string) {
	setExportFlagsDefaults()
	err := validateExportFlags(cmd, exporterRole)
	if err != nil {
		utils.ErrExit("failed to validate export flags: %w", err)
	}
	validateExportTypeFlag()
	if err := validateExcludeColumnListFlag(); err != nil {
		utils.ErrExit("failed to validate export flags: %w", err)
	}
	if err := validateSchemaSnapshotCaptureInterval(cmd); err != nil {
		utils.ErrExit("failed to validate export flags: %w", err)
	}
	if _, err := parseExportDataChecksToSkip(skipExportDataChecks); err != nil {
		utils.ErrExit("failed to validate export flags: %w", err)
	}
	markFlagsRequired(cmd)
	if changeStreamingIsEnabled(exportType) {
		useDebezium = true
	}

	if err := validateBetaFastDataExportSupportedForSource(source.DBType, exportType, useDebezium); err != nil {
		utils.ErrExit("%s", color.RedString("%s", err.Error()))
	}

	if bool(source.AllowOracleClobDataExport) {
		if source.DBType != ORACLE {
			utils.ErrExit("%s", color.RedString("allow-oracle-clob-data-export is only valid with source db type oracle. Remove this flag and retry."))
		} else if changeStreamingIsEnabled(exportType) {
			utils.ErrExit("%s", color.RedString("allow-oracle-clob-data-export is not supported for Live Migration. Remove this flag and retry."))
		} else if useDebezium {
			utils.ErrExit("%s", color.RedString("allow-oracle-clob-data-export is not supported for BETA_FAST_DATA_EXPORT export path. Remove this flag and retry."))
		} else {
			utils.PrintAndLog(color.YellowString("Note: Experimental CLOB export is enabled for Oracle offline export."))
		}
	}
}

// BETA_FAST_DATA_EXPORT routes the snapshot export through debezium and is only supported for
// Oracle and MySQL.
func validateBetaFastDataExportSupportedForSource(dbType string, exportType string, useDebezium bool) error {
	if !useDebezium || changeStreamingIsEnabled(exportType) {
		return nil
	}
	if dbType == POSTGRESQL {
		return goerrors.Errorf("BETA_FAST_DATA_EXPORT is not supported for source database type %q. "+
			"It is available only for oracle and mysql. Unset the BETA_FAST_DATA_EXPORT environment variable and retry.", dbType)
	}
	return nil
}

func handleCutoverAlreadyProcessedForExportData() {
	//If cutover is already processed by this command and the cutover for the respective flow is completed then exit
	cutoverAlreadyProcessed := isCutoverAlreadyProcessed(exporterRole)
	if !cutoverAlreadyProcessed {
		return
	}
	switch exporterRole {
	case SOURCE_DB_EXPORTER_ROLE:
		if GetCutoverStatus(metaDB) == COMPLETED {
			utils.ErrExit("cutover to target already processed, exiting...")
		}
	case TARGET_DB_EXPORTER_FF_ROLE:
		if getCutoverToSourceReplicaStatus(metaDB) == COMPLETED {
			utils.ErrExit("cutover to source-replica already processed, exiting...")
		}
	case TARGET_DB_EXPORTER_FB_ROLE:
		if GetCutoverToSourceStatus(exportDir, metaDB) == COMPLETED {
			utils.ErrExit("cutover to source already processed, exiting...")
		}
	default:
		utils.ErrExit("invalid exporter role: %s", exporterRole)
	}

	//If cutover is not completed then start further commands after current export data
	startFurtherCommandsAfterCurrentExportData()
}
func startFurtherCommandsAfterCurrentExportData() {
	//Fallback import data to source command after export data from source
	startFallBackSetupIfRequired()
	//import data to target on next iteration after export data from target on current iteration
	startNextIterationImportDataToTarget()
}

func exportTypeIsNotSupported(msr *metadb.MigrationStatusRecord, exportType string) bool {
	if exportType != CHANGES_ONLY {
		return false
	}
	if exporterRole != SOURCE_DB_EXPORTER_ROLE {
		return false
	}
	return msr.IsParentMigration()
}

func exportDataCommandFn(cmd *cobra.Command, args []string) {
	metaDB = CreateMigrationProjectIfNotExists(source.DBType, exportDir)
	err := retrieveMigrationUUID()
	if err != nil {
		utils.ErrExit("failed to get migration UUID: %w", err)
	}
	if err := startMetricsServer(exporterRole, migrationUUID); err != nil {
		utils.ErrExit("start metrics server: %w", err)
	}
	metrics.Get().SetExportParallelism(exporterRole, source.NumConnections)

	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		utils.ErrExit("failed to get migration status record: %w", err)
	}

	if exportTypeIsNotSupported(msr, exportType) {
		utils.ErrExit("Error --export-type 'changes-only' is not supported for parent migration")
	}
	if useDebezium && !changeStreamingIsEnabled(exportType) {
		utils.PrintAndLogf("Note: Beta feature to accelerate data export is enabled by setting BETA_FAST_DATA_EXPORT environment variable")
	}
	printLiveMigrationLimitations()
	warnIfYBServerNewerThanLogicalConnector(msr)
	utils.PrintAndLogf("export of data for source type as '%s'", source.DBType)
	sqlname.SourceDBType = source.DBType
	setSourceDetailsForChangesOnly(msr)

	handleCutoverAlreadyProcessedForExportData()

	err = exportData()
	if err == nil {
		sendPayloadAsPerExporterRole(COMPLETE, nil)

		setDataIsExported()
		color.Green("Export of data complete")
		log.Info("Export of data completed.")
		startFurtherCommandsAfterCurrentExportData()
	} else if ProcessShutdownRequested.Load() {
		log.Info("Shutting down as SIGINT/SIGTERM received.")
	} else {
		color.Red("Export of data failed! Check %s/logs for more details.", exportDir)
		log.Error("Export of data failed.")
		if errors.As(err, new(errs.DebeziumStreamingError)) {
			checkSchemaDriftOnExportFailure()
		}
		sendPayloadAsPerExporterRole(ERROR, nil)
		atexit.Exit(1)
	}
}

func setSourceDetailsForChangesOnly(msr *metadb.MigrationStatusRecord) {
	if exportType != CHANGES_ONLY {
		return
	}

	if exporterRole == SOURCE_DB_EXPORTER_ROLE && !msr.IsParentMigration() {
		//iteration and source exporter
		sourcePassword := source.Password
		/*
			we need to keep the table list passed in the table-list/exclude-table-list flags as it is required to get the table list present in the command
			and do the guardrail checks properly in getInitialTableList function
		*/
		tableListFlag := source.TableList
		excludeTableListFlag := source.ExcludeTableList
		runGuardrailsChecks := source.RunGuardrailsChecks
		source = *msr.SourceDBConf
		source.Password = sourcePassword
		source.TableList = tableListFlag
		source.ExcludeTableList = excludeTableListFlag
		source.RunGuardrailsChecks = runGuardrailsChecks
	}

	if isTargetDBExporter(exporterRole) {
		if source.TableList != "" || source.ExcludeTableList != "" {
			utils.ErrExit("table list and exclude table list are not supported for 'export data from target' ")
		}
		source.TableList = strings.Join(msr.TableListExportedFromSource, ",")
	}
}

func waitUntilNextIterationInitialized(metaDB *metadb.MetaDB) error {
	timeout := 2 * time.Minute
	startTime := time.Now()
	utils.PrintAndLogfInfo("\nWaiting for next iteration to be initialized...")
	for {
		if time.Since(startTime) > timeout {
			return goerrors.Errorf("timeout waiting for next iteration to be initialized. Ensure 'import data to source' is running, then re-run this command.")
		}
		record, err := metaDB.GetMigrationStatusRecord()
		if err != nil {
			return fmt.Errorf("failed to get migration status record: %w", err)
		}

		if record.NextIterationInitialized {
			return nil
		}
		time.Sleep(2 * time.Second)
	}
}

func startNextIterationImportDataToTarget() {
	if exporterRole != TARGET_DB_EXPORTER_FB_ROLE {
		return
	}
	currentMsr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		utils.ErrExit("failed to get migration status record: %w", err)
	}

	if !currentMsr.RestartDataMigrationSourceTargetNextIteration {
		return
	}

	//Waiting for the next iteration to be initialized so that we can start import data to target on the next iteration
	err = waitUntilNextIterationInitialized(metaDB)
	if err != nil {
		utils.ErrExit("failed to wait until next iteration initialized: %w", err)
	}

	lockFile.Unlock() // unlock export dir from import data cmd before switching current process to ff/fb sync cmd

	cmd := []string{"yb-voyager", "import", "data", "to", "target"}

	if cfgFile != "" {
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
		//Use the parent export dir for next command always
		cmd = append(cmd, "--export-dir", lo.Ternary(currentMsr.IsParentMigration(), exportDir, currentMsr.ParentExportDir))
		if bool(disablePb) {
			cmd = append(cmd, "--disable-pb=true")
		}
		cmd = append(cmd, fmt.Sprintf("--send-diagnostics=%t", callhome.SendDiagnostics))
		cmd = append(cmd, logSettingsCLIArgs()...)
		//TODO: see if we can do better, but these params are required for import data to target cmd
		cmd = append(cmd, "--target-db-name", currentMsr.TargetDBConf.DBName)
		cmd = append(cmd, "--target-db-user", currentMsr.TargetDBConf.User)
	}

	importDataStatusRecord, err := metaDB.GetImportDataStatusRecord()
	if err != nil {
		utils.ErrExit("failed to get import data status record: %w", err)
	}
	if !importDataStatusRecord.TargetUsePartitionRoot {
		cmd = append(cmd, "--use-partition-root", "false")
	}

	if importDataStatusRecord.CdcPartitioningStrategyConfig != "" {
		cmd = append(cmd, "--cdc-partition-key", importDataStatusRecord.CdcPartitioningStrategyConfig)
	}

	if importDataStatusRecord.CdcPartitionKeyOverridesConfig != "" {
		cmd = append(cmd, "--cdc-partition-key-overrides", importDataStatusRecord.CdcPartitionKeyOverridesConfig)
	}

	iterationExportDir := GetIterationExportDir(currentMsr.GetIterationsDir(exportDir), currentMsr.IterationNo+1)
	utils.PrintAndLogfPhase("\nStarting import data to target on iteration %d at %s.", currentMsr.IterationNo+1, iterationExportDir)
	fmt.Println()

	cmdStr := "TARGET_DB_PASSWORD=*** " + strings.Join(cmd, " ")

	utils.PrintAndLogf("Starting import data to target with command:\n %s", color.GreenString(cmdStr))

	binary, lookErr := exec.LookPath(os.Args[0])
	if lookErr != nil {
		utils.ErrExit("could not find yb-voyager: %w", lookErr)
	}
	env := os.Environ()
	env = slices.Insert(env, 0, "TARGET_DB_PASSWORD="+source.Password)

	execErr := syscall.Exec(binary, cmd, env)
	if execErr != nil {
		utils.ErrExit("failed to run yb-voyager import data to target: %w\n Please re-run with command :\n%s", execErr, cmdStr)
	}

}

var ybCDCSavepointAndReadCommittedFixedVersions = map[string]*ybversion.YBVersion{
	ybversion.SERIES_2024_2: ybversion.V2024_2_8_0,
	ybversion.SERIES_2025_1: ybversion.V2025_1_4_0,
	ybversion.SERIES_2025_2: ybversion.V2025_2_2_0,
	ybversion.SERIES_2026_1: ybversion.V2026_1_0_0,
}

// isCDCSavepointFixedInTargetDBVersion returns whether the CDC savepoint rollback
// filtering fix is present, and the minimum fixed version string for the target's
// series (empty if the series has no known fix).
func isCDCSavepointFixedInTargetDBVersion(dbVersionStr string) (bool, string) {
	if dbVersionStr == "" {
		return false, ""
	}
	ybVersionStr, err := extractYBVersion(dbVersionStr)
	if err != nil {
		log.Warnf("unable to extract YB version from %q for CDC savepoint fix check: %v", dbVersionStr, err)
		return false, ""
	}
	ybVer, err := ybversion.NewYBVersion(ybVersionStr)
	if err != nil {
		log.Warnf("unable to parse YB version %q for CDC savepoint fix check: %v", ybVersionStr, err)
		return false, ""
	}
	minFixedVersion, ok := ybCDCSavepointAndReadCommittedFixedVersions[ybVer.Series()]
	if !ok {
		return false, ""
	}
	return ybVer.GreaterThanOrEqual(minFixedVersion), minFixedVersion.String()
}

// shouldWarnServerSeriesNewerThanConnector reports whether to warn that the target YB
// server may be incompatible with the logical connector. Compatibility is by release
// SERIES (YEAR.TRACK) — the connector tag's trailing part (".3" in "2025.2.3") is a
// connector-internal counter, not a YB patch, so a "2025.2" connector supports all
// 2025.2.x. Warn when:
//   - the server series is newer than the connector's series, or
//   - the server series is unrecognized (ErrUnsupportedSeries) — likely newer, or
//   - the server is on a PREVIEW series the connector was not built for.
//
// Do not warn when the server series is <= the connector's, or is a pre-calendar
// STABLE_OLD (2.x) series (the newer, backward-compatible connector covers it).
// Ref: https://docs.yugabyte.com/stable/releases/versioning/
func shouldWarnServerSeriesNewerThanConnector(connectorYBVersion, serverYBVersion string) (bool, string, error) {
	connSeries, err := ybversion.NewYBVersion(ybversion.SeriesVersion(connectorYBVersion))
	if err != nil {
		// The connector's series should always be a known YB series; if not, we cannot
		// reason about it, so skip rather than warn.
		return false, "", goerrors.Errorf("parsing connector series from %q: %w", connectorYBVersion, err)
	}

	serverSeries, err := ybversion.NewYBVersion(ybversion.SeriesVersion(serverYBVersion))
	if err != nil {
		if errors.Is(err, ybversion.ErrUnsupportedSeries) {
			return true, fmt.Sprintf("the target YugabyteDB server %q is on a release this Voyager build does not recognize (likely newer than the bundled connector)", serverYBVersion), nil
		}
		return false, "", goerrors.Errorf("parsing server series from %q: %w", serverYBVersion, err)
	}

	// Same release type: compare series numerically.
	if connSeries.ReleaseType() == serverSeries.ReleaseType() {
		if serverSeries.GreaterThanOrEqual(connSeries) && !serverSeries.Equal(connSeries) {
			return true, fmt.Sprintf("the target YugabyteDB server release %s is newer than the connector's release %s", serverYBVersion, connectorYBVersion), nil
		}
		return false, "", nil
	}

	// Connector is stable; verdict depends on the server's release type.
	switch serverSeries.ReleaseType() {
	case ybversion.STABLE_OLD:
		return false, "", nil
	case ybversion.PREVIEW:
		return true, fmt.Sprintf("the target YugabyteDB server is on preview release %s, which the connector was not built for", serverYBVersion), nil
	default:
		return false, "", goerrors.Errorf("cannot compare connector series %s (%s) with server series %s (%s)", connSeries.Series(), connSeries.ReleaseType(), serverSeries.Series(), serverSeries.ReleaseType())
	}
}

// warnIfYBServerNewerThanLogicalConnector warns (and prompts to continue) when the target
// YB server is on a newer release series than the logical connector supports — forward-
// compatibility is not guaranteed. Only applies to the logical connector in the
// export-data-from-target (fall-back/fall-forward) flow; a no-op for the gRPC connector or
// when versions cannot be determined.
func warnIfYBServerNewerThanLogicalConnector(msr *metadb.MigrationStatusRecord) {
	if msr == nil || msr.UseYBgRPCConnector {
		return
	}
	if !isTargetDBExporter(exporterRole) || !changeStreamingIsEnabled(exportType) {
		return
	}
	if msr.TargetDBConf == nil || msr.TargetDBConf.DBVersion == "" {
		return
	}

	// Resolve the Debezium distribution if it has not been located yet, so that we can
	// inspect the logical connector jar that will actually be used for this export.
	if dbzm.DEBEZIUM_DIST_DIR == "" {
		if err := dbzm.FindDebeziumDistribution(source.DBType, false); err != nil {
			log.Warnf("skipping connector/YB version compatibility check: %v", err)
			return
		}
	}

	connectorYBVersion, err := dbzm.GetLogicalConnectorYBVersion()
	if err != nil {
		// Multiple connector jars is a broken install: run.sh would load an undefined
		// connector from the classpath, so we must stop rather than run blindly.
		if errors.Is(err, dbzm.ErrMultipleLogicalConnectorVersions) {
			utils.ErrExit("%v.\nThe %q directory must contain exactly one YugabyteDB logical replication connector jar. "+
				"Remove the stale connector jar(s) so that only the intended version remains, then retry.",
				err, filepath.Join(dbzm.DEBEZIUM_DIST_DIR, "yb-connector"))
		}
		// Otherwise best-effort: never block migration because we could not detect the version.
		log.Warnf("skipping connector/YB version compatibility check: %v", err)
		return
	}

	serverYBVersion, err := extractYBVersion(msr.TargetDBConf.DBVersion)
	if err != nil {
		log.Warnf("skipping connector/YB version compatibility check: %v", err)
		return
	}

	warn, reason, err := shouldWarnServerSeriesNewerThanConnector(connectorYBVersion, serverYBVersion)
	if err != nil {
		log.Warnf("skipping connector/YB version compatibility check: %v", err)
		return
	}
	if !warn {
		return
	}

	utils.PrintAndLogfWarning(
		"\nWarning: %s.\n"+
			"Forward-compatibility of the YugabyteDB logical replication connector is not guaranteed, which may lead to silent data-capture issues during live migration.\n"+
			"It is recommended to upgrade YugabyteDB Voyager to a version bundling a connector built for your YugabyteDB server release.\n",
		reason,
	)
	if !utils.AskPrompt("Do you want to continue anyway") {
		utils.ErrExit("aborting export data from target due to connector/YugabyteDB release mismatch")
	}
}

func printLiveMigrationLimitations() {
	if !changeStreamingIsEnabled(exportType) {
		return
	}
	switch source.DBType {
	case ORACLE:
		utils.PrintAndLogfWarning("Note: Live migration is a TECH PREVIEW feature.")
	default:
		if exporterRole == SOURCE_DB_EXPORTER_ROLE {
			utils.PrintAndLogfWarning("\nImportant: The following limitations apply to live migration:\n")
			utils.PrintAndLogfWarning("  1. Schema modifications(for example, adding/droping columns, creating/deleting tables, adding/deleting partitions etc) on the source and target databases are not supported during live migration.\n")
			utils.PrintAndLogfWarning("  2. Primary Key or Unique Key columns should be identical between source and target databases.\n")
			utils.PrintAndLogfWarning("  3. TRUNCATE operations on source database tables are not automatically replicated to the target database.\n")
			utils.PrintAndLogfWarning("  4. Sequences that are not associated with any column or are attached to columns of non-integer types are not supported for automatic value generation resumption. These sequences must be manually resumed during the cutover phase.\n")
			utils.PrintAndLogfWarning("  5. Tables without a Primary Key are not supported for live migration.\n\n")
		} else {
			workflow := lo.Ternary(exporterRole == TARGET_DB_EXPORTER_FF_ROLE, "fall forward", "fall back")
			msr, err := metaDB.GetMigrationStatusRecord()
			if err != nil {
				utils.ErrExit("error getting migration status record: %w", err)
			}
			if msr.UseYBgRPCConnector {
				utils.PrintAndLogfWarning("Note: Live migration with %s using YugabyteDB gRPC connector is a TECH PREVIEW feature.", workflow)
			} else {
				cdcSavepointFixed, fixVersion := isCDCSavepointFixedInTargetDBVersion(msr.TargetDBConf.DBVersion)

				var limitations []string
				if !cdcSavepointFixed {
					upgradeHint := ""
					if fixVersion != "" {
						upgradeHint = fmt.Sprintf(" This is fixed in YugabyteDB version %s and later.", fixVersion)
					}
					limitations = append(limitations,
						fmt.Sprintf("SAVEPOINT statements within transactions on the target database are not supported during live migration with %s enabled. Transactions rolling back to some SAVEPOINT may cause data inconsistency between the databases.%s", workflow, upgradeHint),
						fmt.Sprintf("Workloads with read-committed isolation level are not fully supported. It is recommended to use repeatable-read or serializable isolation levels for the duration of the migration.%s", upgradeHint))
				}
				limitations = append(limitations,
					fmt.Sprintf("Rows larger than 4MB in target database can cause consistency issues during live migration with %s enabled. Refer to this tech advisory for more information %s", workflow, utils.Path.Sprint("https://docs.yugabyte.com/stable/releases/techadvisories/ta-29060/")))

				noun := lo.Ternary(len(limitations) == 1, "limitation", "limitations")
				utils.PrintAndLogfWarning("\nImportant: The following %s %s to live migration with %s:\n\n", noun, lo.Ternary(len(limitations) == 1, "applies", "apply"), workflow)
				for i, lim := range limitations {
					utils.PrintAndLogfWarning("  %d. %s\n", i+1, lim)
				}
				utils.PrintAndLog("\n")
			}
		}

	}
}
func sendPayloadAsPerExporterRole(status string, errorMsg error) {
	if !callhome.SendDiagnostics {
		return
	}
	switch exporterRole {
	case SOURCE_DB_EXPORTER_ROLE:
		packAndSendExportDataPayload(status, errorMsg)
	case TARGET_DB_EXPORTER_FB_ROLE, TARGET_DB_EXPORTER_FF_ROLE:
		packAndSendExportDataFromTargetPayload(status, errorMsg)
	}
}

func packAndSendExportDataPayload(status string, errorMsg error) {

	if !shouldSendCallhome() {
		return
	}
	payload := createCallhomePayload(migrationUUID)

	switch exportType {
	case SNAPSHOT_ONLY:
		payload.MigrationType = OFFLINE
	case SNAPSHOT_AND_CHANGES, CHANGES_ONLY:
		payload.MigrationType = LIVE_MIGRATION
	}
	sourceDBDetails := anonymizeSourceDBDetails(&source)

	payload.SourceDBDetails = callhome.MarshalledJsonString(sourceDBDetails)

	payload.MigrationPhase = EXPORT_DATA_PHASE
	exportDataPayload := callhome.ExportDataPhasePayload{
		PayloadVersion:            callhome.EXPORT_DATA_CALLHOME_PAYLOAD_VERSION,
		ParallelJobs:              int64(source.NumConnections),
		StartClean:                bool(startClean),
		Error:                     callhome.SanitizeErrorMsg(errorMsg, anonymizer),
		ControlPlaneType:          getControlPlaneType(),
		AllowOracleClobDataExport: bool(source.AllowOracleClobDataExport),
	}

	updateExportSnapshotDataStatsInPayload(&exportDataPayload)

	if exportDataPayload.ExportSnapshotMechanism == "debezium" {
		exportDataPayload.ParallelJobs = 1 //In case of debezium parallel-jobs is not used as such
	}

	exportDataPayload.Phase = exportPhase
	if exportPhase != dbzm.MODE_SNAPSHOT {
		exportDataPayload.TotalExportedEvents = totalEventCount
		exportDataPayload.EventsExportRate = throughputInLast3Min
	}

	payload.PhasePayload = callhome.MarshalledJsonString(exportDataPayload)
	payload.Status = status

	err := callhome.SendPayload(&payload)
	if err == nil && (status == COMPLETE || status == ERROR) {
		callHomeErrorOrCompletePayloadSent = true
	}
}

// captureSourceGeneratedStoredColumns records, for a PostgreSQL live-migration source, the
// per-table STORED generated columns into the metaDB (keyed by ForKey). `import data to
// target` reads this — without a source connection of its own — to decide the CDC
// partitioning strategy: a table whose target unique index covers a source-generated column
// must be PARTITION_BY_TABLE, because generated column values are absent from the change
// events (so pk/custom routing and conflict detection cannot see them). No-op for non-PG
// sources / non-streaming exports.
//
// CAVEAT — primary key on a generated column:
// A STORED generated column that is part of the PRIMARY KEY is a broader, currently
// UNSUPPORTED case for live migration and is deliberately NOT handled by the partitioning
// logic that consumes this record. Debezium builds the event's routing/identity key from the
// primary key, but a STORED generated column's value is absent from the logical-replication
// stream, so the key itself is incomplete — no choice of CDC partitioning strategy (including
// PARTITION_BY_TABLE) fixes that. This needs a separate solution (e.g. surfacing the
// generated key value, or an explicit guardrail/error). Until then, the import side only
// intersects these source-generated columns against the target's *unique indexes* (excluding
// the primary key) when resolving the partitioning strategy.
func captureSourceGeneratedStoredColumns(finalTableList []sqlname.NameTuple) error {
	if source.DBType != POSTGRESQL || !changeStreamingIsEnabled(exportType) || exporterRole != SOURCE_DB_EXPORTER_ROLE {
		return nil
	}
	genCols, err := source.DB().GetGeneratedStoredColumns(finalTableList)
	if err != nil {
		return goerrors.Errorf("get source generated stored columns for cdc partitioning: %v", err)
	}
	tableToGeneratedCols := make(map[string][]string)
	_ = genCols.IterKV(func(t sqlname.NameTuple, cols []string) (bool, error) {
		if len(cols) > 0 {
			tableToGeneratedCols[t.ForKey()] = cols
		}
		return true, nil
	})
	err = metaDB.UpdateExportDataSourceDBExporterStatusRecord(func(r *metadb.ExportDataSourceDBExporterStatusRecord) {
		r.TableToGeneratedStoredColumns = tableToGeneratedCols
	})
	if err != nil {
		return goerrors.Errorf("persist source generated stored columns for cdc partitioning: %v", err)
	}
	log.Infof("captured source generated stored columns for cdc partitioning: %v", tableToGeneratedCols)
	return nil
}

func exportData() (failure error) {
	err := source.DB().Connect()
	if err != nil {
		utils.ErrExit("Failed to connect to the source db: %w", err)
	}
	defer source.DB().Disconnect()

	if source.RunGuardrailsChecks {
		err = source.DB().CheckSourceDBVersion(exportType)
		if err != nil {
			utils.ErrExit("Source DB version check failed: %w", err)
		}

		binaryCheckIssues, err := export.CheckDependencies(
			source.DBType,
			source.DB().GetVersion(),
			exportType,
			useDebezium,
		)
		if err != nil {
			utils.ErrExit("check dependencies for export: %w", err)
		} else if len(binaryCheckIssues) > 0 {
			headerStmt := color.RedString("Missing dependencies for export data:")
			utils.PrintAndLogf("\n%s\n%s", headerStmt, strings.Join(binaryCheckIssues, "\n"))
			utils.ErrExit("")
		}
	}

	allSchemas, err := source.DB().GetAllSchemaNamesIdentifiers()
	if err != nil {
		utils.ErrExit("get all schema names identifiers: %w", err)
	}
	//TODO: handle non-start-clean cases for guadrails for not allowing the schema to be changed and use the one stored in MSR
	source.Schemas, err = namereg.SchemaNameMatcher(source.DBType, allSchemas, source.SchemaConfig)
	if err != nil {
		utils.ErrExit("schema name matcher: %w", err)
	}

	source.FetchSourceInfo()

	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		utils.ErrExit("error getting migration status record: %w", err)
	}

	// Compute the schema-snapshot start reason BEFORE clearMigrationStateIfRequired()
	// wipes the data directory (--start-clean empties it): the reason is derived from
	// whether that directory already holds a prior run's output (see snapshotStartReasonFor).
	exportDataDir := filepath.Join(exportDir, "data")
	snapshotStartReason := snapshotStartReasonFor(bool(startClean), utils.IsDirectoryEmpty(exportDataDir))

	if source.DBType == YUGABYTEDB {
		source.IsYBGrpcConnector = msr.UseYBgRPCConnector
	}

	clearMigrationStateIfRequired()

	err = InitNameRegistry(exportDir, exporterRole, &source, source.DB(), nil, nil, false)
	if err != nil {
		utils.ErrExit("initialize name registry: %w", err)
	}

	if source.RunGuardrailsChecks {
		if err := srcdb.CheckSchemasHaveUsagePermissions(&source, export.ChangeStreamingIsEnabled(exportType)); err != nil {
			utils.ErrExit("schema usage permission check failed: %w", err)
		}
	}

	checkSourceDBCharset()
	saveSourceDBConfInMSR()
	saveExportTypeInMSR()
	checksToSkip, err := resolveExportDataChecksToSkip(metaDB, exporterRole, skipExportDataChecks)
	if err != nil {
		utils.ErrExit("resolve export data checks to skip: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var partitionsToRootTableMap map[string]string
	// get initial table list
	partitionsToRootTableMap, finalTableList, err := getInitialTableList()
	if err != nil {
		handleGetInitialTableListError(err)
	}

	// Check if source DB has required permissions for export data
	if source.RunGuardrailsChecks {
		checkExportDataPermissions(finalTableList)
	}

	// finalizing table list and column list to be exported based on the datatypes supported by the source DB
	finalTableList, tablesColumnList := finalizeTableAndColumnList(finalTableList, partitionsToRootTableMap, checksToSkip)
	handleEmptyTableListForExport(finalTableList)

	// Persist source STORED generated columns so import data to target can decide the CDC
	// partitioning strategy from authoritative source facts without a source connection.
	err = captureSourceGeneratedStoredColumns(finalTableList)
	if err != nil {
		utils.ErrExit("capture source generated stored columns: %s", err)
	}

	err = metaDB.UpdateMigrationStatusRecord(func(record *metadb.MigrationStatusRecord) {
		switch source.DBType {
		case POSTGRESQL:
			record.SourceRenameTablesMap = partitionsToRootTableMap
		case YUGABYTEDB:
			//Need to keep this as separate field as we have to rename tables in case of partitions for export from target as we do for source but
			//partitions can change on target during migration so need to handle that case
			record.TargetRenameTablesMap = partitionsToRootTableMap
			record.TargetExportedTableListWithLeafPartitions = lo.Map(finalTableList, func(t sqlname.NameTuple, _ int) string {
				return t.ForOutput()
			})
		}
	})
	if err != nil {
		utils.ErrExit("failed to update rename-tables map in migration status record: %w", err)
	}

	msr, err = metaDB.GetMigrationStatusRecord()
	if err != nil {
		utils.ErrExit("get migration status record: %w", err)
	}

	leafPartitions := utils.NewStructMap[sqlname.NameTuple, []sqlname.NameTuple]()
	tableListTuplesToDisplay := lo.Map(finalTableList, func(table sqlname.NameTuple, _ int) sqlname.NameTuple {
		renamedTable, isRenamed := renameTableIfRequired(table.ForOutput())
		if isRenamed {
			//Fine to lookup directly as this will root table in case of partitions
			tuple, err := namereg.NameReg.LookupTableName(renamedTable)
			if err != nil {
				utils.ErrExit("lookup table name: %s: %w", renamedTable, err)
			}
			currPartitions, ok := leafPartitions.Get(tuple)
			if !ok {
				var partitions []sqlname.NameTuple
				partitions = append(partitions, table)
				leafPartitions.Put(tuple, partitions)
			} else {
				currPartitions = append(currPartitions, table)
				leafPartitions.Put(tuple, currPartitions)
			}
			return tuple
		}
		return table
	})
	tableListTuplesToDisplay = lo.UniqBy(tableListTuplesToDisplay, func(table sqlname.NameTuple) string {
		return table.ForKey()
	})

	//handle case of display in case user is filtering few partitions in table-list
	tableListToDisplay := lo.Map(tableListTuplesToDisplay, func(table sqlname.NameTuple, _ int) string {
		partitions, ok := leafPartitions.Get(table)
		if slices.Contains([]string{POSTGRESQL, YUGABYTEDB}, source.DBType) && ok && msr.IsExportTableListSet {
			partitions := strings.Join(lo.Map(partitions, func(partition sqlname.NameTuple, _ int) string {
				return partition.ForOutput()
			}), ", ")
			return fmt.Sprintf("%s (%s)", table.ForOutput(), partitions)
		}
		return table.ForOutput()
	})

	fmt.Printf("num tables to export: %d\n", len(tableListToDisplay))
	utils.PrintAndLogf("table list for data export: %v", tableListToDisplay)

	if source.DBType == POSTGRESQL && !changeStreamingIsEnabled(exportType) {
		utils.PrintAndLogf("Only the sequences that are attached to the above exported tables will be restored during the migration.")
	}

	//finalTableList is with leaf partitions and root tables after this in the whole export flow to make all the catalog queries work fine

	// successReason distinguishes the two clean endings; the cutover branch below
	// upgrades it. Only read when exportData returns nil.
	successReason := schemasnapshot.ReasonComplete

	if exporterRole == SOURCE_DB_EXPORTER_ROLE {
		if err := sourceCapture().Capture(ctx, schemasnapshot.LabelExportDataFromSourceStart, snapshotStartReason, true); err != nil {
			log.Warnf("schema-snapshot start capture failed, export unaffected: %v", err)
		}
		// One ticker for the whole export -- snapshot AND streaming phases, offline and
		// live. Started here, at the single owner of the export lifetime: starting it in
		// both exportDataOffline and debeziumExportData ran two tickers at once for PG
		// snapshot-and-changes, doubling the periodic snapshots.
		//
		// Its own child context so the exit defer below can stop it first. On ctx alone
		// it would outlive the exit capture -- ctx is cancelled by `defer cancel()`,
		// which is registered earlier and so runs later -- and could persist a periodic
		// snapshot timestamped after the exit one.
		periodicCtx, stopPeriodic := context.WithCancel(ctx)
		sourceCapture().StartPeriodic(periodicCtx, time.Duration(schemaSnapshotCaptureInterval)*time.Minute)
		registerExportDataExitSnapshotHook()

		// One exit capture for EVERY return below, rather than one per return site.
		// Deferred here it runs before this function's `defer cancel()` and
		// `defer source.DB().Disconnect()` (both registered earlier, so later under
		// LIFO), which is what keeps the context live and the source connection open
		// for the capture. Panics are covered too.
		//
		// utils.ErrExit and signals do not unwind, so they never reach this defer --
		// registerExportDataExitSnapshotHook above covers them.
		defer func() {
			stopPeriodic() // no periodic tick during the exit capture
			if failure == nil {
				captureExportDataExitSnapshot(ctx, successReason)
				return
			}
			// The reason here is interrupt OR error, not always error. A signal does not
			// unwind to this defer (see above), but it does kill the in-flight child, so
			// the export reports failure and can still reach this path -- racing os.Exit
			// -- with ProcessShutdownRequested set. exportDataExitReason tells them apart.
			//
			// Background, not ctx: a failing path may already have cancelled ctx
			// (exportDataOffline cancels on its quit path), which would abort the
			// capture just when the drifted end-state matters most.
			captureExportDataExitSnapshot(context.Background(), exportDataExitReason())
		}()
	}

	if changeStreamingIsEnabled(exportType) || useDebezium {
		exportPhase = dbzm.MODE_SNAPSHOT
		err = startDebeziumAsPerExportTypeIfRequired(ctx, cancel, finalTableList, tablesColumnList, leafPartitions, partitionsToRootTableMap)
		if err != nil {
			log.Errorf("Failed to start debezium: %v", err)
			return err
		}
		utils.PrintAndLogfInfo("Processing cutover initiate request...\n")
		if changeStreamingIsEnabled(exportType) {
			log.Infof("live migration complete, proceeding to cutover")
			msr, err := metaDB.GetMigrationStatusRecord()
			if err != nil {
				utils.ErrExit("get migration status record: %w", err)
			}
			if isTargetDBExporter(exporterRole) {
				if msr.UseYBgRPCConnector {
					err = ybCDCClient.DeleteStreamID()
					if err != nil {
						utils.ErrExit("failed to delete stream id after data export: %w", err)
					}
				} else {
					fmt.Println("Deleting YB replication slot and publication...")
					err = deleteYBReplicationSlotAndPublication(msr.YBReplicationSlotName, msr.YBPublicationName, source)
					if err != nil {
						utils.ErrExit("failed to delete replication slot and publication after data export: %w", err)
					}
				}
			}
			if exporterRole == SOURCE_DB_EXPORTER_ROLE {
				if err != nil {
					utils.ErrExit("get migration status record: %w", err)
				}
				fmt.Println("Deleting PG replication slot and publication...")
				deletePGReplicationSlotAndPublication(msr, &source)
			}

			injectAfterDeletingReplicationSlotAndPublication()

			// mark cutover processed only after cleanup like deleting replication slot and yb cdc stream id
			err = markCutoverProcessed(exporterRole)
			if err != nil {
				utils.ErrExit("failed to create trigger file after data export: %w", err)
			}

			if exporterRole == TARGET_DB_EXPORTER_FB_ROLE {
				injectCutoverToSourceExporterPostMarkProcessed()
			}
			if exporterRole == SOURCE_DB_EXPORTER_ROLE {
				injectCutoverToTargetExporterPostMarkProcessed()
			}

			updateCallhomeExportPhase()

			utils.PrintAndLog("\nRun the following command to get the current report of the migration:\n" +
				color.CyanString("yb-voyager get data-migration-report --export-dir %q\n", exportDir))

			successReason = schemasnapshot.ReasonCutover
		}
		// The else branch (useDebezium && !changeStreamingIsEnabled) is a snapshot-only
		// export via debezium: no cutover was processed, so successReason stays complete.
		return nil
	} else {
		exportPhase = dbzm.MODE_SNAPSHOT
		err = storeTableListInMSR(finalTableList)
		if err != nil {
			utils.ErrExit("store table list in MSR: %w", err)
		}
		err = exportDataOffline(ctx, cancel, finalTableList, tablesColumnList, "")
		if err != nil {
			log.Errorf("Export Data failed: %v", err)
			return err
		}
		return nil
	}
}

var skipExportDataChecks string

const exportDataCheckDeferrableConstraints = "deferrable_constraints"

var exportDataSkippableChecks = []string{exportDataCheckDeferrableConstraints}

func parseExportDataChecksToSkip(raw string) ([]string, error) {
	names := utils.CsvStringToSlice(raw)
	if unknown := lo.Without(names, exportDataSkippableChecks...); len(unknown) > 0 {
		return nil, goerrors.Errorf("unknown --skip-checks value(s) %v; supported: %s",
			unknown, strings.Join(exportDataSkippableChecks, ", "))
	}
	return names, nil
}

// resolveExportDataChecksToSkip records this run's --skip-checks under the exporter's role, replacing
// the previous run's. The source exporter's record is what the auto-started export data from target is passed.
func resolveExportDataChecksToSkip(mdb *metadb.MetaDB, role string, rawFlag string) ([]string, error) {
	fromFlag, err := parseExportDataChecksToSkip(rawFlag)
	if err != nil {
		return nil, err
	}
	if isTargetDBExporter(role) {
		err = mdb.UpdateExportDataTargetDBExporterStatusRecord(func(record *metadb.ExportDataTargetDBExporterStatusRecord) {
			record.SkippedChecks = fromFlag
		})
	} else {
		err = mdb.UpdateExportDataSourceDBExporterStatusRecord(func(record *metadb.ExportDataSourceDBExporterStatusRecord) {
			record.SkippedChecks = fromFlag
		})
	}
	if err != nil {
		return nil, goerrors.Errorf("record skipped export data checks for %s: %w", role, err)
	}
	return fromFlag, nil
}

func getSourceExporterSkippedChecks(mdb *metadb.MetaDB) ([]string, error) {
	record, err := mdb.GetExportDataSourceDBExporterStatusRecord()
	if err != nil {
		return nil, goerrors.Errorf("get export data source db exporter status record: %w", err)
	}
	// nil: the source exporter never recorded anything, e.g. an export dir from an older voyager.
	if record == nil {
		return nil, nil
	}
	return record.SkippedChecks, nil
}

func getTargetExporterSkippedChecks(mdb *metadb.MetaDB) ([]string, error) {
	record, err := mdb.GetExportDataTargetDBExporterStatusRecord()
	if err != nil {
		return nil, goerrors.Errorf("get export data target db exporter status record: %w", err)
	}
	if record == nil {
		return nil, nil
	}
	return record.SkippedChecks, nil
}

func copySkippedExportDataChecksToNextIteration(currentMetaDB *metadb.MetaDB, nextIterationMetaDB *metadb.MetaDB) error {
	sourceSkipped, err := getSourceExporterSkippedChecks(currentMetaDB)
	if err != nil {
		return err
	}
	targetSkipped, err := getTargetExporterSkippedChecks(currentMetaDB)
	if err != nil {
		return err
	}
	err = nextIterationMetaDB.UpdateExportDataSourceDBExporterStatusRecord(func(record *metadb.ExportDataSourceDBExporterStatusRecord) {
		record.SkippedChecks = sourceSkipped
	})
	if err != nil {
		return goerrors.Errorf("copy source exporter's skipped export data checks to next iteration: %w", err)
	}
	err = nextIterationMetaDB.UpdateExportDataTargetDBExporterStatusRecord(func(record *metadb.ExportDataTargetDBExporterStatusRecord) {
		record.SkippedChecks = targetSkipped
	})
	if err != nil {
		return goerrors.Errorf("copy target exporter's skipped export data checks to next iteration: %w", err)
	}
	return nil
}

func startDebeziumAsPerExportTypeIfRequired(ctx context.Context, cancel context.CancelFunc, finalTableList []sqlname.NameTuple, tablesColumnList *utils.StructMap[sqlname.NameTuple, []string],
	leafPartitions *utils.StructMap[sqlname.NameTuple, []sqlname.NameTuple], partitionsToRootTableMap map[string]string) error {
	ok, err := isCutoverInitiatedAndCutoverDetected(exporterRole)
	if err != nil {
		return fmt.Errorf("failed to check if cutover is initiated and detected: %w", err)
	}
	if ok {
		utils.PrintAndLogf("Cutover already initiated, skipping export data")
		return nil
	}

	config, tableNametoApproxRowCountMap, err := prepareDebeziumConfig(partitionsToRootTableMap, finalTableList, tablesColumnList, leafPartitions)
	if err != nil {
		return fmt.Errorf("failed to prepare dbzm config: %w", err)
	}
	if source.DBType == POSTGRESQL && changeStreamingIsEnabled(exportType) {
		err = initPGLiveMigrationAndExportSnapshotIfRequired(ctx, cancel, finalTableList, tablesColumnList, leafPartitions, config)
		if err != nil {
			return fmt.Errorf("failed to export snapshot using pg_dump: %w", err)
		}
	}

	err = debeziumExportData(config, tableNametoApproxRowCountMap)
	if err != nil {
		return fmt.Errorf("failed to export data using debezium: %w", err)
	}
	err = updateCutoverDetectedFlag(exporterRole)
	if err != nil {
		return fmt.Errorf("failed to update cutover detected flag: %w", err)
	}
	injectAfterCompletingDebezium()
	return nil
}

func updateCutoverDetectedFlag(exporterRole string) error {
	return metaDB.UpdateMigrationStatusRecord(func(record *metadb.MigrationStatusRecord) {
		switch exporterRole {
		case TARGET_DB_EXPORTER_FB_ROLE:
			record.CutoverDetectedByTargetFBExporter = true
		case TARGET_DB_EXPORTER_FF_ROLE:
			record.CutoverDetectedByTargetFFExporter = true
		case SOURCE_DB_EXPORTER_ROLE:
			record.CutoverDetectedBySourceExporter = true
		}
	})
}

func initPGLiveMigrationAndExportSnapshotIfRequired(ctx context.Context, cancel context.CancelFunc, finalTableList []sqlname.NameTuple, tablesColumnList *utils.StructMap[sqlname.NameTuple, []string], leafPartitions *utils.StructMap[sqlname.NameTuple, []sqlname.NameTuple], config *dbzm.Config) error {
	var err error
	// pg live migration. Steps are as follows:
	// 1. create publication, replication slot.
	// 2. export snapshot corresponding to replication slot by passing it to pg_dump
	// 3. start debezium with configration to read changes from the created replication slot, publication.

	if !dataIsExported() { // if snapshot is not already done...
		err = createReplicationSlotAndExportSnapshotIfRequiredForPG(ctx, cancel, finalTableList, tablesColumnList, leafPartitions)
		if err != nil {
			return fmt.Errorf("create replication slot and export snapshot: %w", err)
		}
	}

	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		utils.ErrExit("get migration status record: %w", err)
	}

	isActive, err := checkIfReplicationSlotIsActive(msr.PGReplicationSlotName)
	if err != nil {
		utils.ErrExit("error checking if replication slot is active: %w", err)
	}
	if isActive {
		errorMsg := fmt.Sprintf("Replication slot '%s' is active", msr.PGReplicationSlotName)
		pid, err := dbzm.GetPIDOfDebeziumOnExportDir(exportDir, exporterRole)
		if err == nil {
			// we have the PID of the process running debezium export
			// so we can suggest the user to terminate it
			errorMsg = fmt.Sprintf("%s. Terminate the process on the pid %s, and re-run the command.", errorMsg, pid)
		} else {
			log.Errorf("error getting debezium PID: %v", err)
		}
		utils.ErrExit("%s", color.RedString("\n%s", errorMsg))
	}

	// Setting up sequence values for debezium to start tracking from..
	sequenceValueMap, err := getSequenceInitialValues()
	if err != nil {
		utils.ErrExit("get sequence initial values: %w", err)
	}

	var sequenceInitValues strings.Builder
	// the callback never returns an error
	_ = sequenceValueMap.IterKV(func(seqName sqlname.NameTuple, seqValue int64) (bool, error) {
		sequenceInitValues.WriteString(fmt.Sprintf("%s:%d,", seqName.ForKey(), seqValue))
		return true, nil
	})

	config.SnapshotMode = "never"
	config.ReplicationSlotName = msr.PGReplicationSlotName
	config.PublicationName = msr.PGPublicationName
	config.InitSequenceMaxMapping = sequenceInitValues.String()

	pgDB, ok := source.DB().(*srcdb.PostgreSQL)
	if !ok {
		log.Warnf("replication-slot WAL monitor: source is not PostgreSQL (%T); skipping", source.DB())
	} else {
		startReplicationSlotWALMonitor(ctx, pgDB, msr.PGReplicationSlotName)
	}
	return nil
}

// startReplicationSlotWALMonitor periodically polls and reports the WAL bytes
// retained by the given replication slot for as long as ctx is active, so that
// operators can be alerted before the slot causes the source to run out of disk.
func startReplicationSlotWALMonitor(ctx context.Context, pg *srcdb.PostgreSQL, slotName string) {
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				bytes, err := pg.GetReplicationSlotRetainedWALBytes(slotName)
				if err != nil {
					log.Warnf("replication-slot WAL monitor: %v", err)
					continue
				}
				metrics.Get().SetSourceReplicationSlotRetainedWALBytes(slotName, bytes)
			}
		}
	}()
}

func checkExportDataPermissions(finalTableList []sqlname.NameTuple) {
	// If source is PostgreSQL or YB, check if the number of existing replicaton slots is less than the max allowed
	if (source.DBType == POSTGRESQL && changeStreamingIsEnabled(exportType)) ||
		(source.DBType == YUGABYTEDB && !bool(useYBgRPCConnector)) {
		// The queries used to check replication slots on YB don't throw an error even if logical replication is not supported
		// in that YB version. They are inbuilt PG queries and will return the default values i.e. max allowed slots = 10 and
		// current slots = 0
		// Hence it is safe to check this in YB irrespective of the version.
		isAvailable, usedCount, maxCount, err := source.DB().CheckIfReplicationSlotsAreAvailable()
		if err != nil {
			utils.ErrExit("check replication slots: %w", err)
		}
		if !isAvailable {
			utils.PrintAndLogf("\n%s Current replication slots: %d; Max allowed replication slots: %d\n", color.RedString("ERROR:"), usedCount, maxCount)
			utils.ErrExit("")
		}
	}

	missingPermissions, hasMissingPermissions, err := source.DB().GetMissingExportDataPermissions(exportType, finalTableList)
	if err != nil {
		utils.ErrExit("get missing export data permissions: %w", err)
	}
	if hasMissingPermissions {
		color.Red("\nPermissions and configurations missing in the source database for export data:\n")
		output := strings.Join(missingPermissions, "\n")
		utils.PrintAndLogf("%s\n", output)

		var link string
		if changeStreamingIsEnabled(exportType) {
			link = "https://docs.yugabyte.com/preview/yugabyte-voyager/migrate/live-migrate/#prepare-the-source-database"
		} else {
			link = "https://docs.yugabyte.com/preview/yugabyte-voyager/migrate/migrate-steps/#prepare-the-source-database"
		}
		fmt.Println("\nCheck the documentation to prepare the database for migration:", color.BlueString(link))

		// All missing permissions are critical - no override allowed
		utils.ErrExit("Migration cannot proceed without the required permissions and configurations.")
	} else {
		// TODO: Print this message on the console too once the code is stable
		log.Info("All required permissions are present for the source database.")
	}
}

func updateCallhomeExportPhase() {
	if !callhome.SendDiagnostics {
		return
	}
	switch exporterRole {
	case SOURCE_DB_EXPORTER_ROLE:
		exportPhase = CUTOVER_TO_TARGET
	case TARGET_DB_EXPORTER_FF_ROLE:
		exportPhase = CUTOVER_TO_SOURCE_REPLICA
	case TARGET_DB_EXPORTER_FB_ROLE:
		exportPhase = CUTOVER_TO_SOURCE
	}

}

// required only for postgresql/yugabytedb since GetAllTables() returns all tables and partitions
// addAllLeafPartitions - this flag helps this function understand if it needs add leaf partitions or the list already consist it
func addLeafPartitionsInTableList(tableList []sqlname.NameTuple, addAllLeafPartitions bool) (map[string]string, []sqlname.NameTuple, error) {
	requiredForSource := source.DBType == "postgresql" || source.DBType == "yugabytedb"
	if !requiredForSource {
		return nil, tableList, nil
	}
	// here we are adding leaf partitions in the list only in yb or pg because events in the
	// these dbs are referred with leaf partitions only but in oracle root table is main point of reference
	// for partitions and in Oracle fall-forward/fall-back case we are doing renaming using the config `ybexporter.tables.rename` in dbzm
	// when event is coming from YB for leaf partitions it is getting renamed to root_table
	// ex - customers -> cust_other, cust_part11, cust_part12, cust_part22, cust_part21
	// events from oracle - will have customers for all of these partitions
	// events from yb,pg will have `cust_other, cust_part11, cust_part12, cust_part22, cust_part21` out of these leaf partitions only
	// using the dbzm we are renaming these events coming from yb to root_table for oracle.
	// not required for pg to rename them.

	modifiedTableList := []sqlname.NameTuple{}
	var partitionsToRootTableMap = make(map[string]string)

	//TODO: optimisation to avoid multiple calls to DB with one call in the starting to fetch TablePartitionTree map.

	//TODO: test when we upgrade to PG13+ as partitions are handled with root table
	//Refer- https://debezium.zulipchat.com/#narrow/stream/302529-community-general/topic/Connector.20not.20working.20with.20partitions
	for _, table := range tableList {
		qualifiedCatalogName := table.AsQualifiedCatalogName()
		rootTable, err := GetRootTableOfPartition(table)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to get root table of partition %s: %w", table.ForKey(), err)
		}
		allLeafPartitions := GetAllLeafPartitions(table)
		prevLengthOfList := len(modifiedTableList)
		switch true {
		case len(allLeafPartitions) == 0 && !rootTable.Equals(table): //leaf partition
			partitionsToRootTableMap[qualifiedCatalogName] = rootTable.AsQualifiedCatalogName() // Unquoted->Unquoted map as debezium uses Unquoted table name
			modifiedTableList = append(modifiedTableList, table)
		case len(allLeafPartitions) == 0 && rootTable.Equals(table): //normal table
			modifiedTableList = append(modifiedTableList, table)
		case len(allLeafPartitions) > 0 && addAllLeafPartitions: // table with partitions in table list
			for _, leafPartition := range allLeafPartitions {
				modifiedTableList = append(modifiedTableList, leafPartition)
				partitionsToRootTableMap[leafPartition.AsQualifiedCatalogName()] = rootTable.AsQualifiedCatalogName()
			}
		}
		if prevLengthOfList < len(modifiedTableList) {
			// will be keeping root in the list if leaf partitions are added for this table as it might be required by some of the catalog queries
			modifiedTableList = append(modifiedTableList, rootTable)
		}
	}
	return partitionsToRootTableMap, lo.UniqBy(modifiedTableList, func(table sqlname.NameTuple) string {
		return table.ForKey()
	}), nil
}

func GetRootTableOfPartition(table sqlname.NameTuple) (sqlname.NameTuple, error) {
	parentTable := source.DB().ParentTableOfPartition(table)
	if parentTable == "" {
		// The original tuples are hand-crafted ones without target names, so for the root,
		//we shouldn't use these but instead get a proper one from the name registry.
		tuple, err := namereg.NameReg.LookupTableName(table.ForKey())
		if err != nil {
			//TODO: fix back to returning error once we remove any DB calls in subsequent even for leaf partitions etc..
			return table, nil
		}
		return tuple, nil
	}

	// non-root table
	tuple := getNameTupleForNonRoot(parentTable)
	return GetRootTableOfPartition(tuple)
}

// For partitions case there is no defined mapping and hence lookup will fail for need to create nametuple for non-root table by hand
func getNameTupleForNonRoot(table string) sqlname.NameTuple {
	parts := strings.Split(table, ".")
	defaultSchemaName, _ := getDefaultSourceSchemaName()
	schema := defaultSchemaName
	tableName := parts[0]
	if len(parts) > 1 {
		schema = parts[0]
		tableName = parts[1]
	}
	//remove quotes if present to pass raw table name to objecName
	schema = strings.Trim(schema, "\"")
	tableName = strings.Trim(tableName, "\"")
	obj := sqlname.NewObjectName(source.DBType, defaultSchemaName, schema, tableName)
	return sqlname.NameTuple{
		SourceName:  obj,
		CurrentName: obj,
	}
}

func GetAllLeafPartitions(table sqlname.NameTuple) []sqlname.NameTuple {
	allLeafPartitions := []sqlname.NameTuple{}
	childPartitions := source.DB().GetPartitions(table)
	for _, childPartition := range childPartitions {
		parititon := getNameTupleForNonRoot(childPartition)
		leafPartitions := GetAllLeafPartitions(parititon)
		if len(leafPartitions) == 0 {
			allLeafPartitions = append(allLeafPartitions, parititon)
		} else {
			allLeafPartitions = append(allLeafPartitions, leafPartitions...)
		}
	}
	return allLeafPartitions
}

func checkIfReplicationSlotIsActive(replicationSlot string) (bool, error) {
	if source.DBType != POSTGRESQL {
		return false, nil
	}
	var isActive bool
	var activePID sql.NullString
	stmt := fmt.Sprintf("select active, active_pid from pg_replication_slots where slot_name='%s'", replicationSlot)
	err := source.DB().QueryRow(stmt).Scan(&isActive, &activePID)
	if err != nil {
		return false, fmt.Errorf("error checking if replication slot is active: %w", err)
	}
	return isActive && (activePID.String != ""), nil
}

func createReplicationSlotAndExportSnapshotIfRequiredForPG(ctx context.Context, cancel context.CancelFunc, finalTableList []sqlname.NameTuple, tablesColumnList *utils.StructMap[sqlname.NameTuple, []string], leafPartitions *utils.StructMap[sqlname.NameTuple, []sqlname.NameTuple]) error {

	// create replication slot
	pgDB := source.DB().(*srcdb.PostgreSQL)
	replicationConn, err := pgDB.GetReplicationConnection()
	if err != nil {
		return fmt.Errorf("export snapshot: failed to create replication connection: %w", err)
	}
	// need to keep the replication connection open until snapshot is complete.
	defer func() {
		err := replicationConn.Close(context.Background())
		if err != nil {
			log.Errorf("close replication connection: %v", err)
		}
	}()

	snapshotName, err := createAndStoreReplicationSlotAndPublication(finalTableList, leafPartitions, replicationConn, pgDB)
	if err != nil {
		return err
	}

	if exportType != CHANGES_ONLY {
		//If the mode is changes only, we don't need to export the snapshot, only we need to create the replication slot and publication.
		// pg_dump
		err = exportDataOffline(ctx, cancel, finalTableList, tablesColumnList, snapshotName)
		if err != nil {
			return fmt.Errorf("export data offline: %w", err)
		}
	}

	setDataIsExported()
	return nil
}

func createAndStoreReplicationSlotAndPublication(finalTableList []sqlname.NameTuple, leafPartitions *utils.StructMap[sqlname.NameTuple, []sqlname.NameTuple],
	replicationConn *pgconn.PgConn, pgDB *srcdb.PostgreSQL) (string, error) {

	// Note: publication object needs to be created before replication slot
	// https://www.postgresql.org/message-id/flat/e0885261-5723-7bab-f541-e6a260f50328%402ndquadrant.com#a5f257b667575719ad98c59281f3e191
	publicationName := "voyager_dbz_publication_" + strings.ReplaceAll(migrationUUID.String(), "-", "_")
	err := pgDB.CreatePublication(replicationConn, publicationName, finalTableList, true, leafPartitions)
	if err != nil {
		return "", fmt.Errorf("create publication: %w", err)
	}
	replicationSlotName := fmt.Sprintf("voyager_%s", strings.ReplaceAll(migrationUUID.String(), "-", "_"))
	res, err := pgDB.CreateLogicalReplicationSlot(replicationConn, replicationSlotName, true)
	if err != nil {
		return "", fmt.Errorf("export snapshot: failed to create replication slot: %w", err)
	}
	yellowBold := color.New(color.FgYellow, color.Bold)
	utils.PrintAndLog(yellowBold.Sprintf("Created replication slot '%s' on source PG database. "+
		"Be sure to run 'initiate cutover to target' or 'end migration' command after completing/aborting this migration to drop the replication slot. "+
		"This is important to avoid filling up disk space.", replicationSlotName))

	// save replication slot, publication name in MSR
	err = metaDB.UpdateMigrationStatusRecord(func(record *metadb.MigrationStatusRecord) {
		record.PGReplicationSlotName = res.SlotName
		record.SnapshotMechanism = "pg_dump"
		record.PGPublicationName = publicationName
	})
	if err != nil {
		return "", fmt.Errorf("update PGReplicationSlotName: update migration status record: %w", err)
	}

	if fpErr := injectReplicationSlotReadyPrePgDumpFailure(); fpErr != nil {
		return "", fpErr
	}

	return res.SnapshotName, nil
}
func getSequenceInitialValues() (*utils.StructMap[sqlname.NameTuple, int64], error) {
	if exportType == CHANGES_ONLY {
		/*
			In changes_only case, we need to get the sequence initial values from the DB as we don't export the snapshot.
			for handling the case
			Initial value on DB for seq1 on table1 = 110 but there are gaps in the sequence values being used in the table could be because of some deletions or updates.

			Insert on source DB for table1 I(103, 'test1') -- valid insert on source
			and on debezium we need to maintain the maximum value of sequence to be restored on target
			so debezium should maintain 110 instead of 103 last value of seq1 for which it needs to know the initial value on DB.
		*/
		return getSequenceInitialValuesFromDB()
	}
	result := utils.NewStructMap[sqlname.NameTuple, int64]()
	path := filepath.Join(exportDir, "data", "postdata.sql")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read file %q: %w", path, err)
	}

	lines := strings.Split(string(data), "\n")
	// Sample line: SELECT pg_catalog.setval('public.actor_actor_id_seq', 200, true);
	// last arg is `is_called``. if is_called=true, next_val= 201, if is_called=false, next_val=200
	setvalRegex := regexp.MustCompile(`(?i)SELECT.*setval\((?P<args>.*)\)`)

	for _, line := range lines {
		matches := setvalRegex.FindStringSubmatch(line)
		if len(matches) == 0 {
			continue
		}
		argsIdx := setvalRegex.SubexpIndex("args")
		if argsIdx > len(matches) {
			return nil, goerrors.Errorf("invalid index %d for matches - %s for line %s", argsIdx, matches, line)
		}
		args := strings.Split(matches[argsIdx], ",")

		seqNameRaw := args[0][1 : len(args[0])-1]
		seqName, err := namereg.NameReg.LookupTableName(seqNameRaw)
		if err != nil {
			return nil, fmt.Errorf("lookup for sequence name %s: %w", seqNameRaw, err)
		}

		seqVal, err := strconv.ParseInt(strings.TrimSpace(args[1]), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse %s to int in line - %s: %w", args[1], line, err)
		}

		isCalled := strings.TrimSpace(args[2])
		if isCalled == "false" {
			// we always restore sequences with is_called=true, therefore, we need to minus 1.
			seqVal--
		}

		result.Put(seqName, seqVal)
	}
	return result, nil
}

func getSequenceInitialValuesFromDB() (*utils.StructMap[sqlname.NameTuple, int64], error) {
	result := utils.NewStructMap[sqlname.NameTuple, int64]()
	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		return nil, fmt.Errorf("get migration status record: %w", err)
	}
	var sequences []string

	//If its a iteration migration, we need to get the sequences list from MSR
	if exporterRole == SOURCE_DB_EXPORTER_ROLE {
		sequences = lo.Uniq(lo.Values(msr.SourceColumnToSequenceMapping))
	} else if isTargetDBExporter(exporterRole) {
		sequences = lo.Uniq(lo.Values(msr.TargetColumnToSequenceMapping))
	}

	var sequencesList []sqlname.NameTuple
	for _, sequence := range sequences {
		sequenceTuple, err := namereg.NameReg.LookupTableName(sequence)
		if err != nil {
			return nil, fmt.Errorf("lookup for sequence name %s: %w", sequence, err)
		}
		sequencesList = append(sequencesList, sequenceTuple)
	}

	sequenceLastValueMap, err := source.DB().GetSequencesLastValues(sequencesList)
	if err != nil {
		return nil, fmt.Errorf("get all sequences last values from DB: %w", err)
	}
	err = sequenceLastValueMap.IterKV(func(sequenceName sqlname.ObjectName, lastValue int64) (bool, error) {
		seqTuple, err := namereg.NameReg.LookupTableName(sequenceName.Qualified.Quoted)
		if err != nil {
			return false, fmt.Errorf("lookup for sequence name %s: %w", sequenceName.Qualified.Quoted, err)
		}
		result.Put(seqTuple, lastValue)
		return true, nil
	})
	if err != nil {
		return nil, fmt.Errorf("iterate over sequence last value map: %w", err)
	}
	return result, nil
}

// Return the nameTuple of the qualfieidObj string
func getNameTupleFromQualifiedObject(qualifiedObjectStr string, qualifiedObjectName *sqlname.ObjectName, goToNameRegDirectly bool) (sqlname.NameTuple, error) {
	sourceTypeHandlesPartitionAsSeparateTable := func(dbType string) bool {
		return dbType == POSTGRESQL || dbType == YUGABYTEDB
	}
	if !sourceTypeHandlesPartitionAsSeparateTable(source.DBType) || goToNameRegDirectly {
		//ORACLE and MySQL no need to care about leaf partitions
		tuple, err := namereg.NameReg.LookupTableName(qualifiedObjectStr)
		if err != nil {
			return sqlname.NameTuple{}, fmt.Errorf("lookup for table name failed err: %s: %w", qualifiedObjectStr, err)
		}
		return tuple, nil
	}
	//Now for PG/YB create a ObjectName and a NameTuple by hand and then check if that is a partition table or not
	var obj *sqlname.ObjectName
	if qualifiedObjectName != nil {
		//if passed in parameter then take it else create one
		obj = qualifiedObjectName
	} else {
		//create the ObjectName by hand
		defaultSchemaName, _ := getDefaultSourceSchemaName()
		obj = sqlname.NewObjectNameWithQualifiedName(source.DBType, defaultSchemaName, qualifiedObjectStr)
	}
	//get the name tupe case its leaf partition return a handcrafted NameTuple else return  from nameReg lookup
	var err error
	tuple := sqlname.NameTuple{
		SourceName:  obj,
		CurrentName: obj,
	}
	parent := source.DB().ParentTableOfPartition(tuple)

	if parent == "" {
		tuple, err = namereg.NameReg.LookupTableName(fmt.Sprintf("%s.%s", obj.SchemaName.Unquoted, obj.Unqualified.Unquoted))
		if err != nil {
			return sqlname.NameTuple{}, fmt.Errorf("lookup for table name failed err: %s: %w", obj.Unqualified, err)
		}
	}
	return tuple, nil
}

func applyTableListFlagsOnFullListAndAddLeafPartitions(fullTableList []sqlname.NameTuple, tableListViaFlag string, excludeTableListViaFlag string) ([]sqlname.NameTuple, []sqlname.NameTuple, error) {
	var err error
	var includeTableList, excludeTableList []sqlname.NameTuple

	applyFilterAndAddLeafTable := func(flagList string, flagName string) ([]sqlname.NameTuple, error) {
		log.Infof("applying filter for %s list of tables and adding leaf tables - %s", flagName, flagList)
		flagTableList, err := extractTableListFromString(fullTableList, flagList, flagName)
		if err != nil {
			return nil, errs.NewExportDataError(errs.APPLY_TABLE_LIST_FLAGS_ON_FULL_LIST, fmt.Sprintf("extract_table_list_from_%s_list", flagName), err)
		}
		_, flagTableList, err = addLeafPartitionsInTableList(flagTableList, true)
		if err != nil {
			return nil, errs.NewExportDataError(errs.APPLY_TABLE_LIST_FLAGS_ON_FULL_LIST, fmt.Sprintf("add_leaf_partitions_in_%s_list", flagName), err)
		}
		log.Infof("filtered %s list of tables and added leaf tables - %v", flagName, lo.Map(flagTableList, func(t sqlname.NameTuple, _ int) string {
			return t.ForOutput()
		}))
		return flagTableList, nil
	}

	if excludeTableListViaFlag != "" {
		//Apply exclude table list filter if present
		excludeTableList, err = applyFilterAndAddLeafTable(excludeTableListViaFlag, "exclude")
		if err != nil {
			return nil, nil, err
		}
	}

	includeTableList = fullTableList
	if tableListViaFlag != "" {
		//Apply include table list filter if present
		includeTableList, err = applyFilterAndAddLeafTable(tableListViaFlag, "include")
		if err != nil {
			return nil, nil, err
		}
	} else {
		//this is only for removing  the mid level partitioned table from fullTableList
		//by passing false in `addAllLeafPartitions` boolean flag which  means this function won't the leaf parittions again it will just filter the list based on type
		//i.e. only add if its a normal, root, or leaf table.
		log.Infof("keeping only leaf and root tables in full table list - %v", lo.Map(includeTableList, func(t sqlname.NameTuple, _ int) string {
			return t.ForOutput()
		}))
		_, includeTableList, err = addLeafPartitionsInTableList(includeTableList, false)
		if err != nil {
			return nil, nil, errs.NewExportDataError(errs.APPLY_TABLE_LIST_FLAGS_ON_FULL_LIST, "add_leaf_partitions", err)
		}
		log.Infof("filtered full table list and added leaf tables - %v", lo.Map(includeTableList, func(t sqlname.NameTuple, _ int) string {
			return t.ForOutput()
		}))
	}
	//return the include and exclude table list generated from the command flags  table-list (include list) / exclude-table-list in this

	return includeTableList, excludeTableList, nil
}

func fetchTablesNamesFromSourceAndFilterTableList() (map[string]string, []sqlname.NameTuple, error) {
	var tableListInFirstRun []sqlname.NameTuple
	var nameTupleTableListFromDB []sqlname.NameTuple
	var err error
	tableListFromDB := source.DB().GetAllTableNames()
	for _, t := range tableListFromDB {
		tuple, err := getNameTupleFromQualifiedObject(t.Qualified.Quoted, nil, false)
		if err != nil {
			return nil, nil, errs.NewExportDataError(errs.FETCH_TABLES_NAMES_FROM_SOURCE, "get_name_tuple_from_qualified_object", err)
		}
		nameTupleTableListFromDB = append(nameTupleTableListFromDB, tuple)
	}
	log.Infof("fetched tables from source - %v", lo.Map(nameTupleTableListFromDB, func(t sqlname.NameTuple, _ int) string {
		return t.ForOutput()
	}))

	//apply table list flags filter on the nameTupleTableListFromDB
	includeTableList, excludeTableList, err := applyTableListFlagsOnFullListAndAddLeafPartitions(nameTupleTableListFromDB, source.TableList, source.ExcludeTableList)
	if err != nil {
		return nil, nil, propagateIfExportDataError(err, errs.FETCH_TABLES_NAMES_FROM_SOURCE)
	}
	tableListInFirstRun = sqlname.SetDifferenceNameTuples(includeTableList, excludeTableList)

	isTableListModified := false
	if source.TableList != "" || source.ExcludeTableList != "" {
		isTableListModified = len(sqlname.SetDifferenceNameTuples(nameTupleTableListFromDB, tableListInFirstRun)) != 0
	}
	if exporterRole == SOURCE_DB_EXPORTER_ROLE {
		err := metaDB.UpdateMigrationStatusRecord(func(record *metadb.MigrationStatusRecord) {
			if isTableListModified {
				record.IsExportTableListSet = true
			} else {
				record.IsExportTableListSet = false
			}
		})
		if err != nil {
			utils.ErrExit("failed to update IsExportTableListSet in migration status record: %w", err)
		}
	}

	var partitionsToRootTableMap map[string]string
	//Just populating the partitionsToRootTableMap from the finalTableList which is filtered from flags if required and has leaf and roots both
	partitionsToRootTableMap, tableListInFirstRun, err = addLeafPartitionsInTableList(tableListInFirstRun, false)
	if err != nil {
		return nil, nil, errs.NewExportDataError(errs.FETCH_TABLES_NAMES_FROM_SOURCE, "add_leaf_partitions", err)
	}
	log.Infof("filtered table list in first run - %v", lo.Map(tableListInFirstRun, func(t sqlname.NameTuple, _ int) string {
		return t.ForOutput()
	}))
	log.Infof("partitions of all root table being exported: %v", partitionsToRootTableMap)
	return partitionsToRootTableMap, tableListInFirstRun, nil
}

func retrieveFirstRunListAndPartitionsRootMap(msr *metadb.MigrationStatusRecord) ([]sqlname.NameTuple, map[string]string, error) {
	var firstRunTableWithLeafsAndRoots []sqlname.NameTuple
	var partitionsToRootTableMap map[string]string
	var err error
	storedTableList := make([]string, 0)
	isFirstRunOfTargetExporter := false
	fetchNameTupleFromNameRegDirectly := true
	switch source.DBType {
	case ORACLE, MYSQL:
		storedTableList = msr.TableListExportedFromSource
	case POSTGRESQL:
		storedTableList = msr.SourceExportedTableListWithLeafPartitions
		partitionsToRootTableMap = msr.SourceRenameTablesMap
		//In case of PG we need to check the leaf condititon for the tables in table list first and then return the nametuple
		//via namereg or handcrafted one
		fetchNameTupleFromNameRegDirectly = false
	case YUGABYTEDB:

		//In case of YB we need to check the leaf condititon for the tables in table list first and then return the nametuple
		//via namereg or handcrafted one
		fetchNameTupleFromNameRegDirectly = false
		// On subsequent run after the first we will use the stored table with leaf partitions
		storedTableList = msr.TargetExportedTableListWithLeafPartitions
		partitionsToRootTableMap = msr.TargetRenameTablesMap
		isFirstRunOfTargetExporter = len(msr.TargetExportedTableListWithLeafPartitions) == 0 || msr.TargetRenameTablesMap == nil
		//For the first run of export data from target we use the TableListExportedFromSource (which has only root tables)
		if isFirstRunOfTargetExporter {
			storedTableList = msr.TableListExportedFromSource
			if msr.SourceDBConf.DBType != POSTGRESQL {
				//but in case we are using this source list and its source is not PG then we can directly use the namereg
				fetchNameTupleFromNameRegDirectly = true
			}

		}

	}

	log.Infof("stored table list from meta db - %v", storedTableList)

	for _, table := range storedTableList {
		tuple, err := getNameTupleFromQualifiedObject(table, nil, fetchNameTupleFromNameRegDirectly)
		if err != nil {
			return nil, nil, errs.NewExportDataError(errs.RETRIEVE_FIRST_RUN_TABLE_LIST_OPERATION, "get_name_tuple_from_qualified_object", err)
		}
		firstRunTableWithLeafsAndRoots = append(firstRunTableWithLeafsAndRoots, tuple)
	}

	if source.DBType == YUGABYTEDB {
		//For the first run of export data from target we will fetch the leaf partitions from target and store them
		if isFirstRunOfTargetExporter {
			//Now add the leaf partitions to the stored table-list for the first run of export data from target
			// as it will only have root table names and get the partitionsToRootTableMap
			partitionsToRootTableMap, firstRunTableWithLeafsAndRoots, err = addLeafPartitionsInTableList(firstRunTableWithLeafsAndRoots, true)
			if err != nil {
				return nil, nil, errs.NewExportDataError(errs.RETRIEVE_FIRST_RUN_TABLE_LIST_OPERATION, "add_leaf_partitions", err)
			}
		}
	}
	return firstRunTableWithLeafsAndRoots, partitionsToRootTableMap, nil
}

func getInitialTableList() (map[string]string, []sqlname.NameTuple, error) {
	// store table list after filtering unsupported or unnecessary tables
	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		utils.ErrExit("error fetching migration status record: %w", err)
	}
	storedTableListNotAvailable := func() bool {
		//if any of the list in DB is empty
		return len(msr.TableListExportedFromSource) == 0 || len(msr.SourceExportedTableListWithLeafPartitions) == 0
	}

	if bool(startClean) || storedTableListNotAvailable() {
		log.Infof("fetching tables names from source and filtering table list")
		// fresh start case or the first run where we don't have a table list stored in msr
		partitionsToRootTableMap, finalTableList, err := fetchTablesNamesFromSourceAndFilterTableList()
		if err != nil {
			return nil, nil, propagateIfExportDataError(err, errs.GET_INITIAL_TABLE_LIST_OPERATION)
		}
		return partitionsToRootTableMap, finalTableList, nil
	}

	//sunsequent run case where we will use a table-list stored in msr
	var firstRunTableWithLeafsAndRoots []sqlname.NameTuple
	var partitionsToRootTableMap map[string]string
	log.Infof("retrieving first run list and partitions root map")

	firstRunTableWithLeafsAndRoots, partitionsToRootTableMap, err = retrieveFirstRunListAndPartitionsRootMap(msr)
	if err != nil {
		return nil, nil, propagateIfExportDataError(err, errs.GET_INITIAL_TABLE_LIST_OPERATION)
	}

	//guardrails around the table-list in case of re-run

	registeredList, err := getRegisteredNameRegList()
	if err != nil {
		return nil, nil, errs.NewExportDataError(errs.GET_INITIAL_TABLE_LIST_OPERATION, "get_registered_name_registry_list", err)
	}

	rootTables := make([]sqlname.NameTuple, 0)
	for _, v := range partitionsToRootTableMap {
		tuple, err := namereg.NameReg.LookupTableName(v)
		if err != nil {
			utils.ErrExit("look up failed for the table name: %s: %w", v, err)
		}
		rootTables = append(rootTables, tuple)
	}
	rootTables = lo.UniqBy(rootTables, func(t sqlname.NameTuple) string {
		return t.ForKey()
	})

	// Finding all the partitions of all root tables part of migration, and report if there any new partitions added
	rootToNewLeafTablesMap, err := detectAndReportNewLeafPartitionsOnPartitionedTables(rootTables, registeredList)
	if err != nil {
		return nil, nil, propagateIfExportDataError(err, errs.GET_INITIAL_TABLE_LIST_OPERATION)
	}

	firstRunTableWithLeafParititons, currentRunTableListWithLeafPartitions, err := applyTableListFlagsOnCurrentAndRemoveRootsFromBothLists(registeredList, source.TableList, source.ExcludeTableList, rootToNewLeafTablesMap, rootTables, firstRunTableWithLeafsAndRoots)
	if err != nil {
		return nil, nil, propagateIfExportDataError(err, errs.GET_INITIAL_TABLE_LIST_OPERATION)
	}
	//Reporting the guardrail msgs only on leaf tables to be consistent so filtering the root table from both the list
	_, _, err = guardrailsAroundFirstRunAndCurrentRunTableList(firstRunTableWithLeafParititons, currentRunTableListWithLeafPartitions)
	if err != nil {
		//Directly erroring out here as we want to fail if guardrails checks fail
		utils.ErrExit("%s", err.Error())
	}

	return partitionsToRootTableMap, firstRunTableWithLeafsAndRoots, nil

}

func applyTableListFlagsOnCurrentAndRemoveRootsFromBothLists(
	registeredList []sqlname.NameTuple,
	tableListViaFlag string,
	excludeTableListViaFlag string,
	rootToNewLeafTablesMap map[string][]string,
	rootTables []sqlname.NameTuple,
	firstRunTableWithLeafsAndRoots []sqlname.NameTuple) ([]sqlname.NameTuple, []sqlname.NameTuple, error) {

	//apply include/exclude flags and if a new table is passed (which is not present in name registry), then error out Unknown table
	currentRunIncludeTableList, currentRunExlcudeTableList, err := applyTableListFlagsOnFullListAndAddLeafPartitions(registeredList, tableListViaFlag, excludeTableListViaFlag)
	if err != nil {
		return nil, nil, propagateIfExportDataError(err, errs.APPLY_TABLE_LIST_FLAGS_ON_SUBSEQUENT_RUN)
	}
	//Filtering the include and exclude list here using the ForKey() because we are using the LookupTableNameAndIgnoreOtherSideMappingIfNotFound for the Registered list
	//Which will populate the NameTuple for all the tables with both sides in case available (including the partitions) and if not available then only one side.
	//but the addLeafPartitions function still adds the leafs with only Source side populated so in case such cases the String comparision won't help so we need to do the Key based Differences
	currentRunTableListFilteredViaFlags := sqlname.SetDifferenceNameTuplesWithKey(currentRunIncludeTableList, currentRunExlcudeTableList)
	//checks if a given table is new leaf table or not
	isNewLeafTable := func(t sqlname.NameTuple) bool {
		for _, leafs := range rootToNewLeafTablesMap {
			if slices.Contains(leafs, t.AsQualifiedCatalogName()) {
				return true
			}
		}
		return false
	}

	var currentRunTableListWithLeafPartitions []sqlname.NameTuple
	for _, t := range currentRunTableListFilteredViaFlags {
		if lo.ContainsBy(rootTables, func(r sqlname.NameTuple) bool {
			return t.Equals(r)
		}) {

			//Remove root table
			continue
		}

		//TODO: Not go to db for leaf partitions in subsequent for applying table-list  re-use the PartitionsToRootMap (by populating it with exhaustive list)
		//of either by handling it in with nameregistry or something.
		//Filtering the new leaf tables if present in filteredListWithoutRootTable as we have reported above
		if isNewLeafTable(t) {
			//remove the new leaf table as reported above already
			continue
		}

		//Add the tuple if its not root table or new Leaf Table
		currentRunTableListWithLeafPartitions = append(currentRunTableListWithLeafPartitions, t)
	}

	firstRunTableWithLeafParititons := lo.Filter(firstRunTableWithLeafsAndRoots, func(t sqlname.NameTuple, _ int) bool {
		return !lo.ContainsBy(rootTables, func(root sqlname.NameTuple) bool {
			return t.Equals(root)
		})
	})

	return firstRunTableWithLeafParititons, currentRunTableListWithLeafPartitions, nil
}

func getRegisteredNameRegList() ([]sqlname.NameTuple, error) {
	registeredList, err := namereg.NameReg.GetRegisteredTableList(true)
	if err != nil {
		utils.ErrExit("error getting registered list in name registry: %w", err)
	}

	return registeredList, nil
}

func guardrailsAroundFirstRunAndCurrentRunTableList(firstRunTableListWithLeafPartitions, currentRunTableListWithLeafPartitions []sqlname.NameTuple) ([]sqlname.NameTuple, []sqlname.NameTuple, error) {
	missingTables := sqlname.SetDifferenceNameTuplesWithKey(firstRunTableListWithLeafPartitions, currentRunTableListWithLeafPartitions)
	extraTables := sqlname.SetDifferenceNameTuplesWithKey(currentRunTableListWithLeafPartitions, firstRunTableListWithLeafPartitions)
	displayList := func(list []sqlname.NameTuple) string {
		return strings.Join(lo.Map(list, func(t sqlname.NameTuple, _ int) string {
			return t.ForOutput()
		}), ",")
	}

	if len(missingTables) > 0 || len(extraTables) > 0 {
		changeListMsg := color.RedString("Changing the table list during live-migration is not allowed.")
		missingMsgFinal := ""
		extraMsgFinal := ""
		if len(missingTables) > 0 {
			missingMsg := color.YellowString("Missing tables in the current run compared to the initial list")
			missingMsgFinal = fmt.Sprintf("\n%s: [%v]", missingMsg, displayList(missingTables))
		}
		if len(extraTables) > 0 {
			extraMsg := color.YellowString("Extra tables in the current run compared to the initial list")
			extraMsgFinal = fmt.Sprintf("\n%s: [%v]", extraMsg, displayList(extraTables))
		}
		tableListInFirstRunMsg := fmt.Sprintf("\n%s: [%v]", color.YellowString("Table list passed in the initial run of migration"), displayList(firstRunTableListWithLeafPartitions))
		reRunMsg := color.YellowString("Re-run the command with the table list passed in the initial run of migration or start a fresh migration.")
		//The following error msg is in format -
		/*
			Changing the table list during live-migration is not allowed.


			Missing tables in the current run compared to the initial list: [<list>]
			Extra tables in the current run compared to the initial list: [<list>]
			Table list passed in the initial run of migration: - [<list>]

			Re-run the command with the table list passed in the initial run of migration or start a fresh migration.
		*/
		return missingTables, extraTables, goerrors.Errorf("\n%s\n\n%s%s%s\n\n%s", changeListMsg, missingMsgFinal, extraMsgFinal, tableListInFirstRunMsg, reRunMsg)
	}

	return nil, nil, nil

}

func detectAndReportNewLeafPartitionsOnPartitionedTables(rootTables []sqlname.NameTuple, registeredList []sqlname.NameTuple) (map[string][]string, error) {
	updatedPartitionsToRootTableMap, _, err := addLeafPartitionsInTableList(rootTables, true)
	if err != nil {
		return nil, errs.NewExportDataError(errs.DETECT_AND_REPORT_NEW_LEAF_PARTITIONS_ON_PARTITIONED_TABLES, "add_leaf_partitions", err)
	}

	rootToNewLeafTablesMap := make(map[string][]string)
	for leaf, rootTable := range updatedPartitionsToRootTableMap {
		if !lo.ContainsBy(registeredList, func(tbl sqlname.NameTuple) bool { //see if
			return tbl.AsQualifiedCatalogName() == leaf
		}) {
			//If this leaf table is not registered in name registry then it is a newly added leaf tables
			rootToNewLeafTablesMap[rootTable] = append(rootToNewLeafTablesMap[rootTable], leaf)
		}
	}

	//TODO: also detect this during ongoing command as well - ticket to track https://github.com/yugabyte/yb-voyager/issues/2356
	if len(lo.Keys(rootToNewLeafTablesMap)) > 0 {
		utils.PrintAndLogf("Detected new partition tables for the following partitioned tables. These will not be considered during migration:")
		listToPrint := ""
		for k, leafs := range rootToNewLeafTablesMap {
			listToPrint += fmt.Sprintf("Root table: %s, new leaf partitions: %s\n", k, strings.Join(leafs, ", "))
		}
		utils.PrintAndLog(listToPrint)
		msg := "Do you want to continue?"
		if !utils.AskPrompt(msg) {
			utils.ErrExit("Aborting, Start a fresh migration if required...")
		}
	}
	return rootToNewLeafTablesMap, nil
}

func propagateIfExportDataError(err error, currentFlow string) error {
	var exportDataErr *errs.ExportDataError
	if errors.As(err, &exportDataErr) {
		exportDataErr.AddCall(exportDataErr.CurrentFlow())
		return errs.NewExportDataErrorWithCompletedCalls(currentFlow, exportDataErr.CallExecutionHistory(), exportDataErr.FailedStep(), exportDataErr.Unwrap())
	}
	return fmt.Errorf("error in %s: %w", currentFlow, err)

}

// handleGetInitialTableListError reports the terminal error from getInitialTableList.
// The metric is recorded exactly once here rather than in the errs.ExportDataError
// constructors, since a single failure is re-wrapped at every propagation hop.
func handleGetInitialTableListError(err error) {
	var exportErr *errs.ExportDataError
	if errors.As(err, &exportErr) {
		utils.ErrExit("%s", err.Error())
	}
	utils.ErrExit("error in get initial table list: %w", err)
}

// exportDataExitSnapshotCaptured claims the one exit capture a run is allowed.
//
// A signal makes both exit paths run at once: the handler fires on the signal
// goroutine while the export goroutine unwinds through its exit defer. Claiming
// has to be a single atomic compare-and-swap, so exactly one of them captures --
// checking a flag and setting it after the capture lets both pass the check and
// write two exit snapshots.
var exportDataExitSnapshotCaptured atomic.Bool

// captureExportDataExitSnapshot captures the exit snapshot and marks it captured, so
// no later site fires a second one. Source-exporter only.
//
// The caller picks the context (SourceCapture.Capture caps it at
// schemasnapshot.CaptureTimeout either way): the run's own ctx on a clean exit, and
// context.Background() wherever that ctx may already be cancelled -- the failing
// export paths, and the atexit hook, which has no ctx at all.
func captureExportDataExitSnapshot(ctx context.Context, reason string) {
	if exporterRole != SOURCE_DB_EXPORTER_ROLE {
		return
	}
	// Claim before capturing, not after: see exportDataExitSnapshotCaptured.
	if !exportDataExitSnapshotCaptured.CompareAndSwap(false, true) {
		log.Infof("schema-snapshot exit capture already recorded; skipping the %q capture", reason)
		return
	}
	if err := sourceCapture().Capture(ctx, schemasnapshot.LabelExportDataFromSourceExit, reason, true); err != nil {
		log.Warnf("schema-snapshot exit capture (%s) failed, migration unaffected: %v", reason, err)
	}
}

// exportDataExitReason classifies an abnormal exit from the shutdown flags, most
// specific first: SIGUSR2 (end-migration teardown) is a clean completion,
// SIGINT/SIGTERM an interrupt, anything else a genuine error.
//
// The failing exit path must use this too rather than assuming ReasonError: a signal
// kills the in-flight child, so the export reports failure and can reach that path
// with a shutdown already requested. Hardcoding ReasonError there recorded every
// Ctrl-C as an error.
func exportDataExitReason() string {
	if EndMigrationStopRequested.Load() {
		return schemasnapshot.ReasonComplete
	}
	if ProcessShutdownRequested.Load() {
		return schemasnapshot.ReasonInterrupt
	}
	return schemasnapshot.ReasonError
}

// registerExportDataExitSnapshotHook covers the exit paths that never unwind, so
// exportData's exit defer cannot run: signals, and utils.ErrExit (whose os.Exit skips
// defers, leaving the connection open). Whichever path gets there first wins the claim.
func registerExportDataExitSnapshotHook() {
	atexit.Register(func() {
		captureExportDataExitSnapshot(context.Background(), exportDataExitReason())
	})
}

func exportDataOffline(ctx context.Context, cancel context.CancelFunc, finalTableList []sqlname.NameTuple, tablesColumnList *utils.StructMap[sqlname.NameTuple, []string], snapshotName string) error {
	if exporterRole == SOURCE_DB_EXPORTER_ROLE {
		exportDataStartEvent := createSnapshotExportStartedEvent()
		controlPlane.SnapshotExportStarted(&exportDataStartEvent)
	}

	exportDataStart := make(chan bool)
	quitChan := make(chan bool)             //for checking failure/errors of the parallel goroutines
	exportSuccessChan := make(chan bool, 1) //Check if underlying tool has exited successfully.
	go func() {
		q := <-quitChan
		if q {
			log.Infoln("Cancel() being called, within exportDataOffline()")
			cancel()                    //will cancel/stop both dump tool and progress bar
			time.Sleep(time.Second * 5) //give sometime for the cancel to complete before this function returns
			utils.ErrExit("yb-voyager encountered internal error: "+
				"Check: %s/logs/yb-voyager-export-data.log for more details.", exportDir)
		}
	}()

	initializeExportTableMetadata(finalTableList)

	err := metaDB.UpdateMigrationStatusRecord(func(record *metadb.MigrationStatusRecord) {
		switch source.DBType {
		case POSTGRESQL:
			record.SnapshotMechanism = "pg_dump"
		case ORACLE, MYSQL:
			record.SnapshotMechanism = "ora2pg"
		}
	})
	if err != nil {
		utils.ErrExit("update PGReplicationSlotName: update migration status record: %w", err)
	}

	log.Infof("Export table metadata: %s", spew.Sdump(tablesProgressMetadata))
	UpdateTableApproxRowCount(&source, exportDir, tablesProgressMetadata)

	if source.DBType == POSTGRESQL {
		//need to export setval() calls to resume sequence value generation
		msr, err := metaDB.GetMigrationStatusRecord()
		if err != nil {
			utils.ErrExit("error getting migration status record: %w", err)
		}
		colToSeqMap, err := fetchOrRetrieveColToSeqMap(msr, finalTableList)
		if err != nil {
			utils.ErrExit("error fetching the column to sequence mapping: %w", err)
		}
		for _, seq := range colToSeqMap {
			seqTuple, err := namereg.NameReg.LookupTableName(seq)
			if err != nil {
				utils.ErrExit("lookup for sequence failed: %s: err: %w", seq, err)
			}
			finalTableList = append(finalTableList, seqTuple)
		}
	}
	fmt.Printf("Initiating data export.\n")
	utils.WaitGroup.Add(1)
	go source.DB().ExportData(ctx, exportDir, finalTableList, quitChan, exportDataStart, exportSuccessChan, tablesColumnList, snapshotName)
	// Wait for the export data to start.
	<-exportDataStart

	if exporterRole == SOURCE_DB_EXPORTER_ROLE {
		exportDataTableMetrics := createUpdateExportedRowCountEventList(
			utils.GetSortedKeys(tablesProgressMetadata))
		controlPlane.UpdateExportedRowCount(exportDataTableMetrics)
	}

	updateFilePaths(&source, exportDir, tablesProgressMetadata)
	utils.WaitGroup.Add(1)
	exportDataStatus(ctx, tablesProgressMetadata, quitChan, exportSuccessChan, bool(disablePb))

	utils.WaitGroup.Wait() // waiting for the dump and progress bars to complete
	if ctx.Err() != nil {
		fmt.Printf("ctx error(exportData.go): %v\n", ctx.Err())
		return fmt.Errorf("ctx error(exportData.go): %w", ctx.Err())
	}

	source.DB().ExportDataPostProcessing(exportDir, tablesProgressMetadata)
	if source.DBType == POSTGRESQL {
		//Make leaf partitions data files entry under the name of root table
		renameDatafileDescriptor(exportDir)
	}
	displayExportedRowCountSnapshot(false)

	// YDB control plane is only implemented for offline migration as of now
	if exporterRole == SOURCE_DB_EXPORTER_ROLE {
		exportDataCompleteEvent := createSnapshotExportCompletedEvent()
		controlPlane.SnapshotExportCompleted(&exportDataCompleteEvent)
	}

	return nil
}

// flagName can be "exclude-table-list" or "table-list"
func validateTableListFlag(tableListValue string, flagName string) {
	if tableListValue == "" {
		return
	}
	tableList := utils.CsvStringToSlice(tableListValue)

	tableNameRegex := regexp.MustCompile(`[a-zA-Z0-9_."]+`)
	for _, table := range tableList {
		if !tableNameRegex.MatchString(table) {
			utils.ErrExit("Error invalid table name: '%s' provided with --%s flag", table, flagName)
		}
	}
}

// flagName can be "exclude-table-list-file-path" or "table-list-file-path"
func validateAndExtractTableNamesFromFile(filePath string, flagName string) (string, error) {
	if filePath == "" {
		return "", nil
	}
	if !utils.FileOrFolderExists(filePath) {
		return "", goerrors.Errorf("path %q does not exist", filePath)
	}
	tableList, err := utils.ReadTableNameListFromFile(filePath)
	if err != nil {
		return "", fmt.Errorf("reading table list from file: %w", err)
	}

	tableNameRegex := regexp.MustCompile(`[a-zA-Z0-9_."]+`)
	for _, table := range tableList {
		if !tableNameRegex.MatchString(table) {
			return "", goerrors.Errorf("invalid table name '%s' provided in file %s with --%s flag", table, filePath, flagName)
		}
	}
	return strings.Join(tableList, ","), nil
}

// snapshotStartReasonFor classifies why export-data is capturing its start snapshot.
//
// The data-directory state is decided FIRST, and only then --start-clean, because
// clean_restart should mean prior output was actually discarded:
//   - empty dir:               initial (even under --start-clean, which cleans nothing)
//   - start-clean + non-empty: clean_restart
//   - non-empty, no clean:     resume
//
// Admissibility is a SEPARATE concern owned by clearMigrationStateIfRequired (the
// guard): it ErrExits a non-empty, non-start-clean offline or mid-snapshot rerun
// (pg_dump can't resume), so the only non-empty run that actually reaches "resume" here
// is the streaming-continue resume — for which "resume" is the correct label.
func snapshotStartReasonFor(startClean, dataDirEmpty bool) string {
	switch {
	case dataDirEmpty:
		return schemasnapshot.ReasonInitial
	case startClean:
		return schemasnapshot.ReasonCleanRestart
	default:
		return schemasnapshot.ReasonResume
	}
}

func clearMigrationStateIfRequired() {
	log.Infof("clearing migration state if required: %t", startClean)
	exportDataDir := filepath.Join(exportDir, "data")
	propertiesFilePath := filepath.Join(exportDir, "metainfo", "conf", "application.properties")
	sslDir := filepath.Join(exportDir, "metainfo", "ssl")
	exportSnapshotStatusFilePath := filepath.Join(exportDir, "metainfo", "export_snapshot_status.json")
	exportSnapshotStatusFile := jsonfile.NewJsonFile[ExportSnapshotStatus](exportSnapshotStatusFilePath)
	dfdFilePath := exportDir + datafile.DESCRIPTOR_PATH
	if startClean {
		if exportType == CHANGES_ONLY {
			utils.ErrExit("Cannot use --start-clean flag with --export-type=changes-only")
		}
		if dataIsExported() {
			if !utils.AskPrompt("Data is already exported. Are you sure you want to clean the data directory and start afresh") {
				utils.ErrExit("Export aborted.")
			}
		}
		utils.CleanDir(exportDataDir)
		utils.CleanDir(sslDir)
		clearDataIsExported()
		err := os.Remove(dfdFilePath)
		if err != nil && !os.IsNotExist(err) {
			utils.ErrExit("Failed to remove data file descriptor: %w", err)
		}
		err = os.Remove(propertiesFilePath)
		if err != nil && !os.IsNotExist(err) {
			utils.ErrExit("Failed to remove properties file: %w", err)
		}
		err = exportSnapshotStatusFile.Delete()
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			utils.ErrExit("Failed to remove export snapshot status file: %w", err)
		}
		nameregFile := filepath.Join(exportDir, "metainfo", "name_registry.json")
		err = os.Remove(nameregFile)
		if err != nil && !os.IsNotExist(err) {
			utils.ErrExit("Failed to remove name registry file: %w", err)
		}

		err = metaDB.UpdateMigrationStatusRecord(func(record *metadb.MigrationStatusRecord) {
			record.TableListExportedFromSource = nil
			record.SourceExportedTableListWithLeafPartitions = nil
			record.SourceRenameTablesMap = nil
			record.SourceColumnToSequenceMapping = nil
			record.TargetExportedTableListWithLeafPartitions = nil
			record.TargetColumnToSequenceMapping = nil
			record.TargetRenameTablesMap = nil
			record.ExportTypeFromSource = ""
		})
		if err != nil {
			utils.ErrExit("Failed to update migration status record: %w", err)
		}
		err = metaDB.UpdateExportDataSourceDBExporterStatusRecord(func(record *metadb.ExportDataSourceDBExporterStatusRecord) {
			record.ExcludedColumns = nil
			record.SkippedChecks = nil
		})
		if err != nil {
			utils.ErrExit("Failed to reset excluded columns and skipped checks of export data from source: %w", err)
		}
		err = metaDB.DeleteJsonObject(metadb.EXPORT_DATA_TARGET_DB_EXPORTER_STATUS_KEY)
		if err != nil {
			utils.ErrExit("Failed to reset excluded columns of export data from target: %w", err)
		}

		err = metadb.TruncateTablesInMetaDb(exportDir, []string{metadb.QUEUE_SEGMENT_META_TABLE_NAME, metadb.EXPORTED_EVENTS_STATS_TABLE_NAME, metadb.EXPORTED_EVENTS_STATS_PER_TABLE_TABLE_NAME})
		if err != nil {
			utils.ErrExit("Failed to truncate tables in metadb: %w", err)
		}
	} else {
		if !utils.IsDirectoryEmpty(exportDataDir) {
			if (changeStreamingIsEnabled(exportType)) &&
				dbzm.IsMigrationInStreamingMode(exportDir) {
				utils.PrintAndLogf("Continuing streaming from where we left off...")
			} else {
				utils.ErrExit("data directory is not empty, use --start-clean flag to clean the directories and start: %s", exportDir)
			}
		}
	}
}

func getDefaultSourceSchemaName() (string, bool) {
	switch source.DBType {
	case MYSQL:
		return source.DBName, false
	case POSTGRESQL, YUGABYTEDB:
		return GetDefaultPGSchema(source.Schemas)
	case ORACLE:
		return source.Schemas[0].Unquoted, false
	default:
		panic("invalid db type")
	}
}

func checkSourceDBCharset() {
	// If source db does not use unicode character set, ask for confirmation before
	// proceeding for export.
	charset, err := source.DB().GetCharset()
	if err != nil {
		utils.PrintAndLogf("[WARNING] Failed to find character set of the source db: %s", err)
		return
	}
	log.Infof("Source database charset: %q", charset)
	if !strings.Contains(strings.ToLower(charset), "utf") {
		utils.PrintAndLogf("voyager supports only unicode character set for source database. "+
			"But the source database is using '%s' character set. ", charset)
		if !utils.AskPrompt("Are you sure you want to proceed with export? ") {
			utils.ErrExit("Export aborted.")
		}
	}
}

func changeStreamingIsEnabled(exportType string) bool {
	return export.ChangeStreamingIsEnabled(exportType)
}

func getTableNameToApproxRowCountMap(tableList []sqlname.NameTuple) map[string]int64 {
	tableNameToApproxRowCountMap := make(map[string]int64)
	for _, table := range tableList {
		tableNameToApproxRowCountMap[table.ForKey()] = source.DB().GetTableApproxRowCount(table)
	}
	return tableNameToApproxRowCountMap
}

func filterTableWithEmptySupportedColumnList(finalTableList []sqlname.NameTuple, tablesColumnList *utils.StructMap[sqlname.NameTuple, []string]) []sqlname.NameTuple {
	filteredTableList := lo.Reject(finalTableList, func(tableName sqlname.NameTuple, _ int) bool {
		column, ok := tablesColumnList.Get(tableName)
		return len(column) == 0 || !ok
	})
	return filteredTableList
}

func startFallBackSetupIfRequired() {
	if exporterRole != SOURCE_DB_EXPORTER_ROLE {
		return
	}
	if !changeStreamingIsEnabled(exportType) {
		return
	}
	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		utils.ErrExit("could not fetch MigrationstatusRecord: %w", err)
	}
	if !msr.FallbackEnabled {
		return
	}

	lockFile.Unlock() // unlock export dir from export data cmd before switching current process to fall-back setup cmd
	cmd := []string{"yb-voyager", "import", "data", "to", "source"}
	if utils.DoNotPrompt {
		cmd = append(cmd, "--yes")
	}

	importDataStatusRecord, err := metaDB.GetImportDataStatusRecord()
	if err != nil {
		utils.ErrExit("failed to get import data status record: %w", err)
	}
	if !importDataStatusRecord.TargetUsePartitionRoot {
		cmd = append(cmd, "--use-partition-root", "false")
	}

	arguments := generateGlobalExportImportArguments()
	cmd = append(cmd, arguments...)
	cmdStr := "SOURCE_DB_PASSWORD=*** " + strings.Join(cmd, " ")

	msg := "Starting fallback flow from target to source"
	if msr.IterationNo > 0 {
		msg += fmt.Sprintf(" on iteration %d", msr.IterationNo)
	}
	utils.PrintfInfo("\n%s\n", msg)

	utils.PrintAndLogf("Starting import data to source with command:\n %s", color.GreenString(cmdStr))

	binary, lookErr := exec.LookPath(os.Args[0])
	if lookErr != nil {
		utils.ErrExit("could not find yb-voyager: %w", err)
	}
	env := os.Environ()
	env = slices.Insert(env, 0, "SOURCE_DB_PASSWORD="+source.Password)

	execErr := syscall.Exec(binary, cmd, env)
	if execErr != nil {
		utils.ErrExit("failed to run yb-voyager import data to source: %w\n Please re-run with command :\n%s", err, cmdStr)
	}
}

func generateGlobalExportImportArguments() []string {
	var arguments []string
	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		utils.ErrExit("failed to get migration status record: %w", err)
	}
	/*
		If config file is provided, pass the global flags if overriden by cli to the command together with  disable pb flag if it is overriden by cli
		If config file is not provided, set some flags for the command like export-dir, log-level, disable-pb, send-diagnostics
	*/
	if cfgFile != "" {
		//If there are cli overrides for the command, pass them as cli overrides to the import data to source command
		//Only disable-pb and log-level are the common flags of both the commands
		for _, override := range resolvedConfig.fromCLI {
			if override.FlagName == "disable-pb" {
				//only for disable-pb flag is overidden then pass it as CLI override also to this command
				arguments = append(arguments, "--"+override.FlagName, override.Value)
				continue
			}
			if !slices.Contains(globalFlags, override.FlagName) {
				//if its not a global flag then skip passing it to the command as it will be command specific flag
				continue
			}
			arguments = append(arguments, "--"+override.FlagName, override.Value)
		}
	} else {
		//else set some overrides for the command
		arguments = append(arguments, logSettingsCLIArgs()...)
		arguments = append(arguments, "--export-dir", lo.Ternary(msr.IsParentMigration(), exportDir, msr.ParentExportDir))
		if bool(disablePb) {
			arguments = append(arguments, "--disable-pb=true")
		}
		arguments = append(arguments, fmt.Sprintf("--send-diagnostics=%t", callhome.SendDiagnostics))
	}
	return arguments
}

// ================================ Export Data table list filtering ================================

// Finalize table and column lists for export, based on migration phase (offline/live) and DB type.
// partitionsToRootTableMap is passed in (rather than read from MSR) so that the partition-aware
// non-PK check in reportUnsupportedTablesForLiveMigration also works on the first export run,
// before the rename map is persisted to MSR.
func finalizeTableAndColumnList(finalTableList []sqlname.NameTuple, partitionsToRootTableMap map[string]string, checksToSkip []string) ([]sqlname.NameTuple, *utils.StructMap[sqlname.NameTuple, []string]) {
	reportUnsupportedTablesForLiveMigration(finalTableList, partitionsToRootTableMap)
	reportTablesWithUniqueAndPKDeferrableConstraintsForLiveMigration(finalTableList, partitionsToRootTableMap, checksToSkip)
	err := checkTablesInvolvedInInheritance(finalTableList)
	if err != nil {
		utils.ErrExit("%s", err)
	}
	log.Infof("initial all tables table list for data export: %v", lo.Map(finalTableList, func(t sqlname.NameTuple, _ int) string {
		return t.ForOutput()
	}))

	log.Info("finalizing table list by filtering empty tables and unsupported tables/columns")

	// 1. empty tables check for offline migration only; live can have events for empty tables
	if !changeStreamingIsEnabled(exportType) {
		var emptyTableList []sqlname.NameTuple
		finalTableList, emptyTableList = source.DB().FilterEmptyTables(finalTableList)
		if len(emptyTableList) != 0 {
			utils.PrintAndLogf("skipping empty tables: %v", lo.Map(emptyTableList, func(table sqlname.NameTuple, _ int) string {
				return table.ForOutput()
			}))
		}
	}

	// 2. filtering unsupported tables(mostly oracle specific)
	var unsupportedTableList []sqlname.NameTuple
	finalTableList, unsupportedTableList = source.DB().FilterUnsupportedTables(migrationUUID, finalTableList, useDebezium)
	if len(unsupportedTableList) != 0 {
		utils.PrintAndLogf("skipping unsupported tables: %v", lo.Map(unsupportedTableList, func(table sqlname.NameTuple, _ int) string {
			return table.ForOutput()
		}))
	}

	// 3. filtering unsupported columns
	tablesColumnList, unsupportedTableColumnsMap, err := source.DB().GetColumnsWithSupportedTypes(finalTableList, useDebezium, changeStreamingIsEnabled(exportType))
	if err != nil {
		utils.ErrExit("get columns with supported types: %w", err)
	}
	if changeStreamingIsEnabled(exportType) && migrationSourceIsPostgreSQL() {
		tablesColumnList, err = finalizeColumnListForLiveMigration(source.DB(), GetRootTableOfPartition, finalTableList, partitionsToRootTableMap, tablesColumnList, unsupportedTableColumnsMap)
		if err != nil {
			utils.ErrExit("%s", err)
		}
	} else if len(unsupportedTableColumnsMap.Keys()) > 0 {
		handleUnsupportedColumnsInExportData(unsupportedTableColumnsMap)
		finalTableList = filterTableWithEmptySupportedColumnList(finalTableList, tablesColumnList)
	}

	log.Infof("final table list after filtering empty tables and unsupported tables/columns - %v", lo.Map(finalTableList, func(t sqlname.NameTuple, _ int) string {
		return t.ForOutput()
	}))
	return finalTableList, tablesColumnList
}

// checkTablesInvolvedInInheritance rejects the export, offline or live, if any table in the list
// inherits from another table or is inherited from. Both sides are reported because excluding
// only one of them still leaves the other in an inheritance relationship.
func checkTablesInvolvedInInheritance(finalTableList []sqlname.NameTuple) error {
	inheritanceTables, err := source.DB().GetTablesInvolvedInInheritance(finalTableList)
	if err != nil {
		return fmt.Errorf("get tables involved in inheritance: %w", err)
	}
	if len(inheritanceTables) == 0 {
		return nil
	}
	tableNames := lo.Map(inheritanceTables, func(t sqlname.NameTuple, _ int) string {
		return t.ForOutput()
	})
	sort.Strings(tableNames)
	return goerrors.Errorf("Voyager does not support data migration for tables that use inheritance (INHERITS), "+
		"in both offline and live migration.\nThe following tables are involved in inheritance: %s\n"+
		"Exclude these tables using the --exclude-table-list argument.", strings.Join(tableNames, ", "))
}

// reportTablesWithUniqueAndPKDeferrableConstraintsForLiveMigration fails the export if any table
// that will be replicated has a DEFERRABLE UNIQUE and PRIMARY KEY constraint. Voyager applies change events on
// the target with immediate (non-deferred) constraint checking and its own transaction
// boundaries, so source transactions that rely on deferring unique and primary key constraint checks (for
// example, swapping unique values between two rows) can fail with unique and primary key constraint violations
// on the target, blocking the streaming phase.
func reportTablesWithUniqueAndPKDeferrableConstraintsForLiveMigration(finalTableList []sqlname.NameTuple, partitionsToRootTableMap map[string]string, checksToSkip []string) {
	if !changeStreamingIsEnabled(exportType) {
		return
	}
	if lo.Contains(checksToSkip, exportDataCheckDeferrableConstraints) {
		utils.PrintAndLogfWarning("Skipping the DEFERRABLE UNIQUE and PRIMARY KEY constraints check (--skip-checks includes %s).", exportDataCheckDeferrableConstraints)
		return
	}
	tablesWithDeferrableUKAndPK, err := source.DB().GetTablesHavingUniqueAndPKDeferrableConstraint(finalTableList)
	if err != nil {
		utils.ErrExit("get tables having unique deferrable constraint: %w", err)
	}
	if len(tablesWithDeferrableUKAndPK) == 0 {
		return
	}
	var reportTables []string
	for _, table := range tablesWithDeferrableUKAndPK {
		reportTables = append(reportTables, table.AsQualifiedCatalogName())
		if rootTable, isLeaf := partitionsToRootTableMap[table.AsQualifiedCatalogName()]; isLeaf {
			reportTables = append(reportTables, rootTable)
		}
	}
	reportTables = lo.Uniq(reportTables)
	sort.Strings(reportTables)

	utils.PrintAndLogfWarning("During live migration, voyager applies change events on the target with immediate constraint checking. " +
		"Source transactions that rely on deferring unique and primary key constraint checks (for example, swapping unique values between rows) " +
		"can fail with constraint violation errors on the target and block the migration.\n" +
		"Either alter these constraints to NOT DEFERRABLE on the source, or exclude these tables using --exclude-table-list.")
	utils.ErrExit("The following tables have UNIQUE and PRIMARY KEY constraints that are DEFERRABLE: %v",
		strings.Join(reportTables, ", "))
}

// reportUnsupportedTablesForLiveMigration fails the export if any table that will be replicated
// lacks a primary key. The check is partition-aware: a partitioned root table that has no PK of
// its own is acceptable as long as every leaf partition under it carries a PK, because Debezium
// streams change events from leaf partitions in PG/YB. Without this awareness, the root added by
// addLeafPartitionsInTableList (so that catalog queries see it) would cause false-positive
// failures for partition hierarchies whose PKs live only on the leaves.
func reportUnsupportedTablesForLiveMigration(finalTableList []sqlname.NameTuple, partitionsToRootTableMap map[string]string) {
	if !changeStreamingIsEnabled(exportType) {
		return
	}
	rootToLeafPartitions, err := buildRootToLeafPartitionsMap(partitionsToRootTableMap, finalTableList)
	if err != nil {
		utils.ErrExit("build root-to-leaf partitions map for non-pk check: %w", err)
	}

	allNonPKTables, err := source.DB().GetNonPKTables()
	if err != nil {
		utils.ErrExit("get non-pk tables: %w", err)
	}
	nonPKMap := lo.SliceToMap(allNonPKTables, func(t string) (string, bool) {
		return t, true
	})
	hasPK := func(t sqlname.NameTuple) bool {
		_, ok := nonPKMap[t.ForKey()]
		return !ok
	}

	var nonPKTables []string
	for _, table := range finalTableList {
		if hasPK(table) {
			continue
		}
		// Accept partitioned roots whose every leaf has its own PK.
		if leaves, isRoot := rootToLeafPartitions.Get(table); isRoot && len(leaves) > 0 && lo.EveryBy(leaves, hasPK) {
			continue
		}
		nonPKTables = append(nonPKTables, table.ForOutput())
	}

	sort.Slice(nonPKTables, func(i, j int) bool {
		return nonPKTables[i] < nonPKTables[j]
	})

	if len(nonPKTables) > 0 {
		utils.PrintAndLogf("Table names without a Primary key: %s", nonPKTables)
		utils.ErrExit("Currently voyager does not support live-migration for tables without a primary key.\n" +
			"You can exclude these tables using the --exclude-table-list argument.")
	}

	reportLeafPartitionsWithMismatchedPrimaryKeys(rootToLeafPartitions, hasPK)
}

// reportLeafPartitionsWithMismatchedPrimaryKeys ensures that, for every
// partitioned root whose own PK is missing but each leaf carries one, all
// leaves share the *same* PK column list (in the same order). With CDC,
// events from different leaves carry different key columns when their PKs
// diverge, which would silently corrupt downstream replication.
//
// The check is intentionally restricted to roots without a PK: PostgreSQL
// already enforces that a PK on a partitioned root is propagated to every
// leaf, so those cases cannot diverge.
func reportLeafPartitionsWithMismatchedPrimaryKeys(
	rootToLeafPartitions *utils.StructMap[sqlname.NameTuple, []sqlname.NameTuple],
	hasPK func(sqlname.NameTuple) bool,
) {
	if source.DBType != constants.POSTGRESQL && source.DBType != constants.YUGABYTEDB {
		return
	}
	mismatches := utils.NewStructMap[sqlname.NameTuple, []string]()
	err := rootToLeafPartitions.IterKV(func(root sqlname.NameTuple, leaves []sqlname.NameTuple) (bool, error) {
		if hasPK(root) || len(leaves) <= 1 {
			// PG enforces same PK across leaves when root has one; a single
			// leaf has nothing to compare against.
			return true, nil
		}
		leafToPrimaryKeyColumns, err := source.DB().GetPrimaryKeyColumns(leaves)
		if err != nil {
			return false, fmt.Errorf("get leaf to primary key columns map: %w", err)
		}
		var firstPK []string
		err = leafToPrimaryKeyColumns.IterKV(func(leaf sqlname.NameTuple, pkColumns []string) (bool, error) {
			if firstPK == nil {
				//continue to the next leaf to check if they share the same PK columns
				firstPK = pkColumns
				return true, nil
			}
			if !slices.Equal(firstPK, pkColumns) {
				pks, ok := mismatches.Get(root)
				if !ok {
					pks = []string{}
				}
				pks = append(pks, strings.Join(pkColumns, ", "))
				mismatches.Put(root, pks)
			}
			return true, nil
		})
		if err != nil {
			return false, fmt.Errorf("iterate leaf to primary key columns map: %w", err)
		}
		pks, ok := mismatches.Get(root)
		if ok {
			pks = append(pks, strings.Join(firstPK, ", "))
			pks = lo.Uniq(pks)
			sort.Strings(pks)
			mismatches.Put(root, pks)
		}
		return true, nil
	})

	if err != nil {
		utils.ErrExit("report leaf partitions with mismatched primary keys: %w", err)
	}

	if len(mismatches.Keys()) == 0 {
		return
	}
	sortFn := func(a sqlname.NameTuple, b sqlname.NameTuple) bool {
		return a.AsQualifiedCatalogName() < b.AsQualifiedCatalogName()
	}
	utils.PrintAndLogfInfo("Partitioned tables with inconsistent primary keys across leaf partitions:")
	// display-only iteration right before ErrExit; the callback never returns an error
	_ = mismatches.IterKVSorted(sortFn, func(root sqlname.NameTuple, pks []string) (bool, error) {
		utils.PrintAndLogf("- %s: (%s)\n", root.ForOutput(), strings.Join(pks, "), ("))
		return true, nil
	})
	utils.ErrExit("Live migration requires all leaf partitions of a partitioned table to share the same primary key columns.\nEither align the leaves' primary keys, or exclude these tables using the --exclude-table-list argument.")
}

// buildRootToLeafPartitionsMap inverts the leaf->root rename map (qualified.Unquoted strings)
// into a NameTuple-keyed map of root -> []leaf partitions, resolving each name through the name
// registry so callers can compare against NameTuples coming from finalTableList.
func buildRootToLeafPartitionsMap(partitionsToRootTableMap map[string]string, finalTableList []sqlname.NameTuple) (*utils.StructMap[sqlname.NameTuple, []sqlname.NameTuple], error) {
	finalTableListMapUnquotedToNameTuple := make(map[string]sqlname.NameTuple)
	for _, table := range finalTableList {
		finalTableListMapUnquotedToNameTuple[table.AsQualifiedCatalogName()] = table
	}
	rootToLeafPartitions := utils.NewStructMap[sqlname.NameTuple, []sqlname.NameTuple]()
	for leafQualified, rootQualified := range partitionsToRootTableMap {
		leafTuple, ok := finalTableListMapUnquotedToNameTuple[leafQualified]
		if !ok {
			return nil, goerrors.Errorf("lookup leaf partition %q", leafQualified)
		}
		rootTuple, ok := finalTableListMapUnquotedToNameTuple[rootQualified]
		if !ok {
			return nil, goerrors.Errorf("lookup root partition %q", rootQualified)
		}
		leaves, ok := rootToLeafPartitions.Get(rootTuple)
		if !ok {
			leaves = []sqlname.NameTuple{}
		}
		leaves = append(leaves, leafTuple)
		rootToLeafPartitions.Put(rootTuple, leaves)
	}
	return rootToLeafPartitions, nil
}

func handleUnsupportedColumnsInExportData(unsupportedTableColumnsMap *utils.StructMap[sqlname.NameTuple, []string]) {
	log.Infof("preparing column list for the data export without unsupported datatype columns: %v", unsupportedTableColumnsMap)

	var unsupportedColsMsg strings.Builder
	unsupportedColsMsg.WriteString("The following columns data export is unsupported:\n")
	// message assembly; the callback never returns an error
	_ = unsupportedTableColumnsMap.IterKV(func(k sqlname.NameTuple, v []string) (bool, error) {
		if len(v) != 0 {
			unsupportedColsMsg.WriteString(fmt.Sprintf("%s: %s\n", k.ForOutput(), v))
		}
		return true, nil
	})
	utils.PrintAndLog(unsupportedColsMsg.String())
	if !utils.AskPrompt("\nDo you want to continue with the export by ignoring just these columns' data") {
		utils.ErrExit("Exiting at user's request. Use `--exclude-table-list` flag to continue without these tables")
	} else {
		utils.PrintAndLog(color.YellowString("Continuing with the export by ignoring just these columns' data.\n"+
			"Please make sure to remove any null constraints on these columns in the %s database.", getImportingDatabaseString()))
	}
}

func getImportingDatabaseString() string {
	if exporterRole == SOURCE_DB_EXPORTER_ROLE {
		return "target"
	} else if exporterRole == TARGET_DB_EXPORTER_FF_ROLE {
		return "source-replica"
	} else if exporterRole == TARGET_DB_EXPORTER_FB_ROLE {
		return "source"
	}
	return "UNKNOWN"
}

func handleEmptyTableListForExport(finalTableList []sqlname.NameTuple) {
	if len(finalTableList) != 0 {
		return
	}

	utils.PrintAndLogf("no tables present to export, exiting...")
	setDataIsExported()
	dfd := datafile.Descriptor{
		ExportDir:    exportDir,
		DataFileList: make([]*datafile.FileEntry, 0),
	}
	dfd.Save()
	finalizeAndCloseStep()
	os.Exit(0)
}

// ================================ MSR or YugabyteD specific functions ================================

func dataIsExported() bool {
	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		utils.ErrExit("error getting migration status record for checking ExportDataDone: %w", err)
	}

	return msr.ExportDataDone
}

func setDataIsExported() {
	err := metaDB.UpdateMigrationStatusRecord(func(record *metadb.MigrationStatusRecord) {
		record.ExportDataDone = true
	})
	if err != nil {
		utils.ErrExit("failed to set data is exported in migration status record: %w", err)
	}
}

func clearDataIsExported() {
	err := metaDB.UpdateMigrationStatusRecord(func(record *metadb.MigrationStatusRecord) {
		record.ExportDataDone = false
	})
	if err != nil {
		utils.ErrExit("failed to clear export data done flag in migration status record: %w", err)
	}
}

func saveSourceDBConfInMSR() {
	if exporterRole != SOURCE_DB_EXPORTER_ROLE {
		return
	}
	err := metaDB.UpdateMigrationStatusRecord(func(record *metadb.MigrationStatusRecord) {
		// overriding the current value of SourceDBConf
		record.SourceDBConf = source.Clone()
		record.SourceDBConf.Password = ""
		record.SourceDBConf.Uri = ""
	})
	if err != nil {
		utils.ErrExit("failed to save source DB conf in migration status record: %w", err)
	}
}

func createSnapshotExportStartedEvent() cp.SnapshotExportStartedEvent {
	result := cp.SnapshotExportStartedEvent{}
	initBaseSourceEvent(&result.BaseEvent, "EXPORT DATA")
	return result
}

func createSnapshotExportCompletedEvent() cp.SnapshotExportCompletedEvent {
	result := cp.SnapshotExportCompletedEvent{}
	initBaseSourceEvent(&result.BaseEvent, "EXPORT DATA")
	return result
}

func createUpdateExportedRowCountEventList(tableNames []string) []*cp.UpdateExportedRowCountEvent {

	result := []*cp.UpdateExportedRowCountEvent{}
	var schemaName, tableName2 string

	for _, tableName := range tableNames {
		tableMetadata := tablesProgressMetadata[tableName]
		schemaName, tableName2 = tableMetadata.TableName.ForKeyTableSchema()
		tableMetrics := cp.UpdateExportedRowCountEvent{
			BaseUpdateRowCountEvent: cp.BaseUpdateRowCountEvent{
				BaseEvent: cp.BaseEvent{
					EventType:     "EXPORT DATA",
					MigrationUUID: migrationUUID,
					SchemaNames:   []string{schemaName},
				},
				TableName:         tableName2,
				Status:            cp.EXPORT_OR_IMPORT_DATA_STATUS_INT_TO_STR[tableMetadata.Status],
				TotalRowCount:     tableMetadata.CountTotalRows,
				CompletedRowCount: tableMetadata.CountLiveRows,
			},
		}
		result = append(result, &tableMetrics)
	}

	return result
}

// ================================ Exclude column list ================================

var excludeColumnList string

const excludeColumnListFlagHelp = "semicolon-separated list of '<table>:<column1>,<column2>,...' entries naming the columns to leave out of the changes streamed in live migration. " +
	"The snapshot still copies these columns. Only for PostgreSQL source databases, including 'export data from target' of a PostgreSQL migration.\n" +
	"For partitioned tables, specify the root table; the columns are excluded from all its partitions. Primary key columns cannot be excluded.\n" +
	"Column names are matched ignoring case; if the table has columns differing only in case, write the column's exact case. " +
	"In case the table names are case sensitive, double-quote them.\n" +
	`For example --exclude-column-list 'public.orders:note,Meta;"Sales":geom'`

var userSpecifiedExcludeColumnListEntries map[string][]string

func validateExcludeColumnListFlag() error {
	if excludeColumnList == "" {
		return nil
	}
	if !migrationSourceIsPostgreSQL() {
		return goerrors.Errorf("--exclude-column-list is supported only for PostgreSQL source databases")
	}
	if !changeStreamingIsEnabled(exportType) {
		return goerrors.Errorf("--exclude-column-list is supported only for live migration (--export-type %s or %s)", SNAPSHOT_AND_CHANGES, CHANGES_ONLY)
	}
	var err error
	userSpecifiedExcludeColumnListEntries, err = parseTableColumnsFlag(excludeColumnListFlagName, excludeColumnList)
	return err
}

// migrationSourceIsPostgreSQL reports whether the migration's source database is PostgreSQL. The target
// exporter has source.DBType set to YUGABYTEDB, so for it the original source is read from the MSR.
func migrationSourceIsPostgreSQL() bool {
	if isTargetDBExporter(exporterRole) {
		return GetSourceDBTypeFromMSR() == POSTGRESQL
	}
	return source.DBType == POSTGRESQL
}

const excludeColumnListFlagName = "exclude-column-list"

// formatExcludeColumnList renders table -> columns as an --exclude-column-list value, with the
// tables sorted.
func formatExcludeColumnList(tableToColumns map[string][]string) string {
	return strings.Join(lo.Map(slices.Sorted(maps.Keys(tableToColumns)), func(table string, _ int) string {
		return table + ":" + strings.Join(tableToColumns[table], ",")
	}), ";")
}

func resolveExcludeColumnList(entries map[string][]string, lookupTable func(string) (sqlname.NameTuple, error)) (*utils.StructMap[sqlname.NameTuple, []string], []string) {
	tables, problems := lookupPerTableFlagTables(slices.Sorted(maps.Keys(entries)), lookupTable)
	resolved := utils.NewStructMap[sqlname.NameTuple, []string]()
	for tableSpec, table := range tables {
		resolved.Put(table, entries[tableSpec])
	}
	return resolved, problems
}

// exportTableColumnMetadata describes the tables being exported and their columns.
type exportTableColumnMetadata struct {
	dbType string
	// roots and leaf partitions, as in the finalized table list
	tableList []sqlname.NameTuple
	// leaf partition -> its root, both as AsQualifiedCatalogName()
	leafToRoot               map[string]string
	tableToColumns           *utils.StructMap[sqlname.NameTuple, []string]
	tableToPrimaryKeyColumns *utils.StructMap[sqlname.NameTuple, []string]
	supportedColumns         *utils.StructMap[sqlname.NameTuple, []string]
	unsupportedColumns       *utils.StructMap[sqlname.NameTuple, []string]
}

func (t exportTableColumnMetadata) rootOf(table sqlname.NameTuple) (sqlname.NameTuple, error) {
	rootCatalogName, isLeaf := t.leafToRoot[table.AsQualifiedCatalogName()]
	if !isLeaf {
		return table, nil
	}
	root, found := lo.Find(t.tableList, func(candidate sqlname.NameTuple) bool {
		return candidate.AsQualifiedCatalogName() == rootCatalogName
	})
	if !found {
		return sqlname.NameTuple{}, goerrors.Errorf("root table %s of partition %s is not in the export table list", rootCatalogName, table.ForOutput())
	}
	return root, nil
}

// addPrimaryKeyToRootTableIfRequired gives a partitioned root without a primary key of its own the
// key its partitions have. reportUnsupportedTablesForLiveMigration accepts such roots, and
// reportLeafPartitionsWithMismatchedPrimaryKeys ensures all their partitions have the same key.
func (t exportTableColumnMetadata) addPrimaryKeyToRootTableIfRequired() error {
	for _, table := range t.tableList {
		root, err := t.rootOf(table)
		if err != nil {
			return err
		}
		if root.Key() == table.Key() {
			continue
		}
		if rootPrimaryKey, _ := t.tableToPrimaryKeyColumns.Get(root); len(rootPrimaryKey) > 0 {
			continue
		}
		if partitionPrimaryKey, _ := t.tableToPrimaryKeyColumns.Get(table); len(partitionPrimaryKey) > 0 {
			t.tableToPrimaryKeyColumns.Put(root, partitionPrimaryKey)
		}
	}
	return nil
}

// validateExcludedColumns resolves userExcludeEntries against the exported tables and replaces each
// given column with the catalog column it matches; rootOfTable lets a named partition be reported as such.
func validateExcludedColumns(userExcludeEntries map[string][]string, lookupTable func(string) (sqlname.NameTuple, error), exportTables exportTableColumnMetadata,
	rootOfTable func(sqlname.NameTuple) (sqlname.NameTuple, error), excludeTableHint string) (*utils.StructMap[sqlname.NameTuple, []string], []string, error) {

	userExcluded, problems := resolveExcludeColumnList(userExcludeEntries, lookupTable)
	for _, table := range userExcluded.ActualKeys() {
		root, err := rootOfTable(table)
		if err != nil {
			return nil, nil, fmt.Errorf("get root table of %s: %w", table.ForOutput(), err)
		}
		if root.ForKey() != table.ForKey() {
			problems = append(problems, fmt.Sprintf("%s: is a partition of %s; specify the root table %s", table.ForOutput(), root.ForOutput(), root.ForOutput()))
			continue
		}
		if !lo.ContainsBy(exportTables.tableList, func(t sqlname.NameTuple) bool { return t.ForKey() == table.ForKey() }) {
			problems = append(problems, fmt.Sprintf("%s: table is not part of this export; check --table-list and --exclude-table-list", table.ForOutput()))
			continue
		}
		tableColumnNames, _ := exportTables.tableToColumns.Get(table)
		primaryKeyColumns, _ := exportTables.tableToPrimaryKeyColumns.Get(table)
		unsupportedColumns, _ := exportTables.unsupportedColumns.Get(table)
		excludedColumns, _ := userExcluded.Get(table)
		matchedColumns, columnProblems, err := resolveTableColumns(exportTables.dbType, table, excludedColumns, tableColumnNames)
		if err != nil {
			return nil, nil, err
		}
		problems = append(problems, columnProblems...)
		for _, column := range lo.Intersect(primaryKeyColumns, matchedColumns) {
			problem := fmt.Sprintf("%s: column %q is part of the primary key and cannot be excluded", table.ForOutput(), column)
			if slices.Contains(unsupportedColumns, column) {
				problem += fmt.Sprintf(". Its datatype is not supported, so %s", excludeTableHint)
			}
			problems = append(problems, problem)
		}
		userExcluded.Put(table, matchedColumns)
	}
	return userExcluded, problems, nil
}

// unsupportedColumnsReport collects, per root table, the unsupported columns left after the exclusions.
type unsupportedColumnsReport struct {
	// root table (as ForOutput) -> its unsupported columns; tables with an unsupported primary key
	// column can only be excluded as a whole
	primaryKeyTables map[string][]string
	otherTables      map[string][]string
	// tables whose every column is excluded
	tablesWithNoColumns []sqlname.NameTuple
	// target exporter only: root table (as ForOutput) -> columns the source exporter excluded that
	// the user's --exclude-column-list leaves out
	missingSourceExcluded map[string][]string
}

func (r unsupportedColumnsReport) isEmpty() bool {
	return len(r.primaryKeyTables) == 0 && len(r.otherTables) == 0 && len(r.tablesWithNoColumns) == 0 && len(r.missingSourceExcluded) == 0
}

// applyExcludedColumns removes the excluded columns, given per root table, from the column list of
// every exported table, and reports the unsupported columns that remain. A table with excluded
// columns always gets an explicit column list: "*" would let Debezium stream the excluded ones.
func applyExcludedColumns(excluded *utils.StructMap[sqlname.NameTuple, []string], exportTables exportTableColumnMetadata) (*utils.StructMap[sqlname.NameTuple, []string], unsupportedColumnsReport, error) {
	columnList := utils.NewStructMap[sqlname.NameTuple, []string]()
	report := unsupportedColumnsReport{primaryKeyTables: map[string][]string{}, otherTables: map[string][]string{}}
	reportedRoots := map[string]bool{}
	for _, table := range exportTables.tableList {
		root, err := exportTables.rootOf(table)
		if err != nil {
			return nil, report, err
		}
		excludedColumns, _ := excluded.Get(root)
		supportedColumns, ok := exportTables.supportedColumns.Get(table)
		if !ok {
			return nil, report, goerrors.Errorf("no column list found for table %s", table.ForOutput())
		}

		if len(excludedColumns) == 0 {
			columnList.Put(table, supportedColumns)
		} else {
			if slices.Equal(supportedColumns, []string{"*"}) {
				supportedColumns, _ = exportTables.tableToColumns.Get(table)
			}
			remainingColumns := lo.Without(supportedColumns, excludedColumns...)
			columnList.Put(table, remainingColumns)
			if len(remainingColumns) == 0 && !reportedRoots[root.ForKey()] {
				report.tablesWithNoColumns = append(report.tablesWithNoColumns, root)
				reportedRoots[root.ForKey()] = true
				continue
			}
		}

		unsupportedColumns, _ := exportTables.unsupportedColumns.Get(table)
		remainingUnsupported := lo.Without(unsupportedColumns, excludedColumns...)
		// partitions share their root's columns, so the root's line covers every leaf
		if len(remainingUnsupported) == 0 || reportedRoots[root.ForKey()] {
			continue
		}
		reportedRoots[root.ForKey()] = true
		primaryKeyColumns, _ := exportTables.tableToPrimaryKeyColumns.Get(root)
		if lo.Some(remainingUnsupported, primaryKeyColumns) {
			report.primaryKeyTables[root.ForOutput()] = lo.Intersect(remainingUnsupported, primaryKeyColumns)
		} else {
			report.otherTables[root.ForOutput()] = remainingUnsupported
		}
	}
	return columnList, report, nil
}

func describeColumns(tableToColumns map[string][]string) string {
	var b strings.Builder
	for _, table := range slices.Sorted(maps.Keys(tableToColumns)) {
		b.WriteString("  ")
		b.WriteString(table)
		b.WriteString(": ")
		b.WriteString(strings.Join(tableToColumns[table], ", "))
		b.WriteString("\n")
	}
	return b.String()
}

func excludedColumnsNote() string {
	if isTargetDBExporter(exporterRole) {
		return fmt.Sprintf("Changes made on the target to excluded columns are not exported: the %s database keeps their values from before cutover, "+
			"and rows inserted after cutover get NULL in them. If any of them has a NOT NULL constraint in the %s database, remove it.",
			getImportingDatabaseString(), getImportingDatabaseString())
	}
	return "Changes to excluded columns are not streamed: the target keeps their snapshot phase of migration, and rows inserted during streaming get NULL in them. " +
		"If any of them has a NOT NULL constraint in the target database, remove it."
}

// buildUnsupportedColumnsError builds the error for the unsupported columns left after the
// exclusions. userExcluded is the user's own flag value, which the suggested value extends.
func buildUnsupportedColumnsError(report unsupportedColumnsReport, userExcluded map[string][]string) error {
	var msg strings.Builder
	isTargetExporter := isTargetDBExporter(exporterRole)
	if len(report.tablesWithNoColumns) > 0 {
		msg.WriteString("Every column of the following tables is excluded by --exclude-column-list:\n")
		for _, table := range report.tablesWithNoColumns {
			msg.WriteString("  " + table.ForOutput() + "\n")
		}
		msg.WriteString("Exclude these tables with --exclude-table-list instead.\n\n")
	}
	if len(report.primaryKeyTables) > 0 {
		msg.WriteString("The following primary key columns have datatypes not supported for this migration:\n")
		msg.WriteString(describeColumns(report.primaryKeyTables))
		tableNames := strings.Join(slices.Sorted(maps.Keys(report.primaryKeyTables)), ",")
		if isTargetExporter {
			msg.WriteString("A table cannot be migrated without its primary key. These tables had to be excluded with --exclude-table-list " +
				"on 'export data from source', which requires starting the migration again:\n")
		} else {
			msg.WriteString("A table cannot be migrated without its primary key. Exclude these tables with --exclude-table-list:\n")
		}
		msg.WriteString(fmt.Sprintf("  --exclude-table-list '%s'\n\n", tableNames))
	}
	suggested := maps.Clone(userExcluded)
	if suggested == nil {
		suggested = map[string][]string{}
	}
	for table, columns := range report.otherTables {
		suggested[table] = append(slices.Clone(suggested[table]), columns...)
	}
	if len(report.missingSourceExcluded) > 0 {
		msg.WriteString("The following columns were excluded by 'export data from source' and must also be in --exclude-column-list, " +
			"since their values on the target are not kept up to date:\n")
		msg.WriteString(describeColumns(report.missingSourceExcluded))
	}
	if len(report.otherTables) > 0 {
		msg.WriteString("The following columns have datatypes not supported for this migration:\n")
		msg.WriteString(describeColumns(report.otherTables))
	}
	if isTargetExporter && (len(report.otherTables) > 0 || len(report.missingSourceExcluded) > 0) {
		msg.WriteString("Restart 'export data from target' with these columns excluded:\n")
		msg.WriteString(fmt.Sprintf("  --exclude-column-list '%s'\n", formatExcludeColumnList(suggested)))
		msg.WriteString(excludedColumnsNote() + "\n")
	}
	if len(report.otherTables) > 0 && !isTargetExporter {
		tableNames := strings.Join(slices.Sorted(maps.Keys(report.otherTables)), ",")
		msg.WriteString("To proceed, do one of the following:\n")
		msg.WriteString("  1. Exclude these columns with --exclude-column-list:\n")
		msg.WriteString(fmt.Sprintf("       --exclude-column-list '%s'\n", formatExcludeColumnList(suggested)))
		msg.WriteString("     " + excludedColumnsNote() + "\n")
		msg.WriteString("  2. Exclude these tables with --exclude-table-list:\n")
		msg.WriteString(fmt.Sprintf("       --exclude-table-list '%s'\n", tableNames))
	}
	return goerrors.Errorf("%s", strings.TrimRight(msg.String(), "\n"))
}

// finalizeColumnListForLiveMigration applies --exclude-column-list to the column list Debezium
// streams for a PostgreSQL source or a YugabyteDB target exporter, and fails on any column with an
// unsupported datatype that is still left.
func finalizeColumnListForLiveMigration(sourceDB srcdb.SourceDB, rootOfTable func(sqlname.NameTuple) (sqlname.NameTuple, error),
	finalTableList []sqlname.NameTuple, partitionsToRootTableMap map[string]string,
	supportedColumns *utils.StructMap[sqlname.NameTuple, []string], unsupportedColumns *utils.StructMap[sqlname.NameTuple, []string]) (*utils.StructMap[sqlname.NameTuple, []string], error) {

	tableToColumns, err := sourceDB.GetTableToColumns(finalTableList)
	if err != nil {
		return nil, fmt.Errorf("get columns of tables: %w", err)
	}
	tableToPrimaryKeyColumns, err := sourceDB.GetPrimaryKeyColumns(finalTableList)
	if err != nil {
		return nil, fmt.Errorf("get primary key columns of tables: %w", err)
	}
	exportTables := exportTableColumnMetadata{
		dbType:                   source.DBType,
		tableList:                finalTableList,
		leafToRoot:               partitionsToRootTableMap,
		tableToColumns:           tableToColumns,
		tableToPrimaryKeyColumns: tableToPrimaryKeyColumns,
		supportedColumns:         supportedColumns,
		unsupportedColumns:       unsupportedColumns,
	}
	err = exportTables.addPrimaryKeyToRootTableIfRequired()
	if err != nil {
		return nil, err
	}

	excludeTableHint := "exclude the whole table with --exclude-table-list"
	if isTargetDBExporter(exporterRole) {
		excludeTableHint = "the table had to be excluded with --exclude-table-list on 'export data from source'"
	}
	userExcluded, problems, err := validateExcludedColumns(userSpecifiedExcludeColumnListEntries, namereg.NameReg.LookupTableNameAndIgnoreIfTargetNotFoundBasedOnRole,
		exportTables, rootOfTable, excludeTableHint)
	if err != nil {
		return nil, err
	}
	if len(problems) > 0 {
		return nil, perTableFlagProblemsError(excludeColumnListFlagName, problems)
	}

	finalExcluded := userExcluded
	var missingSourceExcluded map[string][]string
	if isTargetDBExporter(exporterRole) {
		finalExcluded, missingSourceExcluded, err = handleExcludedColumnForTargetExporter(userExcluded, finalTableList, partitionsToRootTableMap)
		if err != nil {
			return nil, err
		}
	}
	columnList, report, err := applyExcludedColumns(finalExcluded, exportTables)
	if err != nil {
		return nil, err
	}
	report.missingSourceExcluded = missingSourceExcluded
	if !report.isEmpty() {
		userExcludedForOutput := map[string][]string{}
		err = finalExcluded.IterKV(func(table sqlname.NameTuple, columns []string) (bool, error) {
			userExcludedForOutput[table.ForOutput()] = columns
			return true, nil
		})
		if err != nil {
			return nil, err
		}
		return nil, buildUnsupportedColumnsError(report, userExcludedForOutput)
	}

	err = recordExcludedColumns(finalExcluded)
	if err != nil {
		return nil, err
	}
	if len(finalExcluded.Keys()) > 0 {
		var excludedMsg strings.Builder
		excludedMsg.WriteString("Excluding the following columns from the changes streamed in live migration:\n")
		for _, table := range finalExcluded.SortedActualKeys(func(a, b sqlname.NameTuple) bool { return a.ForOutput() < b.ForOutput() }) {
			cols, _ := finalExcluded.Get(table)
			excludedMsg.WriteString(fmt.Sprintf("  %s: %s\n", table.ForOutput(), strings.Join(cols, ", ")))
		}
		excludedMsg.WriteString(excludedColumnsNote())
		utils.PrintAndLog(color.YellowString("%s", excludedMsg.String()))
	}
	return columnList, nil
}

// handleExcludedColumnForTargetExporter adds, for the target exporter, the columns the source exporter
// excluded. Those columns are not kept up to date on the target, so exporting them back would
// overwrite the source(-replica)'s current values with stale ones. Without the flag they are inherited;
// a passed list must name them too, so that it is the full set the target exporter streams without. The
// columns a passed list leaves out are returned as root table (as ForOutput) -> columns.
func handleExcludedColumnForTargetExporter(userExcluded *utils.StructMap[sqlname.NameTuple, []string], finalTableList []sqlname.NameTuple,
	partitionsToRootTableMap map[string]string) (*utils.StructMap[sqlname.NameTuple, []string], map[string][]string, error) {

	sourceExcluded, err := getSourceExporterExcludedColumns(metaDB)
	if err != nil {
		return nil, nil, err
	}
	userPassedList := len(userExcluded.Keys()) > 0
	excluded := utils.NewStructMap[sqlname.NameTuple, []string]()
	missingFromUserList := map[string][]string{}
	for _, table := range finalTableList {
		if _, isLeaf := partitionsToRootTableMap[table.AsQualifiedCatalogName()]; isLeaf {
			continue
		}
		userColumns, _ := userExcluded.Get(table)
		sourceExcludedColumns := sourceExcluded[table.ForKey()]
		if missing := lo.Without(sourceExcludedColumns, userColumns...); userPassedList && len(missing) > 0 {
			missingFromUserList[table.ForOutput()] = missing
		}
		columns := lo.Union(sourceExcludedColumns, userColumns)
		if len(columns) > 0 {
			excluded.Put(table, columns)
		}
	}
	return excluded, missingFromUserList, nil
}

// recordExcludedColumns stores this exporter's effective excluded columns on its first run, and on
// later runs fails if they changed: the column set Debezium streams has to stay the same for the
// whole migration. For the target exporter, excluded already includes the source exporter's columns.
func recordExcludedColumns(excluded *utils.StructMap[sqlname.NameTuple, []string]) error {
	current := map[string][]string{}
	_ = excluded.IterKV(func(table sqlname.NameTuple, columns []string) (bool, error) {
		current[table.ForKey()] = slices.Sorted(slices.Values(columns))
		return true, nil
	})
	isTargetExporter := isTargetDBExporter(exporterRole)
	recorded, err := lo.Ternary(isTargetExporter, getTargetExporterExcludedColumns, getSourceExporterExcludedColumns)(metaDB)
	if err != nil {
		return err
	}
	if recorded != nil {
		if !maps.EqualFunc(recorded, current, slices.Equal[[]string]) {
			return goerrors.Errorf("--exclude-column-list cannot change once export data has started.\n"+
				"  started with: '%s'\n  now:          '%s'\nRe-run with the value it started with.",
				formatExcludeColumnList(recorded), formatExcludeColumnList(current))
		}
		return nil
	}
	if isTargetExporter {
		err = metaDB.UpdateExportDataTargetDBExporterStatusRecord(func(record *metadb.ExportDataTargetDBExporterStatusRecord) {
			record.ExcludedColumns = current
		})
	} else {
		err = metaDB.UpdateExportDataSourceDBExporterStatusRecord(func(record *metadb.ExportDataSourceDBExporterStatusRecord) {
			record.ExcludedColumns = current
		})
	}
	if err != nil {
		return fmt.Errorf("record excluded columns in export data status record: %w", err)
	}
	return nil
}

func getSourceExporterExcludedColumns(mdb *metadb.MetaDB) (map[string][]string, error) {
	record, err := mdb.GetExportDataSourceDBExporterStatusRecord()
	if err != nil {
		return nil, fmt.Errorf("get export data source db exporter status record: %w", err)
	}
	if record == nil {
		return nil, nil
	}
	return record.ExcludedColumns, nil
}

func getTargetExporterExcludedColumns(mdb *metadb.MetaDB) (map[string][]string, error) {
	record, err := mdb.GetExportDataTargetDBExporterStatusRecord()
	if err != nil {
		return nil, fmt.Errorf("get export data target db exporter status record: %w", err)
	}
	if record == nil {
		return nil, nil
	}
	return record.ExcludedColumns, nil
}

// copyExcludedColumnsToNextIteration carries both exporters' excluded columns into the next
// iteration's metaDB. generateExportDataFromTargetCommand reads the target exporter's set there
// before that iteration's target exporter has run.
func copyExcludedColumnsToNextIteration(currentMetaDB *metadb.MetaDB, nextIterationMetaDB *metadb.MetaDB) error {
	sourceExcluded, err := getSourceExporterExcludedColumns(currentMetaDB)
	if err != nil {
		return err
	}
	targetExcluded, err := getTargetExporterExcludedColumns(currentMetaDB)
	if err != nil {
		return err
	}
	err = nextIterationMetaDB.UpdateExportDataSourceDBExporterStatusRecord(func(record *metadb.ExportDataSourceDBExporterStatusRecord) {
		record.ExcludedColumns = sourceExcluded
	})
	if err != nil {
		return fmt.Errorf("copy source exporter's excluded columns to next iteration: %w", err)
	}
	err = nextIterationMetaDB.UpdateExportDataTargetDBExporterStatusRecord(func(record *metadb.ExportDataTargetDBExporterStatusRecord) {
		record.ExcludedColumns = targetExcluded
	})
	if err != nil {
		return fmt.Errorf("copy target exporter's excluded columns to next iteration: %w", err)
	}
	return nil
}
