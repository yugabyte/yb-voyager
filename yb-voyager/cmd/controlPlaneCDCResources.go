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
	"github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
)

// Tells the control plane which replication slot and publication a live
// source export created on the source, so they can be shown and cleaned up.
// Only the source exporter of a PostgreSQL migration creates them under these
// names. Sent on a resume too, with the names the first run stored.
func reportCDCResources(role, dbType, slot, publication string) {
	if role != SOURCE_DB_EXPORTER_ROLE || dbType != POSTGRESQL {
		return
	}
	event := cp.CDCResourcesEvent{ReplicationSlot: slot, Publication: publication}
	initBaseSourceEvent(&event.BaseEvent, "CDC RESOURCES")
	controlPlane.ReportCDCResources(&event)
}
