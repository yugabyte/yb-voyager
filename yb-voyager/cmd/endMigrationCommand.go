package cmd

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/dustin/go-humanize"
	goerrors "github.com/go-errors/errors"
	"github.com/google/uuid"
	"github.com/samber/lo"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/callhome"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/dbzm"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/lockfile"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/metadb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/srcdb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/tgtdb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/ux"
)

var (
	backupSchemaFiles       utils.BoolStr
	backupDataFiles         utils.BoolStr
	saveMigrationReports    utils.BoolStr
	backupLogFiles          utils.BoolStr
	backupDir               string
	sourceReplicaDBPassword string
	sourceDBPassword        string
	streamChangesMode       bool
)

var endMigrationCmd = &cobra.Command{
	Use:   "migration",
	Short: "End the current migration and cleanup all metadata stored in databases(Target, Source-Replica and Source) and export-dir",
	Long:  "End the current migration and cleanup all metadata stored in databases(Target, Source-Replica and Source) and export-dir",

	PreRun: func(cmd *cobra.Command, args []string) {
		if utils.IsDirectoryEmpty(exportDir) {
			utils.ErrExit("export directory is empty, nothing to end")
		}

		err := retrieveMigrationUUID()
		if err != nil {
			utils.ErrExit("failed to get migration UUID: %w", err)
		}
		err = validateEndMigrationFlags(cmd)
		if err != nil {
			utils.ErrExit("failed to validate end-migration flags: %v", err.Error())
		}

	},

	Run: func(cmd *cobra.Command, args []string) {
		msr, err := metaDB.GetMigrationStatusRecord()
		if err != nil {
			utils.ErrExit("failed to get migration status record: %w", err)
		}

		if utils.AskPrompt("Migration can't be resumed or continued after this.", "Are you sure you want to end the migration") {
			log.Info("ending the migration")
		} else {
			utils.ErrExit("Aborting.")
		}
		// migrationUUID is the one the step was claimed under; the migration's
		// meta.db is deleted below, so it is read once here.
		endMigrationUUID := migrationUUID
		sendMigrationEndStartedEvent(endMigrationUUID)

		if msr.IsParentMigration() && msr.LatestIterationNumber == 0 {
			//If normal migration flow
			utils.PrintAndLogfInfo("\nEnding migration")
			endMigrationCommandFn(false)
			sendMigrationEndedEvent(endMigrationUUID)
			utils.PrintAndLogfSuccess("\nEnded migration successfully")
			return
		}
		if msr.IsIteration() {
			//If its an iteration like end migration on specific iteration do the cleanup of that iteration
			utils.PrintAndLogfInfo("\nEnding migration")
			endMigrationCommandFn(true)
			sendMigrationEndedEvent(endMigrationUUID)
			utils.PrintAndLogfSuccess("\nEnded migration successfully")
			return
		}

		//if parent with iterations
		//backup the data migration report with detailed report for all iterations
		err = saveDataMigrationReportForAllIterationsFn(msr)
		if err != nil {
			utils.ErrExit("failed to save data migration report for all iterations: %w", err)
		}
		currMetaDB := metaDB
		currBackupDir := backupDir
		currExportDir := exportDir
		defer func() {
			metaDB = currMetaDB
			backupDir = currBackupDir
			exportDir = currExportDir
		}()
		//while ending the migration for each iteration, we need to end the migration for the latest iteration first and then other iterations and then parent
		//for the scenario where archive is running and end migration has ended the migration of previous iterations untill archer can archive them and thne during latest iteration we try to archie the iterations as part of cleanup and it can fail
		//so archiver is archiving from 0->latest iteration's changes and the end migraion is doing it in reverse order from latest to 0 so that while end latest iteration we finish up the archiver and then end other iterations
		for i := msr.LatestIterationNumber; i >= 1; i-- {
			utils.PrintAndLogfInfo("\nEnding migration for iteration %d\n", i)
			iterationExportDir := GetIterationExportDir(msr.GetIterationsDir(currExportDir), i)
			if !utils.FileOrFolderExists(iterationExportDir) {
				utils.PrintAndLogf("skipping iteration %d as it was previously ended", i)
				continue
			}
			iterationMetaDB, err := metadb.NewMetaDB(iterationExportDir)
			if err != nil {
				utils.ErrExit("failed to create iteration meta db: %w", err)
			}
			if currBackupDir != "" {
				backupDir = filepath.Join(currBackupDir, "live-data-migration-iterations", fmt.Sprintf("live-data-migration-iteration-%d", i))
				err = os.MkdirAll(backupDir, 0755)
				if err != nil {
					utils.ErrExit("creating backup directory: %w", err)
				}
			}
			metaDB = iterationMetaDB
			exportDir = iterationExportDir
			endMigrationCommandFn(true)
			//remove iteration export directory
			err = os.RemoveAll(iterationExportDir)
			if err != nil {
				utils.ErrExit("removing iteration export directory: %w", err)
			}
		}
		metaDB = currMetaDB
		backupDir = currBackupDir
		exportDir = currExportDir
		utils.PrintAndLogfInfo("\nEnding migration for iteration 0")
		endMigrationCommandFn(false)
		sendMigrationEndedEvent(endMigrationUUID)
		utils.PrintAndLogfSuccess("\nEnded migration successfully for all iterations")

	},
}

// The done event is sent after all cleanup succeeded and before the command
// returns. The control plane writes through its own database connection, not
// the export dir or the source and target databases cleaned up here, and end
// migration never deletes migration_state rows. Reporting must not fail end
// migration: a nil UUID is skipped.
func sendMigrationEndStartedEvent(id uuid.UUID) {
	if id == uuid.Nil {
		log.Warnf("not reporting end migration to the control plane: no migration UUID")
		return
	}
	event := cp.MigrationEndStartedEvent{BaseEvent: cp.BaseEvent{EventType: "END MIGRATION", MigrationUUID: id}}
	controlPlane.MigrationEndStarted(&event)
}

