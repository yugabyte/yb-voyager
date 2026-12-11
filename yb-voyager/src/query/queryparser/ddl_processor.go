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
package queryparser

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	goerrors "github.com/go-errors/errors"

	pg_query "github.com/pganalyze/pg_query_go/v6"
	"github.com/samber/lo"
	log "github.com/sirupsen/logrus"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
)

// Base parser interface
/*
Whenever adding a new DDL type to parse for detecting issues, need to extend this DDLProcessor
with the Process() function to adding logic to get the required information out from the parseTree of that DDL
and store it in a DDLObject struct
*/
type DDLProcessor interface {
	Process(*pg_query.ParseResult) (DDLObject, error)
}

// Base DDL object interface
/*
Whenever adding a new DDL type, You need to extend this DDLObject struct to be extended for that object type
with the required for storing the information which should have these required function also extended for the object Name and schema name
*/
type DDLObject interface {
	GetObjectName() string
	GetObjectType() string
	GetSchemaName() string
}

//=========== TABLE PROCESSOR ================================

// TableProcessor handles parsing CREATE TABLE statements
type TableProcessor struct{}

func NewTableProcessor() *TableProcessor {
	return &TableProcessor{}
}

/*
e.g. CREATE TABLE "Test"(

		id int,
		room_id int,
		time_range tsrange,
		room_id1 int,
		time_range1 tsrange
		EXCLUDE USING gist (room_id WITH =, time_range WITH &&),
		EXCLUDE USING gist (room_id1 WITH =, time_range1 WITH &&)
	);

create_stmt:{relation:{relname:"Test" inh:true relpersistence:"p" location:14} table_elts:...table_elts:{constraint:{contype:CONSTR_EXCLUSION
location:226 exclusions:{list:{items:{index_elem:{name:"room_id" ordering:SORTBY_DEFAULT nulls_ordering:SORTBY_NULLS_DEFAULT}}
items:{list:{items:{string:{sval:"="}}}}}} exclusions:{list:{items:{index_elem:{name:"time_range" ordering:SORTBY_DEFAULT nulls_ordering:SORTBY_NULLS_DEFAULT}}
items:{list:{items:{string:{sval:"&&"}}}}}} access_method:"gist"}} table_elts:{constraint:{contype:CONSTR_EXCLUSION location:282 exclusions:{list:
{items:{index_elem:{name:"room_id1" ordering:SORTBY_DEFAULT nulls_ordering:SORTBY_NULLS_DEFAULT}} items:{list:{items:{string:{sval:"="}}}}}}
exclusions:{list:{items:{index_elem:{name:"time_range1" ordering:SORTBY_DEFAULT nulls_ordering:SORTBY_NULLS_DEFAULT}} items:{list:{items:{string:{sval:"&&"}}}}}}
access_method:"gist"}} oncommit:ONCOMMIT_NOOP}} stmt_len:365}

here we are iterating over all the table_elts - table elements and which are comma separated column info in
the DDL so each column has column_def(column definition) in the parse tree but in case it is a constraint, the column_def
is nil.

e.g. In case if PRIMARY KEY is included in column definition

	 CREATE TABLE example2 (
	 	id numeric NOT NULL PRIMARY KEY,
		country_code varchar(3),
		record_type varchar(5)

) PARTITION BY RANGE (country_code, record_type) ;
stmts:{stmt:{create_stmt:{relation:{relname:"example2"  inh:true  relpersistence:"p"  location:193}  table_elts:{column_def:{colname:"id"
type_name:{names:{string:{sval:"pg_catalog"}}  names:{string:{sval:"numeric"}}  typemod:-1  location:208}  is_local:true
constraints:{constraint:{contype:CONSTR_NOTNULL  location:216}}  constraints:{constraint:{contype:CONSTR_PRIMARY  location:225}}
location:205}}  ...  partspec:{strategy:PARTITION_STRATEGY_RANGE
part_params:{partition_elem:{name:"country_code"  location:310}}  part_params:{partition_elem:{name:"record_type"  location:324}}
location:290}  oncommit:ONCOMMIT_NOOP}}  stmt_location:178  stmt_len:159}

In case if PRIMARY KEY in column list CREATE TABLE example1 (..., PRIMARY KEY(id,country_code) ) PARTITION BY RANGE (country_code, record_type);
stmts:{stmt:{create_stmt:{relation:{relname:"example1"  inh:true  relpersistence:"p"  location:15}  table_elts:{column_def:{colname:"id"
type_name:{names:{string:{sval:"pg_catalog"}}  names:{string:{sval:"numeric"}}  ... table_elts:{constraint:{contype:CONSTR_PRIMARY
location:98  keys:{string:{sval:"id"}} keys:{string:{sval:"country_code"}}}}  partspec:{strategy:PARTITION_STRATEGY_RANGE
part_params:{partition_elem:{name:"country_code" location:150}}  part_params:{partition_elem:{name:"record_type"  ...
*/
func (tableProcessor *TableProcessor) Process(parseTree *pg_query.ParseResult) (DDLObject, error) {
	createTableNode, ok := getCreateTableStmtNode(parseTree)
	if !ok {
		return nil, goerrors.Errorf("not a CREATE TABLE statement")
	}

	table := &Table{
		SchemaName: createTableNode.CreateStmt.Relation.Schemaname,
		TableName:  createTableNode.CreateStmt.Relation.Relname,
		/*
			e.g CREATE UNLOGGED TABLE tbl_unlogged (id int, val text);
			stmt:{create_stmt:{relation:{schemaname:"public" relname:"tbl_unlogged" inh:true relpersistence:"u" location:19}
		*/
		IsUnlogged:       createTableNode.CreateStmt.Relation.GetRelpersistence() == "u",
		IsPartitioned:    createTableNode.CreateStmt.GetPartspec() != nil,
		InheritedFrom:    make([]string, 0), // Names of parent tables from which inherited (can be multiple)
		GeneratedColumns: make([]string, 0),
		Constraints:      make([]TableConstraint, 0),
		PartitionColumns: make([]string, 0),
	}

	if ofType := createTableNode.CreateStmt.GetOfTypename(); ofType != nil {
		table.OfTypeName = utils.BuildObjectName(getSchemaAndObjectName(ofType.GetNames()))
	}

	// Populate IsInherited, IsPartitionOf, InheritedFrom, PartitionedFrom
	tableProcessor.detectInheritanceAndPartition(table, createTableNode)

	// Parse columns and their properties
	tableProcessor.parseTableElts(createTableNode.CreateStmt.TableElts, table)

	if table.IsPartitioned {

		partitionElements := createTableNode.CreateStmt.GetPartspec().GetPartParams()
		table.PartitionStrategy = createTableNode.CreateStmt.GetPartspec().GetStrategy()

		for _, partElem := range partitionElements {
			if partElem.GetPartitionElem().GetExpr() != nil {
				table.IsExpressionPartition = true
			} else {
				table.PartitionColumns = append(table.PartitionColumns, partElem.GetPartitionElem().GetName())
			}
		}
	}

	return table, nil
}

