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
	"path/filepath"
	"strings"

	"github.com/fatih/color"
	goerrors "github.com/go-errors/errors"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	"golang.org/x/exp/slices"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/callhome"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/constants"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/errs"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/srcdb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/tgtdb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils/sqlname"
)

var importSchemaCmd = &cobra.Command{
	Use: "schema",
	Short: "Import schema into the target YugabyteDB database\n" +
		"For more details and examples, visit https://docs.yugabyte.com/preview/yugabyte-voyager/reference/schema-migration/import-schema/",

	PreRun: func(cmd *cobra.Command, args []string) {
		if !schemaIsExported() {
			utils.ErrExit("Error schema is not exported yet.")
		}
		if tconf.TargetDBType == "" {
			tconf.TargetDBType = YUGABYTEDB
		}
		if importerRole == "" {
			importerRole = TARGET_DB_IMPORTER_ROLE
		}
		validateTargetDBTypeFlag()

		err := retrieveMigrationUUID()
		if err != nil {
			utils.ErrExit("failed to get migration UUID: %w", err)
		}
		sourceDBType = GetSourceDBTypeFromMSR()
		err = validateImportFlags(cmd, TARGET_DB_IMPORTER_ROLE)
		if err != nil {
			utils.ErrExit("Error validating import flags: %s", err.Error())
		}
	},

	Run: func(cmd *cobra.Command, args []string) {
		tconf.ImportMode = true
		err := importSchema()
		if err != nil {
			utils.ErrExit("%w", err)
		}
		packAndSendImportSchemaPayload(COMPLETE, nil)
	},
}

func init() {
	importCmd.AddCommand(importSchemaCmd)
	registerCommonGlobalFlags(importSchemaCmd)
	registerCommonImportFlags(importSchemaCmd)
	registerTargetDBConnFlags(importSchemaCmd)
	registerTargetDBTypeFlag(importSchemaCmd)
	registerImportSchemaFlags(importSchemaCmd)
}

const ANALYZE_REPORT_SUGGESTION_MSG = "Review the schema analysis report (%s) for any incompatibilities or recommendations that must be resolved before proceeding with schema import. Addressing these will help ensure a successful schema import."

var flagPostSnapshotImport utils.BoolStr
var importObjectsInStraightOrder utils.BoolStr
var flagRefreshMViews utils.BoolStr
var invalidTargetIndexesCache map[string]bool