func sendMigrationEndedEvent(id uuid.UUID) {
	if id == uuid.Nil {
		return
	}
	event := cp.MigrationEndedEvent{BaseEvent: cp.BaseEvent{EventType: "END MIGRATION", MigrationUUID: id}}
	controlPlane.MigrationEnded(&event)
}

// TODO: do not use global variables
func endMigrationCommandFn(isIteration bool) {
	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		utils.ErrExit("getting migration status record: %w", err)
	} else if msr == nil {
		utils.ErrExit("migration status record not found. Is the migration initialized?")
	}

	streamChangesMode, err = checkStreamingMode()
	if err != nil {
		utils.ErrExit("error while checking streaming mode: %w\n", err)
	}

	checkIfEndCommandCanBePerformed(msr)

	// backing up the state from the export directory
	err = saveMigrationReportsFn(msr)
	if err != nil {
		utils.ErrExit("saving migration reports: %w", err)
	}
	if !isIteration {
		backupSchemaFilesFn()
		backupDataFilesFn()
	}

	// cleaning only the migration state wherever and  whatever required
	cleanupSourceDB(msr)
	cleanupTargetDB(msr)
	cleanupSourceReplicaDB(msr)
	cleanupFallBackDB(msr)

	backupLogFilesFn()
	if backupDir != "" {
		utils.PrintAndLogf("saved the backup at %q", backupDir)
	}

	cleanupExportDir()
	utils.PrintAndLogf("Migration ended successfully")
	packAndSendEndMigrationPayload(COMPLETE, nil)
}

func packAndSendEndMigrationPayload(status string, errorMsg error) {
	if !shouldSendCallhome() {
		return
	}
	payload := createCallhomePayload(migrationUUID)
	streamChangesMode, err := checkStreamingMode()
	if err != nil {
		log.Errorf("callhome: error while checking migration type: %v\n", err)
	} else if streamChangesMode {
		payload.MigrationType = LIVE_MIGRATION
	} else {
		payload.MigrationType = OFFLINE
	}
	payload.MigrationPhase = END_MIGRATION_PHASE
	endMigrationPayload := callhome.EndMigrationPhasePayload{
		BackupDataFiles:      bool(backupDataFiles),
		BackupLogFiles:       bool(backupLogFiles),
		BackupSchemaFiles:    bool(backupSchemaFiles),
		SaveMigrationReports: bool(saveMigrationReports),
		Error:                callhome.SanitizeErrorMsg(errorMsg, anonymizer),
		ControlPlaneType:     getControlPlaneType(),
	}
	payload.PhasePayload = callhome.MarshalledJsonString(endMigrationPayload)
	payload.Status = status

	err = callhome.SendPayload(&payload)
	if err == nil && (status == COMPLETE || status == ERROR) {
		callHomeErrorOrCompletePayloadSent = true
	}
}

func backupSchemaFilesFn() {
	schemaDirPath := filepath.Join(exportDir, "schema")
	backupSchemaDirPath := filepath.Join(backupDir, "schema")
	if !bool(backupSchemaFiles) {
		return
	} else if utils.FileOrFolderExists(backupSchemaDirPath) {
		// TODO: check can be made more robust by checking the contents of the backup-dir/schema
		utils.PrintAndLogf("schema files are already backed up at %q", backupSchemaDirPath)
		return
	}

	utils.PrintAndLogf("backing up schema files...")
	cmd := exec.Command("mv", schemaDirPath, backupSchemaDirPath)
	output, err := cmd.CombinedOutput()
	if err != nil {
		utils.ErrExit("moving schema files: %s: %w", string(output), err)
	} else {
		log.Infof("moved schema files from %q to %q", schemaDirPath, backupSchemaDirPath)
	}
}

func backupErrorsDir(exportDir, backupDir string) error {
	errorsSrcDir := filepath.Join(exportDir, "data", "errors")
	errorsDstDir := filepath.Join(backupDir, "data", "errors")
	if !utils.FileOrFolderExists(errorsSrcDir) {
		return nil
	}

	// Step 1: Move the entire errors directory
	cmd := exec.Command("mv", errorsSrcDir, errorsDstDir)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("moving errors directory: %s: %w", string(output), err)
	}
	log.Infof("moved errors directory %q to %q", errorsSrcDir, errorsDstDir)

	// Step 2: For each <table-dir>/<file-dir>, check for symlinks directly inside
	// and move the real file to the symlink location.
	// batch ingestion errors are actually symlinks to the real files stored in metainfo/import_data_state/...
	// They need to be resolved to the actual files in the export directory and moved to the backupDir.
	tableDirs, err := os.ReadDir(errorsDstDir)
	if err != nil {
		return fmt.Errorf("reading table dirs in errors: %w", err)
	}
	for _, tableDir := range tableDirs {
		if !tableDir.IsDir() {
			continue
		}
		tableDirPath := filepath.Join(errorsDstDir, tableDir.Name())
		fileDirs, err := os.ReadDir(tableDirPath)
		if err != nil {
			return fmt.Errorf("reading file dirs in %q: %w", tableDirPath, err)
		}
		for _, fileDir := range fileDirs {
			if !fileDir.IsDir() {
				continue
			}
			fileDirPath := filepath.Join(tableDirPath, fileDir.Name())
			entries, err := os.ReadDir(fileDirPath)
			if err != nil {
				return fmt.Errorf("reading entries in %q: %w", fileDirPath, err)
			}

			log.Debugf("checking for symlinks in %q: %v", fileDirPath, entries)
			for _, entry := range entries {
				entryPath := filepath.Join(fileDirPath, entry.Name())
				info, err := os.Lstat(entryPath)
				if err != nil {
					return fmt.Errorf("lstat on %q: %w", entryPath, err)
				}
				if info.Mode()&os.ModeSymlink != 0 {
					realFile, err := os.Readlink(entryPath)
					if err != nil {
						return fmt.Errorf("readlink on %q: %w", entryPath, err)
					}
					// os.Readlink can potentially return a relative path.
					if !filepath.IsAbs(realFile) {
						realFile = filepath.Join(filepath.Dir(entryPath), realFile)
					}
					cmd := exec.Command("mv", realFile, entryPath)
					output, err := cmd.CombinedOutput()
					log.Infof("moving real file for symlink %q to %q: output: %s", realFile, entryPath, string(output))
					if err != nil {
						return fmt.Errorf("moving real file for symlink from %q to %q: %s: %w", realFile, entryPath, string(output), err)
					}
				}
			}
		}
	}
	return nil
}

