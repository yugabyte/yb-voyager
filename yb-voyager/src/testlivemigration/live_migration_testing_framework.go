//go:build integration_live_migration || failpoint_export || failpoint_import || failpoint_cutover || integration_live_migration_with_failpoint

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
package testlivemigration

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	goerrors "github.com/go-errors/errors"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"

	"github.com/yugabyte/yb-voyager/yb-voyager/cmd"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/dbzm"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/metadb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils/jsonfile"
	testcontainers "github.com/yugabyte/yb-voyager/yb-voyager/test/containers"
	testutils "github.com/yugabyte/yb-voyager/yb-voyager/test/utils"
)

/* ============================================================
Live Migration Testing Framework
It only supports for the normal live migration workflow and live migration workflows
*/

// LiveMigrationTest manages the entire test lifecycle
type LiveMigrationTest struct {
	config                 *TestConfig
	exportDir              string
	backupDir              string
	archiveDir             string
	sourceContainer        testcontainers.TestContainer
	targetContainer        testcontainers.TestContainer
	sourceReplicaContainer testcontainers.TestContainer
	exportCmd              *testutils.VoyagerCommandRunner
	importCmd              *testutils.VoyagerCommandRunner
	exportFromTargetCmd    *testutils.VoyagerCommandRunner
	importToSourceCmd      *testutils.VoyagerCommandRunner
	sourceReplicaImportCmd *testutils.VoyagerCommandRunner
	archiveChangesCmd      *testutils.VoyagerCommandRunner
	cutoverToTargetCmd     *testutils.VoyagerCommandRunner
	metaDB                 *metadb.MetaDB
	ctx                    context.Context
	t                      *testing.T
}

// TestConfig holds all configuration upfront
type TestConfig struct {
	// Container configs
	SourceDB        ContainerConfig
	TargetDB        ContainerConfig // Optional: if Type is empty, no target container is created
	SourceReplicaDB ContainerConfig // Optional: for fall-forward tests that need a 3rd container

	// Schema setup
	SchemaNames          []string
	SchemaSQL            []string // CREATE statements
	SourceSetupSchemaSQL []string // ALTER REPLICA IDENTITY statements
	// SkipTargetSchemaSetup leaves the target empty so that the test creates it with export schema and import schema.
	SkipTargetSchemaSetup bool
	InitialDataSQL        []string // INSERT statements

	SourceDeltaSQL []string // I/U/D statements
	TargetDeltaSQL []string // I/U/D statements

	CleanupSQL []string // DROP statements
}

type databaseManager interface {
	CreateDatabase(dbName string) error
	DropDatabase(dbName string) error
}

type ContainerConfig struct {
	Type         string // "postgresql", "yugabytedb", "yugabytedb-amp" (fake AMP), etc.
	ForLive      bool   // Whether to configure for live migration
	DatabaseName string // Database name to use for the container
	// MTLS, when set, uses a dedicated container that accepts only client-certificate TLS.
	MTLS *testcontainers.MTLSConfig
}

// ============================================================
// INITIALIZATION
// ============================================================

// targetDBTypeOverrideEnv reruns the tests written against a YugabyteDB target against another target type.
const targetDBTypeOverrideEnv = "LIVE_MIGRATION_TEST_TARGET_DB_TYPE"

// NewLiveMigrationTest creates a new test helper
func NewLiveMigrationTest(t *testing.T, config *TestConfig) *LiveMigrationTest {
	applyTargetDBTypeOverride(t, config)
	return &LiveMigrationTest{
		config:    config,
		exportDir: testutils.CreateTempExportDir(),
		ctx:       context.Background(),
		t:         t,
	}
}

func applyTargetDBTypeOverride(t *testing.T, config *TestConfig) {
	targetDBType := os.Getenv(targetDBTypeOverrideEnv)
	switch targetDBType {
	case "", testcontainers.YUGABYTEDB:
		return
	case testcontainers.YUGABYTEDB_AMP:
	default:
		t.Fatalf("unsupported %s %q; supported values: %s, %s", targetDBTypeOverrideEnv, targetDBType, testcontainers.YUGABYTEDB, testcontainers.YUGABYTEDB_AMP)
	}
	if config.TargetDB.Type != testcontainers.YUGABYTEDB {
		return
	}
	if config.SourceReplicaDB.Type != "" {
		t.Skipf("fall-forward is not supported for target %s", testcontainers.YUGABYTEDB_AMP)
	}
	if config.TargetDB.MTLS != nil {
		t.Skipf("the mTLS target container is YugabyteDB only; no %s variant exists", testcontainers.YUGABYTEDB_AMP)
	}
	config.TargetDB.Type = testcontainers.YUGABYTEDB_AMP
	// Fall-back streams out of AMP through PostgreSQL logical replication, which the YugabyteDB tests never ask for.
	config.TargetDB.ForLive = true
}

func (lm *LiveMigrationTest) targetIsYugabyteDBAmp() bool {
	return lm.config.TargetDB.Type == testcontainers.YUGABYTEDB_AMP
}

func (lm *LiveMigrationTest) skipOnYugabyteDBAmp(reason string) { //nolint:unused // only called from failpoint_import and failpoint_cutover tests
	if lm.targetIsYugabyteDBAmp() {
		lm.t.Skipf("%s for target %s", reason, testcontainers.YUGABYTEDB_AMP)
	}
}

// SetupContainers starts source and (optionally) target and source-replica containers
func (lm *LiveMigrationTest) SetupContainers(ctx context.Context) error {
	lm.t.Logf("Setting up containers")
	lm.ctx = ctx

	// Start source container
	containerConfig := &testcontainers.ContainerConfig{
		ForLive: lm.config.SourceDB.ForLive,
		MTLS:    lm.config.SourceDB.MTLS,
	}
	lm.sourceContainer = testcontainers.NewTestContainer(lm.config.SourceDB.Type, containerConfig)
	if err := lm.sourceContainer.Start(ctx); err != nil {
		return goerrors.Errorf("failed to start source container: %w", err)
	}

	// Start target container (optional)
	if lm.config.TargetDB.Type != "" {
		targetContainerConfig := &testcontainers.ContainerConfig{
			ForLive: lm.config.TargetDB.ForLive,
			DBName:  lm.config.TargetDB.DatabaseName,
			MTLS:    lm.config.TargetDB.MTLS,
		}
		lm.targetContainer = testcontainers.NewTestContainer(lm.config.TargetDB.Type, targetContainerConfig)
		if err := lm.targetContainer.Start(ctx); err != nil {
			return goerrors.Errorf("failed to start target container: %w", err)
		}
	}

	// Start source-replica container (optional, for fall-forward tests)
	if lm.config.SourceReplicaDB.Type != "" {
		srConfig := &testcontainers.ContainerConfig{
			ForLive: lm.config.SourceReplicaDB.ForLive,
			DBName:  lm.config.SourceReplicaDB.DatabaseName,
		}
		lm.sourceReplicaContainer = testcontainers.NewTestContainer(lm.config.SourceReplicaDB.Type, srConfig)
		if err := lm.sourceReplicaContainer.Start(ctx); err != nil {
			return goerrors.Errorf("failed to start source-replica container: %w", err)
		}
	}

	if lm.config.SourceDB.DatabaseName != "" {
		pg := lm.sourceContainer.(*testcontainers.PostgresContainer)
		err := pg.CreateDatabase(lm.config.SourceDB.DatabaseName)
		if err != nil {
			return goerrors.Errorf("failed to create source database: %w", err)
		}
	}
	if lm.config.TargetDB.Type != "" && lm.config.TargetDB.DatabaseName != "" {
		target, ok := lm.targetContainer.(databaseManager)
		if !ok {
			return goerrors.Errorf("target container %T cannot create databases", lm.targetContainer)
		}
		err := target.CreateDatabase(lm.config.TargetDB.DatabaseName)
		if err != nil {
			return goerrors.Errorf("failed to create target database: %w", err)
		}
	}
	if lm.sourceReplicaContainer != nil && lm.config.SourceReplicaDB.DatabaseName != "" {
		pg := lm.sourceReplicaContainer.(*testcontainers.PostgresContainer)
		err := pg.CreateDatabase(lm.config.SourceReplicaDB.DatabaseName)
		if err != nil {
			return goerrors.Errorf("failed to create source-replica database: %w", err)
		}
	}
	lm.t.Logf("Containers setup completed")
	return nil
}

// SetupSchema creates schema on source and (optionally) target/source-replica, registers cleanup
func (lm *LiveMigrationTest) SetupSchema() error {
	lm.t.Logf("Setting up schema")
	// Execute schema SQL on source and target
	lm.sourceContainer.ExecuteSqlsOnDB(lm.config.SourceDB.DatabaseName, lm.config.SchemaSQL...)
	lm.sourceContainer.ExecuteSqlsOnDB(lm.config.SourceDB.DatabaseName, lm.config.SourceSetupSchemaSQL...)
	if lm.targetContainer != nil && !lm.config.SkipTargetSchemaSetup {
		lm.targetContainer.ExecuteSqlsOnDB(lm.config.TargetDB.DatabaseName, lm.config.SchemaSQL...)
	}
	if lm.sourceReplicaContainer != nil {
		lm.sourceReplicaContainer.ExecuteSqls(lm.config.SchemaSQL...)
	}

	lm.sourceContainer.ExecuteSqlsOnDB(lm.config.SourceDB.DatabaseName, lm.config.InitialDataSQL...)
	lm.t.Logf("Schema setup completed")

	return nil
}