func (tableProcessor *TableProcessor) parseTableElts(tableElts []*pg_query.Node, table *Table) {
	/*
		Parsing the table elements liek column definitions constraint basically all the things inside the () of CREATE TABLE test(id int, CONSTRAINT Pk PRIMARY KEY (id)....);
		storing all the information of columns - name, typename, isArraytype and constraints - constraint name, columns involved, type of constraint, is deferrable or not

	*/
	for _, element := range tableElts {
		if element.GetColumnDef() != nil {
			if tableProcessor.isGeneratedColumn(element.GetColumnDef()) {
				table.GeneratedColumns = append(table.GeneratedColumns, element.GetColumnDef().Colname)
			}
			colName := element.GetColumnDef().GetColname()

			typeNames := element.GetColumnDef().GetTypeName().GetNames()
			typeSchemaName, typeName := getSchemaAndObjectName(typeNames)

			// Extract typmod values like length or precision from the column definition (e.g., VARCHAR(10) → [10])
			typmods := element.GetColumnDef().GetTypeName().GetTypmods()
			extractedMods := extractTypeMods(typmods)

			/*
				e.g. CREATE TABLE test_xml_type(id int, data xml);
				relation:{relname:"test_xml_type" inh:true relpersistence:"p" location:15} table_elts:{column_def:{colname:"id"
				type_name:{names:{string:{sval:"pg_catalog"}} names:{string:{sval:"int4"}} typemod:-1 location:32}
				is_local:true location:29}} table_elts:{column_def:{colname:"data" type_name:{names:{string:{sval:"xml"}}
				typemod:-1 location:42} is_local:true location:37}} oncommit:ONCOMMIT_NOOP}}

				here checking the type of each column as type definition can be a list names for types which are native e.g. int
				it has type names - [pg_catalog, int4] both to determine but for complex types like text,json or xml etc. if doesn't have
				info about pg_catalog. so checking the 0th only in case XML/XID to determine the type and report
			*/
			table.Columns = append(table.Columns, TableColumn{
				ColumnName:  colName,
				TypeName:    typeName,
				TypeMods:    extractedMods,
				TypeSchema:  typeSchemaName,
				IsArrayType: isArrayType(element.GetColumnDef().GetTypeName()),
				/*
					CREATE TABLE tbl_comp(id int, v text COMPRESSION pglz);
					table_elts:{column_def:{colname:"v" type_name:{names:{string:{sval:"text"}} typemod:-1 location:147} compression:"pglz" is_local:true location:145}}
				*/
				Compression: element.GetColumnDef().Compression,
			})

			constraints := element.GetColumnDef().GetConstraints()
			for idx, c := range constraints {
				constraint := c.GetConstraint()
				if slices.Contains(deferrableConstraintsList, constraint.Contype) {
					/*
							e.g. create table unique_def_test(id int UNIQUE DEFERRABLE, c1 int);

							create_stmt:{relation:{relname:"unique_def_test"  inh:true  relpersistence:"p"  location:15}
							table_elts:{column_def:{colname:"id"  type_name:{names:{string:{sval:"pg_catalog"}}  names:{string:{sval:"int4"}}
							typemod:-1  location:34}  is_local:true  constraints:{constraint:{contype:CONSTR_UNIQUE  location:38}}
							constraints:{constraint:{contype:CONSTR_ATTR_DEFERRABLE  location:45}}  location:31}}  ....

						here checking the case where this clause is in column definition so iterating over each column_def and in that
						constraint type has deferrable or not and also it should not be a foreign constraint as Deferrable on FKs are
						supported.
					*/
					if idx > 0 {
						lastConstraint := table.Constraints[len(table.Constraints)-1]
						lastConstraint.IsDeferrable = true
						table.Constraints[len(table.Constraints)-1] = lastConstraint
					}
				} else {
					/*
						table_elts:{column_def:{colname:"abc_id"  type_name:{names:{string:{sval:"pg_catalog"}}  names:{string:{sval:"int4"}}  typemod:-1
						location:45}  is_local:true  constraints:{constraint:{contype:CONSTR_FOREIGN  initially_valid:true  pktable:{schemaname:"schema1"
						relname:"abc"  inh:true  relpersistence:"p"  location:60}  pk_attrs:{string:{sval:"id"}}  fk_matchtype:"s"  fk_upd_action:"a"  fk_del_action:"a"

						In case of FKs there is field called PkTable which has reference table information
					*/
					table.addConstraint(constraint.Contype, []string{colName}, constraint.Conname, false, constraint.Pktable, constraint.PkAttrs)
				}
			}

		} else if element.GetConstraint() != nil {
			/*
				e.g. create table uniquen_def_test1(id int, c1 int, UNIQUE(id) DEFERRABLE INITIALLY DEFERRED);
					{create_stmt:{relation:{relname:"unique_def_test1"  inh:true  relpersistence:"p"  location:80}  table_elts:{column_def:{colname:"id"
					type_name:{....  names:{string:{sval:"int4"}}  typemod:-1  location:108}  is_local:true  location:105}}
					table_elts:{constraint:{contype:CONSTR_UNIQUE  deferrable:true  initdeferred:true location:113  keys:{string:{sval:"id"}}}} ..

					here checking the case where this constraint is at the at the end as a constraint only, so checking deferrable field in constraint
					in case of its not a FK.
			*/
			constraint := element.GetConstraint()
			conType := element.GetConstraint().Contype
			columns := parseColumnsFromKeys(constraint.GetKeys())
			switch conType {
			case EXCLUSION_CONSTR_TYPE:
				//In case CREATE DDL has EXCLUDE USING gist(room_id '=', time_range WITH &&) - it will be included in columns but won't have columnDef as its a constraint
				exclusions := constraint.GetExclusions()
				//exclusions:{list:{items:{index_elem:{name:"room_id" ordering:SORTBY_DEFAULT nulls_ordering:SORTBY_NULLS_DEFAULT}}
				//items:{list:{items:{string:{sval:"="}}}}}}
				columns = tableProcessor.parseColumnsFromExclusions(exclusions)
			case FOREIGN_CONSTR_TYPE:
				// In case of Foreign key constraint if it is present at the end of table column definition
				fkAttrs := constraint.FkAttrs
				//CREATE TABLE schema1.abc_fk(id int, abc_id INT, val text, PRIMARY KEY(id), FOREIGN KEY (abc_id) REFERENCES schema1.abc(id));
				//table_elts:{constraint:{contype:CONSTR_FOREIGN initially_valid:true pktable:{schemaname:"schema1" relname:"abc" inh:true relpersistence:"p" location:109}
				//fk_attrs:{string:{sval:"abc_id"}} pk_attrs:{string:{sval:"id"}}
				columns = parseColumnsFromKeys(fkAttrs)
			}
			table.addConstraint(conType, columns, constraint.Conname, constraint.Deferrable, constraint.Pktable, constraint.PkAttrs)

		}
	}
}

func (tableProcessor *TableProcessor) detectInheritanceAndPartition(table *Table, createTableNode *pg_query.Node_CreateStmt) {
	/*
		CREATE TABLE Test(id int, name text) inherits(test_parent);
		stmts:{stmt:{create_stmt:{relation:{relname:"test" inh:true relpersistence:"p" location:13} table_elts:{column_def:{colname:"id" ....
		inh_relations:{range_var:{relname:"test_parent" inh:true relpersistence:"p" location:46}} oncommit:ONCOMMIT_NOOP}} stmt_len:58}

		CREATE TABLE accounts_list_partitioned_p_northwest PARTITION OF accounts_list_partitioned FOR VALUES IN ('OR', 'WA');
		version:160001 stmts:{stmt:{create_stmt:{relation:{relname:"accounts_list_partitioned_p_northwest" inh:true relpersistence:"p" location:14}
		inh_relations:{range_var:{relname:"accounts_list_partitioned" inh:true relpersistence:"p" location:65}} partbound:{strategy:"l" listdatums:{a_const:{sval:{sval:"OR"} location:106}}
		listdatums:{a_const:{sval:{sval:"WA"} location:112}} location:102} oncommit:ONCOMMIT_NOOP}}
	*/

	inhRels := createTableNode.CreateStmt.GetInhRelations()

	// This does not get populated in PG
	// In PG the dump contains and ALTER TABLE ... ATTACH PARTITION statement
	partBound := createTableNode.CreateStmt.GetPartbound()

	if len(inhRels) == 0 {
		return
	}

	if partBound != nil {
		// This is a partition
		table.IsPartitionOf = true
		parentRangeVar := inhRels[0].GetRangeVar()
		table.PartitionedFrom = utils.BuildObjectName(parentRangeVar.Schemaname, parentRangeVar.Relname)
	} else {
		// This is a regular inherited table
		table.IsInherited = true
		for _, inh := range inhRels {
			parentRangeVar := inh.GetRangeVar()
			table.InheritedFrom = append(table.InheritedFrom, utils.BuildObjectName(parentRangeVar.Schemaname, parentRangeVar.Relname))
		}
	}

}

func (tableProcessor *TableProcessor) parseColumnsFromExclusions(list []*pg_query.Node) []string {
	var res []string
	for _, k := range list {
		res = append(res, k.GetList().GetItems()[0].GetIndexElem().Name) // every first element of items in exclusions will be col name
	}
	return res
}

func parseColumnsFromKeys(keys []*pg_query.Node) []string {
	var res []string
	for _, k := range keys {
		res = append(res, k.GetString_().Sval)
	}
	return res
}

func (tableProcessor *TableProcessor) isGeneratedColumn(colDef *pg_query.ColumnDef) bool {
	for _, constraint := range colDef.Constraints {
		if constraint.GetConstraint().Contype == pg_query.ConstrType_CONSTR_GENERATED {
			return true
		}
	}
	return false
}

type Table struct {
	SchemaName            string
	TableName             string
	IsUnlogged            bool
	IsInherited           bool
	InheritedFrom         []string // Names of parent tables from which inherited (can be multiple)
	IsPartitioned         bool     // true if this table is a partitioned table
	IsPartitionOf         bool     // true if this table is a partition of a parent table
	PartitionedFrom       string   // Name of the parent partitioned table if this is a partition
	OfTypeName            string   // set for a typed table, CREATE TABLE t OF type; Columns then hold only column options, without types
	Columns               []TableColumn
	IsExpressionPartition bool
	PartitionStrategy     pg_query.PartitionStrategy
	PartitionColumns      []string
	GeneratedColumns      []string
	Constraints           []TableConstraint
}

type TableColumn struct {
	ColumnName  string
	TypeName    string
	TypeMods    []int32
	TypeSchema  string
	IsArrayType bool
	Compression string
}

func (tc *TableColumn) GetFullTypeName() string {
	return utils.BuildObjectName(tc.TypeSchema, tc.TypeName)
}