func importSchema() error {

	//No requirement as such for namereg for this command as its already doing the schema name creation
	// so can't lookup before that so not any real use of namereg
	tconf.Schemas = sqlname.ParseIdentifiersFromString(tconf.TargetDBType, tconf.SchemaConfig, ",")

	if callhome.SendDiagnostics || getControlPlaneType() == YUGABYTED || getControlPlaneType() == YUGABYTEDB_CONTROL_PLANE {
		tconfSchemas := tconf.Schemas
		// setting the tconf schema to public here for initalisation to handle cases where non-public target schema
		// is not created as it will be created with `createTargetSchemas` func, so not a problem in using public as it will be
		// available always and this is just for initialisation of tdb and marking it nil again back.
		tconf.Schemas = []sqlname.Identifier{sqlname.NewIdentifier(constants.YUGABYTEDB, "public")}
		tdb = tgtdb.NewTargetDB(&tconf)
		err := tdb.Init()
		if err != nil {
			return fmt.Errorf("Failed to initialize the target DB during import schema: %w", err)
		}
		targetDBDetails = tdb.GetCallhomeTargetDBInfo()
		//Marking tdb as nil back to not allow others to use it as this is just dummy initialisation of tdb
		//with public schema so Reintialise tdb if required with proper configs when it is available.
		tdb.Finalize()
		tdb = nil
		tconf.Schemas = tconfSchemas
	}

	if tconf.RunGuardrailsChecks {
		// Check import schema permissions
		missingPermissions, err := getMissingImportSchemaPermissions()
		if err != nil {
			return fmt.Errorf("Failed to get missing import schema permissions: %w", err)
		}
		if len(missingPermissions) > 0 {
			output := strings.Join(missingPermissions, "\n")
			utils.PrintAndLog(output)

			link := "https://docs.yugabyte.com/preview/yugabyte-voyager/migrate/migrate-steps/#prepare-the-target-database"
			fmt.Println("\nCheck the documentation to prepare the database for migration:", color.BlueString(link))

			// Prompt user to continue if missing permissions
			if !utils.AskPrompt("Do you want to continue anyway") {
				return goerrors.Errorf("Grant the required permissions and try again.")
			}
		} else {
			log.Info("The target database has the required permissions for importing schema.")
		}
	}

	sendImportOrFinalizeSchemaStartedEvent()

	conn, err := pgx.Connect(context.Background(), tconf.GetConnectionUri())
	if err != nil {
		return fmt.Errorf("failed to connect to target database: %w", err)
	}
	defer conn.Close(context.Background())
	var importTargetDBVersion string
	query := "SELECT setting FROM pg_settings WHERE name = 'server_version'"
	err = conn.QueryRow(context.Background(), query).Scan(&importTargetDBVersion)
	if err != nil {
		return fmt.Errorf("failed to get target db version: %w", err)
	}
	if tconf.TargetDBType == YUGABYTEDB_AMP {
		// yb-amp is a PostgreSQL-compatible compute; version() reports "PostgreSQL 17.x".
		utils.PrintAndLogf("Target (yugabytedb-amp) version: %s\n", importTargetDBVersion)
	} else {
		utils.PrintAndLogf("YugabyteDB version: %s\n", importTargetDBVersion)
	}

	if err := promptIfColocatedTablesInNonColocatedDB(conn); err != nil {
		log.Warnf("failed to prompt for colocated tables in non-colocated DB: %v", err)
	}

	if !flagPostSnapshotImport {
		filePath := filepath.Join(exportDir, "schema", "uncategorized.sql")
		if utils.FileOrFolderExists(filePath) {
			color.Red("\nIMPORTANT NOTE: Please, review and manually import the DDL statements from the %q\n", filePath)
		}

		createTargetSchemas(conn)
		installOrafceIfRequired(conn)
	}

	reportPath, reportErr := generateAnalyzeReport(importTargetDBVersion)
	if reportErr != nil {
		log.Errorf("Error generating analyze report: %v", reportErr)
	}
	importSchemaErrorSuggestions := []string{
		CONTINUE_ON_ERROR_IGNORE_EXIST_MSG,
	}
	if reportPath != "" {
		importSchemaErrorSuggestions = append([]string{fmt.Sprintf(ANALYZE_REPORT_SUGGESTION_MSG, reportPath)}, importSchemaErrorSuggestions...)
	}
	suggestionStr := color.YellowString("\n\n%s\n", strings.Join(importSchemaErrorSuggestions, "\n"))

	var objectList []string
	var execDDLError errs.ExecuteDDLError

	// Pre data load.
	// This list also has defined the order to create object type in target YugabyteDB.
	// if post snapshot import, no objects should be imported.
	if !flagPostSnapshotImport {
		objectList = utils.GetSchemaObjectList(sourceDBType)
		if len(objectList) == 0 {
			return goerrors.Errorf("No schema objects to import! Must import at least 1 of the supported schema object types: %v", utils.GetSchemaObjectList(sourceDBType))
		}

		objectList = applySchemaObjectFilterFlags(objectList)
		log.Infof("list of schema objects to import: %v", objectList)
		// Import some statements only after importing everything else
		isSkipStatement := func(objType, stmt string) bool {
			stmt = strings.ToUpper(strings.TrimSpace(stmt))
			switch objType {
			case "SEQUENCE":
				// ALTER TABLE table_name ALTER COLUMN column_name ... ('sequence_name');
				// ALTER SEQUENCE sequence_name OWNED BY table_name.column_name;
				return strings.HasPrefix(stmt, "ALTER TABLE") || strings.HasPrefix(stmt, "ALTER SEQUENCE")
			case "TABLE":
				// skips the ALTER TABLE table_name ADD CONSTRAINT constraint_name FOREIGN KEY (column_name) REFERENCES another_table_name(another_column_name);
				return strings.Contains(stmt, "ALTER TABLE") && strings.Contains(stmt, "FOREIGN KEY")
			case "UNIQUE INDEX":
				// skips all the INDEX DDLs, Except CREATE UNIQUE INDEX index_name ON table ... (column_name);
				return !strings.Contains(stmt, objType)
			case "INDEX":
				// skips all the CREATE UNIQUE INDEX index_name ON table ... (column_name);
				return strings.Contains(stmt, "UNIQUE INDEX")
			}
			return false
		}
		skipFn := isSkipStatement

		err = importSchemaInternal(exportDir, objectList, skipFn)
		if err != nil {
			if errors.As(err, &execDDLError) {
				//Add the analysis report message to the error suggestion first in the order and then append the existing suggestions
				// to the error suggestions.
				err = fmt.Errorf("%w\n %s", err, suggestionStr)
			}
			return fmt.Errorf("failed to import schema for various objects: %w", err)
		}

		// Import the skipped ALTER TABLE statements from sequence.sql and table.sql if it exists
		skipFn = func(objType, stmt string) bool {
			return !isSkipStatement(objType, stmt)
		}
		if slices.Contains(objectList, "SEQUENCE") {
			err = importSchemaInternal(exportDir, []string{"SEQUENCE"}, skipFn)
			if err != nil {
				if errors.As(err, &execDDLError) {
					err = fmt.Errorf("%w\n %s", err, suggestionStr)
				}
				return fmt.Errorf("failed to import schema for SEQUENCEs: %w", err)
			}
		}
		if slices.Contains(objectList, "TABLE") {
			err = importSchemaInternal(exportDir, []string{"TABLE"}, skipFn)
			if err != nil {
				if errors.As(err, &execDDLError) {
					err = fmt.Errorf("%w\n %s", err, suggestionStr)
				}
				return fmt.Errorf("failed to import schema for TABLEs: %w", err)
			}
		}

		importDeferredStatements()
		log.Info("Schema import is complete.")
		dumpStatements(reportPath, finalFailedSqlStmts, filepath.Join(exportDir, "schema", "failed.sql"))
	}

	if flagPostSnapshotImport {
		err = importSchemaInternal(exportDir, []string{"TABLE"}, nil)
		if err != nil {
			if errors.As(err, &execDDLError) {
				err = fmt.Errorf("%w\n %s", err, suggestionStr)
			}
			return fmt.Errorf("failed to import schema for TABLEs: %w", err)
		}
		if flagRefreshMViews {
			refreshMViews(conn)
		}
	} else {
		utils.PrintAndLogf("\nNOTE: Materialized Views are not populated by default. To populate them, pass --refresh-mviews while executing `finalize-schema-post-data-import`.")
	}

	sendImportOrFinalizeSchemaCompletedEvent()

	return nil
}