func (lm *LiveMigrationTest) InitMetaDB() error {
	if lm.metaDB != nil {
		return nil
	}
	var err error
	lm.metaDB, err = metadb.NewMetaDB(lm.exportDir)
	if err != nil {
		return goerrors.Errorf("failed to initialize meta db: %w", err)
	}
	return nil
}

// Cleanup runs all cleanup operations (called via defer)
func (lm *LiveMigrationTest) Cleanup() {
	lm.t.Logf("Cleaning up")

	// Prefer SIGTERM so yb-voyager can shut down Debezium children; abrupt Kill() on the
	// parent can orphan the JVM (see WaitForImportDataExit / WaitForExportDataExitTimeout).
	// GracefulStop SIGKILLs after the timeout if the process still has not exited.
	const gracefulStopSeconds = 20
	for _, c := range []struct {
		cmd  *testutils.VoyagerCommandRunner
		name string
	}{
		{lm.exportCmd, "export data"},
		{lm.importCmd, "import data"},
		{lm.sourceReplicaImportCmd, "import data (source replica)"},
		{lm.exportFromTargetCmd, "export data from target"},
		{lm.importToSourceCmd, "import data to source"},
		{lm.archiveChangesCmd, "archive changes"},
	} {
		if c.cmd == nil || c.cmd.IsStopped() {
			continue
		}
		if err := c.cmd.GracefulStop(gracefulStopSeconds); err != nil {
			lm.t.Logf("WARNING: graceful stop of %s: %v", c.name, err)
		}
	}

	// Execute cleanup SQL on all containers
	if lm.sourceContainer != nil {
		lm.sourceContainer.ExecuteSqlsOnDB(lm.config.SourceDB.DatabaseName, lm.config.CleanupSQL...)
	}
	if lm.targetContainer != nil {
		lm.targetContainer.ExecuteSqlsOnDB(lm.config.TargetDB.DatabaseName, lm.config.CleanupSQL...)
	}
	if lm.sourceReplicaContainer != nil {
		lm.sourceReplicaContainer.ExecuteSqls(lm.config.CleanupSQL...)
	}

	if lm.config.SourceDB.DatabaseName != "" {
		pg := lm.sourceContainer.(*testcontainers.PostgresContainer)
		err := pg.DropDatabase(lm.config.SourceDB.DatabaseName)
		if err != nil {
			lm.t.Logf("failed to drop source database: %v", err)
		}
	}
	if target, ok := lm.targetContainer.(databaseManager); ok && lm.config.TargetDB.DatabaseName != "" {
		err := target.DropDatabase(lm.config.TargetDB.DatabaseName)
		if err != nil {
			lm.t.Logf("failed to drop target database: %v", err)
		}
	}

	// Containers are shared via the singleton registry, so we do NOT stop them here.
	// Stopping a shared container would destroy databases used by other parallel tests.
	// The containers are cleaned up automatically when the test binary exits.

	if lm.t.Failed() {
		lm.t.Logf("Test failed - preserving export directory for debugging: %s", lm.exportDir)
	} else {
		testutils.RemoveTempExportDir(lm.exportDir)
	}
	lm.t.Logf("Cleanup completed")
}

// ============================================================
// MIGRATION COMMANDS
// ============================================================

// RunAssessMigration runs assess-migration to completion against the source.
func (lm *LiveMigrationTest) RunAssessMigration(extraArgs map[string]string) error {
	args := []string{
		"--export-dir", lm.exportDir,
		"--source-db-schema", strings.Join(lm.config.SchemaNames, ","),
		"--source-db-name", lm.config.SourceDB.DatabaseName,
		"--iops-capture-interval", "0",
		"--yes",
	}
	return lm.runToCompletion(lm.sourceContainer, "assess-migration", args, extraArgs)
}

// RunExportSchema runs export schema to completion against the source.
func (lm *LiveMigrationTest) RunExportSchema(extraArgs map[string]string) error {
	args := []string{
		"--export-dir", lm.exportDir,
		"--source-db-schema", strings.Join(lm.config.SchemaNames, ","),
		"--source-db-name", lm.config.SourceDB.DatabaseName,
		"--yes",
	}
	return lm.runToCompletion(lm.sourceContainer, "export schema", args, extraArgs)
}

// RunImportSchema runs import schema to completion against the target.
func (lm *LiveMigrationTest) RunImportSchema(extraArgs map[string]string) error {
	args := []string{
		"--export-dir", lm.exportDir,
		"--target-db-name", lm.config.TargetDB.DatabaseName,
		"--yes",
	}
	return lm.runToCompletion(lm.targetContainer, "import schema", args, extraArgs)
}

// RunFinalizeSchemaPostDataImport runs finalize-schema-post-data-import to completion against the target.
func (lm *LiveMigrationTest) RunFinalizeSchemaPostDataImport(extraArgs map[string]string) error {
	args := []string{
		"--export-dir", lm.exportDir,
		"--target-db-name", lm.config.TargetDB.DatabaseName,
		"--yes",
	}
	return lm.runToCompletion(lm.targetContainer, "finalize-schema-post-data-import", args, extraArgs)
}

func (lm *LiveMigrationTest) runToCompletion(container testcontainers.TestContainer, cmdName string, args []string, extraArgs map[string]string) error {
	err := testutils.NewVoyagerCommandRunner(container, cmdName, withFlags(args, extraArgs), nil, false).WithT(lm.t).Run()
	if err != nil {
		return goerrors.Errorf("%s: %w", cmdName, err)
	}
	return nil
}

func withFlags(args []string, flags map[string]string) []string {
	for key, value := range flags {
		args = append(args, key, value)
	}
	return args
}

// StartExportData starts export data command
func (lm *LiveMigrationTest) StartExportData(async bool, extraArgs map[string]string) error {
	return lm.startExportData(async, extraArgs, cmd.SNAPSHOT_AND_CHANGES, nil)
}

func (lm *LiveMigrationTest) startExportData(async bool, extraArgs map[string]string, exportType string, env []string) error {
	if len(env) > 0 {
		lm.t.Logf("Starting export data with export type %s and env %v", exportType, env)
	} else {
		lm.t.Logf("Starting export data with export type %s", exportType)
	}
	var onStart func()
	if async {
		onStart = func() {
			time.Sleep(5 * time.Second)
		}
	}

	args := []string{
		"--export-dir", lm.exportDir,
		"--source-db-schema", strings.Join(lm.config.SchemaNames, ","),
		"--source-db-name", lm.config.SourceDB.DatabaseName,
		"--disable-pb", "true",
		"--export-type", exportType,
		"--yes",
	}
	for key, value := range extraArgs {
		args = append(args, key, value)
	}

	lm.exportCmd = testutils.NewVoyagerCommandRunner(lm.sourceContainer, "export data", args, onStart, async).WithEnv(env...).WithT(lm.t)
	err := lm.exportCmd.Run()
	if err != nil {
		return goerrors.Errorf("failed to start export data: %w", err)
	}
	if len(env) > 0 {
		lm.t.Logf("Export data with export type %s started with env %v", exportType, env)
	} else {
		lm.t.Logf("Export data with export type %s started", exportType)
	}
	return nil
}

func (lm *LiveMigrationTest) StartExportDataChangesOnly(async bool, extraArgs map[string]string) error {
	return lm.startExportData(async, extraArgs, cmd.CHANGES_ONLY, nil)
}

// StartExportDataWithEnv starts export data with additional environment variables.
// This is useful for failpoint injection (GO_FAILPOINTS) and Byteman (DEBEZIUM_OPTS).
func (lm *LiveMigrationTest) StartExportDataWithEnv(async bool, extraArgs map[string]string, env []string) error {
	return lm.startExportData(async, extraArgs, cmd.SNAPSHOT_AND_CHANGES, env)
}

// StartImportData starts import data command
func (lm *LiveMigrationTest) StartImportData(async bool, extraArgs map[string]string) error {
	return lm.startImportData(async, extraArgs, nil, true)
}

// StartImportDataWithEnv starts import data with additional environment variables.
// This is useful for failpoint injection and tuning knobs like batch sizes.
func (lm *LiveMigrationTest) StartImportDataWithEnv(async bool, extraArgs map[string]string, env []string) error {
	return lm.startImportData(async, extraArgs, env, true)
}

// StartImportDataWithNoPrompt starts import data with no prompt
func (lm *LiveMigrationTest) StartImportDataWithPromptAnswerNo(async bool, extraArgs map[string]string) error {
	return lm.startImportData(async, extraArgs, nil, false)
}

