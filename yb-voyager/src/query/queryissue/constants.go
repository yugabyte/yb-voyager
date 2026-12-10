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

package queryissue

import "github.com/yugabyte/yb-voyager/yb-voyager/src/query/queryparser"

// Types
const (
	STORED_GENERATED_COLUMNS                 = "STORED_GENERATED_COLUMNS"
	UNLOGGED_TABLES                          = "UNLOGGED_TABLES"
	UNSUPPORTED_GIST_INDEX_METHOD            = "UNSUPPORTED_GIST_INDEX_METHOD"
	UNSUPPORTED_BRIN_INDEX_METHOD            = "UNSUPPORTED_BRIN_INDEX_METHOD"
	UNSUPPORTED_SPGIST_INDEX_METHOD          = "UNSUPPORTED_SPGIST_INDEX_METHOD"
	UNSUPPORTED_IVFFLAT_INDEX_METHOD         = "UNSUPPORTED_IVFFLAT_INDEX_METHOD"
	HNSW_INDEX_UNSUPPORTED_OPERATOR_CLASS    = "HNSW_INDEX_UNSUPPORTED_OPERATOR_CLASS"
	HNSW_INDEX_OPTION_OUT_OF_RANGE           = "HNSW_INDEX_OPTION_OUT_OF_RANGE"
	PARTIAL_VECTOR_INDEX                     = "PARTIAL_VECTOR_INDEX"
	STORAGE_PARAMETERS                       = "STORAGE_PARAMETERS"
	ALTER_TABLE_SET_COLUMN_ATTRIBUTE         = "ALTER_TABLE_SET_COLUMN_ATTRIBUTE"
	ALTER_TABLE_CLUSTER_ON                   = "ALTER_TABLE_CLUSTER_ON"
	ALTER_TABLE_DISABLE_RULE                 = "ALTER_TABLE_DISABLE_RULE"
	EXCLUSION_CONSTRAINTS                    = "EXCLUSION_CONSTRAINTS"
	DEFERRABLE_CONSTRAINTS                   = "DEFERRABLE_CONSTRAINTS"
	MULTI_COLUMN_GIN_INDEX                   = "MULTI_COLUMN_GIN_INDEX"
	ORDERED_GIN_INDEX                        = "ORDERED_GIN_INDEX"
	POLICY_WITH_ROLES                        = "POLICY_WITH_ROLES"
	CONSTRAINT_TRIGGER                       = "CONSTRAINT_TRIGGER"
	REFERENCING_CLAUSE_IN_TRIGGER            = "REFERENCING_CLAUSE_IN_TRIGGER"
	BEFORE_ROW_TRIGGER_ON_PARTITIONED_TABLE  = "BEFORE_ROW_TRIGGER_ON_PARTITIONED_TABLE"
	ALTER_TABLE_ADD_PK_ON_PARTITIONED_TABLE  = "ALTER_TABLE_ADD_PK_ON_PARTITIONED_TABLE"
	EXPRESSION_PARTITION_WITH_PK_UK          = "EXPRESSION_PARTITION_WITH_PK_UK"
	MULTI_COLUMN_LIST_PARTITION              = "MULTI_COLUMN_LIST_PARTITION"
	INSUFFICIENT_COLUMNS_IN_PK_FOR_PARTITION = "INSUFFICIENT_COLUMNS_IN_PK_FOR_PARTITION"
	MISSING_FOREIGN_KEY_INDEX                = "MISSING_FOREIGN_KEY_INDEX"

	UNSUPPORTED_DATATYPE_XML            = "UNSUPPORTED_DATATYPE_XML"
	UNSUPPORTED_DATATYPE_XID            = "UNSUPPORTED_DATATYPE_XID"
	UNSUPPORTED_DATATYPE_XID8           = "UNSUPPORTED_DATATYPE_XID8"
	UNSUPPORTED_DATATYPE_GEOMETRY       = "UNSUPPORTED_DATATYPE_GEOMETRY"
	UNSUPPORTED_DATATYPE_GEOGRAPHY      = "UNSUPPORTED_DATATYPE_GEOGRAPHY"
	UNSUPPORTED_DATATYPE_BOX2D          = "UNSUPPORTED_DATATYPE_BOX2D"
	UNSUPPORTED_DATATYPE_BOX3D          = "UNSUPPORTED_DATATYPE_BOX3D"
	UNSUPPORTED_DATATYPE_TOPOGEOMETRY   = "UNSUPPORTED_DATATYPE_TOPOGEOMETRY"
	UNSUPPORTED_DATATYPE_RASTER         = "UNSUPPORTED_DATATYPE_RASTER"
	UNSUPPORTED_DATATYPE_PG_LSN         = "UNSUPPORTED_DATATYPE_PG_LSN"
	UNSUPPORTED_DATATYPE_TXID_SNAPSHOT  = "UNSUPPORTED_DATATYPE_TXID_SNAPSHOT"
	UNSUPPORTED_DATATYPE_INT8MULTIRANGE = "UNSUPPORTED_DATATYPE_INT8MULTIRANGE"
	UNSUPPORTED_DATATYPE_INT4MULTIRANGE = "UNSUPPORTED_DATATYPE_INT4MULTIRANGE"
	UNSUPPORTED_DATATYPE_DATEMULTIRANGE = "UNSUPPORTED_DATATYPE_DATEMULTIRANGE"
	UNSUPPORTED_DATATYPE_NUMMULTIRANGE  = "UNSUPPORTED_DATATYPE_NUMMULTIRANGE"
	UNSUPPORTED_DATATYPE_TSMULTIRANGE   = "UNSUPPORTED_DATATYPE_TSMULTIRANGE"
	UNSUPPORTED_DATATYPE_TSTZMULTIRANGE = "UNSUPPORTED_DATATYPE_TSTZMULTIRANGE"
	UNSUPPORTED_DATATYPE_LARGE_OBJECT   = "UNSUPPORTED_DATATYPE_LARGE_OBJECT"

	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_POINT   = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_POINT"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_LINE    = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_LINE"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_LSEG    = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_LSEG"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_BOX     = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_BOX"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_PATH    = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_PATH"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_POLYGON = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_POLYGON"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_CIRCLE  = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_CIRCLE"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_VECTOR  = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_VECTOR"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_TIMETZ  = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_TIMETZ"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_XML     = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_XML"

	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_CID = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_CID"

	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_XID8 = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_XID8"

	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_XID = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_XID"

	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_REFCURSOR = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_REFCURSOR"

	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_GEOMETRY       = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_GEOMETRY"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_GEOGRAPHY      = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_GEOGRAPHY"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_BOX2D          = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_BOX2D"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_BOX3D          = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_BOX3D"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_TOPOGEOMETRY   = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_TOPOGEOMETRY"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_RASTER         = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_RASTER"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_PG_LSN         = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_PG_LSN"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_TXID_SNAPSHOT  = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_TXID_SNAPSHOT"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_LARGE_OBJECT   = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_LARGE_OBJECT"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_INT4MULTIRANGE = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_INT4MULTIRANGE"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_INT8MULTIRANGE = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_INT8MULTIRANGE"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_NUMMULTIRANGE  = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_NUMMULTIRANGE"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_TSMULTIRANGE   = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_TSMULTIRANGE"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_TSTZMULTIRANGE = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_TSTZMULTIRANGE"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_DATEMULTIRANGE = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_DATEMULTIRANGE"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_RANGE          = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_RANGE"

	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_WITH_FF_FB_TSQUERY = "UNSUPPORTED_DATATYPE_LIVE_MIGRATION_WITH_FF_FB_TSQUERY"

	PK_UK_ON_CITEXT_DATATYPE        = "PK_UK_ON_CITEXT_DATATYPE"
	PK_UK_ON_TSVECTOR_DATATYPE      = "PK_UK_ON_TSVECTOR_DATATYPE"
	PK_UK_ON_TSQUERY_DATATYPE       = "PK_UK_ON_TSQUERY_DATATYPE"
	PK_UK_ON_JSONB_DATATYPE         = "PK_UK_ON_JSONB_DATATYPE"
	PK_UK_ON_INET_DATATYPE          = "PK_UK_ON_INET_DATATYPE"
	PK_UK_ON_JSON_DATATYPE          = "PK_UK_ON_JSON_DATATYPE"
	PK_UK_ON_MACADDR_DATATYPE       = "PK_UK_ON_MACADDR_DATATYPE"
	PK_UK_ON_MACADDR8_DATATYPE      = "PK_UK_ON_MACADDR8_DATATYPE"
	PK_UK_ON_CIDR_DATATYPE          = "PK_UK_ON_CIDR_DATATYPE"
	PK_UK_ON_BIT_DATATYPE           = "PK_UK_ON_BIT_DATATYPE"
	PK_UK_ON_VARBIT_DATATYPE        = "PK_UK_ON_VARBIT_DATATYPE"
	PK_UK_ON_DATERANGE_DATATYPE     = "PK_UK_ON_DATERANGE_DATATYPE"
	PK_UK_ON_TSRANGE_DATATYPE       = "PK_UK_ON_TSRANGE_DATATYPE"
	PK_UK_ON_TSTZRANGE_DATATYPE     = "PK_UK_ON_TSTZRANGE_DATATYPE"
	PK_UK_ON_NUMRANGE_DATATYPE      = "PK_UK_ON_NUMRANGE_DATATYPE"
	PK_UK_ON_INT4RANGE_DATATYPE     = "PK_UK_ON_INT4RANGE_DATATYPE"
	PK_UK_ON_INT8RANGE_DATATYPE     = "PK_UK_ON_INT8RANGE_DATATYPE"
	PK_UK_ON_INTERVAL_DATATYPE      = "PK_UK_ON_INTERVAL_DATATYPE"
	PK_UK_ON_CIRCLE_DATATYPE        = "PK_UK_ON_CIRCLE_DATATYPE"
	PK_UK_ON_BOX_DATATYPE           = "PK_UK_ON_BOX_DATATYPE"
	PK_UK_ON_LINE_DATATYPE          = "PK_UK_ON_LINE_DATATYPE"
	PK_UK_ON_LSEG_DATATYPE          = "PK_UK_ON_LSEG_DATATYPE"
	PK_UK_ON_POINT_DATATYPE         = "PK_UK_ON_POINT_DATATYPE"
	PK_UK_ON_PGLSN_DATATYPE         = "PK_UK_ON_PG_LSN_DATATYPE"
	PK_UK_ON_PATH_DATATYPE          = "PK_UK_ON_PATH_DATATYPE"
	PK_UK_ON_POLYGON_DATATYPE       = "PK_UK_ON_POLYGON_DATATYPE"
	PK_UK_ON_TXID_SNAPSHOT_DATATYPE = "PK_UK_ON_TXID_SNAPSHOT_DATATYPE"
	PK_UK_ON_ARRAY_DATATYPE         = "PK_UK_ON_ARRAY_DATATYPE"
	PK_UK_ON_USER_DEFINED_DATATYPE  = "PK_UK_ON_USER_DEFINED_DATATYPE"

	INDEX_ON_CITEXT_DATATYPE        = "INDEX_ON_CITEXT_DATATYPE"
	INDEX_ON_TSVECTOR_DATATYPE      = "INDEX_ON_TSVECTOR_DATATYPE"
	INDEX_ON_TSQUERY_DATATYPE       = "INDEX_ON_TSQUERY_DATATYPE"
	INDEX_ON_JSONB_DATATYPE         = "INDEX_ON_JSONB_DATATYPE"
	INDEX_ON_INET_DATATYPE          = "INDEX_ON_INET_DATATYPE"
	INDEX_ON_JSON_DATATYPE          = "INDEX_ON_JSON_DATATYPE"
	INDEX_ON_MACADDR_DATATYPE       = "INDEX_ON_MACADDR_DATATYPE"
	INDEX_ON_MACADDR8_DATATYPE      = "INDEX_ON_MACADDR8_DATATYPE"
	INDEX_ON_CIDR_DATATYPE          = "INDEX_ON_CIDR_DATATYPE"
	INDEX_ON_BIT_DATATYPE           = "INDEX_ON_BIT_DATATYPE"
	INDEX_ON_VARBIT_DATATYPE        = "INDEX_ON_VARBIT_DATATYPE"
	INDEX_ON_DATERANGE_DATATYPE     = "INDEX_ON_DATERANGE_DATATYPE"
	INDEX_ON_TSRANGE_DATATYPE       = "INDEX_ON_TSRANGE_DATATYPE"
	INDEX_ON_TSTZRANGE_DATATYPE     = "INDEX_ON_TSTZRANGE_DATATYPE"
	INDEX_ON_NUMRANGE_DATATYPE      = "INDEX_ON_NUMRANGE_DATATYPE"
	INDEX_ON_INT4RANGE_DATATYPE     = "INDEX_ON_INT4RANGE_DATATYPE"
	INDEX_ON_INT8RANGE_DATATYPE     = "INDEX_ON_INT8RANGE_DATATYPE"
	INDEX_ON_INTERVAL_DATATYPE      = "INDEX_ON_INTERVAL_DATATYPE"
	INDEX_ON_CIRCLE_DATATYPE        = "INDEX_ON_CIRCLE_DATATYPE"
	INDEX_ON_BOX_DATATYPE           = "INDEX_ON_BOX_DATATYPE"
	INDEX_ON_LINE_DATATYPE          = "INDEX_ON_LINE_DATATYPE"
	INDEX_ON_LSEG_DATATYPE          = "INDEX_ON_LSEG_DATATYPE"
	INDEX_ON_POINT_DATATYPE         = "INDEX_ON_POINT_DATATYPE"
	INDEX_ON_PG_LSN_DATATYPE        = "INDEX_ON_PG_LSN_DATATYPE"
	INDEX_ON_PATH_DATATYPE          = "INDEX_ON_PATH_DATATYPE"
	INDEX_ON_POLYGON_DATATYPE       = "INDEX_ON_POLYGON_DATATYPE"
	INDEX_ON_TXID_SNAPSHOT_DATATYPE = "INDEX_ON_TXID_SNAPSHOT_DATATYPE"
	INDEX_ON_ARRAY_DATATYPE         = "INDEX_ON_ARRAY_DATATYPE"
	INDEX_ON_USER_DEFINED_DATATYPE  = "INDEX_ON_USER_DEFINED_DATATYPE"

	FOREIGN_TABLE                            = "FOREIGN_TABLE"
	INHERITANCE                              = "INHERITANCE"
	INHERITANCE_MIGRATION_CAVEAT             = "INHERITANCE_MIGRATION_CAVEAT"
	SECURITY_INVOKER_VIEWS                   = "SECURITY_INVOKER_VIEWS"
	DETERMINISTIC_OPTION_WITH_COLLATION      = "DETERMINISTIC_OPTION_WITH_COLLATION"
	NON_DETERMINISTIC_COLLATION              = "NON_DETERMINISTIC_COLLATION"
	SQL_BODY_IN_FUNCTION                     = "SQL_BODY_IN_FUNCTION"
	UNIQUE_NULLS_NOT_DISTINCT                = "UNIQUE_NULLS_NOT_DISTINCT"
	FOREIGN_KEY_REFERENCES_PARTITIONED_TABLE = "FOREIGN_KEY_REFERENCED_PARTITIONED_TABLE"
	UNSUPPORTED_EXTENSION                    = "UNSUPPORTED_EXTENSION"
	DATABASE_OPTIONS_PG15                    = "DATABASE_OPTIONS_PG15"
	DATABASE_OPTIONS_PG17                    = "DATABASE_OPTIONS_PG17"
	COMPRESSION_CLAUSE_IN_TABLE              = "COMPRESSION_CLAUSE_IN_TABLE"

	// DML Issue Types
	ADVISORY_LOCKS               = "ADVISORY_LOCKS"
	SYSTEM_COLUMN_XMIN           = "SYSTEM_COLUMN_XMIN"
	SYSTEM_COLUMN_XMAX           = "SYSTEM_COLUMN_XMAX"
	SYSTEM_COLUMN_CMIN           = "SYSTEM_COLUMN_CMIN"
	SYSTEM_COLUMN_CMAX           = "SYSTEM_COLUMN_CMAX"
	SYSTEM_COLUMN_CTID           = "SYSTEM_COLUMN_CTID"
	XML_FUNCTIONS                = "XML_FUNCTIONS"
	FETCH_WITH_TIES              = "FETCH_WITH_TIES"
	REGEX_FUNCTIONS              = "REGEX_FUNCTIONS"
	ANY_VALUE_AGGREGATE_FUNCTION = "ANY_VALUE_AGGREGATE_FUNCTION"
	RANGE_AGGREGATE_FUNCTION     = "RANGE_AGGREGATE_FUNCTION"
	JSON_TYPE_PREDICATE          = "JSON_TYPE_PREDICATE"
	JSON_CONSTRUCTOR_FUNCTION    = "JSON_CONSTRUCTOR_FUNCTION"
	JSON_QUERY_FUNCTION          = "JSON_QUERY_FUNCTION"
	LARGE_OBJECT_FUNCTIONS       = "LARGE_OBJECT_FUNCTIONS"
	JSONB_SUBSCRIPTING           = "JSONB_SUBSCRIPTING"
	COPY_FROM_WHERE              = "COPY FROM ... WHERE"
	COPY_ON_ERROR                = "COPY ... ON_ERROR"
	MERGE_STATEMENT              = "MERGE_STATEMENT"
	CTE_WITH_MATERIALIZED_CLAUSE = "CTE_WITH_MATERIALIZED_CLAUSE"
	LISTEN_NOTIFY                = "LISTEN_NOTIFY"
	NON_DECIMAL_INTEGER_LITERAL  = "NON_DECIMAL_INTEGER_LITERAL"
	TWO_PHASE_COMMIT             = "TWO_PHASE_COMMIT"
	SAVEPOINT_USAGE              = "SAVEPOINT_USAGE"
)

