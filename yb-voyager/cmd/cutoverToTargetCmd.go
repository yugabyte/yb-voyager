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
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/fatih/color"
	goerrors "github.com/go-errors/errors"
	"github.com/samber/lo"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/errs"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/metadb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/schema/schemadrift"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/schemasnapshot"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/tgtdb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils/sqlname"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/ybversion"
)

var prepareForFallBack utils.BoolStr
var useYBgRPCConnector utils.BoolStr
var skipCutoverPreChecks string

const cutoverPreCheckSchemaDrift = "schema_drift"

var cutoverToTargetPreChecks = []string{cutoverPreCheckSchemaDrift}

// validateYBVersionForLogicalConnector checks if the YugabyteDB version is greater than minSupportedLogicalConnectorVersion¯
// Logical connector is only supported in YugabyteDB versions greater than minSupportedLogicalConnectorVersion
func checkTargetDBTypeKnownForCutover(msr *metadb.MigrationStatusRecord, prepareForFallBack bool) error {
	if (prepareForFallBack || msr.FallForwardEnabled) && msr.TargetDBConf == nil {
		return goerrors.Errorf("start 'import data' before initiating cutover to target with fall-back or fall-forward: the target database type is not known yet")
	}
	return nil
}

func validateYBVersionForLogicalConnector(tconf *tgtdb.TargetConf) error {
	if tconf == nil {
		return goerrors.Errorf("target database configuration is not available")
	}

	// Version should already be stored in metadata from previous import commands
	if tconf.DBVersion == "" {
		return goerrors.Errorf("YugabyteDB version not found in metadata.")
	}
	versionStr := tconf.DBVersion

	// Extract YB version from PostgreSQL version string
	// Format: PostgreSQL x.x-YB-version-bxxx or version
	ybVersion, err := extractYBVersion(versionStr)
	if err != nil {
		return fmt.Errorf("failed to extract YugabyteDB version from '%s': %w", versionStr, err)
	}

	// Parse the version
	currentVersion, err := ybversion.NewYBVersion(ybVersion)
	if err != nil {
		return fmt.Errorf("failed to parse current YugabyteDB version '%s': %w.", ybVersion, err)
	}

	// We dont support old format of YugabyteDB stable versions for logical connector i.e. 2.20 etc. and we dont support preview versions < 2.29.0.0
	// But 2.29.0.0 is not released yet, so we don't support any preview versions either for now.
	// So, we only support stable versions >= 2024.2.4.0
	// TODO: Once 2.29.0.0 is released, add support for preview versions >= 2.29.0.0
	minSupportedLogicalConnectorVersion := ybversion.V2024_2_4_0

	// Common error message components
	docsURL := utils.InfoColor.Add(color.Underline).Sprint("https://docs.yugabyte.com/preview/yugabyte-voyager/reference/cutover-archive/cutover/#yugabytedb-grpc-vs-yugabytedb-connector")
	versionErrorTemplate := fmt.Sprintf("\nCurrent version: %s\n"+
		"Please use:\n"+
		"   - Supported stable versions >= %s, OR\n"+
		"   - YugabyteDB gRPC connector with --use-yb-grpc-connector=true\n"+
		"For more details, refer to: %s",
		utils.WarningColor.Sprint(currentVersion.String()),
		utils.SuccessColor.Sprint(minSupportedLogicalConnectorVersion.String()),
		docsURL)

	if currentVersion.ReleaseType() == ybversion.PREVIEW {
		return errors.New("YugabyteDB logical replication connector is not supported for preview versions." + versionErrorTemplate)
	}

	// Check if version is greater or equal to 2024.2.4.0
	if !currentVersion.GreaterThanOrEqual(minSupportedLogicalConnectorVersion) {
		return errors.New(fmt.Sprintf("YugabyteDB logical replication connector requires version >= %s.", utils.SuccessColor.Sprint(minSupportedLogicalConnectorVersion.String())) + versionErrorTemplate)
	}

	return nil
}

// extractYBVersion extracts YugabyteDB version from PostgreSQL server_version string
// Examples: "14.6-YB-2.18.1.0-b89" or "14.6-YB-2024.1.1.0"
func extractYBVersion(versionStr string) (string, error) {
	// Try to match pattern like "14.6-YB-2.18.1.0-b89"
	re := regexp.MustCompile(`YB-([0-9.]+)`)
	match := re.FindStringSubmatch(versionStr)
	if len(match) >= 2 {
		version := match[1]
		// Remove build suffix if present (e.g., "-b89")
		if idx := strings.Index(version, "-"); idx != -1 {
			version = version[:idx]
		}
		return version, nil
	}

	return "", goerrors.Errorf("unable to extract YugabyteDB version from PostgreSQL server_version string: %s. Expected format 'PostgreSQL_VERSION-YB-YUGABYTEDB_VERSION'", versionStr)
}