func (lm *LiveMigrationTest) startImportData(async bool, extraArgs map[string]string, env []string, promptAnswer bool) error {
	if len(env) > 0 {
		lm.t.Logf("Starting import data with env %v", env)
	} else {
		lm.t.Logf("Starting import data")
	}
	var onStart func()
	if async {
		onStart = func() {
			time.Sleep(5 * time.Second)
		}
	}

	args := []string{
		"--export-dir", lm.exportDir,
		"--disable-pb", "true",
		"--target-db-name", lm.config.TargetDB.DatabaseName,
	}
	for key, value := range extraArgs {
		args = append(args, key, value)
	}

	answer := "Y\n"
	if !promptAnswer {
		answer = "N\n"
	}
	lm.importCmd = testutils.NewVoyagerCommandRunner(lm.targetContainer, "import data", args, onStart, async).WithEnv(env...).WithT(lm.t).WithStdin(strings.NewReader(answer))
	err := lm.importCmd.Run()
	if err != nil {
		return goerrors.Errorf("failed to start import data: %w", err)
	}
	if len(env) > 0 {
		lm.t.Logf("Import data started with env")
	} else {
		lm.t.Logf("Import data started")
	}
	return nil
}

func (lm *LiveMigrationTest) StartExportDataFromTarget(async bool, extraArgs map[string]string) error {
	return lm.startExportDataFromTarget(async, extraArgs, nil)
}

func (lm *LiveMigrationTest) startExportDataFromTarget(async bool, extraArgs map[string]string, env []string) error {
	if len(env) > 0 {
		lm.t.Logf("Starting export data from target with env %v", env)
	} else {
		lm.t.Logf("Starting export data from target")
	}
	var onStart func()
	if async {
		onStart = func() {
			time.Sleep(5 * time.Second) // Wait for export to start
		}
	}

	targetConfig := lm.targetContainer.GetConfig()
	args := []string{
		"--export-dir", lm.exportDir,
		"--disable-pb", "true",
		"--target-db-password", targetConfig.Password,
		"--yes",
	}
	for key, value := range extraArgs {
		args = append(args, key, value)
	}

	lm.exportFromTargetCmd = testutils.NewVoyagerCommandRunner(nil, "export data from target", args, onStart, async).WithEnv(env...).WithT(lm.t)
	err := lm.exportFromTargetCmd.Run()
	if err != nil {
		return goerrors.Errorf("failed to start export data: %w", err)
	}
	if len(env) > 0 {
		lm.t.Logf("Export data from target started with env %v", env)
	} else {
		lm.t.Logf("Export data from target started")
	}
	return nil
}

func (lm *LiveMigrationTest) StartExportDataFromTargetWithEnv(async bool, extraArgs map[string]string, env []string) error {
	return lm.startExportDataFromTarget(async, extraArgs, env)
}

func (lm *LiveMigrationTest) StartImportDataToSource(async bool, extraArgs map[string]string) error {
	return lm.startImportDataToSource(async, extraArgs, nil)
}

func (lm *LiveMigrationTest) startImportDataToSource(async bool, extraArgs map[string]string, env []string) error {
	if len(env) > 0 {
		lm.t.Logf("Starting import data to source with env %v", env)
	} else {
		lm.t.Logf("Starting import data to source")
	}
	var onStart func()
	if async {
		onStart = func() {
			time.Sleep(5 * time.Second) // Wait for import to start
		}
	}
	sourceConfig := lm.sourceContainer.GetConfig()
	args := []string{
		"--export-dir", lm.exportDir,
		"--disable-pb", "true",
		"--source-db-password", sourceConfig.Password,
		"--yes",
	}
	for key, value := range extraArgs {
		args = append(args, key, value)
	}

	lm.importToSourceCmd = testutils.NewVoyagerCommandRunner(nil, "import data to source", args, onStart, async).WithEnv(env...).WithT(lm.t)
	err := lm.importToSourceCmd.Run()
	if err != nil {
		return goerrors.Errorf("failed to start import data: %w", err)
	}
	if len(env) > 0 {
		lm.t.Logf("Import data to source started with env %v", env)
	} else {
		lm.t.Logf("Import data to source started")
	}
	return nil
}

func (lm *LiveMigrationTest) StartImportDataToSourceWithEnv(async bool, extraArgs map[string]string, env []string) error {
	return lm.startImportDataToSource(async, extraArgs, env)
}

func (lm *LiveMigrationTest) WaitForExportFromTargetFailpointAndProcessCrash(t *testing.T, markerPath string, markerTimeout, exitTimeout time.Duration) error {
	return testutils.WaitForFailpointAndProcessCrash(t, lm.exportFromTargetCmd, markerPath, markerTimeout, exitTimeout)
}

func (lm *LiveMigrationTest) WaitForImportToSourceFailpointAndProcessCrash(t *testing.T, markerPath string, markerTimeout, exitTimeout time.Duration) error {
	return testutils.WaitForFailpointAndProcessCrash(t, lm.importToSourceCmd, markerPath, markerTimeout, exitTimeout)
}

func (lm *LiveMigrationTest) WaitForExportFailpointAndProcessCrash(t *testing.T, markerPath string, markerTimeout, exitTimeout time.Duration) error {
	return testutils.WaitForFailpointAndProcessCrash(t, lm.exportCmd, markerPath, markerTimeout, exitTimeout)
}

// StopExportData stops the running export data command
func (lm *LiveMigrationTest) StopExportData() error {
	lm.t.Logf("Stopping export data")
	if lm.exportCmd == nil {
		return goerrors.Errorf("export command not started")
	}
	err := lm.exportCmd.GracefulStop(20)
	if err != nil {
		return goerrors.Errorf("failed to stop export data: %w", err)
	}
	lm.t.Logf("Export data stopped")
	return nil
}

func (lm *LiveMigrationTest) StopExportDataFromTarget() error {
	lm.t.Logf("Stopping export data from target")
	if lm.exportFromTargetCmd == nil {
		return goerrors.Errorf("export from target command not started")
	}
	err := lm.exportFromTargetCmd.GracefulStop(20)
	if err != nil {
		return goerrors.Errorf("failed to stop export data from target: %w", err)
	}
	lm.t.Logf("Export data from target stopped")
	return nil
}

// WaitForExportDataExitTimeout waits up to 'timeout' for the async export
// command to finish. If it doesn't exit in time (e.g. because an orphaned
// Debezium child still holds the stdout/stderr pipes), Debezium is killed
// and we wait once more. Returns the exit error from the export command.
func (lm *LiveMigrationTest) WaitForExportDataExitTimeout(timeout time.Duration) error {
	if lm.exportCmd == nil {
		return goerrors.Errorf("export command not started")
	}

	deadline := time.Now().Add(timeout)
	for {
		if time.Now().After(deadline) {
			lm.t.Log("Export process did not exit within timeout; killing orphaned Debezium")
			lm.KillDebezium(cmd.SOURCE_DB_EXPORTER_ROLE)
			time.Sleep(2 * time.Second)
			if !lm.exportCmd.IsStopped() {
				_ = lm.exportCmd.Kill()
			}
			return goerrors.Errorf("export process did not exit within %s", timeout)
		}
		if lm.exportCmd.IsStopped() {
			if lm.exportCmd.ExitCode() == testutils.ExitCodeSuccess {
				return nil
			}
			return goerrors.Errorf("export exited with code %s", lm.exportCmd.ExitCode())
		}
		time.Sleep(1 * time.Second)
	}
}

func (lm *LiveMigrationTest) WaitForImportdataToCrashWithError(timeout time.Duration, pollInterval time.Duration, errorMessage string) error {
	require.Eventually(lm.t, func() bool { return lm.GetImportRunner().IsStopped() },
		timeout, pollInterval,
		"import should exit after streaming an update that mutates a custom partition key column")
	output := lm.GetImportCommandStderr() + lm.GetImportCommandStdout()
	require.Contains(lm.t, output, errorMessage,
		"expected the %s error, got: %s", errorMessage, output)
	return nil

}

// WaitForImportDataExit waits for the import data process to exit.
// This is useful when import has exec'd into export-data-from-target and
// you need to detect the crash of the exec'd process.
// Note: This function kills orphaned Debezium processes before waiting to avoid
// hanging on open stdout/stderr pipes held by the child JVM.
func (lm *LiveMigrationTest) WaitForImportDataExit() error {
	if lm.importCmd == nil {
		return goerrors.Errorf("import command not started")
	}

	// Kill Debezium processes first to ensure their inherited stdout/stderr pipes
	// are closed, otherwise Cmd.Wait() can hang indefinitely.
	lm.KillDebezium(cmd.TARGET_DB_EXPORTER_FF_ROLE)
	lm.KillDebezium(cmd.TARGET_DB_EXPORTER_FB_ROLE)

	// Import is started with async=true; a background goroutine already owns exec.Cmd.Wait.
	// Calling Wait() again is invalid and can deadlock in os/exec pipe goroutines on CI.
	return lm.importCmd.WaitForAsyncCompletion(5*time.Minute, 2*time.Minute)
}

// KillDebezium force-kills the Debezium Java process for the given exporter role.
// Debezium runs as a separate child Java process and can outlive the `yb-voyager` parent if
// the parent is SIGKILLed. Used from timeout / wait helpers (e.g. WaitForExportDataExitTimeout,
// WaitForImportDataExit, WaitForImportFailpointAndProcessCrash), not from Cleanup — Cleanup
// stops parent yb-voyager commands with VoyagerCommandRunner.GracefulStop instead.
func (lm *LiveMigrationTest) KillDebezium(exporterRole string) {
	pidStr, err := dbzm.GetPIDOfDebeziumOnExportDir(lm.exportDir, exporterRole)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		lm.t.Logf("WARNING: failed to read Debezium PID from exportDir: %v", err)
		return
	}

	pid, err := strconv.Atoi(strings.TrimSpace(pidStr))
	if err != nil {
		lm.t.Logf("WARNING: failed to parse Debezium PID %q: %v", pidStr, err)
		return
	}

	proc, err := os.FindProcess(pid)
	if err != nil {
		lm.t.Logf("WARNING: failed to find Debezium process pid=%d: %v", pid, err)
		return
	}
	if err := proc.Kill(); err != nil {
		lm.t.Logf("WARNING: failed to kill Debezium process pid=%d: %v", pid, err)
		return
	}
	lm.t.Logf("Killed Debezium process pid=%d", pid)
}