func getMissingImportSchemaPermissions() ([]string, error) {
	var missingPermissions []string

	// Check if the user has superuser privileges
	isSuperUser, err := tgtdb.IsCurrentUserSuperUser(&tconf)
	if err != nil {
		return nil, fmt.Errorf("failed to check if the current user has superuser privileges: %w", err)
	}

	if !isSuperUser {
		msg := fmt.Sprintf("The current user %q does not have superuser privileges", tconf.User)
		missingPermissions = append(missingPermissions, msg)
	}

	return missingPermissions, nil
}

func packAndSendImportSchemaPayload(status string, errMsg error) {
	if !shouldSendCallhome() {
		return
	}
	//Basic details in the payload
	payload := createCallhomePayload(migrationUUID)
	payload.MigrationPhase = IMPORT_SCHEMA_PHASE
	payload.Status = status
	payload.TargetDBDetails = callhome.MarshalledJsonString(targetDBDetails)

	//Handling the error cases in import schema with/without continue-on-error
	var errorsList []string
	//e.g for finalFailedSqlStmts - [`/*\nERROR: changing primary key of a partitioned table is not yet implemented (SQLSTATE XX000)*/\n
	//	ALTER TABLE ONLY public.customers\n ADD CONSTRAINT customers_pkey PRIMARY KEY (id, statuses, arr);`]
	for _, stmt := range finalFailedSqlStmts {
		//parts - ["/*\nERROR: changing primary key of a partitioned table is not yet implemented (SQLSTATE XX000)" "ALTER TABLE ONLY public.customers\n ADD CONSTRAINT customers_pkey PRIMARY KEY (id, statuses, arr);"]
		parts := strings.Split(stmt, "*/\n")
		errorsList = append(errorsList, strings.Trim(parts[0], "/*\n")) //trimming the prefix of `/*\n` from parts[0] (the error msg)
	}

	if len(errorsList) > 0 && status != EXIT {
		payload.Status = COMPLETE_WITH_ERRORS
	}

	//import-schema specific payload details
	importSchemaPayload := callhome.ImportSchemaPhasePayload{
		ContinueOnError:    bool(tconf.ContinueOnError),
		EnableOrafce:       bool(enableOrafce),
		IgnoreExist:        bool(tconf.IgnoreIfExists),
		RefreshMviews:      bool(flagRefreshMViews),
		ErrorCount:         len(errorsList),
		PostSnapshotImport: bool(flagPostSnapshotImport),
		StartClean:         bool(startClean),
		Error:              callhome.SanitizeErrorMsg(errMsg, anonymizer),
		ControlPlaneType:   getControlPlaneType(),
	}

	payload.PhasePayload = callhome.MarshalledJsonString(importSchemaPayload)

	err := callhome.SendPayload(&payload)
	if err == nil && (status == COMPLETE || status == ERROR) {
		callHomeErrorOrCompletePayloadSent = true
	}
}