type TableConstraint struct {
	ConstraintType    pg_query.ConstrType
	ConstraintName    string
	IsDeferrable      bool
	ReferencedTable   string
	Columns           []string
	ReferencedColumns []string
}

func (c *TableConstraint) IsPrimaryKeyORUniqueConstraint() bool {
	return c.ConstraintType == PRIMARY_CONSTR_TYPE || c.ConstraintType == UNIQUE_CONSTR_TYPE
}

func (c *TableConstraint) generateConstraintName(tableName string) string {
	suffix := ""
	//Deferrable is only applicable to following constraint
	//https://www.postgresql.org/docs/current/sql-createtable.html#:~:text=Currently%2C%20only%20UNIQUE%2C%20PRIMARY%20KEY%2C%20EXCLUDE%2C%20and%20REFERENCES
	switch c.ConstraintType {
	case pg_query.ConstrType_CONSTR_UNIQUE:
		suffix = "_key"
	case pg_query.ConstrType_CONSTR_PRIMARY:
		suffix = "_pkey"
	case pg_query.ConstrType_CONSTR_EXCLUSION:
		suffix = "_excl"
	case pg_query.ConstrType_CONSTR_FOREIGN:
		suffix = "_fkey"
	}

	return fmt.Sprintf("%s_%s%s", tableName, strings.Join(c.Columns, "_"), suffix)
}

func (t *Table) GetObjectName() string {
	return utils.BuildObjectName(t.SchemaName, t.TableName)
}
func (t *Table) GetSchemaName() string { return t.SchemaName }

func (t *Table) GetObjectType() string { return TABLE_OBJECT_TYPE }

func (t *Table) GetTableName() string { return t.TableName }

func (t *Table) PrimaryKeyColumns() []string {
	for _, c := range t.Constraints {
		if c.ConstraintType == PRIMARY_CONSTR_TYPE {
			return c.Columns
		}
	}
	return []string{}
}

// TODO: fix the []TableColumns to map[string]TableColumn
func (t *Table) GetColumnType(colName string) string {
	for _, col := range t.Columns {
		if col.ColumnName == colName {
			return col.TypeName
		}
	}
	return ""
}

func (t *Table) GetPKConstraint() TableConstraint {
	for _, constraint := range t.Constraints {
		if constraint.ConstraintType == PRIMARY_CONSTR_TYPE {
			return constraint
		}
	}
	return TableConstraint{}
}

func (t *Table) UniqueKeyColumns() []string {
	uniqueCols := make([]string, 0)
	for _, c := range t.Constraints {
		if c.ConstraintType == UNIQUE_CONSTR_TYPE {
			uniqueCols = append(uniqueCols, c.Columns...)
		}
	}
	return uniqueCols
}

func (t *Table) addConstraint(conType pg_query.ConstrType, columns []string, specifiedConName string, deferrable bool, referencedTable *pg_query.RangeVar, referencedCols []*pg_query.Node) {
	tc := TableConstraint{
		ConstraintType: conType,
		Columns:        columns,
		IsDeferrable:   deferrable,
	}
	generatedConName := tc.generateConstraintName(t.TableName)
	conName := lo.Ternary(specifiedConName == "", generatedConName, specifiedConName)
	tc.ConstraintName = conName
	if conType == FOREIGN_CONSTR_TYPE {
		tc.ReferencedTable = utils.BuildObjectName(referencedTable.Schemaname, referencedTable.Relname)
		if referencedCols != nil {
			tc.ReferencedColumns = parseColumnsFromKeys(referencedCols)
		}
	}
	t.Constraints = append(t.Constraints, tc)
}

//===========FOREIGN TABLE PROCESSOR ================================

type ForeignTableProcessor struct{}

func NewForeignTableProcessor() *ForeignTableProcessor {
	return &ForeignTableProcessor{}
}

func (ftProcessor *ForeignTableProcessor) Process(parseTree *pg_query.ParseResult) (DDLObject, error) {
	foreignTableNode, ok := getForeignTableStmtNode(parseTree)
	if !ok {
		return nil, goerrors.Errorf("not a CREATE FOREIGN TABLE statement")
	}
	baseStmt := foreignTableNode.CreateForeignTableStmt.BaseStmt
	relation := baseStmt.Relation
	table := Table{
		TableName:  relation.GetRelname(),
		SchemaName: relation.GetSchemaname(),
		//Not populating rest info
	}
	for _, element := range baseStmt.TableElts {
		if element.GetColumnDef() != nil {
			colName := element.GetColumnDef().GetColname()

			typeNames := element.GetColumnDef().GetTypeName().GetNames()
			typeSchemaName, typeName := getSchemaAndObjectName(typeNames)
			table.Columns = append(table.Columns, TableColumn{
				ColumnName:  colName,
				TypeName:    typeName,
				TypeSchema:  typeSchemaName,
				IsArrayType: isArrayType(element.GetColumnDef().GetTypeName()),
			})
		}
	}
	return &ForeignTable{
		Table:      table,
		ServerName: foreignTableNode.CreateForeignTableStmt.GetServername(),
	}, nil

}

type ForeignTable struct {
	Table
	ServerName string
}

func (f *ForeignTable) GetObjectName() string {
	return utils.BuildObjectName(f.SchemaName, f.TableName)
}
func (f *ForeignTable) GetSchemaName() string { return f.SchemaName }

func (t *ForeignTable) GetObjectType() string { return FOREIGN_TABLE_OBJECT_TYPE }

//===========INDEX PROCESSOR ================================

// IndexProcessor handles parsing CREATE INDEX statements
type IndexProcessor struct{}

func NewIndexProcessor() *IndexProcessor {
	return &IndexProcessor{}
}

func (indexProcessor *IndexProcessor) Process(parseTree *pg_query.ParseResult) (DDLObject, error) {
	indexNode, ok := GetCreateIndexStmtNode(parseTree)
	if !ok {
		return nil, goerrors.Errorf("not a CREATE INDEX statement")
	}

	index := &Index{
		SchemaName:   indexNode.IndexStmt.Relation.Schemaname,
		IndexName:    indexNode.IndexStmt.Idxname,
		TableName:    indexNode.IndexStmt.Relation.Relname,
		AccessMethod: indexNode.IndexStmt.AccessMethod,
		IsUnique:     indexNode.IndexStmt.Unique,
		/*
			e.g. CREATE INDEX idx on table_name(id) with (fillfactor='70');
			index_stmt:{idxname:"idx" relation:{relname:"table_name" inh:true relpersistence:"p" location:21} access_method:"btree"
			index_params:{index_elem:{name:"id" ordering:SORTBY_DEFAULT nulls_ordering:SORTBY_NULLS_DEFAULT}}
			options:{def_elem:{defname:"fillfactor" arg:{string:{sval:"70"}} ...
			here again similar to ALTER table Storage parameters options is the high level field in for WITH options.
		*/
		StorageOptions:        make(map[string]string),
		Params:                indexProcessor.parseIndexParams(indexNode.IndexStmt.IndexParams),
		WhereClausePredicates: make([]WhereClausePredicate, 0),
		IsPartial:             indexNode.IndexStmt.WhereClause != nil,
	}
	for _, option := range indexNode.IndexStmt.GetOptions() {
		defElem := option.GetDefElem()
		index.StorageOptions[defElem.GetDefname()] = NormalizeDefElemArgToString(defElem.GetArg())
	}
	index.WhereClausePredicates = indexProcessor.parseWhereClause(indexNode.IndexStmt.WhereClause)

	return index, nil
}

func (indexProcessor *IndexProcessor) parseIndexParams(params []*pg_query.Node) []IndexParam {
	/*
		e.g.
		1. CREATE INDEX tsvector_idx ON public.documents  (title_tsvector, id);
		stmt:{index_stmt:{idxname:"tsvector_idx"  relation:{schemaname:"public"  relname:"documents"  inh:true  relpersistence:"p"  location:510}  access_method:"btree"
		index_params:{index_elem:{name:"title_tsvector"  ordering:SORTBY_DEFAULT  nulls_ordering:SORTBY_NULLS_DEFAULT}}  index_params:{index_elem:{name:"id"
		ordering:SORTBY_DEFAULT  nulls_ordering:SORTBY_NULLS_DEFAULT}}}}  stmt_location:479  stmt_len:69

		2. CREATE INDEX idx_json ON public.test_json ((data::jsonb));
		stmt:{index_stmt:{idxname:"idx_json"  relation:{schemaname:"public"  relname:"test_json"  inh:true  relpersistence:"p"  location:703}  access_method:"btree"
		index_params:{index_elem:{expr:{type_cast:{arg:{column_ref:{fields:{string:{sval:"data"}}  location:722}}  type_name:{names:{string:{sval:"jsonb"}}  typemod:-1
		location:728}  location:726}}  ordering:SORTBY_DEFAULT  nulls_ordering:SORTBY_NULLS_DEFAULT}}}}  stmt_location:676  stmt_len:59
	*/
	var indexParams []IndexParam
	for _, i := range params {
		ip := IndexParam{
			SortByOrder:  i.GetIndexElem().Ordering,
			ColName:      i.GetIndexElem().GetName(),
			IsExpression: i.GetIndexElem().GetExpr() != nil,
		}
		_, ip.OpclassName = getSchemaAndObjectName(i.GetIndexElem().GetOpclass())
		if ip.IsExpression {
			//For the expression index case to report in case casting to unsupported types #3
			typeNames := i.GetIndexElem().GetExpr().GetTypeCast().GetTypeName().GetNames()
			ip.ExprCastTypeSchema, ip.ExprCastTypeName = getSchemaAndObjectName(typeNames)
			ip.IsExprCastArrayType = isArrayType(i.GetIndexElem().GetExpr().GetTypeCast().GetTypeName())
		}
		indexParams = append(indexParams, ip)
	}
	return indexParams
}