// StopImportData stops the running import data command
func (lm *LiveMigrationTest) StopImportData() error {
	lm.t.Logf("Stopping import data")
	if lm.importCmd == nil {
		return goerrors.Errorf("import command not started")
	}
	err := lm.importCmd.GracefulStop(20)
	if err != nil {
		return goerrors.Errorf("failed to stop import data: %w", err)
	}
	lm.t.Logf("Import data stopped")
	return nil
}

func (lm *LiveMigrationTest) StopImportDataToSource() error {
	lm.t.Logf("Stopping import data to source")
	if lm.importToSourceCmd == nil {
		return goerrors.Errorf("import to source command not started")
	}
	err := lm.importToSourceCmd.GracefulStop(20)
	if err != nil {
		return goerrors.Errorf("failed to stop import data to source: %w", err)
	}
	lm.t.Logf("Import data to source stopped")
	return nil
}

func (lm *LiveMigrationTest) ResumeImportData(async bool, extraArgs map[string]string) error {
	lm.t.Logf("Resuming import data")
	if lm.importCmd == nil {
		return goerrors.Errorf("import command not started")
	}
	for key, value := range extraArgs {
		lm.importCmd.AddArgs(key, value)
	}

	lm.importCmd.SetAsync(async)
	err := lm.importCmd.Run()
	if err != nil {
		return goerrors.Errorf("failed to resume import data: %w", err)
	}
	lm.t.Logf("Import data resumed")
	return nil
}

func (lm *LiveMigrationTest) ResumeExportData(async bool) error {
	lm.t.Logf("Resuming export data")
	if lm.exportCmd == nil {
		return goerrors.Errorf("export command not started")
	}
	lm.exportCmd.SetAsync(async)
	err := lm.exportCmd.Run()
	if err != nil {
		return goerrors.Errorf("failed to resume export data: %w", err)
	}
	lm.t.Logf("Export data resumed")
	return nil
}

// InitiateCutover initiates cutover to target
func (lm *LiveMigrationTest) InitiateCutoverToTarget(prepareForFallback bool, extraArgs map[string]string) error {
	return lm.initiateCutoverToTarget(prepareForFallback, extraArgs, false)
}

// InitiateCutoverToTargetPipingYes runs cutover without --yes and pipes "y" to every
// prompt, so no terminal is attached.
func (lm *LiveMigrationTest) InitiateCutoverToTargetPipingYes(prepareForFallback bool, extraArgs map[string]string) error {
	return lm.initiateCutoverToTarget(prepareForFallback, extraArgs, true)
}

func (lm *LiveMigrationTest) initiateCutoverToTarget(prepareForFallback bool, extraArgs map[string]string, pipeYes bool) error {
	lm.t.Logf("Initiating cutover to target")
	if prepareForFallback && lm.targetIsYugabyteDBAmp() && !lm.config.SkipTargetSchemaSetup {
		if err := lm.setReplicaIdentityFullOnTarget(); err != nil {
			return err
		}
	}
	args := []string{
		"--export-dir", lm.exportDir,
		"--prepare-for-fall-back", fmt.Sprintf("%t", prepareForFallback),
	}
	if !pipeYes {
		args = append(args, "--yes")
	}

	// Add extra args
	for key, value := range extraArgs {
		args = append(args, key, value)
	}

	// The schema drift pre-check connects to the source.
	lm.cutoverToTargetCmd = testutils.NewVoyagerCommandRunner(nil, "initiate cutover to target", args, nil, false).WithEnv(
		fmt.Sprintf("SOURCE_DB_PASSWORD=%s", lm.sourceContainer.GetConfig().Password),
	).WithT(lm.t)
	if pipeYes {
		lm.cutoverToTargetCmd.WithStdin(strings.NewReader(strings.Repeat("y\n", 5)))
	}
	err := lm.cutoverToTargetCmd.Run()
	if err != nil {
		return goerrors.Errorf("failed to initiate cutover: %w", err)
	}
	lm.t.Logf("Cutover initiated to target")
	return nil
}

func (lm *LiveMigrationTest) GetCutoverToTargetCommandStdout() string {
	if lm.cutoverToTargetCmd == nil {
		return ""
	}
	return lm.cutoverToTargetCmd.Stdout()
}

func (lm *LiveMigrationTest) GetCutoverToTargetCommandStderr() string {
	if lm.cutoverToTargetCmd == nil {
		return ""
	}
	return lm.cutoverToTargetCmd.Stderr()
}

func (lm *LiveMigrationTest) StartArchiveChanges(withArchive bool) error {
	return lm.startArchiveChanges(withArchive, true, nil, nil)
}

func (lm *LiveMigrationTest) startArchiveChanges(withArchive bool, async bool, extraArgs map[string]string, env []string) error {
	if len(env) > 0 {
		lm.t.Logf("Starting archive changes with env %v", env)
	} else {
		lm.t.Logf("Starting archive changes")
	}
	var onStart func()
	if async {
		onStart = func() {
			time.Sleep(5 * time.Second) // Wait for archive changes to start
		}
	}

	args := []string{
		"--export-dir", lm.exportDir,
		"--yes",
	}
	for key, value := range extraArgs {
		args = append(args, key, value)
	}

	if withArchive {
		lm.archiveDir = testutils.CreateTempExportDir()
		args = append(args, "--policy", "archive")
		args = append(args, "--archive-dir", lm.archiveDir)
	} else {
		args = append(args, "--policy", "delete")
		args = append(args, "--fs-utilization-threshold", "0")
	}

	lm.archiveChangesCmd = testutils.NewVoyagerCommandRunner(nil, "archive changes", args, onStart, async).WithEnv(env...).WithT(lm.t)
	err := lm.archiveChangesCmd.Run()
	if err != nil {
		return goerrors.Errorf("failed to start archive changes: %w", err)
	}
	if len(env) > 0 {
		lm.t.Logf("Archive changes started with env %v", env)
	} else {
		lm.t.Logf("Archive changes started")
	}
	return nil
}

func (lm *LiveMigrationTest) WaitForArchiveChangesComplete(archiveChangesTimeout time.Duration) error {
	lm.t.Logf("Waiting for archive changes complete")
	ok := utils.RetryWorkWithTimeout(1, archiveChangesTimeout, func() bool {
		return lm.archiveChangesCmd.IsStopped()
	})
	if !ok {
		return goerrors.Errorf("archive changes did not complete within %v", archiveChangesTimeout)
	}
	return nil
}

// setReplicaIdentityFullOnTarget does what import schema does for an AMP target: the fall-back exporter streams
// from AMP with the PostgreSQL connector, which needs REPLICA IDENTITY FULL. These tests create the target
// schema directly from SchemaSQL, so it is not there otherwise. Tests that run import schema (SkipTargetSchemaSetup)
// get it from there, and may have changed it on purpose.
func (lm *LiveMigrationTest) setReplicaIdentityFullOnTarget() error {
	schemaList := strings.Join(lo.Map(lm.config.SchemaNames, func(schema string, _ int) string {
		return "'" + strings.Trim(schema, `"`) + "'"
	}), ", ")
	return lm.WithTargetConn(func(db *sql.DB) error {
		_, err := db.Exec(fmt.Sprintf(`DO $$
DECLARE
	r RECORD;
BEGIN
	FOR r IN
		SELECT c.oid::regclass AS table_name
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		-- SchemaNames hold case-sensitive names both quoted ("Test_Schema") and bare (TestSchemaCase)
		WHERE n.nspname IN (%s)
		-- the fall-back exporter checks both regular and partitioned tables
		AND c.relkind IN ('r', 'p')
	LOOP
		EXECUTE format('ALTER TABLE %%s REPLICA IDENTITY FULL', r.table_name);
	END LOOP;
END $$;`, schemaList))
		if err != nil {
			return goerrors.Errorf("set REPLICA IDENTITY FULL on the AMP target tables of schemas %v: %w", lm.config.SchemaNames, err)
		}
		return nil
	})
}

func (lm *LiveMigrationTest) InitiateCutoverToSource(extraArgs map[string]string) error {
	lm.t.Logf("Initiating cutover to source")
	if lm.targetIsYugabyteDBAmp() && extraArgs["--restart-data-migration-source-target"] == "true" {
		lm.t.Skipf("iterative cutover is not supported for target %s", testcontainers.YUGABYTEDB_AMP)
	}
	args := []string{
		"--export-dir", lm.exportDir,
		"--yes",
	}

	// Add extra args
	for key, value := range extraArgs {
		args = append(args, key, value)
	}

	cutoverCmd := testutils.NewVoyagerCommandRunner(nil, "initiate cutover to source", args, nil, false).WithT(lm.t)
	err := cutoverCmd.Run()
	if err != nil {
		return goerrors.Errorf("failed to initiate cutover: %w", err)
	}
	lm.t.Logf("Cutover initiated to source")
	return nil
}