const (
	// Issue Names
	INDEX_ON_CITEXT_DATATYPE_ISSUE_NAME        = "Index on column with citext datatype"
	INDEX_ON_TSVECTOR_DATATYPE_ISSUE_NAME      = "Index on column with tsvector datatype"
	INDEX_ON_TSQUERY_DATATYPE_ISSUE_NAME       = "Index on column with tsquery datatype"
	INDEX_ON_JSONB_DATATYPE_ISSUE_NAME         = "Index on column with jsonb datatype"
	INDEX_ON_INET_DATATYPE_ISSUE_NAME          = "Index on column with inet datatype"
	INDEX_ON_JSON_DATATYPE_ISSUE_NAME          = "Index on column with json datatype"
	INDEX_ON_MACADDR_DATATYPE_ISSUE_NAME       = "Index on column with macaddr datatype"
	INDEX_ON_MACADDR8_DATATYPE_ISSUE_NAME      = "Index on column with macaddr8 datatype"
	INDEX_ON_CIDR_DATATYPE_ISSUE_NAME          = "Index on column with cidr datatype"
	INDEX_ON_BIT_DATATYPE_ISSUE_NAME           = "Index on column with bit datatype"
	INDEX_ON_VARBIT_DATATYPE_ISSUE_NAME        = "Index on column with varbit datatype"
	INDEX_ON_DATERANGE_DATATYPE_ISSUE_NAME     = "Index on column with daterange datatype"
	INDEX_ON_TSRANGE_DATATYPE_ISSUE_NAME       = "Index on column with tsrange datatype"
	INDEX_ON_TSTZRANGE_DATATYPE_ISSUE_NAME     = "Index on column with tstzrange datatype"
	INDEX_ON_NUMRANGE_DATATYPE_ISSUE_NAME      = "Index on column with numrange datatype"
	INDEX_ON_INT4RANGE_DATATYPE_ISSUE_NAME     = "Index on column with int4range datatype"
	INDEX_ON_INT8RANGE_DATATYPE_ISSUE_NAME     = "Index on column with int8range datatype"
	INDEX_ON_INTERVAL_DATATYPE_ISSUE_NAME      = "Index on column with interval datatype"
	INDEX_ON_CIRCLE_DATATYPE_ISSUE_NAME        = "Index on column with circle datatype"
	INDEX_ON_BOX_DATATYPE_ISSUE_NAME           = "Index on column with box datatype"
	INDEX_ON_LINE_DATATYPE_ISSUE_NAME          = "Index on column with line datatype"
	INDEX_ON_LSEG_DATATYPE_ISSUE_NAME          = "Index on column with lseg datatype"
	INDEX_ON_POINT_DATATYPE_ISSUE_NAME         = "Index on column with point datatype"
	INDEX_ON_PG_LSN_DATATYPE_ISSUE_NAME        = "Index on column with pg_lsn datatype"
	INDEX_ON_PATH_DATATYPE_ISSUE_NAME          = "Index on column with path datatype"
	INDEX_ON_POLYGON_DATATYPE_ISSUE_NAME       = "Index on column with polygon datatype"
	INDEX_ON_TXID_SNAPSHOT_DATATYPE_ISSUE_NAME = "Index on column with txid_snapshot datatype"
	INDEX_ON_ARRAY_DATATYPE_ISSUE_NAME         = "Index on column with array datatype"
	INDEX_ON_USER_DEFINED_DATATYPE_ISSUE_NAME  = "Index on column with user defined datatype"

	UNSUPPORTED_GIST_INDEX_METHOD_ISSUE_NAME         = "Index with GIST access method"
	UNSUPPORTED_BRIN_INDEX_METHOD_ISSUE_NAME         = "Index with BRIN access method"
	UNSUPPORTED_SPGIST_INDEX_METHOD_ISSUE_NAME       = "Index with SPGIST access method"
	UNSUPPORTED_IVFFLAT_INDEX_METHOD_ISSUE_NAME      = "Index with IVFFLAT access method"
	HNSW_INDEX_UNSUPPORTED_OPERATOR_CLASS_ISSUE_NAME = "HNSW index with unsupported operator class"
	HNSW_INDEX_OPTION_OUT_OF_RANGE_ISSUE_NAME        = "HNSW index option out of range"
	PARTIAL_VECTOR_INDEX_ISSUE_NAME                  = "Partial vector index"

	PK_UK_ON_CITEXT_DATATYPE_ISSUE_NAME        = "Primary/Unique key on column with citext datatype"
	PK_UK_ON_TSVECTOR_DATATYPE_ISSUE_NAME      = "Primary/Unique key on column with tsvector datatype"
	PK_UK_ON_TSQUERY_DATATYPE_ISSUE_NAME       = "Primary/Unique key on column with tsquery datatype"
	PK_UK_ON_JSONB_DATATYPE_ISSUE_NAME         = "Primary/Unique key on column with jsonb datatype"
	PK_UK_ON_INET_DATATYPE_ISSUE_NAME          = "Primary/Unique key on column with inet datatype"
	PK_UK_ON_JSON_DATATYPE_ISSUE_NAME          = "Primary/Unique key on column with json datatype"
	PK_UK_ON_MACADDR_DATATYPE_ISSUE_NAME       = "Primary/Unique key on column with macaddr datatype"
	PK_UK_ON_MACADDR8_DATATYPE_ISSUE_NAME      = "Primary/Unique key on column with macaddr8 datatype"
	PK_UK_ON_CIDR_DATATYPE_ISSUE_NAME          = "Primary/Unique key on column with cidr datatype"
	PK_UK_ON_BIT_DATATYPE_ISSUE_NAME           = "Primary/Unique key on column with bit datatype"
	PK_UK_ON_VARBIT_DATATYPE_ISSUE_NAME        = "Primary/Unique key on column with varbit datatype"
	PK_UK_ON_DATERANGE_DATATYPE_ISSUE_NAME     = "Primary/Unique key on column with daterange datatype"
	PK_UK_ON_TSRANGE_DATATYPE_ISSUE_NAME       = "Primary/Unique key on column with tsrange datatype"
	PK_UK_ON_TSTZRANGE_DATATYPE_ISSUE_NAME     = "Primary/Unique key on column with tstzrange datatype"
	PK_UK_ON_NUMRANGE_DATATYPE_ISSUE_NAME      = "Primary/Unique key on column with numrange datatype"
	PK_UK_ON_INT4RANGE_DATATYPE_ISSUE_NAME     = "Primary/Unique key on column with int4range datatype"
	PK_UK_ON_INT8RANGE_DATATYPE_ISSUE_NAME     = "Primary/Unique key on column with int8range datatype"
	PK_UK_ON_INTERVAL_DATATYPE_ISSUE_NAME      = "Primary/Unique key on column with interval datatype"
	PK_UK_ON_CIRCLE_DATATYPE_ISSUE_NAME        = "Primary/Unique key on column with circle datatype"
	PK_UK_ON_BOX_DATATYPE_ISSUE_NAME           = "Primary/Unique key on column with box datatype"
	PK_UK_ON_LINE_DATATYPE_ISSUE_NAME          = "Primary/Unique key on column with line datatype"
	PK_UK_ON_LSEG_DATATYPE_ISSUE_NAME          = "Primary/Unique key on column with lseg datatype"
	PK_UK_ON_POINT_DATATYPE_ISSUE_NAME         = "Primary/Unique key on column with point datatype"
	PK_UK_ON_PGLSN_DATATYPE_ISSUE_NAME         = "Primary/Unique key on column with pg_lsn datatype"
	PK_UK_ON_PATH_DATATYPE_ISSUE_NAME          = "Primary/Unique key on column with path datatype"
	PK_UK_ON_POLYGON_DATATYPE_ISSUE_NAME       = "Primary/Unique key on column with polygon datatype"
	PK_UK_ON_TXID_SNAPSHOT_DATATYPE_ISSUE_NAME = "Primary/Unique key on column with txid_snapshot datatype"
	PK_UK_ON_ARRAY_DATATYPE_ISSUE_NAME         = "Primary/Unique key on column with array datatype"
	PK_UK_ON_USER_DEFINED_DATATYPE_ISSUE_NAME  = "Primary/Unique key on column with user defined datatype"

	UNSUPPORTED_DATATYPE_XML_ISSUE_NAME            = "Unsupported datatype - xml"
	UNSUPPORTED_DATATYPE_XID_ISSUE_NAME            = "Unsupported datatype - xid"
	UNSUPPORTED_DATATYPE_XID8_ISSUE_NAME           = "Unsupported datatype - xid8"
	UNSUPPORTED_DATATYPE_GEOMETRY_ISSUE_NAME       = "Unsupported datatype - geometry"
	UNSUPPORTED_DATATYPE_GEOGRAPHY_ISSUE_NAME      = "Unsupported datatype - geography"
	UNSUPPORTED_DATATYPE_BOX2D_ISSUE_NAME          = "Unsupported datatype - box2d"
	UNSUPPORTED_DATATYPE_BOX3D_ISSUE_NAME          = "Unsupported datatype - box3d"
	UNSUPPORTED_DATATYPE_TOPOGEOMETRY_ISSUE_NAME   = "Unsupported datatype - topogeometry"
	UNSUPPORTED_DATATYPE_RASTER_ISSUE_NAME         = "Unsupported datatype - raster"
	UNSUPPORTED_DATATYPE_PG_LSN_ISSUE_NAME         = "Unsupported datatype - pg_lsn"
	UNSUPPORTED_DATATYPE_TXID_SNAPSHOT_ISSUE_NAME  = "Unsupported datatype - txid_snapshot"
	UNSUPPORTED_DATATYPE_INT8MULTIRANGE_ISSUE_NAME = "Unsupported datatype - int8multirange"
	UNSUPPORTED_DATATYPE_INT4MULTIRANGE_ISSUE_NAME = "Unsupported datatype - int4multirange"
	UNSUPPORTED_DATATYPE_DATEMULTIRANGE_ISSUE_NAME = "Unsupported datatype - datemultirange"
	UNSUPPORTED_DATATYPE_NUMMULTIRANGE_ISSUE_NAME  = "Unsupported datatype - nummultirange"
	UNSUPPORTED_DATATYPE_TSMULTIRANGE_ISSUE_NAME   = "Unsupported datatype - tsmultirange"
	UNSUPPORTED_DATATYPE_TSTZMULTIRANGE_ISSUE_NAME = "Unsupported datatype - tstzmultirange"
	UNSUPPORTED_DATATYPE_LARGE_OBJECT_ISSUE_NAME   = "Unsupported datatype - lo"

	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_POINT_ISSUE_NAME   = "Unsupported datatype for Live migration - point"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_LINE_ISSUE_NAME    = "Unsupported datatype for Live migration - line"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_LSEG_ISSUE_NAME    = "Unsupported datatype for Live migration - lseg"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_BOX_ISSUE_NAME     = "Unsupported datatype for Live migration - box"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_PATH_ISSUE_NAME    = "Unsupported datatype for Live migration - path"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_POLYGON_ISSUE_NAME = "Unsupported datatype for Live migration - polygon"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_CIRCLE_ISSUE_NAME  = "Unsupported datatype for Live migration - circle"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_VECTOR_ISSUE_NAME  = "Unsupported datatype for Live migration - vector"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_TIMETZ_ISSUE_NAME  = "Unsupported datatype for Live migration - timetz"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_XML_ISSUE_NAME     = "Unsupported datatype for Live migration - xml"

	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_GEOMETRY_ISSUE_NAME  = "Unsupported datatype for Live migration - geometry"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_GEOGRAPHY_ISSUE_NAME = "Unsupported datatype for Live migration - geography"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_BOX2D_ISSUE_NAME     = "Unsupported datatype for Live migration - box2d"

	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_CID_ISSUE_NAME  = "Unsupported datatype for Live migration - cid"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_XID8_ISSUE_NAME = "Unsupported datatype for Live migration - xid8"

	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_REFCURSOR_ISSUE_NAME      = "Unsupported datatype for Live migration - refcursor"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_XID_ISSUE_NAME            = "Unsupported datatype for Live migration - xid"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_BOX3D_ISSUE_NAME          = "Unsupported datatype for Live migration - box3d"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_TOPOGEOMETRY_ISSUE_NAME   = "Unsupported datatype for Live migration - topogeometry"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_RASTER_ISSUE_NAME         = "Unsupported datatype for Live migration - raster"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_PG_LSN_ISSUE_NAME         = "Unsupported datatype for Live migration - pg_lsn"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_TXID_SNAPSHOT_ISSUE_NAME  = "Unsupported datatype for Live migration - txid_snapshot"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_LARGE_OBJECT_ISSUE_NAME   = "Unsupported datatype for Live migration - lo"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_INT4MULTIRANGE_ISSUE_NAME = "Unsupported datatype for Live migration - int4multirange"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_INT8MULTIRANGE_ISSUE_NAME = "Unsupported datatype for Live migration - int8multirange"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_NUMMULTIRANGE_ISSUE_NAME  = "Unsupported datatype for Live migration - nummultirange"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_TSMULTIRANGE_ISSUE_NAME   = "Unsupported datatype for Live migration - tsmultirange"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_TSTZMULTIRANGE_ISSUE_NAME = "Unsupported datatype for Live migration - tstzmultirange"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_DATEMULTIRANGE_ISSUE_NAME = "Unsupported datatype for Live migration - datemultirange"
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_RANGE_ISSUE_NAME          = "Unsupported datatype for Live migration - range"

	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_WITH_FF_FB_TSQUERY_ISSUE_NAME = "Unsupported datatype for Live migration with fall-forward/fallback - tsquery Datatype"
	UNSUPPORTED_EXTENSION_ISSUE_NAME                                  = "Unsupported Extension"

	FOREIGN_KEY_REFERENCES_PARTITIONED_TABLE_ISSUE_NAME = "Foreign key constraint references partitioned table"
	SQL_BODY_IN_FUNCTION_ISSUE_NAME                     = "SQL Body in function"
	UNIQUE_NULLS_NOT_DISTINCT_ISSUE_NAME                = "Unique Nulls Not Distinct"
	COMPRESSION_CLAUSE_IN_TABLE_ISSUE_NAME              = "COMPRESSION clause in table for TOASTing"
	SECURITY_INVOKER_VIEWS_ISSUE_NAME                   = "Security Invoker Views"
	DETERMINISTIC_OPTION_WITH_COLLATION_ISSUE_NAME      = "Deterministic attribute in collation"
	NON_DETERMINISTIC_COLLATION_ISSUE_NAME              = "Non-Deterministic collations"

	// DMLs Issue Names
	ADVISORY_LOCKS_ISSUE_NAME               = "Advisory Locks"
	SYSTEM_COLUMN_XMIN_ISSUE_NAME           = "System Column - xmin"
	SYSTEM_COLUMN_XMAX_ISSUE_NAME           = "System Column - xmax"
	SYSTEM_COLUMN_CMIN_ISSUE_NAME           = "System Column - cmin"
	SYSTEM_COLUMN_CMAX_ISSUE_NAME           = "System Column - cmax"
	SYSTEM_COLUMN_CTID_ISSUE_NAME           = "System Column - ctid"
	XML_FUNCTIONS_ISSUE_NAME                = "XML Functions"
	REGEX_FUNCTIONS_ISSUE_NAME              = "Regex Functions"
	ANY_VALUE_AGGREGATE_FUNCTION_ISSUE_NAME = "ANY_VALUE() aggregate Function"
	RANGE_AGGREGATE_FUNCTION_ISSUE_NAME     = "Range aggregate Functions"
	JSON_CONSTRUCTOR_FUNCTION_ISSUE_NAME    = "Json Constructor Functions"
	JSON_QUERY_FUNCTIONS_ISSUE_NAME         = "Json Query Functions"
	LARGE_OBJECT_FUNCTIONS_ISSUE_NAME       = "Large Object Functions"
	JSONB_SUBSCRIPTING_ISSUE_NAME           = "Jsonb Subscripting"
	JSON_TYPE_PREDICATE_ISSUE_NAME          = "Json Type Predicate"
	COPY_FROM_WHERE_ISSUE_NAME              = "COPY FROM ... WHERE"
	COPY_ON_ERROR_ISSUE_NAME                = "COPY ... ON_ERROR"
	FETCH_WITH_TIES_ISSUE_NAME              = "FETCH .. WITH TIES"
	MERGE_STATEMENT_ISSUE_NAME              = "Merge Statement"
	CTE_WITH_MATERIALIZED_CLAUSE_ISSUE_NAME = "CTE with MATERIALIZE clause"
	LISTEN_NOTIFY_ISSUE_NAME                = "Events Listen / Notify"
	NON_DECIMAL_INTEGER_LITERAL_ISSUE_NAME  = "Non-decimal integer literal"
	TWO_PHASE_COMMIT_ISSUE_NAME             = "Two-Phase Commit (XA syntax)"
	SAVEPOINT_USAGE_ISSUE_NAME              = "SAVEPOINT usage in transactions"
	INHERITANCE_MIGRATION_CAVEAT_ISSUE_NAME = "Data migration of inherited tables"
)