func (ip *IndexProcessor) parseWhereClause(node *pg_query.Node) []WhereClausePredicate {
	if node == nil {
		return nil
	}

	var results []WhereClausePredicate

	switch {
	case node.GetBoolExpr() != nil:
		/*
			WHERE status <> 'active'::text OR (status <> 'inactive' AND status IS NOT NULL)
			- where_clause:{bool_expr:{boolop:OR_EXPR  args:{a_expr:{kind:AEXPR_OP  name:{string:{sval:"<>"}}  lexpr:{column_ref:{fields:{string:{sval:"status"}}  location:60}}  rexpr:{type_cast:{arg:{a_const:{sval:{sval:"active"}  location:70}}  type_name:{names:{string:{sval:"text"}}
			typemod:-1  location:80}  location:78}}  location:67}}  args:{bool_expr:{boolop:AND_EXPR  args:{a_expr:{kind:AEXPR_OP  name:{string:{sval:"<>"}}  lexpr:{column_ref:{fields:{string:{sval:"status"}}  location:89}}  rexpr:{a_const:{sval:{sval:"inactive"}  location:99}}  location:96}}
			args:{null_test:{arg:{column_ref:{fields:{string:{sval:"status"}}  location:114}}  nulltesttype:IS_NOT_NULL  location:121}}  location:110}}  location:85}
		*/
		for _, arg := range node.GetBoolExpr().Args {
			results = append(results, ip.parseWhereClause(arg)...)
		}
	case node.GetAExpr() != nil:
		results = append(results, ip.parseAExpr(node.GetAExpr())...)

	case node.GetNullTest() != nil:
		results = append(results, ip.parseNULLTest(node.GetNullTest())...)

	case node.GetBooleanTest() != nil:
		results = append(results, ip.parseBooleanTest(node.GetBooleanTest())...)

	case node.GetColumnRef() != nil:
		/*
			CREATE INDEX idx_simple1 ON public.test (id, employed) WHERE employed;
			- where_clause:{column_ref:{fields:{string:{sval:"employed"}} location:53}}}}
		*/
		colName := TraverseAndFindColumnName(node)
		results = append(results, WhereClausePredicate{
			ColName: colName,
		})
	}

	return results
}

/*
WHERE employed IS NOT true
- where_clause:{boolean_test:{arg:{column_ref:{fields:{string:{sval:"employed"}}  location:53}}  booltesttype:IS_NOT_TRUE  location:62}}}}  stmt_len:73}
*/
func (ip *IndexProcessor) parseBooleanTest(booleanTest *pg_query.BooleanTest) []WhereClausePredicate {
	if booleanTest == nil {
		return nil
	}
	var results []WhereClausePredicate
	colName := TraverseAndFindColumnName(booleanTest.Arg)
	val := ""
	switch booleanTest.Booltesttype {
	case pg_query.BoolTestType_IS_FALSE, pg_query.BoolTestType_IS_NOT_TRUE:
		val = "f"
	case pg_query.BoolTestType_IS_TRUE, pg_query.BoolTestType_IS_NOT_FALSE:
		val = "t"

	}
	results = append(results, WhereClausePredicate{
		ColName: colName,
		Value:   val,
	})
	return results
}

/*
WHERE status IS NOT NULL
- where_clause:{null_test:{arg:{column_ref:{fields:{string:{sval:"status"}}  location:139}}  nulltesttype:IS_NOT_NULL  location:146}}}}  stmt_location:79  stmt_len:78}
*/
func (ip *IndexProcessor) parseNULLTest(nullTest *pg_query.NullTest) []WhereClausePredicate {
	var results []WhereClausePredicate
	if nullTest == nil {
		return nil
	}
	colName := TraverseAndFindColumnName(nullTest.Arg)
	results = append(results, WhereClausePredicate{
		ColName:      colName,
		ColIsNULL:    nullTest.Nulltesttype == pg_query.NullTestType_IS_NULL,
		ColIsNotNULL: nullTest.Nulltesttype == pg_query.NullTestType_IS_NOT_NULL,
	})
	return results
}

/*
WHERE status <> 'active'::text
- where_clause:{a_expr:{kind:AEXPR_OP  name:{string:{sval:"<>"}}  lexpr:{column_ref:{fields:{string:{sval:"status"}}  location:60}}  rexpr:{type_cast:{arg:{a_const:{sval:{sval:"active"}  location:70}}  type_name:{names:{string:{sval:"text"}}  typemod:-1  location:80}  location:78}}  location:67}}}}  stmt_len:84}

WHERE status <> 'active'
- where_clause:{a_expr:{kind:AEXPR_OP  name:{string:{sval:"<>"}}  lexpr:{column_ref:{fields:{string:{sval:"status"}}  location:60}}  rexpr:{a_const:{sval:{sval:"active"}  location:70}}  location:67}}}}  stmt_len:78}
*/
func (ip *IndexProcessor) parseAExpr(aexpr *pg_query.A_Expr) []WhereClausePredicate {
	if aexpr == nil {
		return nil
	}
	var results []WhereClausePredicate
	op := ""
	if len(aexpr.Name) > 0 && aexpr.Name[0].GetString_() != nil {
		op = aexpr.Name[0].GetString_().Sval
	}
	colName := TraverseAndFindColumnName(aexpr.Lexpr)
	switch {
	case aexpr.Rexpr.GetList() != nil:
		/*
			WHERE status IN ('PROGRESS', 'DONE');
			- where_clause:{a_expr:{kind:AEXPR_IN  name:{string:{sval:"="}}  lexpr:{column_ref:{fields:{string:{sval:"status"}}  location:53}}
			rexpr:{list:{items:{a_const:{sval:{sval:"PROGRESS"}  location:64}}  items:{a_const:{sval:{sval:"DONE"}  location:70}}}}  location:60}}}}
		*/
		// in case IN and NOT IN operators it will be a list of items
		results = append(results, ip.parseItemsInList(aexpr.Rexpr.GetList().Items, colName, op)...)
	case aexpr.Rexpr.GetAArrayExpr() != nil:
		/*
			WHERE status = ANY (ARRAY['PROAO'::text, 'dfsad'::text]))
			- where_clause:{a_expr:{kind:AEXPR_OP_ANY  name:{string:{sval:"="}}  lexpr:{column_ref:{fields:{string:{sval:"status"}}  location:381}}
			rexpr:{a_array_expr:{elements:{type_cast:{arg:{a_const:{sval:{sval:"PROAO"}  location:401}}  type_name:{names:{string:{sval:"text"}}  typemod:-1  location:410}  location:408}}  elements:{type_cast:{arg:{a_const:{sval:{sval:"dfsad"}  location:416}}
		*/
		results = append(results, ip.parseItemsInList(aexpr.Rexpr.GetAArrayExpr().Elements, colName, op)...)
	default:
		// not a list which is single in condition
		results = append(results, WhereClausePredicate{
			ColName:  colName,
			Value:    getAConstValue(aexpr.Rexpr),
			Operator: op,
		})

	}
	return results
}

func (ip *IndexProcessor) parseItemsInList(list []*pg_query.Node, colName, op string) []WhereClausePredicate {
	var results []WhereClausePredicate
	for _, item := range list {
		//Append all of them as a separate item in clauses
		results = append(results, WhereClausePredicate{
			ColName:  colName,
			Value:    getAConstValue(item),
			Operator: op,
		})
	}
	return results
}

type Index struct {
	SchemaName   string
	IndexName    string
	TableName    string
	AccessMethod string
	IsUnique     bool
	// WITH options by name, e.g. fillfactor or hnsw's m
	StorageOptions        map[string]string
	Params                []IndexParam
	WhereClausePredicates []WhereClausePredicate
	IsPartial             bool
}

// All the where clause separated by AND / OR operators - not storing the relation with respect to operators for now
type WhereClausePredicate struct {
	//If the left expression in the condition is column name
	ColName string

	//If the right expression in the condition is a specific constant value
	Value string

	Operator string //operator in the left and right expression

	//If IS NOT NULL / IS NULL clause is used with the column
	ColIsNULL    bool
	ColIsNotNULL bool
}