func backupDataFilesFn() {
	if !backupDataFiles {
		return
	}

	utils.PrintAndLogf("backing up snapshot sql data files")
	err := os.MkdirAll(filepath.Join(backupDir, "data"), 0755)
	if err != nil {
		utils.ErrExit("creating data directory for backup: %w", err)
	}

	files, err := os.ReadDir(filepath.Join(exportDir, "data"))
	if err != nil {
		utils.ErrExit("reading data directory: %w", err)
	}
	for _, file := range files {
		if file.IsDir() || !strings.HasSuffix(file.Name(), ".sql") {
			continue
		}

		dataFilePath := filepath.Join(exportDir, "data", file.Name())
		backupFilePath := filepath.Join(backupDir, "data", file.Name())

		cmd := exec.Command("mv", dataFilePath, backupFilePath)
		output, err := cmd.CombinedOutput()
		if err != nil {
			utils.ErrExit("moving data files: %s: %w", string(output), err)
		} else {
			log.Infof("moved data file %q to %q", dataFilePath, backupFilePath)
		}
	}

	if err := backupErrorsDir(exportDir, backupDir); err != nil {
		utils.ErrExit("%w", err)
	}
}

func saveDataMigrationReportForAllIterationsFn(msr *metadb.MigrationStatusRecord) error {
	if !bool(saveMigrationReports) {
		return nil
	}

	err := os.MkdirAll(filepath.Join(backupDir, "reports"), 0755)
	if err != nil {
		return fmt.Errorf("creating reports directory for backup: %w", err)
	}

	saveDataMigrationReport(msr, true)
	return nil
}

func saveMigrationReportsFn(msr *metadb.MigrationStatusRecord) error {
	if !saveMigrationReports {
		return nil
	}

	err := os.MkdirAll(filepath.Join(backupDir, "reports"), 0755)
	if err != nil {
		return fmt.Errorf("creating reports directory for backup: %w", err)
	}

	saveMigrationAssessmentReport()
	saveSchemaAnalysisReport()
	err = saveSchemaOptimizationReport()
	if err != nil {
		return fmt.Errorf("saving schema optimization report: %w", err)
	}
	if streamChangesMode {
		saveDataMigrationReport(msr, false)
	} else { // snapshot case
		if msr.SnapshotMechanism != "" {
			saveDataExportReport()
		}
		saveDataImportReport(msr)
	}
	return nil
}

func saveSchemaOptimizationReport() error {
	optimizationReportBackUpPath := filepath.Join(backupDir, "reports", fmt.Sprintf("%s.html", SCHEMA_OPTIMIZATION_REPORT_FILE_NAME))
	alreadyBackedUp := utils.FileOrFolderExistsWithGlobPattern(optimizationReportBackUpPath)
	if alreadyBackedUp {
		utils.PrintAndLogf("schema optimization report is already present at %q", optimizationReportBackUpPath)
		return nil
	}
	utils.PrintAndLogf("saving schema optimization report...")

	optimizationReportCurrentPath := filepath.Join(exportDir, "reports", fmt.Sprintf("%s.html", SCHEMA_OPTIMIZATION_REPORT_FILE_NAME))
	if !utils.FileOrFolderExists(optimizationReportCurrentPath) {
		log.Infof("schema optimization report not found at %q", optimizationReportCurrentPath)
		return nil
	}
	cmd := exec.Command("mv", optimizationReportCurrentPath, optimizationReportBackUpPath)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("moving schema optimization report: %s: %w", string(output), err)
	} else {
		log.Infof("moved schema optimization report %q to %q", optimizationReportCurrentPath, optimizationReportBackUpPath)
	}
	return nil
}

func saveMigrationAssessmentReport() {
	assessmentReportGlobPath := filepath.Join(backupDir, "reports", fmt.Sprintf("%s.*", ASSESSMENT_FILE_NAME))
	alreadyBackedUp := utils.FileOrFolderExistsWithGlobPattern(assessmentReportGlobPath)
	migrationAssessmentDone, err := IsMigrationAssessmentDoneDirectly(metaDB)
	if err != nil {
		utils.ErrExit("checking if migration assessment is done: %w", err)
	}
	if alreadyBackedUp {
		utils.PrintAndLogf("assessment report is already present at %q", assessmentReportGlobPath)
		return
	} else if !migrationAssessmentDone {
		utils.PrintAndLogf("no assessment report to save as assessment command is not executed as part of migration workflow")
		return
	}
	utils.PrintAndLogf("saving assessment report...")
	files, err := os.ReadDir(filepath.Join(exportDir, "assessment", "reports"))
	if err != nil {
		utils.ErrExit("reading assessment reports directory: %w", err)
	}
	for _, file := range files {
		if file.IsDir() || !strings.HasPrefix(file.Name(), fmt.Sprintf("%s.", ASSESSMENT_FILE_NAME)) {
			continue
		}
		oldPath := filepath.Join(exportDir, "assessment", "reports", file.Name())
		newPath := filepath.Join(backupDir, "reports", file.Name())
		cmd := exec.Command("mv", oldPath, newPath)
		output, err := cmd.CombinedOutput()
		if err != nil {
			utils.ErrExit("moving assessment report: %s: %w", string(output), err)
		} else {
			log.Infof("moved assessment report %q to %q", oldPath, newPath)
		}
	}
}

