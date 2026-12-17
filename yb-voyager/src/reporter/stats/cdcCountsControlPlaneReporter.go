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
package stats

import (
	"sync"
	"time"

	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/cp"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/tgtdb"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils/sqlname"
)

type CDCCountsReader func() (*utils.StructMap[sqlname.NameTuple, *tgtdb.EventCounter], error)

// CDCCountsControlPlaneReporter publishes every table's cumulative CDC counts every
// interval while streaming, and once more on Stop. A failed read skips that
// tick: reporting never fails the stream.
type CDCCountsControlPlaneReporter struct {
	eventType     string
	migrationUUID uuid.UUID
	read          CDCCountsReader
	publish       func([]*cp.UpdateCDCEventCountsEvent)
	stop          chan struct{}
	done          chan struct{}
	stopOnce      sync.Once
}

func StartCDCCountsControlPlaneReporter(eventType string, migrationUUID uuid.UUID, read CDCCountsReader, publish func([]*cp.UpdateCDCEventCountsEvent), interval time.Duration) *CDCCountsControlPlaneReporter {
	r := &CDCCountsControlPlaneReporter{
		eventType:     eventType,
		migrationUUID: migrationUUID,
		read:          read,
		publish:       publish,
		stop:          make(chan struct{}),
		done:          make(chan struct{}),
	}
	go r.run(interval)
	return r
}

func (r *CDCCountsControlPlaneReporter) run(interval time.Duration) {
	defer close(r.done)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-ticker.C:
			r.tick()
		}
	}
}

// Stop publishes the final totals from the caller's goroutine, after the
// ticker goroutine has exited. Nil-safe and idempotent.
func (r *CDCCountsControlPlaneReporter) Stop() {
	if r == nil {
		return
	}
	r.stopOnce.Do(func() {
		close(r.stop)
		<-r.done
		r.tick()
	})
}

func (r *CDCCountsControlPlaneReporter) tick() {
	totals, err := r.read()
	if err != nil {
		log.Warnf("reading %s CDC totals for the control plane: %v", r.eventType, err)
		return
	}
	events := r.toEvents(totals)
	if len(events) > 0 {
		r.publish(events)
	}
}

func (r *CDCCountsControlPlaneReporter) toEvents(totals *utils.StructMap[sqlname.NameTuple, *tgtdb.EventCounter]) []*cp.UpdateCDCEventCountsEvent {
	var events []*cp.UpdateCDCEventCountsEvent
	// the callback never returns an error
	_ = totals.IterKV(func(nt sqlname.NameTuple, ec *tgtdb.EventCounter) (bool, error) {
		schemaName, tableName := nt.ForKeyTableSchema()
		events = append(events, &cp.UpdateCDCEventCountsEvent{
			BaseEvent: cp.BaseEvent{
				EventType:     r.eventType,
				MigrationUUID: r.migrationUUID,
				SchemaNames:   []string{schemaName},
			},
			TableName: tableName,
			Inserts:   ec.NumInserts,
			Updates:   ec.NumUpdates,
			Deletes:   ec.NumDeletes,
		})
		return true, nil
	})
	return events
}
