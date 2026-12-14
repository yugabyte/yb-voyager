//go:build unit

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
package dbzm

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestConnectorDirName(t *testing.T) {
	tests := []struct {
		name               string
		exporterRole       string
		sourceDBType       string
		useYBgRPCConnector bool
		expected           string
	}{
		{"source exporter, postgresql", "source_db_exporter", "postgresql", false, "pg-connector"},
		{"fall-back from yugabytedb, logical connector", TARGET_DB_EXPORTER_FB_ROLE, "yugabytedb", false, "yb-connector"},
		{"fall-forward from yugabytedb, logical connector", TARGET_DB_EXPORTER_FF_ROLE, "yugabytedb", false, "yb-connector"},
		{"fall-back from yugabytedb, gRPC connector", TARGET_DB_EXPORTER_FB_ROLE, "yugabytedb", true, "yb-grpc-connector"},
		{"fall-back from yugabytedb-amp", TARGET_DB_EXPORTER_FB_ROLE, "yugabytedb-amp", false, "pg-connector"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, connectorDirName(tt.exporterRole, tt.sourceDBType, tt.useYBgRPCConnector))
		})
	}
}

func TestConfigStringForYugabyteDBAmpTargetExporter(t *testing.T) {
	config := &Config{
		SourceDBType:        "yugabytedb-amp",
		ExporterRole:        TARGET_DB_EXPORTER_FB_ROLE,
		ExportDir:           t.TempDir(),
		Host:                "amp-host",
		Port:                5432,
		Username:            "amp_user",
		DatabaseName:        "appdb",
		SchemaNames:         "public|Sales",
		TableList:           []string{`public.orders`, `Sales.Items`},
		SnapshotMode:        "never",
		SSLMode:             "require",
		ReplicationSlotName: "voyager_slot",
		PublicationName:     "voyager_dbz_publication",
		TransactionOrdering: true,
	}

	conf := config.String()

	assert.Contains(t, conf, "\ndebezium.source.connector.class=io.debezium.connector.postgresql.PostgresConnector\n")
	assert.Contains(t, conf, "\ndebezium.source.table.include.list=public.orders,Sales.Items\n")
	assert.Contains(t, conf, "\ndebezium.source.schema.include.list=public,Sales\n")
	assert.Contains(t, conf, "\ndebezium.source.plugin.name=pgoutput\n")
	assert.Contains(t, conf, "\ndebezium.source.snapshot.mode=never\n")
	assert.Contains(t, conf, "\ndebezium.source.slot.name=voyager_slot")
	assert.Contains(t, conf, "\ndebezium.source.publication.name=voyager_dbz_publication\n")
	assert.Contains(t, conf, "\ndebezium.source.database.sslmode=require\n")
	assert.Contains(t, conf, "\ndebezium.sink.ybexporter.exporter.role=target_db_exporter_fb\n")
	// transaction ordering is a YugabyteDB connector setting; the PostgreSQL connector streams in commit order
	assert.NotContains(t, conf, "transaction.ordering")
	assert.NotContains(t, conf, "YugabyteDBConnector")
}