func saveSchemaAnalysisReport() {
	analysisReportGlobPath := filepath.Join(backupDir, "reports", fmt.Sprintf("%s.*", ANALYSIS_REPORT_FILE_NAME))
	alreadyBackedUp := utils.FileOrFolderExistsWithGlobPattern(analysisReportGlobPath)
	if alreadyBackedUp {
		utils.PrintAndLogf("schema analysis report is already present at %q", analysisReportGlobPath)
		return
	} else if !schemaIsAnalyzed() {
		utils.PrintAndLogf("no schema analysis report to save as analyze-schema command is not executed as part of migration workflow")
		return
	}
	utils.PrintAndLogf("saving schema analysis report...")
	files, err := os.ReadDir(filepath.Join(exportDir, "reports"))
	if err != nil {
		utils.ErrExit("reading reports directory: %w", err)
	}
	for _, file := range files {
		if file.IsDir() || !strings.HasPrefix(file.Name(), fmt.Sprintf("%s.", ANALYSIS_REPORT_FILE_NAME)) {
			continue
		}

		oldPath := filepath.Join(exportDir, "reports", file.Name())
		newPath := filepath.Join(backupDir, "reports", file.Name())
		cmd := exec.Command("mv", oldPath, newPath)
		output, err := cmd.CombinedOutput()
		if err != nil {
			utils.ErrExit("moving schema analysis report: %s: %w", string(output), err)
		} else {
			log.Infof("moved schema analysis report %q to %q", oldPath, newPath)
		}
	}
}

func saveDataMigrationReport(msr *metadb.MigrationStatusRecord, includeIterations bool) {
	dataMigrationReportPath := filepath.Join(backupDir, "reports", "data_migration_report.json")
	if utils.FileOrFolderExists(dataMigrationReportPath) {
		utils.PrintAndLogf("data migration report is already present at %q", dataMigrationReportPath)
		return
	}

	utils.PrintAndLogf("saving data migration report...")
	askAndStorePasswords(msr)
	passwordsEnvVars := []string{
		fmt.Sprintf("TARGET_DB_PASSWORD=%s", targetDBPassword),
		fmt.Sprintf("SOURCE_REPLICA_DB_PASSWORD=%s", sourceReplicaDBPassword),
		fmt.Sprintf("SOURCE_DB_PASSWORD=%s", sourceDBPassword),
	}

	parentExportDir := exportDir
	if includeIterations {
		parentExportDir = msr.GetParentExportDir(exportDir)
	}

	strCmd := fmt.Sprintf("yb-voyager get data-migration-report --export-dir %s %s --output-format json",
		parentExportDir, strings.Join(logSettingsCLIArgs(), " "))
	if includeIterations {
		strCmd += " --include-detailed-iterations-stats true"
	}
	liveMigrationReportCmd := exec.Command("bash", "-c", strCmd)
	liveMigrationReportCmd.Env = append(controlPlane.ChildProcessEnv(os.Environ(), false), passwordsEnvVars...)

	saveCommandGeneratedReport(liveMigrationReportCmd, "data migration report", "data-migration-report", dataMigrationReportPath)
}

func saveDataExportReport() {
	exportDataReportFilePath := filepath.Join(backupDir, "reports", "export_data_status_report.json")
	if utils.FileOrFolderExists(exportDataReportFilePath) {
		utils.PrintAndLogf("export data report is already present at %q", exportDataReportFilePath)
	}

	utils.PrintAndLogf("saving data export report...")
	strCmd := fmt.Sprintf("yb-voyager export data status --export-dir %s --output-format json", exportDir)
	exportDataStatusCmd := exec.Command("bash", "-c", strCmd)
	exportDataStatusCmd.Env = controlPlane.ChildProcessEnv(os.Environ(), false)
	saveCommandGeneratedReport(exportDataStatusCmd, "export data status", "export-data-status-report", exportDataReportFilePath)
}

func saveDataImportReport(msr *metadb.MigrationStatusRecord) {
	if !dataIsExported() {
		utils.PrintAndLogf("data is not exported. skipping data import report")
		return
	}

	if msr.TargetDBConf == nil {
		utils.PrintAndLogf("data import is not started. skipping data import report")
		return
	}

	importDataReportFilePath := filepath.Join(backupDir, "reports", "import_data_status_report.json")
	if utils.FileOrFolderExists(importDataReportFilePath) {
		utils.PrintAndLogf("import data report is already present at %q", importDataReportFilePath)
	}

	utils.PrintAndLogf("saving data import report...")
	strCmd := fmt.Sprintf("yb-voyager import data status --export-dir %s --output-format json", exportDir)
	importDataStatusCmd := exec.Command("bash", "-c", strCmd)
	importDataStatusCmd.Env = controlPlane.ChildProcessEnv(os.Environ(), false)
	saveCommandGeneratedReport(importDataStatusCmd, "import data status", "import-data-status-report", importDataReportFilePath)
}

