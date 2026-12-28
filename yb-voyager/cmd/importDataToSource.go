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

	goerrors "github.com/go-errors/errors"
	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/callhome"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/dbzm"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/metadb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/types"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
)

var importDataToSourceCmd = &cobra.Command{
	Use: "source",
	Short: "Import data into the source DB to prepare for fall-back.\n" +
		"For more details and examples, visit https://docs.yugabyte.com/preview/yugabyte-voyager/migrate/live-fall-back/",
	Long: ``,

	Run: func(cmd *cobra.Command, args []string) {
		validateMetaDBCreated()
		importType = SNAPSHOT_AND_CHANGES
		msr, err := metaDB.GetMigrationStatusRecord()
		if err != nil {
			utils.ErrExit("failed to get migration status record: %w", err)
		}
		if !msr.FallbackEnabled {
			utils.ErrExit("fallback is not enabled for this migration")
		}
		importerRole = SOURCE_DB_IMPORTER_ROLE
		err = initTargetConfFromSourceConf()
		if err != nil {
			utils.ErrExit("failed to setup target conf from source conf in MSR: %w", err)
		}
		tconf.AdaptiveParallelismMode = types.DisabledAdaptiveParallelismMode
		importDataCmd.PreRun(cmd, args)
		importDataCmd.Run(cmd, args)
	},
}

func init() {
	importDataToCmd.AddCommand(importDataToSourceCmd)
	registerCommonGlobalFlags(importDataToSourceCmd)
	registerCommonImportFlags(importDataToSourceCmd)
	registerSourceDBAsTargetConnFlags(importDataToSourceCmd)
	registerFlagsForSourceAndSourceReplica(importDataToSourceCmd)
	registerImportDataCommonFlags(importDataToSourceCmd)
	registerImportUsePartitionRootFlagToSource(importDataToSourceCmd)
	registerCdcPartitionKeyFlags(importDataToSourceCmd,
		fmt.Sprintf("\n\t\tApplies only after a cutover from --target-db-type %s. Other fall-backs always use table.", YUGABYTEDB_AMP))
	hideImportFlagsInFallForwardOrBackCmds(importDataToSourceCmd)
	mustMarkFlagHidden(importDataToSourceCmd, "batch-size")

	importDataToSourceCmd.Flags().IntVar(&prometheusMetricsPort, "prometheus-metrics-port", 0,
		"Port for Prometheus metrics server (default: 9104)")
	mustMarkFlagHidden(importDataToSourceCmd, "prometheus-metrics-port")

	importDataToSourceCmd.Flags().IntVar(&metricsPort, "metrics-port", 0,
		"Port to expose Prometheus metrics on (0 disables). Serves GET /metrics.")
}

func initTargetConfFromSourceConf() error {
	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		return fmt.Errorf("get migration status record: %w", err)
	}
	sconf := msr.SourceDBConf
	tconf.TargetDBType = sconf.DBType
	tconf.Host = sconf.Host
	tconf.Port = sconf.Port
	tconf.User = sconf.User
	tconf.DBName = sconf.DBName
	tconf.Schemas = sconf.Schemas
	tconf.SchemaConfig = sconf.SchemaConfig
	tconf.SSLMode = sconf.SSLMode
	tconf.SSLMode = sconf.SSLMode
	tconf.SSLCertPath = sconf.SSLCertPath
	tconf.SSLKey = sconf.SSLKey
	tconf.SSLRootCert = sconf.SSLRootCert
	tconf.SSLCRL = sconf.SSLCRL
	tconf.SSLQueryString = sconf.SSLQueryString
	tconf.DBSid = sconf.DBSid
	tconf.TNSAlias = sconf.TNSAlias
	tconf.OracleHome = sconf.OracleHome
	tconf.Uri = sconf.Uri
	return nil
}

