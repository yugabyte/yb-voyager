package testcontainers

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"os"
	"sync"

	"github.com/samber/lo"
	log "github.com/sirupsen/logrus"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
	"github.com/yugabyte/yb-voyager/yb-voyager/versions"
)

// containerRegistry to ensure one container per database(dbtype+version) [Singleton Pattern]
// Limitation - go test spawns different process for running tests of each package, hence the containers won't be shared across packages.
var (
	containerRegistry = make(map[string]TestContainer)
	registryMutex     sync.Mutex
)

type TestContainer interface {
	// lifecycle
	Start(ctx context.Context) error
	// Stop works for pausing the container, so that it can be restarted later
	Stop(ctx context.Context) error
	Terminate(ctx context.Context)

	// connectivity and config
	GetHostPort() (string, int, error)
	GetConfig() ContainerConfig
	GetConnectionString() string
	GetConnection() (*sql.DB, error)
	GetConnectionWithDB(dbName string) (*sql.DB, error)
	GetVersion() (string, error)

	// SQL helpers
	Query(sql string, args ...interface{}) (*sql.Rows, error)
	ExecuteSqls(sqls ...string)

	QueryOnDB(dbName string, sql string, args ...interface{}) (*sql.Rows, error)
	ExecuteSqlsOnDB(dbName string, sqls ...string)

	SetConfig(config ContainerConfig)
	/*
		TODOs
			1. // Function to run sql script for a specific test case
			   SetupSqlScript(scriptName string, dbName string) error

			2. // Add Capability to run multiple versions of a dbtype parallely
	*/
}

type ContainerConfig struct {
	DBType    string
	DBVersion string
	User      string
	Password  string
	DBName    string
	Schema    string
	ForLive   bool
	// YugabyteDB Cluster-specific fields
	NodeCount         int // Number of nodes in cluster (default: 1)
	ReplicationFactor int // RF-1, RF-3, etc. (default: 1)
	// MTLS, when set, starts a dedicated container that accepts only TLS connections
	// authenticated by a client certificate.
	MTLS *MTLSConfig
}

// MTLSConfig locks a container down to TLS connections that present a client certificate
// signed by CACertPEM whose CN is the connecting role.
type MTLSConfig struct {
	CACertPEM     []byte
	ServerCertPEM []byte
	ServerKeyPEM  []byte
	// Client-side files for the container's own connections (Start's readiness check, ExecuteSqls,
	// Query, GetConnectionString): the server accepts no connection without a client certificate,
	// so the container cannot even be set up without these. The certificate's CN must be
	// ContainerConfig.User.
	RootCertPath   string
	ClientCertPath string
	ClientKeyPath  string
}

// sslQueryParams returns the URI query for the container's own connections: the client
// certificate for an mTLS container, which accepts nothing else, and plaintext for every other one.
func sslQueryParams(mtls *MTLSConfig) string {
	if mtls == nil {
		return "sslmode=disable"
	}
	return fmt.Sprintf("sslmode=verify-full&sslrootcert=%s&sslcert=%s&sslkey=%s",
		utils.EscapeConnUriQueryValue(mtls.RootCertPath),
		utils.EscapeConnUriQueryValue(mtls.ClientCertPath),
		utils.EscapeConnUriQueryValue(mtls.ClientKeyPath))
}

func withConnQuery(uri string, query string) string {
	if query == "" {
		return uri
	}
	return uri + "?" + query
}

func (config *ContainerConfig) buildContainerName(dbType string) string {
	containerName := fmt.Sprintf("%s-%s", dbType, config.DBVersion)
	// TODO: combination of live and multi node cluster is yet to be implemented in testcontainers
	if config.ForLive {
		containerName = fmt.Sprintf("%s-live-%s", dbType, config.DBVersion)
	} else if config.NodeCount > 1 {
		containerName = fmt.Sprintf("%s-cluster-%d-%s", dbType, config.NodeCount, config.DBVersion)
	}
	if config.MTLS != nil {
		// Tests with different CAs must not share a container: the second would get the first one's PKI.
		caHash := sha256.Sum256(config.MTLS.CACertPEM)
		containerName += fmt.Sprintf("-mtls-%x", caHash[:6])
	}
	return containerName
}

func (config *ContainerConfig) SetDBName(dbName string) {
	config.DBName = dbName
}

func NewTestContainer(dbType string, containerConfig *ContainerConfig) TestContainer {
	registryMutex.Lock()
	defer registryMutex.Unlock()

	// initialise containerConfig struct if nothing is provided
	if containerConfig == nil {
		containerConfig = &ContainerConfig{}
	}
	setContainerConfigDefaultsIfNotProvided(dbType, containerConfig)
	if containerConfig.MTLS != nil && dbType != POSTGRESQL && !(dbType == YUGABYTEDB && containerConfig.NodeCount <= 1) {
		panic(fmt.Sprintf("MTLS is supported only for postgresql and single-node yugabytedb containers, not %q",
			containerConfig.buildContainerName(dbType)))
	}

	// check if container is already created after fetching default configs
	containerName := containerConfig.buildContainerName(dbType)
	if container, exists := containerRegistry[containerName]; exists {
		log.Infof("container '%s' already exists in the registry", containerName)
		container.SetConfig(*containerConfig)
		return container
	}

	var testContainer TestContainer
	switch dbType {
	case POSTGRESQL, YUGABYTEDB_AMP:
		testContainer = &PostgresContainer{
			ContainerConfig: *containerConfig,
		}
	case YUGABYTEDB:
		if containerConfig.NodeCount > 1 {
			testContainer = &YugabyteDBClusterContainer{
				ContainerConfig: *containerConfig,
			}
		} else {
			testContainer = &YugabyteDBContainer{
				ContainerConfig: *containerConfig,
			}
		}
	case ORACLE:
		testContainer = &OracleContainer{
			ContainerConfig: *containerConfig,
		}
	case MYSQL:
		testContainer = &MysqlContainer{
			ContainerConfig: *containerConfig,
		}
	default:
		panic(fmt.Sprintf("unsupported db type '%q' for creating test container\n", dbType))
	}

	containerRegistry[containerName] = testContainer
	return testContainer
}