func saveCommandGeneratedReport(cmd *exec.Cmd, cmdName string, outputReportFileName string, backupReportFilePath string) {
	var outbuf, errbuf bytes.Buffer
	cmd.Stdout = &outbuf
	cmd.Stderr = &errbuf
	err := cmd.Run()
	if err != nil {
		log.Errorf("running %s command: %s: %s", cmdName, errbuf.String(), err)
		utils.ErrExit("running %s command: %s: %w", cmdName, errbuf.String(), err)
	}

	dumpedReportFilePath := filepath.Join(exportDir, "reports", fmt.Sprintf("%s.json", outputReportFileName))
	mvCmd := exec.Command("mv", dumpedReportFilePath, backupReportFilePath)
	output, err := mvCmd.CombinedOutput()
	if err != nil {
		utils.ErrExit("moving %s report: %s: %w", cmdName, string(output), err)
	} else {
		log.Infof("moved %s report %q to %q", cmdName, dumpedReportFilePath, backupReportFilePath)
	}
	utils.PrintAndLogf("saved %s report to %q", cmdName, backupReportFilePath)
}

func backupLogFilesFn() {
	if !backupLogFiles {
		return
	}
	// TODO: in case of failures when cmd is executed again, even if logs were backed up, new log file for end migration will come up

	backupLogDir := filepath.Join(backupDir, "logs")
	err := os.MkdirAll(backupLogDir, 0755)
	if err != nil {
		utils.ErrExit("creating logs directory for backup: %w", err)
	}

	_, err = os.ReadDir(filepath.Join(exportDir, "logs"))
	if err != nil {
		if !os.IsNotExist(err) {
			utils.ErrExit("reading logs directory: %w", err)
		} else {
			return
		}
	}

	utils.PrintAndLogf("backing up log files")
	cmdStr := fmt.Sprintf("mv %s/logs/*.log %s", exportDir, backupLogDir)
	cmd := exec.Command("bash", "-c", cmdStr)
	output, err := cmd.CombinedOutput()
	if err != nil {
		utils.ErrExit("moving log files: %s: %w", string(output), err)
	}
}

func askAndStorePasswords(msr *metadb.MigrationStatusRecord) {
	var err error
	if msr.TargetDBConf != nil {
		targetDBPassword, err = ux.AskPassword("target DB", "", "TARGET_DB_PASSWORD")
		if err != nil {
			utils.ErrExit("getting target db password: %w", err)
		}
	}
	if msr.FallForwardEnabled {
		sourceReplicaDBPassword, err = ux.AskPassword("source-replica DB", "", "SOURCE_REPLICA_DB_PASSWORD")
		if err != nil {
			utils.ErrExit("getting source-replica db password: %w", err)
		}
	}
	if msr.FallbackEnabled {
		sourceDBPassword, err = ux.AskPassword("source DB", "", "SOURCE_DB_PASSWORD")
		if err != nil {
			utils.ErrExit("getting source password: %w", err)
		}
	}
}

func cleanupSourceDB(msr *metadb.MigrationStatusRecord) {
	// there won't be anything required to be cleaned up in source-db(Oracle) for debezium snapshot migration
	// TODO: verify it for PG and MySQL
	if !streamChangesMode {
		utils.PrintAndLogf("nothing to clean up in source db for snapshot migration")
		return
	}
	utils.PrintAndLogf("cleaning up voyager state from source db...")
	source := msr.SourceDBConf
	if source == nil {
		log.Info("source db conf is not set. skipping cleanup")
		return
	}

	var err error
	if sourceDBPassword == "" {
		sourceDBPassword, err = ux.AskPassword("source DB", source.User, "SOURCE_DB_PASSWORD")
		if err != nil {
			utils.ErrExit("getting source db password: %w", err)
		}
	}
	source.Password = sourceDBPassword
	err = source.DB().Connect()
	if err != nil {
		utils.ErrExit("connecting to source db: %w", err)
	}
	defer source.DB().Disconnect()
	err = source.DB().ClearMigrationState(migrationUUID, exportDir)
	if err != nil {
		utils.ErrExit("clearing migration state from source db: %w", err)
	}

	deletePGReplicationSlotAndPublication(msr, source)
}

func deletePGReplicationSlotAndPublication(msr *metadb.MigrationStatusRecord, source *srcdb.Source) {
	if source.DBType != POSTGRESQL {
		log.Infof("source db type is not postgresql. skipping deleting pg replication slot name and publication")
		return
	}

	log.Infof("deleting PG replication slot name %q", msr.PGReplicationSlotName)
	pgDB := source.DB().(*srcdb.PostgreSQL)
	if msr.PGReplicationSlotName != "" {
		err := pgDB.DropLogicalReplicationSlot(nil, msr.PGReplicationSlotName)
		if err != nil {
			utils.ErrExit("dropping PG replication slot name: %w", err)
		}
	}
	if msr.PGPublicationName != "" {
		err := pgDB.DropPublication(msr.PGPublicationName)
		if err != nil {
			utils.ErrExit("dropping PG publication name: %w", err)
		}
	}
}