func (lm *LiveMigrationTest) ExecuteSourceDelta() error {
	lm.sourceContainer.ExecuteSqlsOnDB(lm.config.SourceDB.DatabaseName, lm.config.SourceDeltaSQL...)
	return nil
}

func (lm *LiveMigrationTest) ExecuteTargetDelta() error {
	lm.targetContainer.ExecuteSqlsOnDB(lm.config.TargetDB.DatabaseName, lm.config.TargetDeltaSQL...)
	return nil
}

// GetCurrentExportDir returns the active export directory, accounting for live-migration iterations
// when metainfo exists. Before export has created metainfo/meta.db, it returns lm.exportDir
func (lm *LiveMigrationTest) GetCurrentExportDir() string {
	if !utils.FileOrFolderExists(metadb.GetMetaDBPath(lm.exportDir)) {
		return lm.exportDir
	}
	if lm.metaDB == nil {
		err := lm.InitMetaDB()
		if err != nil {
			testutils.FatalIfError(lm.t, err, "failed to initialize meta db")
		}
	}
	msr, err := lm.metaDB.GetMigrationStatusRecord()
	if err != nil {
		testutils.FatalIfError(lm.t, err, "failed to get migration status record")
	}
	if msr == nil {
		testutils.FatalIfError(lm.t, goerrors.Errorf("migration status record not found"), "migration status record not found")
	}
	if msr.LatestIterationNumber > 0 {
		return cmd.GetIterationExportDir(msr.GetIterationsDir(lm.exportDir), msr.LatestIterationNumber)
	}
	return lm.exportDir
}

// ReadMigrationUUID reads the migration UUID from the export directory's metaDB.
func (lm *LiveMigrationTest) ReadMigrationUUID() (string, error) {
	if err := lm.InitMetaDB(); err != nil {
		return "", err
	}
	msr, err := lm.metaDB.GetMigrationStatusRecord()
	if err != nil {
		return "", err
	}
	if msr == nil {
		return "", goerrors.Errorf("migration status record not found")
	}
	return msr.MigrationUUID, nil
}

func (lm *LiveMigrationTest) GetImportRunner() *testutils.VoyagerCommandRunner {
	return lm.importCmd
}

func (lm *LiveMigrationTest) GetImportToSourceRunner() *testutils.VoyagerCommandRunner {
	return lm.importToSourceCmd
}

func (lm *LiveMigrationTest) WaitForImportFailpointAndProcessCrash(t *testing.T, markerPath string, markerTimeout, exitTimeout time.Duration) error {
	return testutils.WaitForFailpointAndProcessCrash(t, lm.importCmd, markerPath, markerTimeout, exitTimeout)
}

func (lm *LiveMigrationTest) GetExportCommandStderr() string {
	if lm.exportCmd == nil {
		return ""
	}
	return lm.exportCmd.Stderr()
}

func (lm *LiveMigrationTest) GetExportCommandStdout() string {
	if lm.exportCmd == nil {
		return ""
	}
	return lm.exportCmd.Stdout()
}

// GetImportCommandStderr gets stderr from import command
func (lm *LiveMigrationTest) GetImportCommandStderr() string {
	if lm.importCmd == nil {
		return ""
	}
	return lm.importCmd.Stderr()
}

func (lm *LiveMigrationTest) GetImportCommandStdout() string {
	if lm.importCmd == nil {
		return ""
	}
	return lm.importCmd.Stdout()
}

// GetImportToSourceCommandStderr gets stderr from import to source command
func (lm *LiveMigrationTest) GetImportToSourceCommandStderr() string {
	if lm.importToSourceCmd == nil {
		return ""
	}
	return lm.importToSourceCmd.Stderr()
}

func (lm *LiveMigrationTest) EndMigration(extraArgs map[string]string, withBackup bool) error {
	lm.t.Logf("Ending migration")
	if withBackup {
		lm.backupDir = testutils.CreateBackupDir(lm.t)
		defer testutils.RemoveTempExportDir(lm.backupDir)
	}

	args := []string{
		"--export-dir", lm.exportDir,
		"--yes",
	}
	if withBackup {
		args = append(args, "--backup-dir", lm.backupDir)
		args = append(args, "--backup-schema-files", "true")
		args = append(args, "--backup-data-files", "true")
		args = append(args, "--backup-log-files", "true")
		args = append(args, "--save-migration-reports", "true")
	} else {
		args = append(args, "--backup-schema-files", "false")
		args = append(args, "--backup-data-files", "false")
		args = append(args, "--backup-log-files", "false")
		args = append(args, "--save-migration-reports", "false")
	}

	// Add extra args
	for key, value := range extraArgs {
		args = append(args, key, value)
	}

	cutoverCmd := testutils.NewVoyagerCommandRunner(nil, "end migration", args, nil, false).WithEnv(
		fmt.Sprintf("SOURCE_DB_PASSWORD=%s", lm.sourceContainer.GetConfig().Password),
		fmt.Sprintf("TARGET_DB_PASSWORD=%s", lm.targetContainer.GetConfig().Password),
	).WithT(lm.t)
	err := cutoverCmd.Run()
	if err != nil {
		return goerrors.Errorf("failed to initiate cutover: %w", err)
	}
	lm.t.Logf("Migration ended")
	return nil
}

// ============================================================
// WAIT functions For Migration Phases to complete
// ============================================================

// WaitForSnapshotComplete waits until snapshot phase is done
func (lm *LiveMigrationTest) WaitForSnapshotComplete(expectedData map[string]int64, snapshotTimeout time.Duration) error {
	lm.t.Logf("Waiting for snapshot complete")

	ok := utils.RetryWorkWithTimeout(1, snapshotTimeout, func() bool {
		ok, err := lm.snapshotPhaseCompleted(expectedData)
		if err != nil {
			lm.t.Logf("failed to get snapshot data report: %v", err)
			return false
		}
		return ok
	})

	if !ok {
		return goerrors.Errorf("snapshot phase did not complete within %ds", snapshotTimeout)
	}
	lm.t.Logf("Snapshot complete")
	return nil
}

// WaitForForwardStreamingComplete waits until streaming events are processed
func (lm *LiveMigrationTest) WaitForForwardStreamingComplete(expectedChanges map[string]ChangesCount, streamingTimeout time.Duration, streamingSleep time.Duration) error {
	lm.t.Logf("Waiting for streaming complete")

	ok := utils.RetryWorkWithTimeout(streamingSleep, streamingTimeout, func() bool {
		ok, err := lm.streamingPhaseCompleted(expectedChanges, "source", "target")
		if err != nil {
			lm.t.Logf("failed to get data migration report: %v", err)
			return false
		}
		return ok
	})

	if !ok {
		return goerrors.Errorf("streaming phase did not complete within %v", streamingTimeout)
	}
	lm.t.Logf("Streaming complete")
	return nil
}

// WaitForFallbackStreamingComplete waits until streaming events are processed (target -> source).
func (lm *LiveMigrationTest) WaitForFallbackStreamingComplete(expectedChanges map[string]ChangesCount, streamingTimeout time.Duration, streamingSleep time.Duration) error {
	lm.t.Logf("Waiting for streaming complete")

	ok := utils.RetryWorkWithTimeout(streamingSleep, streamingTimeout, func() bool {
		ok, err := lm.streamingPhaseCompleted(expectedChanges, "target", "source")
		if err != nil {
			lm.t.Logf("failed to get streaming data report: %v", err)
			return false
		}
		return ok
	})

	if !ok {
		return goerrors.Errorf("streaming phase did not complete within %v", streamingTimeout)
	}
	lm.t.Logf("Streaming complete")
	return nil
}

func (lm *LiveMigrationTest) WaitForFallForwardStreamingComplete(tables []string, streamingTimeout time.Duration, streamingSleep time.Duration) error {
	fmt.Printf("Waiting for fall-forward streaming complete\n")

	ok := utils.RetryWorkWithTimeout(streamingSleep, streamingTimeout, func() bool {
		allMatch := true
		err := lm.WithTargetConn(func(targetConn *sql.DB) error {
			return lm.WithSourceReplicaConn(func(replicaConn *sql.DB) error {
				for _, table := range tables {
					if err := testutils.CompareRowCount(lm.ctx, targetConn, replicaConn, table); err != nil {
						allMatch = false
						return nil
					}
				}
				return nil
			})
		})
		if err != nil {
			return false
		}
		return allMatch
	})

	if !ok {
		return goerrors.Errorf("fall-forward streaming did not complete within %v seconds", streamingTimeout)
	}
	fmt.Printf("Fall-forward streaming complete\n")
	return nil
}

func (lm *LiveMigrationTest) WaitForExportedEvents(expectedExportedEvents map[string]ChangesCount, streamingTimeout time.Duration, streamingSleep time.Duration) error {
	lm.t.Logf("Waiting for exported events")

	ok := utils.RetryWorkWithTimeout(streamingSleep, streamingTimeout, func() bool {
		ok, err := lm.exportedEventsCompleted(expectedExportedEvents, "source")
		if err != nil {
			lm.t.Logf("failed to get exported events report: %v", err)
			return false
		}
		return ok
	})
	if !ok {
		return goerrors.Errorf("exported events did not complete within %v", streamingTimeout)
	}
	lm.t.Logf("Exported events complete")
	return nil
}