/*
Challenges in golang for running this a teardown step
1. In golang when you execute go test in the top level folder it executes all the tests one by one.
2. Where each defined package, can have its TestMain() which can control the setup and teardown steps for that package
3. There is no way to run these before/after the tests of first/last package in codebase

Potential solution: Implement a counter(total=number_of_package) based logic to execute teardown(i.e. TerminateAllContainers() in our case)
Figure out the best solution.

For now we can rely on TestContainer ryuk(the container repear), which terminates all the containers after the process exits.
But the test framework should have capability of terminating all containers at the end.
*/
func TerminateAllContainers() {
	registryMutex.Lock()
	defer registryMutex.Unlock()

	ctx := context.Background()
	for name, container := range containerRegistry {
		log.Infof("terminating the container '%s'", name)
		container.Terminate(ctx)
	}
}

func setContainerConfigDefaultsIfNotProvided(dbType string, config *ContainerConfig) {
	// TODO: discuss and decide the default DBVersion values for each dbtype

	ybVersion := os.Getenv("YB_VERSION")
	if ybVersion == "" {
		ybVersion = versions.GetLatestStableYBVersion()
	}

	pgVersion := os.Getenv("PG_VERSION")
	if pgVersion == "" {
		pgVersion = "17"
	}

	oracleVersion := os.Getenv("ORACLE_VERSION")
	if oracleVersion == "" {
		oracleVersion = "21"
	}
	mysqlVersion := os.Getenv("MYSQL_VERSION")
	if mysqlVersion == "" {
		mysqlVersion = "8.4"
	}

	config.DBType = dbType
	switch dbType {
	case POSTGRESQL:
		config.User = lo.Ternary(config.User == "", "ybvoyager", config.User)
		config.Password = lo.Ternary(config.Password == "", "passsword", config.Password)
		config.DBVersion = lo.Ternary(config.DBVersion == "", pgVersion, config.DBVersion)
		config.Schema = lo.Ternary(config.Schema == "", "public", config.Schema)
		config.DBName = lo.Ternary(config.DBName == "", "postgres", config.DBName)

	case YUGABYTEDB_AMP:
		config.User = lo.Ternary(config.User == "", "ybvoyager", config.User)
		config.Password = lo.Ternary(config.Password == "", "passsword", config.Password)
		if config.DBVersion != "" && config.DBVersion != fakeYugabyteDBAmpPGVersion {
			panic(fmt.Sprintf("the fake yugabytedb-amp container is PostgreSQL %s only, got DBVersion %q", fakeYugabyteDBAmpPGVersion, config.DBVersion))
		}
		config.DBVersion = fakeYugabyteDBAmpPGVersion
		config.Schema = lo.Ternary(config.Schema == "", "public", config.Schema)
		config.DBName = lo.Ternary(config.DBName == "", "postgres", config.DBName)

	case YUGABYTEDB:
		config.User = lo.Ternary(config.User == "", "yugabyte", config.User) // ybdb docker doesn't create specified user
		config.Password = lo.Ternary(config.Password == "", "passsword", config.Password)
		config.DBVersion = lo.Ternary(config.DBVersion == "", ybVersion, config.DBVersion)
		config.Schema = lo.Ternary(config.Schema == "", "public", config.Schema)
		config.DBName = lo.Ternary(config.DBName == "", "yugabyte", config.DBName)
		config.NodeCount = lo.Ternary(config.NodeCount == 0, 1, config.NodeCount)
		config.ReplicationFactor = lo.Ternary(config.ReplicationFactor == 0, 1, config.ReplicationFactor)

	case ORACLE:
		config.User = lo.Ternary(config.User == "", "ybvoyager", config.User)
		config.Password = lo.Ternary(config.Password == "", "passsword", config.Password)
		config.DBVersion = lo.Ternary(config.DBVersion == "", oracleVersion, config.DBVersion)
		config.Schema = lo.Ternary(config.Schema == "", "YBVOYAGER", config.Schema)
		config.DBName = lo.Ternary(config.DBName == "", "DMS", config.DBName)

	case MYSQL:
		config.User = lo.Ternary(config.User == "", "ybvoyager", config.User)
		config.Password = lo.Ternary(config.Password == "", "passsword", config.Password)
		config.DBVersion = lo.Ternary(config.DBVersion == "", mysqlVersion, config.DBVersion)
		config.DBName = lo.Ternary(config.DBName == "", "dms", config.DBName)

	default:
		panic(fmt.Sprintf("unsupported db type '%q' for creating test container\n", dbType))
	}
}