func cleanupTargetDB(msr *metadb.MigrationStatusRecord) {
	utils.PrintAndLogf("cleaning up voyager state from target db...")
	if msr.TargetDBConf == nil {
		log.Info("target db conf is not set. skipping cleanup")
		return
	}

	var err error
	tconf := msr.TargetDBConf
	if tconf == nil {
		log.Info("target db conf is not set. skipping cleanup")
		return
	}
	if targetDBPassword == "" {
		targetDBPassword, err = ux.AskPassword("target DB", tconf.User, "TARGET_DB_PASSWORD")
		if err != nil {
			utils.ErrExit("getting target db password: %w", err)
		}
	}
	tconf.Password = targetDBPassword
	tdb := tgtdb.NewTargetDB(tconf)
	err = tdb.Init()
	if err != nil {
		utils.ErrExit("initializing target db: %w", err)
	}
	defer tdb.Finalize()
	err = tdb.ClearMigrationState(migrationUUID, exportDir)
	if err != nil {
		utils.ErrExit("clearing migration state from target db: %w", err)
	}

	if msr.ExportFromTargetFallBackStarted || msr.ExportFromTargetFallForwardStarted {
		fmt.Println("deleting yb replication slot and publication")
		sourceYB := srcdb.Source{
			DBType:         tconf.TargetDBType,
			Host:           tconf.Host,
			Port:           tconf.Port,
			User:           tconf.User,
			Password:       tconf.Password,
			DBName:         tconf.DBName,
			Schemas:        tconf.Schemas,
			SSLMode:        tconf.SSLMode,
			SSLCertPath:    tconf.SSLCertPath,
			SSLKey:         tconf.SSLKey,
			SSLRootCert:    tconf.SSLRootCert,
			SSLCRL:         tconf.SSLCRL,
			SSLQueryString: tconf.SSLQueryString,
			Uri:            tconf.Uri,
		}
		err = sourceYB.DB().Connect()
		if err != nil {
			utils.ErrExit("connecting to YB as source db for deleting replication slot and publication: %w", err)
		}
		defer sourceYB.DB().Disconnect()
		err = deleteYBReplicationSlotAndPublication(msr.YBReplicationSlotName, msr.YBPublicationName, sourceYB)
		if err != nil {
			utils.ErrExit("deleting yb replication slot and publication: %w", err)
		}
	}

	if msr.YBCDCStreamID == "" {
		log.Info("yugabytedb cdc stream id is not set. skipping deleting stream id")
		return
	}
	deleteCDCStreamIDForEndMigration(tconf)
}

func deleteYBReplicationSlotAndPublication(replicationSlotName string, publicationName string, source srcdb.Source) (err error) {
	ybDB, ok := source.DB().(*srcdb.YugabyteDB)
	if !ok {
		return goerrors.Errorf("unable to cast source db to yugabytedb")
	}

	if replicationSlotName != "" && source.DBType == YUGABYTEDB {
		log.Info("deleting yb replication slot: ", replicationSlotName)
		err = ybDB.DropLogicalReplicationSlot(nil, replicationSlotName)
		if err != nil {
			return fmt.Errorf("dropping YB replication slot name: %w", err)
		}
	}

	if publicationName != "" && source.DBType == YUGABYTEDB {
		log.Info("deleting yb publication: ", publicationName)
		err = ybDB.DropPublication(publicationName)
		if err != nil {
			return fmt.Errorf("dropping YB publication name: %w", err)
		}
	}

	return nil
}

func deleteCDCStreamIDForEndMigration(tconf *tgtdb.TargetConf) {
	utils.PrintAndLogf("Deleting YugabyteDB CDC stream id\n")
	source := srcdb.Source{
		DBType:         tconf.TargetDBType,
		Host:           tconf.Host,
		Port:           tconf.Port,
		User:           tconf.User,
		Password:       tconf.Password,
		DBName:         tconf.DBName,
		Schemas:        tconf.Schemas,
		SSLMode:        tconf.SSLMode,
		SSLCertPath:    tconf.SSLCertPath,
		SSLKey:         tconf.SSLKey,
		SSLRootCert:    tconf.SSLRootCert,
		SSLCRL:         tconf.SSLCRL,
		SSLQueryString: tconf.SSLQueryString,
		Uri:            tconf.Uri,
	}
	err := source.DB().Connect()
	if err != nil {
		utils.ErrExit("connecting to YB as source db for deleting stream id: %w", err)
	}
	defer source.DB().Disconnect()

	ybCDCClient := dbzm.NewYugabyteDBCDCClient(exportDir, strings.Join(source.DB().GetServers(), ","),
		source.SSLRootCert, source.DBName, strings.Split(source.TableList, ",")[0], metaDB)
	err = ybCDCClient.Init()
	if err != nil {
		utils.ErrExit("initializing yugabytedb cdc client: %w", err)
	}

	_, err = ybCDCClient.ListMastersNodes()
	if err != nil {
		utils.ErrExit("listing yugabytedb master nodes: %w", err)
	}

	// TODO: check the error once streamID is expirted and ignore it
	err = ybCDCClient.DeleteStreamID()
	if err != nil {
		utils.ErrExit("deleting yugabytedb cdc stream id: %w", err)
	}
}

func cleanupSourceReplicaDB(msr *metadb.MigrationStatusRecord) {
	if !msr.FallForwardEnabled {
		return
	}

	utils.PrintAndLogf("cleaning up voyager state from source-replica db...")
	var err error
	sourceReplicaconf := msr.SourceReplicaDBConf
	if sourceReplicaconf == nil {
		log.Info("source replica db conf is not set. skipping cleanup")
		return
	}
	if sourceReplicaDBPassword == "" {
		sourceReplicaDBPassword, err = ux.AskPassword("source-replica DB", sourceReplicaconf.User, "SOURCE_REPLICA_DB_PASSWORD")
		if err != nil {
			utils.ErrExit("getting source-replica db password: %w", err)
		}
	}
	sourceReplicaconf.Password = sourceReplicaDBPassword
	sourceReplicaDB := tgtdb.NewTargetDB(sourceReplicaconf)
	err = sourceReplicaDB.Init()
	if err != nil {
		utils.ErrExit("initializing source-replica db: %w", err)
	}
	defer sourceReplicaDB.Finalize()
	err = sourceReplicaDB.ClearMigrationState(migrationUUID, exportDir)
	if err != nil {
		utils.ErrExit("clearing migration state from source-replica db: %w", err)
	}
}