func isYBDatabaseIsColocated(conn *pgx.Conn) bool {
	var isColocated bool
	query := "SELECT yb_is_database_colocated();"
	err := conn.QueryRow(context.Background(), query).Scan(&isColocated)
	if err != nil {
		utils.ErrExit("failed to check if Target DB  is colocated or not: %q: %w", tconf.DBName, err)
	}
	log.Infof("target DB '%s' colocoated='%t'", tconf.DBName, isColocated)
	return isColocated
}

func assessmentRecommendedColocatedTables() (bool, error) {
	reportPath := GetJsonAssessmentReportPath()
	if !utils.FileOrFolderExists(reportPath) {
		return false, goerrors.Errorf("assessment report not found at %s", reportPath)
	}
	report, err := ParseJSONToAssessmentReport(reportPath)
	if err != nil {
		return false, fmt.Errorf("failed to parse assessment report: %w", err)
	}
	colocatedTables, err := report.GetColocatedTablesRecommendation()
	if err != nil {
		return false, fmt.Errorf("failed to get colocated tables recommendation: %w", err)
	}
	if colocatedTables == nil {
		return false, nil
	}
	return len(colocatedTables) > 0, nil
}

func promptIfColocatedTablesInNonColocatedDB(conn *pgx.Conn) error {
	// Colocation is a YugabyteDB-only concept; the underlying check runs
	// yb_is_database_colocated(), a YB-only function absent on non-YB targets
	// like yb-amp's PG17 compute (it would fatally ErrExit). Only run it for a
	// real YugabyteDB target.
	if tconf.TargetDBType != YUGABYTEDB {
		return nil
	}
	migrationAssessmentDoneAndApplied, err := MigrationAssessmentDoneAndApplied()
	if err != nil {
		return fmt.Errorf("failed to check if the migration assessment is completed and applied recommendations on schema in export schema: %w", err)
	}
	if !migrationAssessmentDoneAndApplied {
		return nil
	}
	if isYBDatabaseIsColocated(conn) {
		return nil
	}
	hasColocatedTables, err := assessmentRecommendedColocatedTables()
	if err != nil {
		return fmt.Errorf("failed to check assessment recommended colocated tables: %w", err)
	}
	if !hasColocatedTables {
		return nil
	}
	if !utils.AskPrompt(fmt.Sprintf("\nWarning: Target DB '%s' is a non-colocated database. "+
		"The migration assessment has recommended colocated tables, which require a colocated database.\n", tconf.DBName),
		"Do you still want to continue without colocation") {
		utils.ErrExit("Exiting...")
	}
	return nil
}

