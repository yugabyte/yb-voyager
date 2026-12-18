# Weekly charters

The scheduled weekly round takes the next charter in this list (ISO week number modulo the number of charters, counting from 1). Each fits one host with PostgreSQL and a local YugabyteDB. A release round does not use this list: its charter is the release's new features.

1. Datatypes and edge values, live migration with fall-back and fall-forward, every special value through INSERT, UPDATE and DELETE in both directions.
2. Target outage during cutover to target and during the switch from snapshot to streaming, live migration.
3. Source faults: PostgreSQL restart, a dropped replication connection, and replication slot problems during export data, live migration and changes-only.
4. Unusual identifiers: case-sensitive names, spaces, reserved words and unicode in schema, table, column and index names, through assess-migration, export, import and cutover, offline and live.
5. Partitioned tables (multi-level, default partitions) and sequences of every kind (serial, identity, owned by), changes-only and iterative cutover.
6. Large rows, many tables and foreign keys, live migration with the voyager processes killed and resumed during snapshot and streaming.