// WaitForCutoverComplete waits until cutover is done
func (lm *LiveMigrationTest) WaitForCutoverComplete(iterationNumber int, cutoverTimeout time.Duration) error {
	lm.t.Logf("Waiting for cutover complete")

	// Initialize metaDB if not already done
	if lm.metaDB == nil {
		err := lm.InitMetaDB()
		if err != nil {
			return goerrors.Errorf("failed to initialize meta db: %w", err)
		}
	}

	ok := utils.RetryWorkWithTimeout(1, cutoverTimeout, func() bool {
		return lm.GetCutoverStatusForIteration(iterationNumber) == cmd.COMPLETED
	})

	if !ok {
		return goerrors.Errorf("cutover did not complete within %v", cutoverTimeout)
	}
	lm.t.Logf("Cutover complete")
	//update the export and import commands to the new export and import commands
	lm.exportFromTargetCmd = lm.importCmd
	lm.importToSourceCmd = lm.exportCmd
	return nil
}

// WaitForCutoverSourceComplete waits until cutover to source is done
func (lm *LiveMigrationTest) WaitForCutoverSourceComplete(iterationNumber int, cutoverTimeout time.Duration) error {
	lm.t.Logf("Waiting for cutover to source complete")

	// Initialize metaDB if not already done
	if lm.metaDB == nil {
		err := lm.InitMetaDB()
		if err != nil {
			return goerrors.Errorf("failed to initialize meta db: %w", err)
		}
	}

	ok := utils.RetryWorkWithTimeout(1, cutoverTimeout, func() bool {
		return lm.GetCutoverToSourceStatus(iterationNumber) == cmd.COMPLETED
	})

	if !ok {
		return goerrors.Errorf("cutover to source did not complete within %v", cutoverTimeout)
	}
	lm.t.Logf("Cutover to source complete")
	lm.exportCmd = lm.importToSourceCmd
	lm.importCmd = lm.exportFromTargetCmd
	return nil
}

func (lm *LiveMigrationTest) WaitForFallForwardEnabled(iterationNo int, timeout time.Duration) error {
	fmt.Printf("Waiting for fall-forward enabled\n")
	if err := lm.InitMetaDB(); err != nil {
		return goerrors.Errorf("failed to initialize meta db: %w", err)
	}
	ok := utils.RetryWorkWithTimeout(1, timeout, func() bool {
		msr, err := lm.metaDB.GetMigrationStatusRecord()
		if err != nil {
			return false
		}

		// Only return true if the flag is set AND the config that
		// the CLI expects is actually present.
		// This is to prevent the panic in get data migration report command if FallForwardEnabled is set but SourceReplicaDBConf is not set.
		return msr.FallForwardEnabled && msr.SourceReplicaDBConf != nil
	})
	if !ok {
		return goerrors.Errorf("fall-forward was not enabled within %v seconds", timeout)
	}
	fmt.Printf("Fall-forward enabled\n")
	return nil
}

func (lm *LiveMigrationTest) WaitForExportFromTargetStarted(timeout time.Duration) error {
	fmt.Printf("Waiting for export from target started\n")
	if err := lm.InitMetaDB(); err != nil {
		return goerrors.Errorf("failed to initialize meta db: %w", err)
	}
	ok := utils.RetryWorkWithTimeout(1, timeout, func() bool {
		msr, err := lm.metaDB.GetMigrationStatusRecord()
		if err != nil {
			return false
		}
		return msr.ExportFromTargetFallForwardStarted || msr.ExportFromTargetFallBackStarted
	})
	if !ok {
		return goerrors.Errorf("export from target did not start within %v seconds", timeout)
	}
	fmt.Printf("Export from target started\n")
	return nil
}

func (lm *LiveMigrationTest) WaitForNextIterationInitialized(iterationNo int, waitTimeout time.Duration) error {
	lm.t.Logf("Waiting for next iteration initialized")
	// Initialize metaDB if not already done
	if lm.metaDB == nil {
		err := lm.InitMetaDB()
		if err != nil {
			return goerrors.Errorf("failed to initialize meta db: %w", err)
		}
	}
	msr, err := lm.metaDB.GetMigrationStatusRecord()
	if err != nil {
		return goerrors.Errorf("failed to get migration status record: %w", err)
	}
	if msr.LatestIterationNumber == 0 {
		return nil
	}

	lm.t.Logf("Waiting for next iteration initialized: iterationNo = %d", iterationNo)
	var iterationMetaDB *metadb.MetaDB
	if iterationNo > 0 {
		iterationsExportDir := msr.GetIterationsDir(lm.exportDir)
		iterationExportDir := cmd.GetIterationExportDir(iterationsExportDir, iterationNo)
		if !utils.FileOrFolderExists(iterationExportDir) {
			return goerrors.Errorf("iteration export directory does not exist")
		}
		lm.t.Logf("Iteration export directory exists: %s", iterationExportDir)
		iterationMetaDB, err = metadb.NewMetaDB(iterationExportDir)
		if err != nil {
			return goerrors.Errorf("failed to create iteration meta db: %w", err)
		}
	} else {
		iterationMetaDB = lm.metaDB
	}

	ok := utils.RetryWorkWithTimeout(1, waitTimeout, func() bool {
		msr, err := iterationMetaDB.GetMigrationStatusRecord()
		if err != nil {
			return false
		}
		return msr.NextIterationInitialized
	})
	if !ok {
		return goerrors.Errorf("next iteration did not initialize within %v", waitTimeout)
	}
	return nil
}

// ============================================================
// DATA OPERATIONS & VALIDATION
// ============================================================

// ExecuteOnSource executes SQL statements on source database (test-specific DB)
func (lm *LiveMigrationTest) ExecuteOnSource(sqlStatements ...string) error {
	lm.sourceContainer.ExecuteSqlsOnDB(lm.config.SourceDB.DatabaseName, sqlStatements...)
	return nil
}

// ExecuteOnTarget executes SQL statements on target database (test-specific DB)
func (lm *LiveMigrationTest) ExecuteOnTarget(sqlStatements ...string) error {
	if lm.targetContainer == nil {
		return goerrors.Errorf("target container not configured")
	}
	lm.targetContainer.ExecuteSqlsOnDB(lm.config.TargetDB.DatabaseName, sqlStatements...)
	return nil
}

// ValidateDataConsistency compares data between source and target
func (lm *LiveMigrationTest) ValidateDataConsistency(tables []string, orderBy string) error {
	lm.t.Logf("Validating data consistency")
	return lm.WithSourceTargetConn(func(source, target *sql.DB) error {
		for _, table := range tables {
			if err := testutils.CompareTableData(lm.ctx, source, target, table, orderBy); err != nil {
				return goerrors.Errorf("table data mismatch for %s: %w", table, err)
			}
			lm.t.Logf("Data consistency validated for %s", table)
		}
		return nil
	})
}

func (lm *LiveMigrationTest) ValidateRowCount(tables []string) error {
	lm.t.Logf("Validating row count")
	return lm.WithSourceTargetConn(func(source, target *sql.DB) error {
		for _, table := range tables {
			if err := testutils.CompareRowCount(lm.ctx, source, target, table); err != nil {
				return goerrors.Errorf("row count mismatch for %s: %w", table, err)
			}
			lm.t.Logf("Row count validated for %s", table)
		}
		return nil
	})
}

// WithSourceConn provides source database connection to callback (test-specific DB)
func (lm *LiveMigrationTest) WithSourceConn(fn func(*sql.DB) error) error {
	conn, err := lm.sourceContainer.GetConnectionWithDB(lm.config.SourceDB.DatabaseName)
	if err != nil {
		return goerrors.Errorf("failed to get source connection: %w", err)
	}
	defer conn.Close()
	return fn(conn)
}

// WithTargetConn provides target database connection to callback (test-specific DB)
func (lm *LiveMigrationTest) WithTargetConn(fn func(*sql.DB) error) error {
	conn, err := lm.targetContainer.GetConnectionWithDB(lm.config.TargetDB.DatabaseName)
	if err != nil {
		return goerrors.Errorf("failed to get target connection: %w", err)
	}
	defer conn.Close()
	return fn(conn)
}

func (lm *LiveMigrationTest) WithSourceReplicaConn(fn func(*sql.DB) error) error {
	if lm.sourceReplicaContainer == nil {
		return goerrors.Errorf("source-replica container not configured")
	}
	conn, err := lm.sourceReplicaContainer.GetConnectionWithDB(lm.config.SourceReplicaDB.DatabaseName)
	if err != nil {
		return goerrors.Errorf("failed to get source-replica connection: %w", err)
	}
	defer conn.Close()
	return fn(conn)
}

// WithSourceTargetConn provides both connections to callback (test-specific DBs)
func (lm *LiveMigrationTest) WithSourceTargetConn(fn func(source, target *sql.DB) error) error {
	sourceConn, err := lm.sourceContainer.GetConnectionWithDB(lm.config.SourceDB.DatabaseName)
	if err != nil {
		return goerrors.Errorf("failed to get source connection: %w", err)
	}
	defer sourceConn.Close()

	targetConn, err := lm.targetContainer.GetConnectionWithDB(lm.config.TargetDB.DatabaseName)
	if err != nil {
		return goerrors.Errorf("failed to get target connection: %w", err)
	}
	defer targetConn.Close()

	return fn(sourceConn, targetConn)
}