func dumpStatements(reportPath string, stmts []string, filePath string) {
	if len(stmts) == 0 {
		if flagPostSnapshotImport {
			// nothing
		} else if utils.FileOrFolderExists(filePath) {
			err := os.Remove(filePath)
			if err != nil {
				utils.ErrExit("remove file: %w", err)
			}
		}
		log.Infof("no failed sql statements to dump")
		return
	}

	var fileMode int
	if flagPostSnapshotImport {
		fileMode = os.O_WRONLY | os.O_CREATE | os.O_APPEND
	} else {
		fileMode = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}
	file, err := os.OpenFile(filePath, fileMode, 0644)
	if err != nil {
		utils.ErrExit("open file: %w", err)
	}

	for i := 0; i < len(stmts); i++ {
		_, err = file.WriteString(stmts[i] + "\n\n")
		if err != nil {
			utils.ErrExit("failed writing in file: %s: %w", filePath, err)
		}
	}

	msg := fmt.Sprintf("\nSQL statements failed during migration are present in %q file\n", filePath)
	color.Red(msg)
	log.Info(msg)

	//if there is failed sql statements, print analyze report
	if reportPath != "" {
		color.Yellow("\n%s", fmt.Sprintf(ANALYZE_REPORT_SUGGESTION_MSG, reportPath))
	}
}

// installs Orafce extension in target YugabyteDB.
func installOrafceIfRequired(conn *pgx.Conn) {
	if sourceDBType != ORACLE || !enableOrafce {
		return
	}

	utils.PrintAndLogf("Installing Orafce extension in target YugabyteDB")
	_, err := conn.Exec(context.Background(), "CREATE EXTENSION IF NOT EXISTS orafce")
	if err != nil {
		utils.ErrExit("failed to install Orafce extension: %w", err)
	}
}

func refreshMViews(conn *pgx.Conn) {
	utils.PrintAndLogf("\nRefreshing Materialized Views..\n\n")
	var mViewNames []string
	mViewsSqlInfoArr := getDDLStmts("MVIEW")
	for _, eachMviewSql := range mViewsSqlInfoArr {
		if strings.Contains(strings.ToUpper(eachMviewSql.stmt), "CREATE MATERIALIZED VIEW") {
			mViewNames = append(mViewNames, eachMviewSql.objName)
		}
	}
	log.Infof("List of Mviews Imported to refresh - %v", mViewNames)
	for _, mViewName := range mViewNames {
		query := fmt.Sprintf("REFRESH MATERIALIZED VIEW %s", mViewName)
		_, err := conn.Exec(context.Background(), query)
		if err != nil && !strings.Contains(strings.ToLower(err.Error()), "has not been populated") {
			utils.ErrExit("error in refreshing the materialized view: %s: %w", mViewName, err)
		}
	}
	log.Infof("Checking if mviews are refreshed or not - %v", mViewNames)
	var mviewsNotRefreshed []string
	for _, mViewName := range mViewNames {
		query := fmt.Sprintf("SELECT * from %s LIMIT 1;", mViewName)
		rows, err := conn.Query(context.Background(), query)
		if err != nil {
			utils.ErrExit("error in checking whether mview  is refreshed or not: %q: %w", mViewName, err)
		}
		if !rows.Next() {
			mviewsNotRefreshed = append(mviewsNotRefreshed, mViewName)
		}
		rows.Close()
	}
	if len(mviewsNotRefreshed) > 0 {
		utils.PrintAndLogf("\nNOTE: Following Materialized Views might not be refreshed - %v, Please verify and refresh them manually if required!", mviewsNotRefreshed)
	}
}