type IndexParam struct {
	SortByOrder         pg_query.SortByDir
	ColName             string
	IsExpression        bool
	ExprCastTypeName    string //In case of expression and casting to a type
	ExprCastTypeSchema  string //In case of expression and casting to a type
	IsExprCastArrayType bool
	// without its schema; empty when the column uses its type's default operator class
	OpclassName string
	//Add more fields
}

func (indexParam *IndexParam) GetFullExprCastTypeName() string {
	return utils.BuildObjectName(indexParam.ExprCastTypeSchema, indexParam.ExprCastTypeName)
}

func (i *Index) GetObjectName() string {
	return fmt.Sprintf("%s ON %s", i.IndexName, i.GetTableName())
}
func (i *Index) GetSchemaName() string { return i.SchemaName }

func (i *Index) GetTableName() string {
	return utils.BuildObjectName(i.SchemaName, i.TableName)
}

func (i *Index) GetObjectType() string { return INDEX_OBJECT_TYPE }

//===========ALTER TABLE PROCESSOR ================================

// AlterTableProcessor handles parsing ALTER TABLE statements
type AlterTableProcessor struct{}

func NewAlterTableProcessor() *AlterTableProcessor {
	return &AlterTableProcessor{}
}

func (atProcessor *AlterTableProcessor) Process(parseTree *pg_query.ParseResult) (DDLObject, error) {
	alterNode, ok := getAlterStmtNode(parseTree)
	if !ok {
		return nil, goerrors.Errorf("not an ALTER TABLE statement")
	}

	alter := &AlterTable{
		SchemaName: alterNode.AlterTableStmt.Relation.Schemaname,
		TableName:  alterNode.AlterTableStmt.Relation.Relname,
		AlterType:  alterNode.AlterTableStmt.Cmds[0].GetAlterTableCmd().GetSubtype(),
	}

	// TODO: Alter statements can have multiple subcommands, but currently we are only processing the first one
	// Example:
	// ALTER TABLE ONLY public.device_events
	// ALTER COLUMN device_id SET NOT NULL;
	// ALTER COLUMN device_name DROP NOT NULL;
	// ALTER COLUMN device_type SET NOT NULL;
	// Add support for multiple alter commands in the same query

	// Parse specific alter command
	cmd := alterNode.AlterTableStmt.Cmds[0].GetAlterTableCmd()
	switch alter.AlterType {
	case pg_query.AlterTableType_AT_SetOptions:
		/*
			e.g. alter table test_1 alter column col1 set (attribute_option=value);
			cmds:{alter_table_cmd:{subtype:AT_SetOptions name:"col1" def:{list:{items:{def_elem:{defname:"attribute_option"
			arg:{type_name:{names:{string:{sval:"value"}} typemod:-1 location:263}} defaction:DEFELEM_UNSPEC location:246}}}}...

			for set attribute issue we will the type of alter setting the options and in the 'def' definition field which has the
			information of the type, we will check if there is any list which will only present in case there is syntax like <SubTYPE> (...)
		*/
		alter.NumSetAttributes = len(cmd.GetDef().GetList().GetItems())
	case pg_query.AlterTableType_AT_AddConstraint:
		alter.NumStorageOptions = len(cmd.GetDef().GetConstraint().GetOptions())
		/*
			e.g.
				ALTER TABLE example2
					ADD CONSTRAINT example2_pkey PRIMARY KEY (id);
				tmts:{stmt:{alter_table_stmt:{relation:{relname:"example2"  inh:true  relpersistence:"p"  location:693}
				cmds:{alter_table_cmd:{subtype:AT_AddConstraint  def:{constraint:{contype:CONSTR_PRIMARY  conname:"example2_pkey"
				location:710  keys:{string:{sval:"id"}}}}  behavior:DROP_RESTRICT}}  objtype:OBJECT_TABLE}}  stmt_location:679  stmt_len:72}

			e.g. ALTER TABLE ONLY public.meeting ADD CONSTRAINT no_time_overlap EXCLUDE USING gist (room_id WITH =, time_range WITH &&);
			cmds:{alter_table_cmd:{subtype:AT_AddConstraint def:{constraint:{contype:CONSTR_EXCLUSION conname:"no_time_overlap" location:41
			here again same checking the definition of the alter stmt if it has constraint and checking its type

			e.g. ALTER TABLE ONLY public.users ADD CONSTRAINT users_email_key UNIQUE (email) DEFERRABLE;
			alter_table_cmd:{subtype:AT_AddConstraint  def:{constraint:{contype:CONSTR_UNIQUE  conname:"users_email_key"
			deferrable:true  location:196  keys:{string:{sval:"email"}}}}  behavior:DROP_RESTRICT}}  objtype:OBJECT_TABLE}}

			similar to CREATE table 2nd case where constraint is at the end of column definitions mentioning the constraint only
			so here as well while adding constraint checking the type of constraint and the deferrable field of it.

			ALTER TABLE test ADD CONSTRAINT chk check (id<>'') NOT VALID;
			stmts:{stmt:...subtype:AT_AddConstraint def:{constraint:{contype:CONSTR_CHECK conname:"chk" location:22
			raw_expr:{a_expr:{kind:AEXPR_OP name:{string:{sval:"<>"}} lexpr:{column_ref:{fields:{string:{sval:"id"}} location:43}} rexpr:{a_const:{sval:{}
			location:47}} location:45}} skip_validation:true}} behavior:DROP_RESTRICT}} objtype:OBJECT_TABLE}} stmt_len:60}
		*/
		constraint := cmd.GetDef().GetConstraint()
		alter.ConstraintType = constraint.Contype
		alter.ConstraintName = constraint.Conname
		alter.IsDeferrable = constraint.Deferrable
		alter.ConstraintNotValid = constraint.SkipValidation // this is set for the NOT VALID clause
		alter.ConstraintColumns = parseColumnsFromKeys(constraint.GetKeys())
		if alter.ConstraintType == FOREIGN_CONSTR_TYPE {
			/*
				alter_table_cmd:{subtype:AT_AddConstraint  def:{constraint:{contype:CONSTR_FOREIGN  conname:"fk"  initially_valid:true
				pktable:{schemaname:"schema1"  relname:"abc"  inh:true  relpersistence:"p"
				In case of FKs the reference table is in PKTable field and columns are in FkAttrs
			*/
			alter.ConstraintColumns = parseColumnsFromKeys(constraint.FkAttrs)
			alter.ConstraintReferencedTable = utils.BuildObjectName(constraint.Pktable.Schemaname, constraint.Pktable.Relname)
			alter.ConstraintReferencedColumns = parseColumnsFromKeys(constraint.PkAttrs)
		}

	case pg_query.AlterTableType_AT_DisableRule:
		/*
			e.g. ALTER TABLE example DISABLE example_rule;
			cmds:{alter_table_cmd:{subtype:AT_DisableRule name:"example_rule" behavior:DROP_RESTRICT}} objtype:OBJECT_TABLE}}
			checking the subType is sufficient in this case
		*/
		alter.RuleName = cmd.Name
		//case CLUSTER ON
		/*
			e.g. ALTER TABLE example CLUSTER ON idx;
			stmt:{alter_table_stmt:{relation:{relname:"example" inh:true relpersistence:"p" location:13}
			cmds:{alter_table_cmd:{subtype:AT_ClusterOn name:"idx" behavior:DROP_RESTRICT}} objtype:OBJECT_TABLE}} stmt_len:32

		*/

	case pg_query.AlterTableType_AT_AttachPartition:
		/*
			e.g. ALTER TABLE ONLY public.device_events ATTACH PARTITION public.device_events_june2024 FOR VALUES FROM ('2024-06-01 00:00:00+00') TO ('2024-07-01 00:00:00+00');
			stmt:{alter_table_stmt:{relation:{schemaname:"public" relname:"device_events_pkey" inh:true relpersistence:"p" location:12}
			cmds:{alter_table_cmd:{subtype:AT_AttachPartition def:{partition_cmd:{name:{schemaname:"public" relname:"device_events_june2024_pkey" inh:true relpersistence:"p" location:55}}}behavior:DROP_RESTRICT}} objtype:OBJECT_INDEX}} stmt_len:89
		*/
		partitionCmd := cmd.GetDef().GetPartitionCmd()
		partitionChildTable := partitionCmd.GetName()
		alter.PartitionedChild = utils.BuildObjectName(partitionChildTable.Schemaname, partitionChildTable.Relname)

	case pg_query.AlterTableType_AT_SetNotNull:
		/*
			e.g. ALTER TABLE ONLY public.device_events ALTER COLUMN device_id SET NOT NULL;
			stmt:{alter_table_stmt:{relation:{schemaname:"public" relname:"device_events" inh:true relpersistence:"p" location:12}
			cmds:{alter_table_cmd:{subtype:AT_SetNotNull name:"device_id" behavior:DROP_RESTRICT}} objtype:OBJECT_TABLE}} stmt_len:40}
		*/
		alter.SetNotNullColumn = cmd.Name

	case pg_query.AlterTableType_AT_DropNotNull:
		/*
			e.g. ALTER TABLE ONLY public.device_events ALTER COLUMN device_id DROP NOT NULL;
			stmt:{alter_table_stmt:{relation:{schemaname:"public" relname:"device_events" inh:true relpersistence:"p" location:12}
			cmds:{alter_table_cmd:{subtype:AT_DropNotNull name:"device_id" behavior:DROP_RESTRICT}} objtype:OBJECT_TABLE}} stmt_len:40}
		*/
		alter.DropNotNullColumn = cmd.Name
	}

	return alter, nil
}