var cutoverToTargetCmd = &cobra.Command{
	Use:   "target",
	Short: "Initiate cutover to target DB",
	Long:  `Initiate cutover to target DB`,

	Run: func(cmd *cobra.Command, args []string) {
		preChecksToSkip, err := parseCutoverPreChecksToSkip(skipCutoverPreChecks)
		if err != nil {
			utils.ErrExit("%w", err)
		}
		metaDB, err = metadb.NewMetaDB(exportDir)
		if err != nil {
			utils.ErrExit("Failed to initialize meta db: %w", err)
		}
		msr, err := metaDB.GetMigrationStatusRecord()
		if err != nil {
			utils.ErrExit("get migration status record: %w", err)
		}
		if msr == nil {
			utils.ErrExit("migration status record not found")
		}
		if err := retrieveMigrationUUID(); err != nil {
			utils.ErrExit("failed to get migration UUID: %w", err)
		}
		sendCutoverInitiateStartedEventUnlessRequested(msr)
		err = checkTargetDBTypeKnownForCutover(msr, bool(prepareForFallBack))
		if err != nil {
			utils.ErrExit("%w", err)
		}
		isAmpTarget := isYugabyteDBAmpTarget(msr)
		if isAmpTarget {
			if msr.FallForwardEnabled {
				utils.ErrExit("fall-forward is not supported for --target-db-type %s", YUGABYTEDB_AMP)
			}
			if useYBgRPCConnector {
				utils.ErrExit("--use-yb-grpc-connector (use-yb-grpc-connector in the config file) is not applicable for --target-db-type %s: fall-back streams changes from it with the PostgreSQL connector", YUGABYTEDB_AMP)
			}
		}
		if !msr.FallForwardEnabled {
			// --prepare-for-fall-back is mandatory in this case.
			prepareForFallBackSpecified := cmd.Flags().Changed("prepare-for-fall-back")
			if !prepareForFallBackSpecified {
				utils.ErrExit(`missing required flag "--prepare-for-fall-back [yes|no]"`)
			}
		}
		if prepareForFallBack {
			if msr.FallForwardEnabled {
				utils.ErrExit("Live migration with Fall-forward workflow is already started on this export-dir. So --prepare-for-fall-back is not applicable.")
			}
		}
		isFallForwardOrFallBackEnabled := bool(prepareForFallBack) || msr.FallForwardEnabled
		if isFallForwardOrFallBackEnabled {
			if prepareForFallBack {
				log.Infof("Migration workflow opted is live migration with fall-back.")
			} else if msr.FallForwardEnabled {
				log.Infof("Migration workflow opted is live migration with fall-forward.")
			}

			switch {
			case isAmpTarget:
				utils.PrintAndLog("Using PostgreSQL connector for export data from target")
			case bool(useYBgRPCConnector):
				utils.PrintAndLog("Using YB gRPC connector for export data from target")
			default:
				err = validateYBVersionForLogicalConnector(msr.TargetDBConf)
				if err != nil {
					utils.ErrExit("%w", err)
				}
				utils.PrintAndLog("Using YB Logical Replication connector for export data from target")
			}
		} else {
			log.Infof("Migration workflow opted is normal live migration.")
		}
		if !msr.CutoverToTargetRequested {
			if err := checkSchemaDriftBeforeCutover(cmd, msr, preChecksToSkip); err != nil {
				utils.ErrExit("%w", err)
			}
		}
		requested, err := InitiateCutover("target", bool(prepareForFallBack), bool(useYBgRPCConnector))
		if err != nil {
			utils.ErrExit("failed to initiate cutover: %w", err)
		}
		// Also sent when an earlier run recorded the request, which repairs a lost
		// first write.
		if requested {
			sendCutoverInitiatedEvent()
		}
	},
}

func sendCutoverInitiateStartedEvent() {
	event := cp.CutoverInitiateStartedEvent{BaseEvent: cp.BaseEvent{EventType: "INITIATE CUTOVER", MigrationUUID: migrationUUID}}
	controlPlane.CutoverInitiateStarted(&event)
}