func cleanupFallBackDB(msr *metadb.MigrationStatusRecord) {
	if !msr.FallbackEnabled {
		return
	}

	utils.PrintAndLogf("cleaning up voyager state from source db(used for fall-back)...")
	var err error
	fbconf := msr.SourceDBAsTargetConf
	if fbconf == nil {
		//in case if sourceDBAsTargetConf is not initialized becasue of various like some guardrails failures etc..
		//no need to run any clean up for source db as its not
		log.Info("source db as target conf is not set. skipping cleanup")
		return
	}
	if sourceDBPassword == "" {
		sourceDBPassword, err = ux.AskPassword("source DB", fbconf.User, "SOURCE_DB_PASSWORD")
		if err != nil {
			utils.ErrExit("getting source db password: %w", err)
		}
	}
	fbconf.Password = sourceDBPassword
	fbdb := tgtdb.NewTargetDB(fbconf)
	err = fbdb.Init()
	if err != nil {
		utils.ErrExit("initializing source db: %w", err)
	}
	defer fbdb.Finalize()
	err = fbdb.ClearMigrationState(migrationUUID, exportDir)
	if err != nil {
		utils.ErrExit("clearing migration state from source db: %w", err)
	}
}

func cleanupExportDir() {
	utils.PrintAndLogf("cleaning up export dir...")
	subdirs := []string{"schema", "assessment", "data", "logs", "reports", "temp", "metainfo", "sqlldr"}
	for _, subdir := range subdirs {
		err := os.RemoveAll(filepath.Join(exportDir, subdir))
		if err != nil {
			utils.ErrExit("removing directory: %q: %w", subdir, err)
		}
	}
}

func validateEndMigrationFlags(cmd *cobra.Command) error {
	flags := []string{"backup-schema-files", "backup-data-files", "save-migration-reports", "backup-log-files"}
	for _, flag := range flags {
		if cmd.Flag(flag).Value.String() == "true" && !cmd.Flag("backup-dir").Changed {
			return goerrors.Errorf("flag %s requires --backup-dir flag to be set", flag)
		}
	}

	if backupDir != "" && !utils.FileOrFolderExists(backupDir) { // ignoring the case where backupDir is not set/required
		return goerrors.Errorf("backup-dir %q doesn't exists", backupDir)
	}
	return nil
}

func checkIfEndCommandCanBePerformed(msr *metadb.MigrationStatusRecord) {
	// check if any ongoing voyager command
	matches, err := filepath.Glob(filepath.Join(exportDir, ".*Lockfile.lck")) // we should stop the voyager commands only which are suffixed by .Lockfile.lck and not their child processes like debezium as now we also have lockfile of debezium exporter
	if err != nil {
		utils.ErrExit("checking for ongoing voyager commands: %w", err)
	}
	if len(matches) > 0 {

		//if there are any ongoing command in the current iteration then figure out if there are any ongoing command in the parent iteration also and combine them
		parentExportDir := msr.GetParentExportDir(exportDir)
		parentCmdMatch, err := filepath.Glob(filepath.Join(parentExportDir, ".archive-changesLockfile.lck"))
		if err != nil {
			utils.ErrExit("checking for ongoing archive changes command: %w", err)
		}
		matches = append(matches, parentCmdMatch...)
		var lockFiles []*lockfile.Lockfile
		for _, match := range matches {
			lockFile := lockfile.NewLockfile(match)
			if lockFile.IsPIDActive() {
				switch lockFile.GetCmdName() {
				case "end migration":
					continue
				default:
					lockFiles = append(lockFiles, lockFile)
				}
			}
		}
		if len(lockFiles) > 0 {
			cmds := getCommandNamesFromLockFiles(lockFiles)
			msg := fmt.Sprintf("found other ongoing voyager commands: '%s'. Do you want to continue with end migration command by stopping them", strings.Join(cmds, "', '"))
			if utils.AskPrompt(msg) {
				stopVoyagerCommands(msr, lockFiles)
			} else {
				utils.ErrExit("aborting the end migration command")
			}
		}
	} else {
		log.Info("no ongoing voyager commands found")
	}

	if bool(backupSchemaFiles) && !msr.ExportSchemaDone {
		utils.PrintAndLogf("backup schema files flag is set but schema export is not done, skipping schema backup...")
		backupSchemaFiles = false
	}

	if backupDataFiles {
		if !areOnDifferentFileSystems(exportDir, backupDir) {
			return
		}

		if !msr.ExportDataDone {
			utils.PrintAndLogf("backup data files flag is set but data export is not done, skipping data backup...")
			backupDataFiles = false
			return
		}

		// verify that the size of backup-data dir to be greater the export-dir/data dir
		exportDirDataSize, err := calculateDirSizeWithPattern(exportDir, "data/*.sql")
		if err != nil {
			utils.ErrExit("calculating export dir data size: %w", err)
		}

		backupDirSize, err := getFreeDiskSpace(backupDir)
		if err != nil {
			utils.ErrExit("calculating backup dir size: %w", err)
		}

		if exportDirDataSize >= int64(backupDirSize) {
			utils.ErrExit(`backup directory free space is less than the export directory data size.
			Please provide a backup directory with more free space than the export directory data size(%s).`, humanize.Bytes(uint64(exportDirDataSize)))
		}
	}
}

func getLockFileForCommand(lockFiles []*lockfile.Lockfile, cmdName string) *lockfile.Lockfile {
	result, _ := lo.Find(lockFiles, func(lockFile *lockfile.Lockfile) bool {
		return lockFile.GetCmdName() == cmdName
	})
	return result
}

func getCommandNamesFromLockFiles(lockFiles []*lockfile.Lockfile) []string {
	var cmds []string
	for _, lockFile := range lockFiles {
		cmds = append(cmds, lockFile.GetCmdName())
	}
	return cmds
}