// Issues Description
// Note: Any issue description added here should be updated in reasonsIncludingSensitiveInformationToCallhome and descriptionsIncludingSensitiveInformationToCallhome
const (
	// for DMLs
	ADVISORY_LOCKS_ISSUE_DESCRIPTION               = "Advisory locks are not yet implemented in YugabyteDB."
	SYSTEM_COLUMNS_ISSUE_DESCRIPTION               = "System column '%s' is not yet supported in YugabyteDB."
	XML_FUNCTIONS_ISSUE_DESCRIPTION                = "XML functions are not yet supported in YugabyteDB."
	REGEX_FUNCTIONS_ISSUE_DESCRIPTION              = "Regex functions are not yet supported in YugabyteDB."
	ANY_VALUE_AGGREGATE_FUNCTION_ISSUE_DESCRIPTION = "any_value function are not supported yet in YugabyteDB."
	RANGE_AGGREGATE_FUNCTION_ISSUE_DESCRIPTION     = "range_agg, range_intersect_agg function are not supported yet in YugabyteDB."
	JSON_CONSTRUCTOR_FUNCTION_ISSUE_DESCRIPTION    = "JSON constructor functions from PostgreSQL 17 are not yet supported in YugabyteDB."
	JSON_QUERY_FUNCTION_ISSUE_DESCRIPTION          = "JSON query functions from PostgreSQL 17 are not yet supported in YugabyteDB."
	LO_FUNCTIONS_ISSUE_DESCRIPTION                 = "Large Objects functions are not supported in YugabyteDB."
	JSONB_SUBSCRIPTING_ISSUE_DESCRIPTION           = "Jsonb subscripting is not yet supported in YugabyteDB."
	JSON_PREDICATE_ISSUE_DESCRIPTION               = "IS JSON predicate expressions are not yet supported in YugabyteDB."
	COPY_FROM_WHERE_ISSUE_DESCRIPTION              = "COPY FROM ... WHERE is not yet supported in YugabyteDB."
	COPY_ON_ERROR_ISSUE_DESCRIPTION                = "COPY ... ON_ERROR is not yet supported in YugabyteDB."
	FETCH_WITH_TIES_ISSUE_DESCRIPTION              = "FETCH .. WITH TIES is not yet supported in YugabyteDB."
	MERGE_STATEMENT_ISSUE_DESCRIPTION              = "MERGE statement is not yet supported in YugabyteDB."

	// for DDLs
	// NOTE: In Description string we something can be sensitive information(like object names) which should not be sent to callhome
	// 	 So, we have to add those sensitive information in reasonsIncludingSensitiveInformationToCallhome slice in analyzeSchema.go
	//   Plus use %s format specifier for that, and for rest of the dynamic values use %v
	STORED_GENERATED_COLUMNS_ISSUE_DESCRIPTION                       = "Stored generated columns are not supported in YugabyteDB. Detected columns are (%s)."
	UNLOGGED_TABLES_ISSUE_DESCRIPTION                                = "UNLOGGED tables are not yet supported in YugabyteDB."
	UNSUPPORTED_INDEX_METHOD_DESCRIPTION                             = "The schema contains an index with an access method '%v' which is not supported in YugabyteDB."
	STORAGE_PARAMETERS_ISSUE_DESCRIPTION                             = "Storage parameters in tables, indexes, and constraints are not yet supported in YugabyteDB."
	HNSW_INDEX_UNSUPPORTED_OPERATOR_CLASS_ISSUE_DESCRIPTION          = "The HNSW index uses the operator class '%v', which is not supported in YugabyteDB."
	HNSW_INDEX_OPTION_OUT_OF_RANGE_ISSUE_DESCRIPTION                 = "The HNSW index sets options outside the ranges YugabyteDB accepts: %v."
	PARTIAL_VECTOR_INDEX_ISSUE_DESCRIPTION                           = "Partial vector indexes are not supported in YugabyteDB."
	ALTER_TABLE_SET_COLUMN_ATTRIBUTE_ISSUE_DESCRIPTION               = "ALTER TABLE .. ALTER COLUMN .. SET ( attribute = value ) is not yet supported in YugabyteDB."
	ALTER_TABLE_CLUSTER_ON_ISSUE_DESCRIPTION                         = "ALTER TABLE CLUSTER is not yet supported in YugabyteDB."
	ALTER_TABLE_DISABLE_RULE_ISSUE_DESCRIPTION                       = "ALTER TABLE name DISABLE RULE is not yet supported in YugabyteDB."
	EXCLUSION_CONSTRAINT_ISSUE_DESCRIPTION                           = "Exclusion constraints are not yet supported in YugabyteDB."
	DEFERRABLE_CONSTRAINT_ISSUE_DESCRIPTION                          = "Deferrable constraints are not yet supported in YugabyteDB."
	MULTI_COLUMN_GIN_INDEX_ISSUE_DESCRIPTION                         = "GIN indexes on multiple columns are not supported in YugabyteDB."
	ORDERED_GIN_INDEX_ISSUE_DESCRIPTION                              = "GIN indexes on columns with ASC/DESC/HASH clause are not yet supported in YugabyteDB."
	POLICY_ROLE_ISSUE_DESCRIPTION                                    = "Policies require specific roles (%s) to be created in the target database, as roles are not migrated during schema migration."
	CONSTRAINT_TRIGGER_ISSUE_DESCRIPTION                             = "CONSTRAINT TRIGGER is not yet supported in YugabyteDB."
	REFERENCING_CLAUSE_IN_TRIGGER_ISSUE_DESCRIPTION                  = "REFERENCING clause (transition tables) in triggers is not yet supported in YugabyteDB."
	BEFORE_ROW_TRIGGER_ON_PARTITION_TABLE_ISSUE_DESCRIPTION          = "BEFORE ROW triggers on partitioned tables are not yet supported in YugabyteDB."
	ALTER_TABLE_ADD_PK_ON_PARTITION_ISSUE_DESCRIPTION                = "Adding primary key using ALTER TABLE to a partitioned table is not yet supported in YugabyteDB."
	EXPRESSION_PARTITION_ISSUE_DESCRIPTION                           = "Tables partitioned using expressions cannot contain primary or unique keys in YugabyteDB."
	MULTI_COLUMN_LIST_PARTITION_ISSUE_DESCRIPTION                    = "Multi-column partition by list i.e. PARTITION BY LIST (col1, col2) is not supported in YugabyteDB."
	INSUFFICIENT_COLUMNS_IN_PK_FOR_PARTITION_ISSUE_DESCRIPTION       = "Partition key columns(%s) are not part of Primary Key columns which is not supported in YugabyteDB."
	UNSUPPORTED_DATATYPE_ISSUE_DESCRIPTION                           = "%v datatype is not yet supported in YugabyteDB. Affected column: %s."
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_ISSUE_DESCRIPTION            = "%v datatype not yet supported by voyager in live migration. Affected column: %s. This column will be excluded when exporting and importing data in live migration workflows."
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_WITH_FF_FB_ISSUE_DESCRIPTION = "%v datatype not yet supported by voyager in live migration with fall-forward/fallback. Affected column: %s. These columns will be excluded when exporting and importing data in live migration workflows."
	DATABASE_OPTIONS_DESCRIPTION                                     = "Database options (%s) introduced in PostgreSQL 12 and later are not supported yet in YugabyteDB."

	PK_UK_ON_CITEXT_DATATYPE_ISSUE_DESCRIPTION        = "Primary key and Unique constraints on columns with citext data type are not yet supported in YugabyteDB."
	PK_UK_ON_TSVECTOR_DATATYPE_ISSUE_DESCRIPTION      = "Primary key and Unique constraints on columns with tsvector data type are not yet supported in YugabyteDB."
	PK_UK_ON_TSQUERY_DATATYPE_ISSUE_DESCRIPTION       = "Primary key and Unique constraints on columns with tsquery data type are not yet supported in YugabyteDB."
	PK_UK_ON_JSONB_DATATYPE_ISSUE_DESCRIPTION         = "Primary key and Unique constraints on columns with jsonb data type are not yet supported in YugabyteDB."
	PK_UK_ON_INET_DATATYPE_ISSUE_DESCRIPTION          = "Primary key and Unique constraints on columns with inet data type are not yet supported in YugabyteDB."
	PK_UK_ON_JSON_DATATYPE_ISSUE_DESCRIPTION          = "Primary key and Unique constraints on columns with json data type are not yet supported in YugabyteDB."
	PK_UK_ON_MACADDR_DATATYPE_ISSUE_DESCRIPTION       = "Primary key and Unique constraints on columns with macaddr data type are not yet supported in YugabyteDB."
	PK_UK_ON_MACADDR8_DATATYPE_ISSUE_DESCRIPTION      = "Primary key and Unique constraints on columns with macaddr8 data type are not yet supported in YugabyteDB."
	PK_UK_ON_CIDR_DATATYPE_ISSUE_DESCRIPTION          = "Primary key and Unique constraints on columns with cidr data type are not yet supported in YugabyteDB."
	PK_UK_ON_BIT_DATATYPE_ISSUE_DESCRIPTION           = "Primary key and Unique constraints on columns with bit data type are not yet supported in YugabyteDB."
	PK_UK_ON_VARBIT_DATATYPE_ISSUE_DESCRIPTION        = "Primary key and Unique constraints on columns with varbit data type are not yet supported in YugabyteDB."
	PK_UK_ON_DATERANGE_DATATYPE_ISSUE_DESCRIPTION     = "Primary key and Unique constraints on columns with daterange data type are not yet supported in YugabyteDB."
	PK_UK_ON_TSRANGE_DATATYPE_ISSUE_DESCRIPTION       = "Primary key and Unique constraints on columns with tsrange data type are not yet supported in YugabyteDB."
	PK_UK_ON_TSTZRANGE_DATATYPE_ISSUE_DESCRIPTION     = "Primary key and Unique constraints on columns with tstzrange data type are not yet supported in YugabyteDB."
	PK_UK_ON_NUMRANGE_DATATYPE_ISSUE_DESCRIPTION      = "Primary key and Unique constraints on columns with numrange data type are not yet supported in YugabyteDB."
	PK_UK_ON_INT4RANGE_DATATYPE_ISSUE_DESCRIPTION     = "Primary key and Unique constraints on columns with int4range data type are not yet supported in YugabyteDB."
	PK_UK_ON_INT8RANGE_DATATYPE_ISSUE_DESCRIPTION     = "Primary key and Unique constraints on columns with int8range data type are not yet supported in YugabyteDB."
	PK_UK_ON_INTERVAL_DATATYPE_ISSUE_DESCRIPTION      = "Primary key and Unique constraints on columns with interval data type are not yet supported in YugabyteDB."
	PK_UK_ON_CIRCLE_DATATYPE_ISSUE_DESCRIPTION        = "Primary key and Unique constraints on columns with circle data type are not yet supported in YugabyteDB."
	PK_UK_ON_BOX_DATATYPE_ISSUE_DESCRIPTION           = "Primary key and Unique constraints on columns with box data type are not yet supported in YugabyteDB."
	PK_UK_ON_LINE_DATATYPE_ISSUE_DESCRIPTION          = "Primary key and Unique constraints on columns with line data type are not yet supported in YugabyteDB."
	PK_UK_ON_LSEG_DATATYPE_ISSUE_DESCRIPTION          = "Primary key and Unique constraints on columns with lseg data type are not yet supported in YugabyteDB."
	PK_UK_ON_POINT_DATATYPE_ISSUE_DESCRIPTION         = "Primary key and Unique constraints on columns with point data type are not yet supported in YugabyteDB."
	PK_UK_ON_PGLSN_DATATYPE_ISSUE_DESCRIPTION         = "Primary key and Unique constraints on columns with pg_lsn data type are not yet supported in YugabyteDB."
	PK_UK_ON_PATH_DATATYPE_ISSUE_DESCRIPTION          = "Primary key and Unique constraints on columns with path data type are not yet supported in YugabyteDB."
	PK_UK_ON_POLYGON_DATATYPE_ISSUE_DESCRIPTION       = "Primary key and Unique constraints on columns with polygon data type are not yet supported in YugabyteDB."
	PK_UK_ON_TXID_SNAPSHOT_DATATYPE_ISSUE_DESCRIPTION = "Primary key and Unique constraints on columns with txid_snapshot data type are not yet supported in YugabyteDB."
	PK_UK_ON_ARRAY_DATATYPE_ISSUE_DESCRIPTION         = "Primary key and Unique constraints on columns with array data type are not yet supported in YugabyteDB."
	PK_UK_ON_USER_DEFINED_DATATYPE_ISSUE_DESCRIPTION  = "Primary key and Unique constraints on columns with user defined data types are not yet supported in YugabyteDB."

	INDEX_ON_CITEXT_DATATYPE_ISSUE_DESCRIPTION        = "Indexes on columns with citext data type are not yet supported in YugabyteDB."
	INDEX_ON_TSVECTOR_DATATYPE_ISSUE_DESCRIPTION      = "Indexes on columns with tsvector data type are not yet supported in YugabyteDB."
	INDEX_ON_TSQUERY_DATATYPE_ISSUE_DESCRIPTION       = "Indexes on columns with tsquery data type are not yet supported in YugabyteDB."
	INDEX_ON_JSONB_DATATYPE_ISSUE_DESCRIPTION         = "Indexes on columns with jsonb data type are not yet supported in YugabyteDB."
	INDEX_ON_INET_DATATYPE_ISSUE_DESCRIPTION          = "Indexes on columns with inet data type are not yet supported in YugabyteDB."
	INDEX_ON_JSON_DATATYPE_ISSUE_DESCRIPTION          = "Indexes on columns with json data type are not yet supported in YugabyteDB."
	INDEX_ON_MACADDR_DATATYPE_ISSUE_DESCRIPTION       = "Indexes on columns with macaddr data type are not yet supported in YugabyteDB."
	INDEX_ON_MACADDR8_DATATYPE_ISSUE_DESCRIPTION      = "Indexes on columns with macaddr8 data type are not yet supported in YugabyteDB."
	INDEX_ON_CIDR_DATATYPE_ISSUE_DESCRIPTION          = "Indexes on columns with cidr data type are not yet supported in YugabyteDB."
	INDEX_ON_BIT_DATATYPE_ISSUE_DESCRIPTION           = "Indexes on columns with bit data type are not yet supported in YugabyteDB."
	INDEX_ON_VARBIT_DATATYPE_ISSUE_DESCRIPTION        = "Indexes on columns with varbit data type are not yet supported in YugabyteDB."
	INDEX_ON_DATERANGE_DATATYPE_ISSUE_DESCRIPTION     = "Indexes on columns with daterange data type are not yet supported in YugabyteDB."
	INDEX_ON_TSRANGE_DATATYPE_ISSUE_DESCRIPTION       = "Indexes on columns with tsrange data type are not yet supported in YugabyteDB."
	INDEX_ON_TSTZRANGE_DATATYPE_ISSUE_DESCRIPTION     = "Indexes on columns with tstzrange data type are not yet supported in YugabyteDB."
	INDEX_ON_NUMRANGE_DATATYPE_ISSUE_DESCRIPTION      = "Indexes on columns with numrange data type are not yet supported in YugabyteDB."
	INDEX_ON_INT4RANGE_DATATYPE_ISSUE_DESCRIPTION     = "Indexes on columns with int4range data type are not yet supported in YugabyteDB."
	INDEX_ON_INT8RANGE_DATATYPE_ISSUE_DESCRIPTION     = "Indexes on columns with int8range data type are not yet supported in YugabyteDB."
	INDEX_ON_INTERVAL_DATATYPE_ISSUE_DESCRIPTION      = "Indexes on columns with interval data type are not yet supported in YugabyteDB."
	INDEX_ON_CIRCLE_DATATYPE_ISSUE_DESCRIPTION        = "Indexes on columns with circle data type are not yet supported in YugabyteDB."
	INDEX_ON_BOX_DATATYPE_ISSUE_DESCRIPTION           = "Indexes on columns with box data type are not yet supported in YugabyteDB."
	INDEX_ON_LINE_DATATYPE_ISSUE_DESCRIPTION          = "Indexes on columns with line data type are not yet supported in YugabyteDB."
	INDEX_ON_LSEG_DATATYPE_ISSUE_DESCRIPTION          = "Indexes on columns with lseg data type are not yet supported in YugabyteDB."
	INDEX_ON_POINT_DATATYPE_ISSUE_DESCRIPTION         = "Indexes on columns with point data type are not yet supported in YugabyteDB."
	INDEX_ON_PG_LSN_DATATYPE_ISSUE_DESCRIPTION        = "Indexes on columns with pg_lsn data type are not yet supported in YugabyteDB."
	INDEX_ON_PATH_DATATYPE_ISSUE_DESCRIPTION          = "Indexes on columns with path data type are not yet supported in YugabyteDB."
	INDEX_ON_POLYGON_DATATYPE_ISSUE_DESCRIPTION       = "Indexes on columns with polygon data type are not yet supported in YugabyteDB."
	INDEX_ON_TXID_SNAPSHOT_DATATYPE_ISSUE_DESCRIPTION = "Indexes on columns with txid_snapshot data type are not yet supported in YugabyteDB."
	INDEX_ON_ARRAY_DATATYPE_ISSUE_DESCRIPTION         = "Indexes on columns with array data type are not yet supported in YugabyteDB."
	INDEX_ON_USER_DEFINED_DATATYPE_ISSUE_DESCRIPTION  = "Indexes on columns with user defined data types are not yet supported in YugabyteDB."

	FOREIGN_TABLE_ISSUE_DESCRIPTION                            = "Foreign table creation fails as SERVER and USER MAPPING objects are not exported by voyager."
	INHERITANCE_ISSUE_DESCRIPTION                              = "Table inheritance is not yet supported in YugabyteDB."
	INHERITANCE_MIGRATION_CAVEAT_ISSUE_DESCRIPTION             = "Tables using inheritance are not supported for data migration via voyager in both offline and live migration flows."
	SECURITY_INVOKER_VIEWS_ISSUE_DESCRIPTION                   = "Security invoker views are not yet supported in YugabyteDB."
	DETERMINISTIC_OPTION_WITH_COLLATION_ISSUE_DESCRIPTION      = "Deterministic option/attribute with collation is not yet supported in YugabyteDB."
	NON_DETERMINISTIC_COLLATION_ISSUE_DESCRIPTION              = "Non-Deterministic collations are not yet supported in YugabyteDB."
	FOREIGN_KEY_REFERENCES_PARTITIONED_TABLE_ISSUE_DESCRIPTION = "Foreign key references to partitioned table are not yet supported in YugabyteDB."
	SQL_BODY_IN_FUNCTION_ISSUE_DESCRIPTION                     = "SQL language functions with an inline body are not supported in YugabyteDB."
	UNIQUE_NULLS_NOT_DISTINCT_ISSUE_DESCRIPTION                = "Unique constraint treating NULL values as non-distinct is not yet supported in YugabyteDB."
	UNSUPPORTED_EXTENSION_ISSUE_DESCRIPTION                    = "This extension is not supported in YugabyteDB by default."

	SAVEPOINT_USAGE_ISSUE_DESCRIPTION = "Detected SAVEPOINT usage in transactions. YugabyteDB CDC has a known limitation where DML operations rolled back via ROLLBACK TO SAVEPOINT are incorrectly emitted as CDC events. This can cause data inconsistencies during fall-forward/fall-back workflows."
	SAVEPOINT_USAGE_ISSUE_SUGGESTION  = "Review and refactor transactions that use SAVEPOINTs. Consider using separate transactions or application-level error handling instead."

	//Hotspot on timestamp/date indexes

	HOTSPOTS_ON_TIMESTAMP_INDEX                       = "HOTSPOTS_ON_TIMESTAMP_INDEX"
	HOTSPOTS_ON_DATE_INDEX                            = "HOTSPOTS_ON_DATE_INDEX"
	HOTSPOTS_ON_TIMESTAMP_INDEX_ISSUE                 = "Hotspots with indexes on timestamp as first column"
	HOTSPOTS_ON_DATE_INDEX_ISSUE                      = "Hotspots with indexes on date as first column"
	HOTSPOTS_ON_RANGE_SHARDED_INDEX_ISSUE_DESCRIPTION = `Indexes on timestamp or date columns can lead to read/write hotspots in distributed databases like YugabyteDB, primarily due to the increasing nature of these values (e.g., created_at timestamp). This increasing pattern can cause an uneven distribution of data and query load, leading to performance bottlenecks.
To address this issue and improve query performance, the recommendation is to change the sharding key to a modulo of hash of timestamp column value while keeping the timestamp column value as clustering key. Ensure that the index on the column is configured to be range-sharded on timestamp column.
Note: If the table is created as colocated, this hotspot concern can safely be ignored, as all the data resides on a single tablet, and the distribution is no longer relevant.`

	HOTSPOTS_ON_TIMESTAMP_PK_UK                       = "HOTSPOTS_ON_TIMESTAMP_PK_UK"
	HOTSPOTS_ON_DATE_PK_UK                            = "HOTSPOTS_ON_DATE_PK_UK"
	HOTSPOTS_ON_TIMESTAMP_PK_UK_ISSUE                 = "Hotspots with primary/unique key constraint on timestamp as first column"
	HOTSPOTS_ON_DATE_PK_UK_ISSUE                      = "Hotspots with primary/unique key constraint on date as first column"
	HOTSPOTS_ON_RANGE_SHARDED_PK_UK_ISSUE_DESCRIPTION = `Primary or Unique key constraints on timestamp or date columns can lead to read/write hotspots in distributed databases like YugabyteDB, primarily due to the increasing nature of these values (e.g., created_at timestamp). This increasing pattern can cause an uneven distribution of data and query load, leading to performance bottlenecks.
To address this issue and improve query performance, the recommendation is to change the sharding key to a modulo of hash of timestamp column value while keeping the timestamp column value as clustering key. Ensure that the index on the column is configured to be range-sharded on timestamp column.
Note: If the table is created as colocated, this hotspot concern can safely be ignored, as all the data resides on a single tablet, and the distribution is no longer relevant.`

	REDUNDANT_INDEXES             = "REDUNDANT_INDEXES"
	REDUNDANT_INDEXES_ISSUE_NAME  = "Redundant index"
	REDUNDANT_INDEXES_DESCRIPTION = "Redundant indexes can be dropped when a stronger index is present. A stronger index is one that includes the same initial key columns (in order) and may extend with additional keys, thus fully covering the redundant one."

	LOW_CARDINALITY_INDEX_ISSUE_NAME          = "Index on low-cardinality column"
	LOW_CARDINALITY_INDEXES                   = "INDEX_ON_LOW_CARDINALITY_COLUMN"
	LOW_CARDINALITY_DESCRIPTION               = "In distributed databases, index design should ensure even data distribution across multiple nodes. Indexes built on low-cardinality columns (e.g., boolean, days of the week) are not optimal, as they may lead to bad data distribution among tablets."
	LOW_CARDINALITY_DESCRIPTION_SINGLE_COLUMN = `This index is built on a low-cardinality column.`
	LOW_CARDINALITY_DESCRIPTION_MULTI_COLUMN  = `The first column of this index is low-cardinality column.`

	NULL_VALUE_INDEXES_ISSUE_NAME                = "Index on column with a high percentage of NULL values"
	NULL_VALUE_INDEXES                           = "INDEX_ON_COLUMN_WITH_HIGH_PERCENTAGE_OF_NULL_VALUES"
	NULL_VALUE_INDEXES_DESCRIPTION               = "If queries do not filter on NULL values, consider using partial indexes that excludes NULL values. In distributed databases, unnecessary index entries for NULL values can increase write performance and storage usage."
	NULL_VALUE_INDEXES_DESCRIPTION_SINGLE_COLUMN = `This index is built on a column having high percentage of NULL values. Use the Recommended SQL in case NULL values are not being queried.`
	NULL_VALUE_INDEXES_DESCRIPTION_MULTI_COLUMN  = `The first column of this index has high percentage of NULL values. Use the Recommended SQL in case NULL values are not being queried.`

	MOST_FREQUENT_VALUE_INDEXES_ISSUE_NAME              = "Index on column with high percentage of a particular value"
	MOST_FREQUENT_VALUE_INDEXES                         = "INDEX_ON_COLUMN_WITH_HIGH_PERCENTAGE_OF_PARTICULAR_VALUE"
	MOST_FREQUENT_VALUE_INDEX_DESCRIPTION               = `If queries do not filter on this value, using partial indexes that excludes this value. In distributed databases, unnecessary index entries for a value can increase write performance and storage usage.`
	MOST_FREQUENT_VALUE_INDEX_DESCRIPTION_SINGLE_COLUMN = `This index is built on column having a value occuring in large number of rows. Use the Recommended SQL in case this value is not being queried.`
	MOST_FREQUENT_VALUE_INDEX_DESCRIPTION_MULTI_COLUMN  = `The first column of this index has value occuring in large number of rows. Use the Recommended SQL in case this value is not being queried.`

	FOREIGN_KEY_DATATYPE_MISMATCH_ISSUE_NAME  = "Foreign key datatype mismatch"
	FOREIGN_KEY_DATATYPE_MISMATCH             = "FOREIGN_KEY_DATATYPE_MISMATCH"
	FOREIGN_KEY_DATATYPE_MISMATCH_DESCRIPTION = "Foreign key constraint has a datatype mismatch with the referenced column. The foreign key column is of type '%s', while the referenced column is of type '%s'. This can cause performance issues due to implicit casting during foreign key checks. To resolve this, modify the type of one to be the same as the other."

	MISSING_FOREIGN_KEY_INDEX_ISSUE_NAME  = "Missing index on foreign key columns"
	MISSING_FOREIGN_KEY_INDEX_DESCRIPTION = "Foreign key columns do not have a proper index. The index must include all foreign key columns as leading columns (either in exact order, any permutation, or as a prefix of a composite index). This can cause performance issues during DML operations on the referenced table."

	// Recommend PK when UNIQUE + all NOT NULL but no PK exists
	MISSING_PRIMARY_KEY_WHEN_UNIQUE_NOT_NULL             = "MISSING_PRIMARY_KEY_WHEN_UNIQUE_NOT_NULL"
	MISSING_PRIMARY_KEY_WHEN_UNIQUE_NOT_NULL_ISSUE_NAME  = "Missing primary key for table when unique and not null columns exist"
	MISSING_PRIMARY_KEY_WHEN_UNIQUE_NOT_NULL_DESCRIPTION = "YugabyteDB's table storage is index-oriented. So, a table without a primary key is not viable in YugabyteDB. If you don't specify a primary key, YugabyteDB will use the internal ybrowid column as PRIMARY KEY and the table will be sharded on ybrowid HASH. However, if there are candidate primary keys (unique + NOT NULL), it is recommended to define them as a Primary Key to avoid secondary index structures."
)