// A re-run after the request was recorded must not unset cutover.initiated;
// it only re-sends the done entry.
func sendCutoverInitiateStartedEventUnlessRequested(msr *metadb.MigrationStatusRecord) {
	if !msr.CutoverToTargetRequested {
		sendCutoverInitiateStartedEvent()
	}
}

func sendCutoverInitiatedEvent() {
	event := cp.CutoverInitiatedEvent{BaseEvent: cp.BaseEvent{EventType: "INITIATE CUTOVER", MigrationUUID: migrationUUID}}
	controlPlane.CutoverInitiated(&event)
}

func parseCutoverPreChecksToSkip(raw string) ([]string, error) {
	names := utils.CsvStringToSlice(raw)
	if unknown := lo.Without(names, cutoverToTargetPreChecks...); len(unknown) > 0 {
		return nil, goerrors.Errorf("unknown --skip-pre-checks value(s) %v; supported: %s",
			unknown, strings.Join(cutoverToTargetPreChecks, ", "))
	}
	return names, nil
}

const cutoverDriftSkipHint = "pass --skip-pre-checks " + cutoverPreCheckSchemaDrift + " to cut over without the check"

// checkSchemaDriftBeforeCutover runs the drift pre-check, so the user reads the
// result before confirming. An error means cutover must not be initiated.
func checkSchemaDriftBeforeCutover(cmd *cobra.Command, msr *metadb.MigrationStatusRecord, preChecksToSkip []string) error {
	if lo.Contains(preChecksToSkip, cutoverPreCheckSchemaDrift) {
		utils.PrintAndLogf("Skipping the schema drift check (--skip-pre-checks includes %s).\n", cutoverPreCheckSchemaDrift)
		return nil
	}
	if msr.SourceDBConf == nil {
		return goerrors.Errorf("Could not check the source schema for drift: the migration status record has no source database configuration.\nFix the cause, or %s.", cutoverDriftSkipHint)
	}
	if msr.SourceDBConf.DBType != POSTGRESQL {
		log.Infof("skipping the schema drift pre-check: it supports only PostgreSQL sources, and this source is %s", msr.SourceDBConf.DBType)
		return nil
	}
	headers, err := schemasnapshot.ListSnapshots(metaDB)
	if err != nil {
		return fmt.Errorf("Could not check the source schema for drift: failed to list schema snapshots: %w\nFix the cause, or %s.", err, cutoverDriftSkipHint)
	}
	if len(headers) == 0 {
		utils.PrintAndLogf("Skipping the schema drift check: this export directory holds no schema snapshots.\n")
		return nil
	}
	if !lo.SomeBy(headers, func(h schemasnapshot.SnapshotHeader) bool { return !h.IsPlaceholder }) {
		utils.PrintAndLogfWarning("Skipping the schema drift check: every schema snapshot captured during this migration failed, so there is nothing to compare against. See the export data log for why.\n")
		return nil
	}
	var report *schemadrift.Report
	const connectHint = "Check the source connection and --source-db-password, or "
	fail := func(err error, hint string) error {
		packAndSendSchemaDriftPayload(ERROR, err, report, driftInvokerCutoverToTarget)
		return fmt.Errorf("Could not check the source schema for drift: %w\n%s%s.", err, hint, cutoverDriftSkipHint)
	}

	// checkSchemaDrift, its live read and the callhome payload read the package-level
	// source; cutover sets up no source of its own.
	source = *msr.SourceDBConf
	// sqlname's quoting helpers read this global; nothing else in cutover sets it.
	sqlname.SourceDBType = source.DBType
	utils.PrintAndLogf("\nChecking the source schema for drift...\n")
	if source.Password, err = getPassword(cmd, "source-db-password", "SOURCE_DB_PASSWORD"); err != nil {
		return fail(errs.NewSchemaDriftError(errs.SCHEMA_DRIFT_STEP_CONNECT_TO_SOURCE, err),
			"Pass --source-db-password or set SOURCE_DB_PASSWORD, or ")
	}
	source.ConnectTimeout = schemasnapshot.CaptureTimeout
	if err := source.DB().Connect(); err != nil {
		return fail(errs.NewSchemaDriftError(errs.SCHEMA_DRIFT_STEP_CONNECT_TO_SOURCE, fmt.Errorf("connect to source: %w", err)), connectHint)
	}
	defer source.DB().Disconnect()

	var paths []string
	report, paths, err = checkSchemaDrift(driftCheckInput{
		Schemas: source.GetSchemaListUnquoted(),
		// TODO: the stored names go through --table-list pattern matching, where an unquoted
		// name also matches a case-variant table (orders vs "Orders"). Look them up exactly.
		Filters:  driftScopeFilters{tableList: strings.Join(msr.TableListExportedFromSource, ",")},
		LiveRead: true,
		Formats:  driftValidOutputFormats,
		Invoker:  driftInvokerCutoverToTarget,
	})
	if err != nil {
		return fail(err, "Fix the cause, or ")
	}
	packAndSendSchemaDriftPayload(COMPLETE, nil, report, driftInvokerCutoverToTarget)

	htmlReport, hasHTML := lo.Find(paths, func(p string) bool { return strings.HasSuffix(p, ".html") })
	if report.Summary.ChangeCount == 0 && hasHTML {
		utils.PrintAndLogfSuccess("No schema drift found on the source. Report: %s\n", htmlReport)
		return nil
	}
	printDriftSummary(*report, paths)
	if report.Summary.ChangeCount == 0 {
		return nil
	}
	// A piped answer (echo y |, an Ansible stdin:) would confirm a summary nobody
	// read, as --yes would.
	canPrompt := !utils.DoNotPrompt && term.IsTerminal(int(os.Stdin.Fd()))
	return confirmCutoverOverDrift(report.Summary.ChangeCount, canPrompt)
}