func packAndSendImportDataToSourcePayload(status string, errorMsg error) {

	if !shouldSendCallhome() {
		return
	}
	payload := createCallhomePayload(migrationUUID)

	payload.MigrationType = LIVE_MIGRATION

	sourceDBDetails := callhome.SourceDBDetails{
		DBType: tconf.TargetDBType,
	}
	if targetDBDetails != nil {
		sourceDBDetails.DBVersion = targetDBDetails.DBVersion
	}
	payload.SourceDBDetails = callhome.MarshalledJsonString(sourceDBDetails)

	payload.MigrationPhase = IMPORT_DATA_SOURCE_PHASE
	// Create ImportDataMetrics struct
	dataMetrics := callhome.ImportDataMetrics{}
	if callhomeMetricsCollector != nil {
		dataMetrics.SnapshotTotalRows = callhomeMetricsCollector.GetSnapshotTotalRows()
		dataMetrics.SnapshotTotalBytes = callhomeMetricsCollector.GetSnapshotTotalBytes()
	}

	// Set live migration metrics if applicable
	if importPhase != dbzm.MODE_SNAPSHOT && statsReporter != nil {
		dataMetrics.MigrationCdcTotalImportedEvents = statsReporter.TotalEventsImported
		dataMetrics.CdcEventsImportRate3min = statsReporter.EventsImportRateLast3Min
	}

	// Set table list count
	dataMetrics.TableListCount = len(importTableList)

	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		log.Infof("callhome: error getting MSR for iterative cutover enabled: %v", err)
		return
	}
	iterativeCutoverEnabled := msr.RestartDataMigrationSourceTargetNextIteration && msr.NextIterationInitialized

	importDataPayload := callhome.ImportDataPhasePayload{
		PayloadVersion:          callhome.IMPORT_DATA_CALLHOME_PAYLOAD_VERSION,
		ParallelJobs:            int64(tconf.Parallelism),
		StartClean:              bool(startClean),
		LiveWorkflowType:        FALL_BACK,
		Error:                   callhome.SanitizeErrorMsg(errorMsg, anonymizer),
		ControlPlaneType:        getControlPlaneType(),
		DataMetrics:             dataMetrics,
		Phase:                   importPhase,
		IterativeCutoverEnabled: iterativeCutoverEnabled,
	}
	if iterativeCutoverEnabled {
		nextIterationMigrationUUID, err := getMigrationUUIDForNextIteration(msr)
		if err != nil {
			log.Infof("callhome: error getting migration UUID for next iteration: %v", err)
			return
		}
		importDataPayload.NextIterationMigrationUUID = &nextIterationMigrationUUID
	}

	importDataPayload.CutoverTimings = CalculateCutoverTimingsForSource(msr)

	payload.PhasePayload = callhome.MarshalledJsonString(importDataPayload)
	payload.Status = status

	err = callhome.SendPayload(&payload)
	if err == nil && (status == COMPLETE || status == ERROR) {
		callHomeErrorOrCompletePayloadSent = true
	}
}

func getMigrationUUIDForNextIteration(currentMSR *metadb.MigrationStatusRecord) (uuid.UUID, error) {
	parentExportDir := currentMSR.GetParentExportDir(exportDir)
	iterationsDir := currentMSR.GetIterationsDir(parentExportDir)
	latestIterationNumber, err := metaDB.GetLatestIterationNumber()
	if err != nil {
		return uuid.Nil, goerrors.Errorf("get latest iteration number: %w", err)
	}
	nextIterationExportDir := GetIterationExportDir(iterationsDir, latestIterationNumber)
	nextIterationMetaDB, err := metadb.NewMetaDB(nextIterationExportDir)
	if err != nil {
		return uuid.Nil, goerrors.Errorf("create next iteration meta db: %w", err)
	}

	nextIterationMsr, err := nextIterationMetaDB.GetMigrationStatusRecord()
	if err != nil {
		return uuid.Nil, goerrors.Errorf("get next iteration MSR: %w", err)
	}
	nextIterationMigrationUUID, err := uuid.Parse(nextIterationMsr.MigrationUUID)
	if err != nil {
		return uuid.Nil, goerrors.Errorf("parse next iteration migration UUID: %w", err)
	}
	return nextIterationMigrationUUID, nil
}