// Object types
const (
	//BEFORE ADDING ANY KEY FOR DETAILS MAP, ADD IT TO THE SensitiveKeysInIssueDetailsMap in query_issue.go
	CONSTRAINT_NAME           = "ConstraintName"
	FUNCTION_NAMES            = "FunctionNames"
	RECOMMENDED_RESOLUTION    = "RecommendedResolution"
	TABLE_OBJECT_TYPE         = "TABLE"
	FOREIGN_TABLE_OBJECT_TYPE = "FOREIGN TABLE"
	FUNCTION_OBJECT_TYPE      = "FUNCTION"
	INDEX_OBJECT_TYPE         = "INDEX"
	POLICY_OBJECT_TYPE        = "POLICY"
	TRIGGER_OBJECT_TYPE       = "TRIGGER"
	DML_QUERY_OBJECT_TYPE     = "DML_QUERY"
)

// Issue Suggestions
// Note: Any issue description added here should be updated in reasonsIncludingSensitiveInformationToCallhome and descriptionsIncludingSensitiveInformationToCallhome
const (
	STORED_GENERATED_COLUMN_ISSUE_SUGGESTION                  = "Using Triggers to update the generated columns is one way to work around this issue."
	UNLOGGED_TABLES_ISSUE_SUGGESTION                          = "Remove UNLOGGED keyword to make it work"
	STORAGE_PARAMETERS_ISSUE_SUGGESTION                       = "Remove the storage parameters from the DDL"
	VECTOR_INDEX_ISSUE_SUGGESTION                             = "Drop the index, or recreate it as an HNSW index on a vector column with vector_l2_ops, vector_ip_ops or vector_cosine_ops."
	HNSW_INDEX_OPTION_OUT_OF_RANGE_ISSUE_SUGGESTION           = "Set %v."
	PARTIAL_VECTOR_INDEX_ISSUE_SUGGESTION                     = "Remove the WHERE clause from the index, or drop the index."
	ALTER_TABLE_SET_COLUMN_ATTRIBUTE_ISSUE_SUGGESTION         = "Remove it from the exported schema"
	ALTER_TABLE_CLUSTER_ON_ISSUE_SUGGESTION                   = "Remove it from the exported schema."
	ALTER_TABLE_DISABLE_RULE_ISSUE_SUGGESTION                 = "Remove this and the rule '%s' from the exported schema to be not enabled on the table."
	DEFERRABLE_CONSTRAINT_ISSUE_SUGGESTION                    = "Remove these constraints from the exported schema and make the neccessary changes to the application to work on target seamlessly"
	POLICY_ROLE_ISSUE_SUGGESTION                              = "Create the Users manually to make the policies work."
	BEFORE_ROW_TRIGGER_ON_PARTITION_TABLE_ISSUE_SUGGESTION    = "Create the triggers on individual partitions."
	ALTER_TABLE_ADD_PK_ON_PARTITION_ISSUE_SUGGESTION          = "After export schema, the ALTER table should be merged with CREATE table for partitioned tables."
	EXPRESSION_PARTITION_ISSUE_SUGGESTION                     = "Remove the Constriant from the table definition"
	MULTI_COLUMN_LIST_PARTITION_ISSUE_SUGGESTION              = "Make it a single column partition by list or choose other supported Partitioning methods"
	INSUFFICIENT_COLUMNS_IN_PK_FOR_PARTITION_ISSUE_SUGGESTION = "Add all Partition columns to Primary Key"
	XML_DATATYPE_ISSUE_SUGGESTION                             = "Data ingestion is not supported for this type in YugabyteDB so handle this type in different way. Refer link for more details."
	XID_DATATYPE_ISSUE_SUGGESTION                             = "Functions for this type e.g. txid_current are not supported in YugabyteDB yet"

	FOREIGN_TABLE_ISSUE_SUGGESTION = "SERVER '%s', and USER MAPPING should be created manually on the target to create and use the foreign table"
)