func (lm *LiveMigrationTest) WithMetaDB(iterationNo int, fn func(*metadb.MetaDB) error) error {
	if lm.metaDB == nil {
		err := lm.InitMetaDB()
		if err != nil {
			return goerrors.Errorf("failed to initialize meta db: %w", err)
		}
	}
	if iterationNo == 0 {
		return fn(lm.metaDB)
	}
	msr, err := lm.metaDB.GetMigrationStatusRecord()
	if err != nil {
		return goerrors.Errorf("failed to get migration status record: %w", err)
	}
	iterationsExportDir := msr.GetIterationsDir(lm.exportDir)
	iterationExportDir := cmd.GetIterationExportDir(iterationsExportDir, iterationNo)
	if !utils.FileOrFolderExists(iterationExportDir) {
		return goerrors.Errorf("iteration export directory does not exist")
	}
	iterationMetaDB, err := metadb.NewMetaDB(iterationExportDir)
	if err != nil {
		return goerrors.Errorf("failed to create iteration meta db: %w", err)
	}
	return fn(iterationMetaDB)
}

// CheckIfReplicationSlotExists checks if a replication slot exists on the given database type
func (lm *LiveMigrationTest) CheckIfReplicationSlotExists(slotName string, dbType string) (bool, error) {
	var exists bool

	runWithConn := lm.WithTargetConn
	if dbType == "source" {
		runWithConn = lm.WithSourceConn
	}

	err := runWithConn(func(db *sql.DB) error {
		query := `SELECT EXISTS (SELECT 1 FROM pg_replication_slots WHERE slot_name = $1);`
		if err := db.QueryRow(query, slotName).Scan(&exists); err != nil {
			return goerrors.Errorf("failed to check if replication slot exists on %s: %w", dbType, err)
		}
		return nil
	})

	return exists, err
}

// ============================================================
// INTERNAL HELPERS
// ============================================================

// snapshotPhaseCompleted checks if snapshot phase is complete
func (lm *LiveMigrationTest) snapshotPhaseCompleted(expectedData map[string]int64) (bool, error) {
	report, err := lm.GetDataMigrationReport()
	if err != nil {
		return false, goerrors.Errorf("failed to get data migration report: %w", err)
	}
	allMatches := true
	for tableName, expectedRows := range expectedData {
		exportSnapshot := int64(0)
		importSnapshot := int64(0)

		for _, row := range report.RowData {
			if row.TableName == tableName {
				if row.DBType == "source" {
					exportSnapshot = row.ExportedSnapshotRows
				}
				if row.DBType == "target" {
					importSnapshot = row.ImportedSnapshotRows
				}
			}
		}
		changesMatchForTable := exportSnapshot == expectedRows && exportSnapshot == importSnapshot
		if !changesMatchForTable {
			allMatches = false
			break
		}
	}
	return allMatches, nil
}

type ChangesCount struct {
	Inserts int64
	Updates int64
	Deletes int64
}

// streamingPhaseCompleted checks if streaming phase is complete
func (lm *LiveMigrationTest) streamingPhaseCompleted(changesCount map[string]ChangesCount, exportFrom string, importTo string) (bool, error) {
	lm.t.Logf("Waiting for streaming complete")
	report, err := lm.GetDataMigrationReport()
	if err != nil {
		return false, goerrors.Errorf("failed to get data migration report: %w", err)
	}

	allMatches := true
	for tableName, changesCount := range changesCount {
		exportInserts := int64(0)
		importInserts := int64(0)
		exportUpdates := int64(0)
		importUpdates := int64(0)
		exportDeletes := int64(0)
		importDeletes := int64(0)

		for _, row := range report.RowData {
			if row.TableName == tableName {
				if row.DBType == exportFrom {
					exportInserts = row.ExportedInserts
					exportUpdates = row.ExportedUpdates
					exportDeletes = row.ExportedDeletes
				}
				if row.DBType == importTo {
					importInserts = row.ImportedInserts
					importUpdates = row.ImportedUpdates
					importDeletes = row.ImportedDeletes
				}
			}
		}
		expectedInserts := changesCount.Inserts
		expectedUpdates := changesCount.Updates
		expectedDeletes := changesCount.Deletes
		changesMatchForTable := exportInserts == expectedInserts && exportInserts == importInserts &&
			exportUpdates == expectedUpdates && exportUpdates == importUpdates &&
			exportDeletes == expectedDeletes && exportDeletes == importDeletes

		if !changesMatchForTable {
			lm.t.Logf("Changes for %s not yet complete: expected %+v, exported from %s %+v, imported to %s %+v", tableName, changesCount,
				exportFrom, ChangesCount{Inserts: exportInserts, Updates: exportUpdates, Deletes: exportDeletes},
				importTo, ChangesCount{Inserts: importInserts, Updates: importUpdates, Deletes: importDeletes})
			allMatches = false
			break
		}
	}

	return allMatches, nil
}

func (lm *LiveMigrationTest) exportedEventsCompleted(expectedExportedEvents map[string]ChangesCount, exportFrom string) (bool, error) {
	report, err := lm.GetDataMigrationReport()
	if err != nil {
		return false, goerrors.Errorf("failed to get data migration report: %w", err)
	}
	allMatches := true
	for tableName, exportedEvents := range expectedExportedEvents {
		exportedInserts := int64(0)
		exportedUpdates := int64(0)
		exportedDeletes := int64(0)
		for _, row := range report.RowData {
			if row.TableName == tableName {
				if row.DBType == exportFrom {
					exportedInserts = row.ExportedInserts
					exportedUpdates = row.ExportedUpdates
					exportedDeletes = row.ExportedDeletes
				}
			}
		}
		expectedInserts := exportedEvents.Inserts
		expectedUpdates := exportedEvents.Updates
		expectedDeletes := exportedEvents.Deletes
		changesMatchForTable := exportedInserts == expectedInserts && exportedUpdates == expectedUpdates && exportedDeletes == expectedDeletes
		if !changesMatchForTable {
			allMatches = false
			break
		}
	}
	return allMatches, nil
}

// GetCutoverStatusForIteration gets the current cutover status for the given iteration.
func (lm *LiveMigrationTest) GetCutoverStatusForIteration(iterationNumber int) string {
	if lm.metaDB == nil {
		return ""
	}
	if iterationNumber == 0 {
		return cmd.GetCutoverStatus(lm.metaDB)
	}

	iterationCutoverMap := cmd.CollectCutoverStatusRowsForAllIterations(lm.exportDir, lm.metaDB)
	rows := iterationCutoverMap[iterationNumber]
	if len(rows) < 1 {
		return cmd.NOT_INITIATED
	}
	return rows[0].Status
}

// GetCutoverToSourceStatus gets the current cutover to source status for the given iteration.
func (lm *LiveMigrationTest) GetCutoverToSourceStatus(iterationNumber int) string {
	if lm.metaDB == nil {
		return ""
	}
	if iterationNumber == 0 {
		return cmd.GetCutoverToSourceStatus(lm.exportDir, lm.metaDB)
	}

	iterationCutoverMap := cmd.CollectCutoverStatusRowsForAllIterations(lm.exportDir, lm.metaDB)
	rows := iterationCutoverMap[iterationNumber]
	if len(rows) < 2 {
		return cmd.NOT_INITIATED
	}
	return rows[1].Status
}

func (lm *LiveMigrationTest) ValidateIntermediateArchivalState(iterationNumber int) {
	archiveDir := lm.archiveDir
	exportDir := lm.exportDir
	if iterationNumber > 0 {
		archiveDir = filepath.Join(lm.archiveDir, "live-data-migration-iterations", fmt.Sprintf("live-data-migration-iteration-%d", iterationNumber))
		exportDir = filepath.Join(lm.exportDir, "live-data-migration-iterations", fmt.Sprintf("live-data-migration-iteration-%d", iterationNumber), "export-dir")
	}
	require.Eventually(lm.t, func() bool {
		totalSegments, err := lm.GetTotalSegments(iterationNumber)
		testutils.FatalIfError(lm.t, err, "failed to get total segments")

		fmt.Printf("Validating intermediate archival state for iteration %d\n", iterationNumber)
		// Verify that the queue retains at least 3 segment files (cleanup buffer)
		// and the archive directory has received at least one file.
		files, err := os.ReadDir(exportDir + "/data/queue/")
		if err != nil {
			return false
		}
		remainingSegments := len(files)
		if remainingSegments < 3 {
			return false
		}
		if lm.archiveDir != "" {
			files, err = os.ReadDir(archiveDir)
			if err != nil {
				return false
			}
			archivedSegments := len(files)
			if archivedSegments == 0 {
				return false
			}
			if archivedSegments+remainingSegments != totalSegments {
				return false
			}
		}
		return true
	}, 30*time.Second, 1*time.Second)
}