func getDDLStmts(objType string) []sqlInfo {
	var sqlInfoArr []sqlInfo
	schemaDir := filepath.Join(exportDir, "schema")
	importMViewFilePath := utils.GetObjectFilePath(schemaDir, objType)
	if utils.FileOrFolderExists(importMViewFilePath) {
		sqlInfoArr = parseSqlFileForObjectType(importMViewFilePath, objType)
	}
	return sqlInfoArr
}

func createTargetSchemas(conn *pgx.Conn) {
	var targetSchemas []sqlname.Identifier

	schemaAnalysisReport := analyzeSchemaInternal(
		&srcdb.Source{
			DBType: sourceDBType,
		}, false, false)

	switch sourceDBType {
	case "postgresql": // in case of postgreSQL as source, there can be multiple schemas present in a database
		source = srcdb.Source{DBType: sourceDBType}
		schemaNames := utils.GetObjectNameListFromReport(schemaAnalysisReport, "SCHEMA")
		targetSchemas = sqlname.ParseIdentifiersFromStrings(constants.YUGABYTEDB, schemaNames)
	case "oracle": // ORACLE PACKAGEs are exported as SCHEMAs
		source = srcdb.Source{DBType: sourceDBType}
		targetSchemas = append(targetSchemas, tconf.Schemas...)
		packages := utils.GetObjectNameListFromReport(schemaAnalysisReport, "PACKAGE")
		targetSchemas = append(targetSchemas, sqlname.ParseIdentifiersFromStrings(constants.YUGABYTEDB, packages)...)
	case "mysql":
		source = srcdb.Source{DBType: sourceDBType}
		targetSchemas = append(targetSchemas, tconf.Schemas...)

	}

	// Pre-build the `SET search_path = …` that executeSqlFile will append to
	// sessionVariables for FUNCTION/PROCEDURE files only. Populated once here
	// so the consumer doesn't need to re-derive the list from analysis state.
	if len(targetSchemas) > 0 {
		setStmt := fmt.Sprintf("SET search_path = %s", sqlname.JoinIdentifiersMinQuoted(targetSchemas, ", "))
		importTargetSearchPathStmt = sqlInfo{stmt: setStmt, formattedStmt: setStmt}
	}

	utils.PrintAndLogf("schemas to be present in target database %q: %v\n", tconf.DBName, sqlname.JoinIdentifiersMinQuoted(targetSchemas, ", "))
	for _, targetSchema := range targetSchemas {
		//check if target schema exists or not
		schemaExists := checkIfTargetSchemaExists(conn, targetSchema)
		dropSchemaQuery := fmt.Sprintf("DROP SCHEMA %s CASCADE", targetSchema.MinQuoted)

		if schemaExists {
			if startClean {
				promptMsg := fmt.Sprintf("do you really want to drop the '%s' schema", targetSchema.MinQuoted)
				if !utils.AskPrompt(promptMsg) {
					continue
				}

				utils.PrintAndLogf("dropping schema '%s' in target database", targetSchema.MinQuoted)
				_, err := conn.Exec(context.Background(), dropSchemaQuery)
				if err != nil {
					utils.ErrExit("Failed to drop schema: %q: %w", targetSchema, err)
				}
			} else {
				utils.PrintAndLogf("schema '%s' already present in target database, continuing with it..\n", targetSchema.MinQuoted)
			}
		}
	}

	if sourceDBType != POSTGRESQL { // with the new schema list flag, pg_dump takes care of all schema creation DDLs
		for _, targetSchema := range targetSchemas {
			schemaExists := checkIfTargetSchemaExists(conn, targetSchema)
			createSchemaQuery := fmt.Sprintf("CREATE SCHEMA %s", targetSchema.MinQuoted)
			/* --target-db-schema(or target.Schema) flag valid for Oracle & MySQL
			only create target.Schema, other required schemas are created via .sql files */
			if !schemaExists {
				utils.PrintAndLogf("creating schema '%s' in target database...", targetSchema.MinQuoted)
				_, err := conn.Exec(context.Background(), createSchemaQuery)
				if err != nil {
					utils.ErrExit("Failed to create schema in the target DB: %q: %w", targetSchema, err)
				}
			}

			if targetSchema.MinQuoted == YUGABYTEDB_DEFAULT_SCHEMA &&
				!utils.AskPrompt("do you really want to import into 'public' schema") {
				utils.ErrExit("User selected not to import in the `public` schema. Exiting.")
			}
		}
	}
}