const (
	LOW_CARDINALITY_MIN_THRESHOLD = 0
	LOW_CARDINALITY_MAX_THRESHOLD = 10
	NULL_FREQUENCY_THRESHOLD      = 40 // percentage of nulls in the column
	MOST_FREQUENT_VALUE_THRESHOLD = 60 // percentage of most frequent value in the column
)

const VECTOR_EXTENSION = "vector"

var vectorIndexAccessMethods = []string{queryparser.HNSW_ACCESS_METHOD, queryparser.IVFFLAT_ACCESS_METHOD}

// pgvector's other hnsw operator classes (halfvec, bit, sparsevec, and L1 distance) do not exist in YugabyteDB
var supportedHnswOperatorClasses = []string{"vector_l2_ops", "vector_ip_ops", "vector_cosine_ops"}

type hnswOptionRange struct {
	option   string
	min, max int
}

// narrower than pgvector's, so an index valid on the source can fail on YugabyteDB
var hnswOptionRanges = []hnswOptionRange{
	{option: "m", min: 5, max: 64},
	{option: "ef_construction", min: 50, max: 1000},
}

// vectorIndexIssueTypes are reported only for a target that supports the vector extension: on
// any other target the column types do not exist, and UNSUPPORTED_EXTENSION already covers them.
var vectorIndexIssueTypes = []string{
	UNSUPPORTED_IVFFLAT_INDEX_METHOD,
	HNSW_INDEX_UNSUPPORTED_OPERATOR_CLASS,
	HNSW_INDEX_OPTION_OUT_OF_RANGE,
	PARTIAL_VECTOR_INDEX,
}
