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
package srcdb

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pglogrepl"
	"github.com/samber/lo"
	log "github.com/sirupsen/logrus"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils/sqlname"
)

// MAX_SUPPORTED_AMP_PG_VERSION is the PostgreSQL major version of YugabyteDB AMP's compute, which is
// higher than what voyager supports for a plain PostgreSQL source.
const MAX_SUPPORTED_AMP_PG_VERSION = "19"

// YugabyteDBAmp is YugabyteDB AMP read as a source by `export data from target` in the fall-back
// workflow. AMP speaks PostgreSQL logical replication, so it reuses the PostgreSQL driver and is
// streamed by the Debezium PostgreSQL connector (pgoutput).
type YugabyteDBAmp struct {
	*PostgreSQL
}

var _ LogicalReplicationSlotManager = (*YugabyteDBAmp)(nil)

func newYugabyteDBAmp(s *Source) *YugabyteDBAmp {
	return &YugabyteDBAmp{PostgreSQL: newPostgreSQL(s)}
}

func (amp *YugabyteDBAmp) CheckSourceDBVersion(exportType string) error {
	return checkPGVersionInSupportedRange(amp.GetVersion(), exportType, MAX_SUPPORTED_AMP_PG_VERSION)
}

func (amp *YugabyteDBAmp) CreateOrGetReplicationSlotAndPublication(replicationSlotName string, publicationName string, tableList []sqlname.NameTuple) error {
	var publicationExists bool
	err := amp.db.QueryRow("SELECT EXISTS (SELECT 1 FROM pg_publication WHERE pubname = $1)", publicationName).Scan(&publicationExists)
	if err != nil {
		return fmt.Errorf("check if publication %s exists: %w", publicationName, err)
	}
	if publicationExists {
		log.Infof("publication %s already exists, skipping creation", publicationName)
	} else {
		tableListQuoted := lo.Map(tableList, func(table sqlname.NameTuple, _ int) string {
			return table.ForUserQuery()
		})
		stmt := fmt.Sprintf("CREATE PUBLICATION %s FOR TABLE %s", publicationName, strings.Join(tableListQuoted, ","))
		_, err = amp.db.Exec(stmt)
		if err != nil {
			return fmt.Errorf("create publication with stmt %s: %w", stmt, err)
		}
		log.Infof("created publication with stmt %s", stmt)
	}

	slotExists, err := amp.replicationSlotExists(replicationSlotName)
	if err != nil {
		return err
	}
	if slotExists {
		log.Infof("replication slot %s already exists, skipping creation", replicationSlotName)
		return nil
	}
	replicationConn, err := amp.GetReplicationConnection()
	if err != nil {
		return fmt.Errorf("create replication connection: %w", err)
	}
	defer func() {
		err := replicationConn.Close(context.Background())
		if err != nil {
			log.Errorf("close replication connection: %v", err)
		}
	}()
	log.Infof("creating replication slot %s", replicationSlotName)
	_, err = pglogrepl.CreateReplicationSlot(context.Background(), replicationConn, replicationSlotName, "pgoutput",
		pglogrepl.CreateReplicationSlotOptions{Mode: pglogrepl.LogicalReplication})
	if err != nil {
		return fmt.Errorf("create replication slot %s: %w", replicationSlotName, err)
	}
	return nil
}

func (amp *YugabyteDBAmp) DropReplicationSlotAndPublication(replicationSlotName string, publicationName string) error {
	if replicationSlotName != "" {
		log.Infof("dropping replication slot %s if it exists", replicationSlotName)
		_, err := amp.db.Exec("SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = $1", replicationSlotName)
		if err != nil {
			return fmt.Errorf("drop replication slot %s: %w", replicationSlotName, err)
		}
	}
	if publicationName != "" {
		err := amp.DropPublication(publicationName)
		if err != nil {
			return err
		}
	}
	return nil
}

func (amp *YugabyteDBAmp) replicationSlotExists(replicationSlotName string) (bool, error) {
	var exists bool
	err := amp.db.QueryRow("SELECT EXISTS (SELECT 1 FROM pg_replication_slots WHERE slot_name = $1)", replicationSlotName).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check if replication slot %s exists: %w", replicationSlotName, err)
	}
	return exists, nil
}