func checkIfTargetSchemaExists(conn *pgx.Conn, targetSchema sqlname.Identifier) bool {
	checkSchemaExistQuery := fmt.Sprintf("select nspname from pg_namespace n where n.nspname = '%s'", targetSchema.Unquoted)

	var fetchedSchema string
	err := conn.QueryRow(context.Background(), checkSchemaExistQuery).Scan(&fetchedSchema)
	log.Infof("check if schema %q exists: fetchedSchema: %q, err: %s", targetSchema, fetchedSchema, err)
	if err != nil && (strings.Contains(err.Error(), "no rows in result set") && fetchedSchema == "") {
		return false
	} else if err != nil {
		utils.ErrExit("Failed to check if schema exists: %q: %w", targetSchema, err)
	}

	return fetchedSchema == targetSchema.Unquoted
}

func missingRequiredSchemaObject(err error) bool {
	return strings.Contains(err.Error(), "does not exist")
}

// PL/pgSQL %TYPE / %ROWTYPE resolution failure under empty or missing
// search_path surfaces as SQLSTATE 42601 with `invalid type name "X%TYPE"`
func isPercentTypeResolutionError(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42601" {
		return false
	}
	text := pgErr.Message + " " + pgErr.Where
	return strings.Contains(text, "invalid type name") &&
		(strings.Contains(text, "%TYPE") || strings.Contains(text, "%ROWTYPE"))
}

func isAlreadyExists(errString string) bool {
	alreadyExistsErrors := []string{"already exists",
		"multiple primary keys",
		"already a partition"}
	for _, subStr := range alreadyExistsErrors {
		if strings.Contains(errString, subStr) {
			return true
		}
	}
	return false
}

func sendImportOrFinalizeSchemaStartedEvent() {
	if flagPostSnapshotImport {
		event := cp.FinalizeSchemaStartedEvent{}
		initBaseTargetEvent(&event.BaseEvent, cp.EVENT_TYPE_FINALIZE_SCHEMA)
		controlPlane.FinalizeSchemaStarted(&event)
		return
	}
	event := cp.ImportSchemaStartedEvent{}
	initBaseTargetEvent(&event.BaseEvent, cp.EVENT_TYPE_IMPORT_SCHEMA)
	controlPlane.ImportSchemaStarted(&event)
}

func sendImportOrFinalizeSchemaCompletedEvent() {
	if flagPostSnapshotImport {
		event := cp.FinalizeSchemaCompletedEvent{}
		initBaseTargetEvent(&event.BaseEvent, cp.EVENT_TYPE_FINALIZE_SCHEMA)
		controlPlane.FinalizeSchemaCompleted(&event)
		return
	}
	event := cp.ImportSchemaCompletedEvent{}
	initBaseTargetEvent(&event.BaseEvent, cp.EVENT_TYPE_IMPORT_SCHEMA)
	controlPlane.ImportSchemaCompleted(&event)
}

func MigrationAssessmentDoneAndApplied() (bool, error) {
	msr, err := metaDB.GetMigrationStatusRecord()
	if err != nil {
		return false, fmt.Errorf("failed to get migration status record for targetDB colocation check: %w", err)
	}

	return (msr.MigrationAssessmentDone && msr.AssessmentRecommendationsApplied), nil
}