func stopVoyagerCommands(msr *metadb.MigrationStatusRecord, lockFiles []*lockfile.Lockfile) {
	parentMSR := msr
	if msr.IsIteration() {
		parentMetaDB, err := metaDB.GetParentMetaDB()
		if err != nil {
			utils.ErrExit("error getting parent meta db: %w", err)
		}
		parentMSR, err = parentMetaDB.GetMigrationStatusRecord()
		if err != nil {
			utils.ErrExit("error getting parent migration status record: %w", err)
		}
	}
	//checking if archiver is running on parent iteration as it is only expected to run on the main export directory
	if parentMSR.ArchivingEnabled || parentMSR.SegmentCleanupRunning {
		exportDataLockFile := getLockFileForCommand(lockFiles, "export data")
		exportDataFromTargetLockFile := getLockFileForCommand(lockFiles, "export data from target")
		exportDataFromSourceLockFile := getLockFileForCommand(lockFiles, "export data from source")
		archiveChangesLockFile := getLockFileForCommand(lockFiles, "archive changes")
		stopDataExportCommand(exportDataLockFile)
		stopDataExportCommand(exportDataFromSourceLockFile)
		stopDataExportCommand(exportDataFromTargetLockFile)
		stopVoyagerCommand(archiveChangesLockFile, syscall.SIGUSR1)
	}

	for _, lockFile := range lockFiles {
		stopVoyagerCommand(lockFile, syscall.SIGUSR2)
	}
}

// stop the voyager command by sending the signal to the process(if alive)
func stopVoyagerCommand(lockFile *lockfile.Lockfile, signal syscall.Signal) {
	if lockFile == nil || !lockFile.IsPIDActive() {
		return
	}

	ongoingCmd := lockFile.GetCmdName()
	ongoingCmdPID, err := lockFile.GetCmdPID()
	if err != nil {
		utils.ErrExit("getting PID of ongoing voyager command: %q: %w", ongoingCmd, err)
	}

	fmt.Printf("stopping the ongoing command: %s\n", ongoingCmd)
	log.Infof("stopping the ongoing command: %q with PID=%d", ongoingCmd, ongoingCmdPID)
	err = signalProcess(ongoingCmdPID, signal)
	if err != nil {
		log.Warnf("stopping ongoing voyager command %q with PID=%d: %v", ongoingCmd, ongoingCmdPID, err)
	}
	waitForProcessToExit(ongoingCmdPID, -1)
}

func stopDataExportCommand(lockFile *lockfile.Lockfile) {
	if lockFile == nil || !lockFile.IsPIDActive() {
		return
	}

	err := metaDB.UpdateMigrationStatusRecord(func(record *metadb.MigrationStatusRecord) {
		// dbzm plugin detects this MSR flag, and stops the data export gracefully
		// so that the ongoing segment in closed and can be processed -> archived -> deleted
		record.EndMigrationRequested = true
	})
	if err != nil {
		// if this flag is not persisted, the export never learns it should stop
		utils.ErrExit("failed to set EndMigrationRequested in migration status record: %w", err)
	}

	ongoingCmd := lockFile.GetCmdName()
	ongoingCmdPID, err := lockFile.GetCmdPID()
	if err != nil {
		utils.ErrExit("getting PID of ongoing voyager command: %q: %w", ongoingCmd, err)
	}

	fmt.Printf("stopping the ongoing command: %s\n", ongoingCmd)
	log.Infof("stopping the ongoing command: %q with PID=%d", ongoingCmd, ongoingCmdPID)

	waitForProcessToExit(ongoingCmdPID, -1)
}

// NOTE: function is for Linux only (Windows won't work)
// TODO: verify with dockerized voyager
func areOnDifferentFileSystems(path1 string, path2 string) bool {
	stat1 := syscall.Stat_t{}
	stat2 := syscall.Stat_t{}

	err1 := syscall.Stat(path1, &stat1)
	err2 := syscall.Stat(path2, &stat2)

	if err1 != nil || err2 != nil {
		utils.ErrExit("getting file system info: for %s and %s: %w, %w", path1, path2, err1, err2)
	}

	return stat1.Dev != stat2.Dev
}

func calculateDirSizeWithPattern(dirPath string, filePattern string) (int64, error) {
	var size int64

	fileMatches, err := filepath.Glob(filepath.Join(dirPath, filePattern))
	if err != nil {
		return 0, fmt.Errorf("matching the file pattern %q in the directory %q: %w", filePattern, dirPath, err)
	}

	for _, filePath := range fileMatches {
		fileInfo, err := os.Stat(filePath)
		if err != nil {
			return 0, fmt.Errorf("getting file info for %q: %w", filePath, err)
		}

		if !fileInfo.IsDir() {
			size += fileInfo.Size()
		}
	}

	return size, nil
}

func getFreeDiskSpace(path string) (uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, err
	}
	// calculate the free space in bytes
	freeSpace := stat.Bfree * uint64(stat.Bsize)
	return freeSpace, nil
}

func init() {
	endCmd.AddCommand(endMigrationCmd)

	BoolVar(endMigrationCmd.Flags(), &backupSchemaFiles, "backup-schema-files", false, "backup migration schema files")
	BoolVar(endMigrationCmd.Flags(), &backupDataFiles, "backup-data-files", false, "backup snapshot data files")
	BoolVar(endMigrationCmd.Flags(), &saveMigrationReports, "save-migration-reports", false, "save migration assessment report, analyze schema report and data migration reports")
	BoolVar(endMigrationCmd.Flags(), &backupLogFiles, "backup-log-files", false, "backup yb-voyager log files for this migration")
	endMigrationCmd.Flags().StringVar(&backupDir, "backup-dir", "", "backup directory is where all the backup files of schema, data, logs and reports will be saved")

	registerCommonGlobalFlags(endMigrationCmd)
	mustMarkFlagHidden(endMigrationCmd, "send-diagnostics")

	mustMarkFlagRequired(endMigrationCmd, "backup-schema-files")
	mustMarkFlagRequired(endMigrationCmd, "backup-data-files")
	mustMarkFlagRequired(endMigrationCmd, "save-migration-reports")
	mustMarkFlagRequired(endMigrationCmd, "backup-log-files")
	mustMarkPersistentFlagRequired(endMigrationCmd, "export-dir")
}