type AlterTable struct {
	Query             string
	SchemaName        string
	TableName         string
	AlterType         pg_query.AlterTableType
	RuleName          string
	NumSetAttributes  int
	NumStorageOptions int
	//In case AlterType - ADD_CONSTRAINT
	ConstraintType              pg_query.ConstrType
	ConstraintName              string
	ConstraintNotValid          bool
	ConstraintReferencedTable   string
	ConstraintReferencedColumns []string //In case of Foreign key constraint
	IsDeferrable                bool
	ConstraintColumns           []string
	PartitionedChild            string // In case this is a partitioned table
	// In case the ALTER TABLE contains multiple subcommands, collect all SET/DROP NOT NULL columns
	SetNotNullColumn  string
	DropNotNullColumn string
}

func (a *AlterTable) GetObjectName() string {
	return utils.BuildObjectName(a.SchemaName, a.TableName)
}
func (a *AlterTable) GetSchemaName() string { return a.SchemaName }

func (a *AlterTable) GetObjectType() string { return TABLE_OBJECT_TYPE }

func (a *AlterTable) GetTableName() string { return a.TableName }

func (a *AlterTable) AddPrimaryKeyOrUniqueCons() bool {
	return a.ConstraintType == PRIMARY_CONSTR_TYPE || a.ConstraintType == UNIQUE_CONSTR_TYPE
}

func (a *AlterTable) IsAddConstraintType() bool {
	return a.AlterType == pg_query.AlterTableType_AT_AddConstraint
}

//===========POLICY PROCESSOR ================================

// PolicyProcessor handles parsing CREATE POLICY statements
type PolicyProcessor struct{}

func NewPolicyProcessor() *PolicyProcessor {
	return &PolicyProcessor{}
}

func (policyProcessor *PolicyProcessor) Process(parseTree *pg_query.ParseResult) (DDLObject, error) {
	policyNode, ok := getPolicyStmtNode(parseTree)
	if !ok {
		return nil, goerrors.Errorf("not a CREATE POLICY statement")
	}

	policy := &Policy{
		PolicyName: policyNode.CreatePolicyStmt.GetPolicyName(),
		SchemaName: policyNode.CreatePolicyStmt.GetTable().GetSchemaname(),
		TableName:  policyNode.CreatePolicyStmt.GetTable().GetRelname(),
		RoleNames:  make([]string, 0),
	}
	roles := policyNode.CreatePolicyStmt.GetRoles()
	/*
		e.g. CREATE POLICY P ON tbl1 TO regress_rls_eve, regress_rls_frank USING (true);
		stmt:{create_policy_stmt:{policy_name:"p" table:{relname:"tbl1" inh:true relpersistence:"p" location:20} cmd_name:"all"
		permissive:true roles:{role_spec:{roletype:ROLESPEC_CSTRING rolename:"regress_rls_eve" location:28}} roles:{role_spec:
		{roletype:ROLESPEC_CSTRING rolename:"regress_rls_frank" location:45}} qual:{a_const:{boolval:{boolval:true} location:70}}}}
		stmt_len:75

		here role_spec of each roles is managing the roles related information in a POLICY DDL if any, so we can just check if there is
		a role name available in it which means there is a role associated with this DDL. Hence report it.

	*/
	for _, role := range roles {
		roleName := role.GetRoleSpec().GetRolename() // only in case there is role associated with a policy it will error out in schema migration
		if roleName != "" {
			//this means there is some role or grants used in this Policy, so detecting it
			policy.RoleNames = append(policy.RoleNames, roleName)
		}
	}
	return policy, nil
}

type Policy struct {
	SchemaName string
	TableName  string
	PolicyName string
	RoleNames  []string
}

func (p *Policy) GetObjectName() string {
	qualifiedTable := utils.BuildObjectName(p.SchemaName, p.TableName)
	return fmt.Sprintf("%s ON %s", p.PolicyName, qualifiedTable)
}
func (p *Policy) GetSchemaName() string { return p.SchemaName }

func (p *Policy) GetObjectType() string { return POLICY_OBJECT_TYPE }

//=====================TRIGGER PROCESSOR ==================

// TriggerProcessor handles parsing CREATE Trigger statements
type TriggerProcessor struct{}

func NewTriggerProcessor() *TriggerProcessor {
	return &TriggerProcessor{}
}

/*
e.g.CREATE CONSTRAINT TRIGGER some_trig

	AFTER DELETE ON xyz_schema.abc
	DEFERRABLE INITIALLY DEFERRED
	FOR EACH ROW EXECUTE PROCEDURE xyz_schema.some_trig();

create_trig_stmt:{isconstraint:true trigname:"some_trig" relation:{schemaname:"xyz_schema" relname:"abc" inh:true relpersistence:"p"
location:56} funcname:{string:{sval:"xyz_schema"}} funcname:{string:{sval:"some_trig"}} row:true events:8 deferrable:true initdeferred:true}}
stmt_len:160}

e.g. CREATE TRIGGER projects_loose_fk_trigger

	AFTER DELETE ON public.projects
	REFERENCING OLD TABLE AS old_table
	FOR EACH STATEMENT EXECUTE FUNCTION xyz_schema.some_trig();

stmt:{create_trig_stmt:{trigname:"projects_loose_fk_trigger" relation:{schemaname:"public" relname:"projects" inh:true
relpersistence:"p" location:58} funcname:{string:{sval:"xyz_schema"}} funcname:{string:{sval:"some_trig"}} events:8
transition_rels:{trigger_transition:{name:"old_table" is_table:true}}}} stmt_len:167}
*/
func (triggerProcessor *TriggerProcessor) Process(parseTree *pg_query.ParseResult) (DDLObject, error) {
	triggerNode, ok := getCreateTriggerStmtNode(parseTree)
	if !ok {
		return nil, goerrors.Errorf("not a CREATE TRIGGER statement")
	}

	trigger := &Trigger{
		SchemaName:  triggerNode.CreateTrigStmt.Relation.Schemaname,
		TableName:   triggerNode.CreateTrigStmt.Relation.Relname,
		TriggerName: triggerNode.CreateTrigStmt.Trigname,

		IsConstraint:           triggerNode.CreateTrigStmt.Isconstraint,
		NumTransitionRelations: len(triggerNode.CreateTrigStmt.GetTransitionRels()),
		Timing:                 triggerNode.CreateTrigStmt.Timing,
		Events:                 triggerNode.CreateTrigStmt.Events,
		ForEachRow:             triggerNode.CreateTrigStmt.Row,
	}
	_, trigger.FuncName = getSchemaAndObjectName(triggerNode.CreateTrigStmt.Funcname)

	return trigger, nil
}

type Trigger struct {
	SchemaName             string
	TableName              string
	TriggerName            string
	IsConstraint           bool
	NumTransitionRelations int
	ForEachRow             bool
	Timing                 int32
	Events                 int32
	FuncName               string //Unqualified function name
}

func (t *Trigger) GetObjectName() string {
	return fmt.Sprintf("%s ON %s", t.TriggerName, t.GetTableName())
}

func (t *Trigger) GetTableName() string {
	return utils.BuildObjectName(t.SchemaName, t.TableName)
}

func (t *Trigger) GetSchemaName() string { return t.SchemaName }

func (t *Trigger) GetObjectType() string { return TRIGGER_OBJECT_TYPE }

/*
e.g.CREATE TRIGGER after_insert_or_delete_trigger

	BEFORE INSERT OR DELETE ON main_table
	FOR EACH ROW
	EXECUTE FUNCTION handle_insert_or_delete();

stmt:{create_trig_stmt:{trigname:"after_insert_or_delete_trigger" relation:{relname:"main_table" inh:true relpersistence:"p"
location:111} funcname:{string:{sval:"handle_insert_or_delete"}} row:true timing:2 events:12}} stmt_len:177}

here,
timing - bits of BEFORE/AFTER/INSTEAD
events - bits of "OR" INSERT/UPDATE/DELETE/TRUNCATE
row - FOR EACH ROW (true), FOR EACH STATEMENT (false)
refer - https://github.com/pganalyze/pg_query_go/blob/c3a818d346a927c18469460bb18acb397f4f4301/parser/include/postgres/catalog/pg_trigger_d.h#L49

	TRIGGER_TYPE_BEFORE				(1 << 1)
	TRIGGER_TYPE_INSERT				(1 << 2)
	TRIGGER_TYPE_DELETE				(1 << 3)
	TRIGGER_TYPE_UPDATE				(1 << 4)
	TRIGGER_TYPE_TRUNCATE			(1 << 5)
	TRIGGER_TYPE_INSTEAD			(1 << 6)
*/
func (t *Trigger) IsBeforeRowTrigger() bool {
	isSecondBitSet := t.Timing&(1<<1) != 0
	return t.ForEachRow && isSecondBitSet
}