// confirmCutoverOverDrift returns nil only when a person at a terminal says the
// target has the source's schema changes.
func confirmCutoverOverDrift(changeCount int, canPrompt bool) error {
	changes := fmt.Sprintf("%d %s, listed above", changeCount, lo.Ternary(changeCount == 1, "change", "changes"))
	if canPrompt {
		utils.PrintAndLogf("\nThe source schema changed during this migration (%s).\n", changes)
		if !utils.AskPrompt("Have you applied these changes to the target") {
			return goerrors.Errorf("Cutover not started. To cut over without the drift check, pass --skip-pre-checks %s.", cutoverPreCheckSchemaDrift)
		}
		return nil
	}
	return goerrors.Errorf("Cutover not started: the source schema changed during this migration (%s), and this run cannot ask for confirmation.\n"+
		"Apply the changes to the target, then re-run interactively to confirm, or pass --skip-pre-checks %s to cut over without this check.",
		changes, cutoverPreCheckSchemaDrift)
}

func init() {
	cutoverToCmd.AddCommand(cutoverToTargetCmd)
	registerExportDirFlag(cutoverToTargetCmd)
	registerConfigFileFlag(cutoverToTargetCmd)
	BoolVar(cutoverToTargetCmd.Flags(), &prepareForFallBack, "prepare-for-fall-back", false,
		"prepare for fallback by streaming changes from target DB back to source DB. Not applicable for fall-forward workflow.")
	BoolVar(cutoverToTargetCmd.Flags(), &useYBgRPCConnector, "use-yb-grpc-connector", false,
		`Applicable to Fall-forward/fall-back workflows where it is required to export changes from YugabyteDB during 'export data from target'. YugabyteDB provides two types of CDC (Change Data Capture) connectors:
Logical Connector(GA): It does not require access to internal ports. It is recommended for all deployments unless the version is less than 2024.1.1.
gRPC Connector: Requires direct access to the cluster's internal ports—specifically, TServer (9100) and Master (7100). This connector is suitable for deployments where these ports are accessible.
If set to true, workflow will use the gRPC connector. Otherwise, the logical connector (supported in YugabyteDB versions 2024.1.1+) is used.
Not applicable for --target-db-type yugabytedb-amp.`)
	cutoverToTargetCmd.Flags().String("source-db-password", "",
		"source password for the schema drift pre-check. Host, port, user, database and schemas come from the migration. Alternatively, you can also specify the password by setting the environment variable SOURCE_DB_PASSWORD. If you don't provide a password via the CLI, yb-voyager will prompt you at runtime for a password. If the password contains special characters that are interpreted by the shell (for example, # and $), enclose the password in single quotes.")
	cutoverToTargetCmd.Flags().StringVar(&skipCutoverPreChecks, "skip-pre-checks", "",
		"comma-separated cutover pre-checks to skip. Supported: "+strings.Join(cutoverToTargetPreChecks, ", ")+". "+
			"schema_drift compares the source schema against the snapshots taken during the migration, including a live read of the source.")
	cutoverToCmd.PersistentFlags().StringVarP(&cfgFile, "config-file", "c", "",
		"path of the config file which is used to set the various parameters for yb-voyager commands")
}