func (lm *LiveMigrationTest) GetTotalSegments(iterationNumber int) (int, error) {
	var totalSegments int
	err := lm.WithMetaDB(iterationNumber, func(metaDB *metadb.MetaDB) error {
		row, err := metaDB.QueryRow("SELECT max(segment_no) + 1 FROM queue_segment_meta;")
		if err != nil {
			return goerrors.Errorf("failed to get total segments: %w", err)
		}
		err = row.Scan(&totalSegments)
		if err != nil {
			return goerrors.Errorf("failed to scan total segments: %w", err)
		}
		return nil
	})
	return totalSegments, err
}

func (lm *LiveMigrationTest) ValidateEndArchivalState(iterationNumber int) {
	archiveDir := lm.archiveDir
	exportDir := lm.exportDir
	if iterationNumber > 0 {
		archiveDir = filepath.Join(lm.archiveDir, "live-data-migration-iterations", fmt.Sprintf("live-data-migration-iteration-%d", iterationNumber))
		exportDir = filepath.Join(lm.exportDir, "live-data-migration-iterations", fmt.Sprintf("live-data-migration-iteration-%d", iterationNumber), "export-dir")
	}
	require.Eventually(lm.t, func() bool {
		totalSegments, err := lm.GetTotalSegments(iterationNumber)
		testutils.FatalIfError(lm.t, err, "failed to get total segments")

		fmt.Printf("Validating end archival state for iteration %d\n", iterationNumber)
		// After migration ends, the queue should be fully drained (0 files)
		// and the archive directory should contain the archived segments.
		files, err := os.ReadDir(exportDir + "/data/queue/")
		if err != nil {
			return false
		}
		remainingSegments := len(files)
		if remainingSegments > 0 {
			return false
		}
		files, err = os.ReadDir(archiveDir)
		if err != nil {
			return false
		}
		archivedSegments := len(files)
		if archivedSegments == 0 {
			return false
		}
		if archivedSegments != totalSegments {
			return false
		}
		return true
	}, 30*time.Second, 1*time.Second)
}

type DataMigrationReport struct {
	RowData []*cmd.RowData
}

// GetDataMigrationReport retrieves the migration report
// This function retries 5 times with a 2 second delay between retries.
// If the function fails to get the data migration report for any reason it just logs the error and retries until it succeeds or retries exhausted.
func (lm *LiveMigrationTest) GetDataMigrationReport() (*DataMigrationReport, error) {
	if lm.metaDB == nil {
		err := lm.InitMetaDB()
		if err != nil {
			return nil, goerrors.Errorf("failed to initialize meta db: %w", err)
		}
	}

	maxRetry := 5
	for {
		reportArgs := []string{
			"--export-dir", lm.exportDir,
			"--output-format", "json",
			"--source-db-password", lm.sourceContainer.GetConfig().Password,
		}
		if lm.targetContainer != nil {
			reportArgs = append(reportArgs, "--target-db-password", lm.targetContainer.GetConfig().Password)
		}
		if lm.sourceReplicaContainer != nil {
			reportArgs = append(reportArgs, "--source-replica-db-password", lm.sourceReplicaContainer.GetConfig().Password)
		}
		err := testutils.NewVoyagerCommandRunner(nil, "get data-migration-report", reportArgs, nil, false).WithT(lm.t).Run()
		if err != nil {
			lm.t.Logf("failed to get data migration report: %v", err)
			maxRetry--
			if maxRetry <= 0 {
				return nil, goerrors.Errorf("failed to get data migration report: %w", err)
			}
			time.Sleep(2 * time.Second)
			continue
		}

		reportFilePath := filepath.Join(lm.exportDir, "reports", "data-migration-report.json")
		if !utils.FileOrFolderExists(reportFilePath) {
			lm.t.Logf("report file does not exist: %v", reportFilePath)
			maxRetry--
			if maxRetry <= 0 {
				return nil, goerrors.Errorf("report file does not exist")
			}
			time.Sleep(2 * time.Second)
			continue
		}

		jsonFile := jsonfile.NewJsonFile[[]*cmd.RowData](reportFilePath)
		rowData, err := jsonFile.Read()
		if err != nil {
			return nil, goerrors.Errorf("error reading data-migration-report: %w", err)
		}

		return &DataMigrationReport{RowData: *rowData}, nil
	}
}

// ============================================================
// CONTAINER AND COMMAND ACCESSORS
// ============================================================

func (lm *LiveMigrationTest) GetMetaDB() *metadb.MetaDB {
	return lm.metaDB
}

func (lm *LiveMigrationTest) GetSourceContainer() testcontainers.TestContainer {
	return lm.sourceContainer
}

func (lm *LiveMigrationTest) GetTargetContainer() testcontainers.TestContainer {
	return lm.targetContainer
}

func (lm *LiveMigrationTest) GetSourceReplicaContainer() testcontainers.TestContainer {
	return lm.sourceReplicaContainer
}

// ============================================================
// EXPORT-SIDE HELPERS
// ============================================================

// WaitForStreamingMode polls the export status until Debezium enters streaming mode
func (lm *LiveMigrationTest) WaitForStreamingMode(timeout time.Duration, pollInterval time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		status, err := dbzm.ReadExportStatus(filepath.Join(lm.exportDir, "data", "export_status.json"))
		if err == nil && status != nil && status.Mode == dbzm.MODE_STREAMING {
			return nil
		}
		time.Sleep(pollInterval)
	}
	return goerrors.Errorf("timed out waiting for streaming mode")
}

// WaitForCDCEventCount polls queue segments until the expected number of CDC events appear.
func (lm *LiveMigrationTest) WaitForCDCEventCount(t *testing.T, expected int, timeout time.Duration, pollInterval time.Duration) int {
	t.Helper()
	var lastCount int
	require.Eventually(t, func() bool {
		count, err := testutils.CountEventsInQueueSegments(lm.exportDir)
		if err != nil {
			t.Logf("Failed to count CDC events yet: %v", err)
			return false
		}
		lastCount = count
		t.Logf("Current CDC event count: %d / %d expected", count, expected)
		return count >= expected
	}, timeout, pollInterval, "Timed out waiting for CDC event count to reach %d (last=%d)", expected, lastCount)
	return lastCount
}

// StartImportDataToSourceReplica starts "import data to source-replica" command
func (lm *LiveMigrationTest) StartImportDataToSourceReplica(async bool, extraArgs map[string]string) error {
	fmt.Printf("Starting import data to source-replica\n")
	if lm.sourceReplicaContainer == nil {
		return goerrors.Errorf("source-replica container not configured")
	}

	var onStart func()
	if async {
		onStart = func() {
			time.Sleep(5 * time.Second)
		}
	}

	srConfig := lm.sourceReplicaContainer.GetConfig()
	srHost, srPort, err := lm.sourceReplicaContainer.GetHostPort()
	if err != nil {
		return goerrors.Errorf("failed to get source-replica host:port: %w", err)
	}

	args := []string{
		"--export-dir", lm.exportDir,
		"--source-replica-db-host", srHost,
		"--source-replica-db-port", strconv.Itoa(srPort),
		"--source-replica-db-user", srConfig.User,
		"--source-replica-db-password", srConfig.Password,
		"--source-replica-db-name", srConfig.DBName,
		"--disable-pb", "true",
		"--yes",
	}
	for key, value := range extraArgs {
		args = append(args, key, value)
	}

	runner := testutils.NewVoyagerCommandRunner(nil, "import data to source-replica", args, onStart, async)
	if err := runner.Run(); err != nil {
		return goerrors.Errorf("failed to start import data to source-replica: %w", err)
	}
	lm.sourceReplicaImportCmd = runner
	return nil
}

//----------------common helpers

// cdcStrategiesByTable returns the persisted per-table CDC partitioning strategy, keyed as stored.
func cdcStrategiesByTable(t *testing.T, lm *LiveMigrationTest) map[string]string { //nolint:unused // only called from integration_live_migration and integration_live_migration_with_failpoint tests
	t.Helper()
	require.NoError(t, lm.InitMetaDB(), "failed to initialize meta db")
	importDataStatus, err := lm.GetMetaDB().GetImportDataStatusRecord()
	require.NoError(t, err, "failed to get import data status record")
	strategies := map[string]string{}
	for table, partitionKey := range importDataStatus.TableToCDCPartitionKey {
		strategies[table] = partitionKey.Strategy
	}
	return strategies
}

// requireCustomCdcPartitionKeyPersisted checks that table was persisted with the custom CDC
// partitioning strategy and exactly cols as its key columns. This is the precondition that makes
// a custom-key test's conflict assertions meaningful, so it stops the test rather than only
// recording a failure.
func requireCustomCdcPartitionKeyPersisted(t *testing.T, lm *LiveMigrationTest, table string, cols []string) { //nolint:unused // only called from integration_live_migration and integration_live_migration_with_failpoint tests
	t.Helper()
	require.NoError(t, lm.InitMetaDB(), "failed to initialize meta db")
	importDataStatus, err := lm.GetMetaDB().GetImportDataStatusRecord()
	require.NoError(t, err, "failed to get import data status record")
	partitionKey, ok := importDataStatus.TableToCDCPartitionKey[table]
	require.True(t, ok, "no persisted cdc partition key for %s", table)
	require.Equal(t, cmd.PARTITION_BY_CUSTOM, partitionKey.Strategy, "%s should use the custom partition strategy", table)
	require.Equal(t, cols, partitionKey.Columns, "%s custom key columns should be persisted", table)
}