// ========================TYPE PROCESSOR======================

type TypeProcessor struct{}

func NewTypeProcessor() *TypeProcessor {
	return &TypeProcessor{}
}

func (typeProcessor *TypeProcessor) Process(parseTree *pg_query.ParseResult) (DDLObject, error) {
	compositeNode, isComposite := getCompositeTypeStmtNode(parseTree)
	enumNode, isEnum := getEnumTypeStmtNode(parseTree)
	rangeNode, isRange := getRangeTypeStmtNode(parseTree)

	switch {
	case isComposite:
		createType := &CreateType{
			TypeName:   compositeNode.CompositeTypeStmt.Typevar.GetRelname(),
			SchemaName: compositeNode.CompositeTypeStmt.Typevar.GetSchemaname(),
			Kind:       CreateTypeComposite,
		}
		for _, element := range compositeNode.CompositeTypeStmt.GetColdeflist() {
			colDef := element.GetColumnDef()
			if colDef == nil {
				continue
			}
			typeSchemaName, typeName := getSchemaAndObjectName(colDef.GetTypeName().GetNames())
			createType.CompositeFields = append(createType.CompositeFields, TableColumn{
				ColumnName:  colDef.GetColname(),
				TypeName:    typeName,
				TypeSchema:  typeSchemaName,
				IsArrayType: isArrayType(colDef.GetTypeName()),
			})
		}
		return createType, nil
	case isEnum:
		typeNames := enumNode.CreateEnumStmt.GetTypeName()
		typeSchemaName, typeName := getSchemaAndObjectName(typeNames)
		createType := &CreateType{
			TypeName:   typeName,
			SchemaName: typeSchemaName,
			Kind:       CreateTypeEnum,
		}
		return createType, nil
	case isRange:
		typeSchemaName, typeName := getSchemaAndObjectName(rangeNode.CreateRangeStmt.GetTypeName())
		createType := &CreateType{
			TypeName:   typeName,
			SchemaName: typeSchemaName,
			Kind:       CreateTypeRange,
		}
		multirangeSchemaName, multirangeTypeName, err := getMultirangeTypeName(rangeNode.CreateRangeStmt, typeSchemaName, typeName)
		if err != nil {
			return nil, err
		}
		createType.MultirangeSchemaName, createType.MultirangeTypeName = multirangeSchemaName, multirangeTypeName
		return createType, nil

	default:
		return nil, goerrors.Errorf("not CREATE TYPE statement")
	}

}

type CreateTypeKind int

const (
	CreateTypeUnknown CreateTypeKind = iota
	CreateTypeComposite
	CreateTypeEnum
	CreateTypeRange
	// not parsed from a statement: the multirange PostgreSQL creates along with a range type
	CreateTypeMultirange
)

type CreateType struct {
	TypeName   string
	SchemaName string
	Kind       CreateTypeKind
	// the multirange type PostgreSQL creates along with a range type
	MultirangeSchemaName string
	MultirangeTypeName   string
	CompositeFields      []TableColumn
}

func (c *CreateType) GetObjectName() string {
	return utils.BuildObjectName(c.SchemaName, c.TypeName)
}
func (c *CreateType) GetSchemaName() string { return c.SchemaName }

func (c *CreateType) GetObjectType() string { return TYPE_OBJECT_TYPE }

// getMultirangeTypeName returns the multirange_type_name option if given, else the name PostgreSQL
// derives (makeMultirangeTypeName): "multi" inserted before the first "range", or "_multirange"
// appended to the first 52 bytes of the name; either result is clipped to 63 bytes. An unqualified
// name is assumed to be in the range type's schema (pg_dump always qualifies it).
func getMultirangeTypeName(stmt *pg_query.CreateRangeStmt, rangeSchemaName string, rangeTypeName string) (string, string, error) {
	for _, param := range stmt.GetParams() {
		defElem := param.GetDefElem()
		if defElem == nil || defElem.GetDefname() != "multirange_type_name" {
			continue
		}
		var schemaName, typeName string
		// mirrors PG's defGetQualifiedName: a string literal or keyword is one unqualified name
		switch arg := defElem.GetArg(); {
		case arg.GetTypeName() != nil:
			schemaName, typeName = getSchemaAndObjectName(arg.GetTypeName().GetNames())
		case arg.GetString_() != nil:
			typeName = arg.GetString_().GetSval()
		}
		if typeName == "" {
			return "", "", goerrors.Errorf("unrecognized multirange_type_name of range type %s: %v", utils.BuildObjectName(rangeSchemaName, rangeTypeName), defElem.GetArg())
		}
		if schemaName == "" {
			schemaName = rangeSchemaName
		}
		return schemaName, typeName, nil
	}
	if idx := strings.Index(rangeTypeName, "range"); idx >= 0 {
		return rangeSchemaName, clipIdentifier(rangeTypeName[:idx] + "multi" + rangeTypeName[idx:]), nil
	}
	// PG cuts the name by bytes here (pnstrdup), even inside a multibyte character
	return rangeSchemaName, clipIdentifier(rangeTypeName[:min(len(rangeTypeName), maxIdentifierBytes-len("_multirange"))] + "_multirange"), nil
}

// NAMEDATALEN - 1
const maxIdentifierBytes = 63

// clipIdentifier cuts name to maxIdentifierBytes without splitting a multibyte character, as
// PostgreSQL's pg_mbcliplen does.
func clipIdentifier(name string) string {
	if len(name) <= maxIdentifierBytes {
		return name
	}
	end := maxIdentifierBytes
	for end > 0 && !utf8.RuneStart(name[end]) {
		end--
	}
	return name[:end]
}

//===========================DOMAIN PROCESSOR===================

type DomainProcessor struct{}

func NewDomainProcessor() *DomainProcessor {
	return &DomainProcessor{}
}

func (domainProcessor *DomainProcessor) Process(parseTree *pg_query.ParseResult) (DDLObject, error) {
	domainNode, ok := parseTree.Stmts[0].Stmt.Node.(*pg_query.Node_CreateDomainStmt)
	if !ok {
		return nil, goerrors.Errorf("not CREATE DOMAIN statement")
	}
	domainSchemaName, domainName := getSchemaAndObjectName(domainNode.CreateDomainStmt.GetDomainname())
	baseType := domainNode.CreateDomainStmt.GetTypeName()
	baseTypeSchemaName, baseTypeName := getSchemaAndObjectName(baseType.GetNames())
	return &CreateDomain{
		DomainName:      domainName,
		SchemaName:      domainSchemaName,
		BaseTypeName:    baseTypeName,
		BaseTypeSchema:  baseTypeSchemaName,
		IsBaseTypeArray: isArrayType(baseType),
	}, nil
}

type CreateDomain struct {
	DomainName      string
	SchemaName      string
	BaseTypeName    string
	BaseTypeSchema  string
	IsBaseTypeArray bool
}

func (d *CreateDomain) GetObjectName() string {
	return utils.BuildObjectName(d.SchemaName, d.DomainName)
}
func (d *CreateDomain) GetSchemaName() string { return d.SchemaName }

func (d *CreateDomain) GetObjectType() string { return DOMAIN_OBJECT_TYPE }

func (d *CreateDomain) GetFullBaseTypeName() string {
	return utils.BuildObjectName(d.BaseTypeSchema, d.BaseTypeName)
}

//===========================VIEW PROCESSOR===================

type ViewProcessor struct{}

func NewViewProcessor() *ViewProcessor {
	return &ViewProcessor{}
}

func (v *ViewProcessor) Process(parseTree *pg_query.ParseResult) (DDLObject, error) {
	viewNode, ok := getCreateViewNode(parseTree)
	if !ok {
		return nil, goerrors.Errorf("not a CREATE VIEW statement")
	}

	viewSchemaName := viewNode.ViewStmt.View.Schemaname
	viewName := viewNode.ViewStmt.View.Relname
	qualifiedViewName := utils.BuildObjectName(viewSchemaName, viewName)

	/*
		view_stmt:{view:{schemaname:"public" relname:"invoker_view" inh:true relpersistence:"p" location:12}
		query:{select_stmt:{target_list:{res_target:{val:{column_ref:{fields:{string:{sval:"id"}} location:95}} location:95}}
		from_clause:{...}
		where_clause:{...}
		options:{def_elem:{defname:"security_invoker" arg:{string:{sval:"true"}} defaction:DEFELEM_UNSPEC location:32}}
		options:{def_elem:{defname:"security_barrier" arg:{string:{sval:"false"}} defaction:DEFELEM_UNSPEC location:57}}
		with_check_option:NO_CHECK_OPTION}
	*/
	log.Infof("checking the view '%s' is security invoker view", qualifiedViewName)
	msg := GetProtoMessageFromParseTree(parseTree)
	defNamesWithValues, err := TraverseAndExtractDefNamesFromDefElem(msg)
	if err != nil {
		return nil, err
	}
	_, securityInvokerOptionPresent := defNamesWithValues["security_invoker"]
	view := View{
		SchemaName:      viewSchemaName,
		ViewName:        viewName,
		SecurityInvoker: securityInvokerOptionPresent,
	}
	return &view, nil
}

type View struct {
	SchemaName      string
	ViewName        string
	SecurityInvoker bool
}

func (v *View) GetObjectName() string {
	return utils.BuildObjectName(v.SchemaName, v.ViewName)
}
func (v *View) GetSchemaName() string { return v.SchemaName }

func (v *View) GetObjectType() string { return VIEW_OBJECT_TYPE }

//===========================MVIEW PROCESSOR===================

type MViewProcessor struct{}

func NewMViewProcessor() *MViewProcessor {
	return &MViewProcessor{}
}

func (mv *MViewProcessor) Process(parseTree *pg_query.ParseResult) (DDLObject, error) {
	mviewNode, ok := getCreateTableAsStmtNode(parseTree)
	if !ok {
		return nil, goerrors.Errorf("not a CREATE VIEW statement")
	}
	mview := MView{
		SchemaName: mviewNode.CreateTableAsStmt.Into.Rel.Schemaname,
		ViewName:   mviewNode.CreateTableAsStmt.Into.Rel.Relname,
	}
	return &mview, nil
}

type MView struct {
	SchemaName string
	ViewName   string
}

func (mv *MView) GetObjectName() string {
	return utils.BuildObjectName(mv.SchemaName, mv.ViewName)
}
func (mv *MView) GetSchemaName() string { return mv.SchemaName }

func (mv *MView) GetObjectType() string { return MVIEW_OBJECT_TYPE }

//=============================COLLATION PROCESSOR ==============

type CollationProcessor struct{}

func NewCollationProcessor() *CollationProcessor {
	return &CollationProcessor{}
}

func (cp *CollationProcessor) Process(parseTree *pg_query.ParseResult) (DDLObject, error) {
	defineStmt, ok := getDefineStmtNode(parseTree)
	if !ok {
		return nil, goerrors.Errorf("not a CREATE COLLATION statement")
	}
	schema, colName := getSchemaAndObjectName(defineStmt.Defnames)
	defNamesWithValues, err := TraverseAndExtractDefNamesFromDefElem(defineStmt.ProtoReflect())
	if err != nil {
		return nil, goerrors.Errorf("error getting the defElems in collation: %w", err)
	}
	collation := Collation{
		SchemaName:    schema,
		CollationName: colName,
		Options:       defNamesWithValues,
	}
	return &collation, nil
}

type Collation struct {
	SchemaName    string
	CollationName string
	Options       map[string]string
}

func (c *Collation) GetObjectName() string {
	return lo.Ternary(c.SchemaName != "", fmt.Sprintf("%s.%s", c.SchemaName, c.CollationName), c.CollationName)
}
func (c *Collation) GetSchemaName() string { return c.SchemaName }

func (c *Collation) GetObjectType() string { return COLLATION_OBJECT_TYPE }

// ============================Function Processor =================

type FunctionProcessor struct{}

func NewFunctionProcessor() *FunctionProcessor {
	return &FunctionProcessor{}
}

func (mv *FunctionProcessor) Process(parseTree *pg_query.ParseResult) (DDLObject, error) {
	funcNode, ok := getCreateFuncStmtNode(parseTree)
	if !ok {
		return nil, goerrors.Errorf("not a CREATE FUNCTION statement")
	}

	funcNameList := funcNode.CreateFunctionStmt.GetFuncname()
	funcSchemaName, funcName := getSchemaAndObjectName(funcNameList)
	function := Function{
		SchemaName: funcSchemaName,
		FuncName:   funcName,
		ReturnType: GetReturnTypeOfFunc(parseTree),
		HasSqlBody: funcNode.CreateFunctionStmt.GetSqlBody() != nil,
	}
	return &function, nil
}

type Function struct {
	SchemaName string
	FuncName   string
	ReturnType string
	HasSqlBody bool
}

func (f *Function) GetObjectName() string {
	return utils.BuildObjectName(f.SchemaName, f.FuncName)
}
func (f *Function) GetSchemaName() string { return f.SchemaName }

func (f *Function) GetObjectType() string { return FUNCTION_OBJECT_TYPE }

// ============================Extension Processor =================

type ExtensionProcessor struct{}

func NewExtensionProcessor() *ExtensionProcessor {
	return &ExtensionProcessor{}
}

func (ep *ExtensionProcessor) Process(parseTree *pg_query.ParseResult) (DDLObject, error) {
	extensionNode, ok := getCreateExtensionStmtNode(parseTree)
	if !ok {
		return nil, goerrors.Errorf("not a CREATE EXTENSION statement")
	}

	/*
		stmt:{create_extension_stmt:{extname:"hstore" if_not_exists:true
		options:{def_elem:{defname:"schema" arg:{string:{sval:"public"}}....
	*/
	defNames, err := TraverseAndExtractDefNamesFromDefElem(extensionNode.CreateExtensionStmt.ProtoReflect())
	if err != nil {
		return nil, goerrors.Errorf("error getting the defElems in extension: %w", err)
	}

	extension := &Extension{
		SchemaName:    defNames["schema"],
		ExtensionName: extensionNode.CreateExtensionStmt.Extname,
	}
	return extension, nil
}

type Extension struct {
	SchemaName    string
	ExtensionName string
}

func (e *Extension) GetObjectName() string {
	// returning unqualified name as extension name as required in most of the cases
	return e.ExtensionName
}

func (e *Extension) GetSchemaName() string { return e.SchemaName }

func (e *Extension) GetObjectType() string { return EXTENSION_OBJECT_TYPE }

//=============================No-Op PROCESSOR ==================

//No op Processor for objects we don't have Processor yet

type NoOpProcessor struct{}

func NewNoOpProcessor() *NoOpProcessor {
	return &NoOpProcessor{}
}

type Object struct {
	ObjectName string
	SchemaName string
}

func (o *Object) GetObjectName() string { return o.ObjectName }
func (o *Object) GetSchemaName() string { return o.SchemaName }
func (o *Object) GetObjectType() string { return "OBJECT" }

func (n *NoOpProcessor) Process(parseTree *pg_query.ParseResult) (DDLObject, error) {
	return &Object{}, nil
}

func GetDDLProcessor(parseTree *pg_query.ParseResult) (DDLProcessor, error) {
	stmtType := GetStatementType(parseTree.Stmts[0].Stmt.ProtoReflect())
	switch stmtType {
	case PG_QUERY_CREATE_STMT_NODE:
		return NewTableProcessor(), nil
	case PG_QUERY_INDEX_STMT:
		return NewIndexProcessor(), nil
	case PG_QUERY_ALTER_TABLE_STMT_NODE:
		return NewAlterTableProcessor(), nil
	case PG_QUERY_POLICY_STMT:
		return NewPolicyProcessor(), nil
	case PG_QUERY_CREATE_TRIG_STMT:
		return NewTriggerProcessor(), nil
	case PG_QUERY_COMPOSITE_TYPE_STMT, PG_QUERY_ENUM_TYPE_STMT, PG_QUERY_CREATE_RANGE_STMT_NODE:
		return NewTypeProcessor(), nil
	case PG_QUERY_CREATE_DOMAIN_STMT_NODE:
		return NewDomainProcessor(), nil
	case PG_QUERY_FOREIGN_TABLE_STMT:
		return NewForeignTableProcessor(), nil
	case PG_QUERY_VIEW_STMT:
		return NewViewProcessor(), nil
	case PG_QUERY_CREATE_TABLE_AS_STMT:
		if IsMviewObject(parseTree) {
			return NewMViewProcessor(), nil
		}
		return NewNoOpProcessor(), nil
	case PG_QUERY_DEFINE_STMT_NODE:
		if IsCollationObject(parseTree) {
			return NewCollationProcessor(), nil
		}
		return NewNoOpProcessor(), nil
	case PG_QUERY_CREATE_FUNCTION_STMT:
		return NewFunctionProcessor(), nil
	case PG_QUERY_CREATE_EXTENSION_STMT:
		return NewExtensionProcessor(), nil
	default:
		return NewNoOpProcessor(), nil
	}
}

var deferrableConstraintsList = []pg_query.ConstrType{
	pg_query.ConstrType_CONSTR_ATTR_DEFERRABLE,
	pg_query.ConstrType_CONSTR_ATTR_DEFERRED,
	pg_query.ConstrType_CONSTR_ATTR_IMMEDIATE,
}
