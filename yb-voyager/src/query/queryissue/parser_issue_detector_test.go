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
package queryissue

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	pg_query "github.com/pganalyze/pg_query_go/v6"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yugabyte/yb-voyager/yb-voyager/src/constants"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/issue"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/query/queryparser"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/utils"
	"github.com/yugabyte/yb-voyager/yb-voyager/src/ybversion"
	testutils "github.com/yugabyte/yb-voyager/yb-voyager/test/utils"
)

const (
	stmt1 = `CREATE OR REPLACE FUNCTION list_high_earners(threshold NUMERIC) RETURNS public.emp1.salary%TYPE AS $$
DECLARE
    emp_name employees.name%TYPE;
    emp_salary employees.salary%TYPE;
BEGIN
    FOR emp_name, emp_salary IN 
        SELECT name, salary FROM employees WHERE salary > threshold
    LOOP
        RAISE NOTICE 'Employee: %, Salary: %', emp_name, emp_salary;
    END LOOP;
	EXECUTE 'ALTER TABLE employees CLUSTER ON idx;';
	PERFORM pg_advisory_unlock(sender_id);
	PERFORM pg_advisory_unlock(receiver_id);

	 -- Conditional logic
	IF balance >= withdrawal THEN
		RAISE NOTICE 'Sufficient balance, processing withdrawal.';
		-- Add the amount to the receiver's account
		UPDATE accounts SET balance = balance + amount WHERE account_id = receiver;
	ELSIF balance > 0 AND balance < withdrawal THEN
		RAISE NOTICE 'Insufficient balance, consider reducing the amount.';
		-- Add the amount to the receiver's account
		UPDATE accounts SET balance = balance + amount WHERE account_id = receiver;
	ELSE
		-- Add the amount to the receiver's account
		UPDATE accounts SET balance = balance + amount WHERE account_id = receiver;
		RAISE NOTICE 'No funds available.';
	END IF;

    SELECT id, xpath('/person/name/text()', data) AS name FROM test_xml_type;

    SELECT * FROM employees e WHERE e.xmax = (SELECT MAX(xmax) FROM employees WHERE department = e.department);
	RETURN emp_salary;

END;
$$ LANGUAGE plpgsql;`
	stmt2 = `CREATE OR REPLACE FUNCTION process_order(orderid orders.id%TYPE) RETURNS VOID AS $$
DECLARE
    lock_acquired BOOLEAN;
BEGIN
    lock_acquired := pg_try_advisory_lock(orderid); -- not able to report this as it is an assignment statement TODO: fix when support this 

    IF NOT lock_acquired THEN
        RAISE EXCEPTION 'Order % already being processed by another session', orderid;
    END IF;

    UPDATE orders
    SET processed_at = NOW()
    WHERE orders.order_id = orderid;

    RAISE NOTICE 'Order % processed successfully', orderid;

	EXECUTE 'ALTER TABLE ONLY public.example ADD CONSTRAINT example_email_key UNIQUE (email) WITH (fillfactor=70)';

	EXECUTE 'CREATE UNLOGGED TABLE tbl_unlog (id int, val text);';

	EXECUTE 'CREATE INDEX idx_example ON example_table USING gin(name, name1);';

	EXECUTE 'CREATE INDEX idx_example ON schema1.example_table USING gist(name);';

    PERFORM pg_advisory_unlock(orderid);
END;
$$ LANGUAGE plpgsql;`
	stmt3 = `CREATE INDEX abc ON public.example USING btree (new_id) WITH (fillfactor='70');`
	stmt4 = `ALTER TABLE public.example DISABLE RULE example_rule;`
	stmt5 = `ALTER TABLE abc ADD CONSTRAINT cnstr_id UNIQUE (id) DEFERRABLE;`
	stmt6 = `SELECT id, first_name FROM employees WHERE pg_try_advisory_lock(600) IS TRUE AND salary > 700;`
	stmt7 = `SELECT xmin, COUNT(*) FROM employees GROUP BY xmin HAVING COUNT(*) > 1;`
	stmt8 = `SELECT  id, xml_column, xpath('/root/element/@attribute', xml_column) as xpath_resuls FROM xml_documents;`
	stmt9 = `CREATE TABLE order_details (
    detail_id integer NOT NULL,
    quantity integer,
    price_per_unit numeric,
    amount numeric GENERATED ALWAYS AS (((quantity)::numeric * price_per_unit)) STORED
);`
	stmt10 = `CREATE TABLE test_non_pk_multi_column_list (
	id numeric NOT NULL PRIMARY KEY,
	country_code varchar(3),
	record_type varchar(5),
	descriptions varchar(50)
) PARTITION BY LIST (country_code, record_type) ;`

	stmt11 = `CREATE TABLE "Test"(
	id int, 
	room_id int, 
	time_range trange,
	roomid int,
	timerange tsrange, 
	EXCLUDE USING gist (room_id WITH =, time_range WITH &&),
	CONSTRAINT no_time_overlap_constr EXCLUDE USING gist (roomid WITH =, timerange WITH &&)
);`
	stmt12 = `CREATE TABLE test_dt (id int, d daterange);`
	stmt13 = `CREATE INDEX idx_on_daterange on test_dt (d);`
	stmt14 = `CREATE MATERIALIZED VIEW public.sample_data_view AS
 SELECT sample_data.id,
    sample_data.name,
    sample_data.description,
    XMLFOREST(sample_data.name AS name, sample_data.description AS description) AS xml_data,
    pg_try_advisory_lock((sample_data.id)::bigint) AS lock_acquired,
    sample_data.ctid AS row_ctid,
    sample_data.xmin AS xmin_value
   FROM public.sample_data
  WITH NO DATA;`
	stmt15 = `CREATE VIEW public.orders_view AS
 SELECT orders.order_id,
    orders.customer_name,
    orders.product_name,
    orders.quantity,
    orders.price,
    XMLELEMENT(NAME "OrderDetails", XMLELEMENT(NAME "Customer", orders.customer_name), XMLELEMENT(NAME "Product", orders.product_name), XMLELEMENT(NAME "Quantity", orders.quantity), XMLELEMENT(NAME "TotalPrice", (orders.price * (orders.quantity)::numeric))) AS order_xml,
    XMLCONCAT(XMLELEMENT(NAME "Customer", orders.customer_name), XMLELEMENT(NAME "Product", orders.product_name)) AS summary_xml,
    pg_try_advisory_lock((hashtext((orders.customer_name || orders.product_name)))::bigint) AS lock_acquired,
    orders.ctid AS row_ctid,
    orders.xmin AS transaction_id
   FROM public.orders
   WITH LOCAL CHECK OPTION;`
	stmt16 = `CREATE TABLE public.xml_data_example (
    id SERIAL PRIMARY KEY,
    name VARCHAR(255),
	d daterange Unique,
    description XML DEFAULT xmlparse(document '<product><name>Default Product</name><price>100.00</price><category>Electronics</category></product>'),
    created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
) PARTITION BY LIST(id, name);`
	stmt17 = `ALTER TABLE invoices
ADD CONSTRAINT valid_invoice_structure
CHECK (xpath_exists('/invoice/customer', data));`
	stmt18 = `CREATE INDEX idx_invoices on invoices (xpath('/invoice/customer/text()', data));`
	stmt19 = `create table test_lo_default (id int, raster lo DEFAULT lo_import('3242'));`
	stmt20 = `CREATE VIEW public.view_explicit_security_invoker
	WITH (security_invoker = true) AS
	SELECT employee_id, first_name
	FROM public.employees;`
	stmt21 = `CREATE COLLATION case_insensitive (provider = icu, locale = 'und-u-ks-level2', deterministic = false);`
	stmt22 = `CREATE COLLATION new_schema.ignore_accents (provider = icu, locale = 'und-u-ks-level1-kc-true', deterministic = false);`
	stmt23 = `CREATE COLLATION upperfirst (provider = icu, locale = 'en-u-kf-upper', deterministic = true);`
	stmt24 = `CREATE COLLATION special (provider = icu, locale = 'en-u-kf-upper-kr-grek-latn');`
	stmt25 = `CREATE TABLE public.products (
    id INTEGER PRIMARY KEY,
    product_name VARCHAR(100),
    serial_number TEXT,
    UNIQUE NULLS NOT DISTINCT (product_name, serial_number)
	);`
	stmt26 = `ALTER TABLE public.products ADD CONSTRAINT unique_product_name UNIQUE NULLS NOT DISTINCT (product_name);`
	stmt27 = `CREATE UNIQUE INDEX unique_email_idx ON users (email) NULLS NOT DISTINCT;`

	// Foreign Key Datatype Mismatch Cases
	// Case 1: BIGINT → INTEGER (Simple mismatch)
	stmt28 = `CREATE TABLE users (id INTEGER PRIMARY KEY);`
	stmt29 = `CREATE TABLE orders (order_id SERIAL PRIMARY KEY, user_id BIGINT, FOREIGN KEY (user_id) REFERENCES users(id));`

	// Case 2: UUID → TEXT mismatch
	stmt30 = `CREATE TABLE payments (payment_id UUID PRIMARY KEY);`
	stmt31 = `CREATE TABLE invoices (invoice_id SERIAL PRIMARY KEY, payment_id TEXT);`
	stmt32 = `ALTER TABLE invoices ADD CONSTRAINT fk_payment_id FOREIGN KEY (payment_id) REFERENCES payments(payment_id);`

	// Case 3: Composite FK with partial mismatch (CHAR vs VARCHAR, INT vs TEXT)
	stmt33 = `CREATE TABLE shipments (shipment_id INTEGER, shipment_code CHAR(5), country_code INTEGER, PRIMARY KEY (shipment_id, shipment_code, country_code));`
	stmt34 = `CREATE TABLE delivery_tracking (tracking_id SERIAL PRIMARY KEY, shipment_id INTEGER, shipment_code VARCHAR(10), country_code TEXT);`
	stmt35 = `ALTER TABLE delivery_tracking ADD CONSTRAINT fk_shipment_ref FOREIGN KEY (shipment_id, shipment_code, country_code) REFERENCES shipments (shipment_id, shipment_code, country_code);`

	// Case 4: VARCHAR(10) → VARCHAR(5) mismatch
	stmt36 = `CREATE TABLE customers2 (customer_code VARCHAR(5) PRIMARY KEY);`
	stmt37 = `CREATE TABLE orders2 (order_id SERIAL PRIMARY KEY, customer_code VARCHAR(10));`
	stmt38 = `ALTER TABLE orders2 ADD CONSTRAINT fk_customer_code FOREIGN KEY (customer_code) REFERENCES customers2(customer_code);`

	// Case 5: NUMERIC(10,2) → NUMERIC(8,2) mismatch
	stmt39 = `CREATE TABLE products2 (product_id SERIAL PRIMARY KEY, price NUMERIC(10,2));`
	stmt40 = `CREATE TABLE orders3 (order_id SERIAL PRIMARY KEY, product_price NUMERIC(8,2));`
	stmt41 = `ALTER TABLE orders3 ADD CONSTRAINT fk_price FOREIGN KEY (product_price) REFERENCES products2(price);`

	// Case 6: Case sensitive tables and columns, INTERGER → BIGINT mismatch
	stmt42 = `CREATE TABLE "Accounts" ("UserID" INTEGER PRIMARY KEY);`
	stmt43 = `CREATE TABLE "Sessions" ("SessionID" SERIAL PRIMARY KEY, "UserID" BIGINT);`
	stmt44 = `ALTER TABLE "Sessions" ADD CONSTRAINT fk_userid FOREIGN KEY ("UserID") REFERENCES "Accounts"("UserID");`

	// Case 7: Partitioned table (single level), BIGINT → INTEGER mismatch
	stmt45 = `CREATE TABLE customers_root (id INTEGER PRIMARY KEY);`
	stmt46 = `CREATE TABLE orders_partitioned (
		order_id SERIAL,
		customer_id BIGINT
	) PARTITION BY RANGE (order_id);`
	stmt47 = `CREATE TABLE orders_p1 PARTITION OF orders_partitioned FOR VALUES FROM (1) TO (10000);`
	stmt48 = `ALTER TABLE orders_partitioned ADD CONSTRAINT fk_customer_id FOREIGN KEY (customer_id) REFERENCES customers_root(id);`

	// Case 8: Multi-level partitioned table, BIGINT → INTEGER mismatch
	stmt49 = `CREATE TABLE products_root (id INTEGER PRIMARY KEY);`
	stmt50 = `CREATE TABLE sales (
		sale_id INT,
		product_id BIGINT
	) PARTITION BY RANGE (sale_id);`
	stmt51 = `CREATE TABLE sales_q1 PARTITION OF sales FOR VALUES FROM (1) TO (1000) PARTITION BY RANGE (sale_id);`
	stmt52 = `CREATE TABLE sales_q1_jan PARTITION OF sales_q1 FOR VALUES FROM (1) TO (250);`
	stmt53 = `ALTER TABLE sales ADD CONSTRAINT fk_product_id FOREIGN KEY (product_id) REFERENCES products_root(id);`

	// Case 9: Inherited table (multi-level), BIGINT → INTEGER mismatch
	stmt54 = `CREATE TABLE base_items (item_id INTEGER PRIMARY KEY);`
	stmt55 = `CREATE TABLE derived_items_1 (extra_info TEXT) INHERITS (base_items);`
	stmt56 = `CREATE TABLE derived_items_2 (notes TEXT, item_id BIGINT) INHERITS (derived_items_1);`
	stmt57 = `ALTER TABLE derived_items_2 ADD CONSTRAINT fk_item_id FOREIGN KEY (item_id) REFERENCES base_items(item_id);`

	// Case 10: Cross-schema foreign key with BIGINT → INTEGER mismatch
	stmt58 = `CREATE SCHEMA schema1;`
	stmt59 = `CREATE SCHEMA schema2;`
	stmt60 = `CREATE TABLE schema2.departments (dept_id INTEGER PRIMARY KEY);`
	stmt61 = `CREATE TABLE schema1.employees (emp_id SERIAL PRIMARY KEY, dept_id BIGINT);`
	stmt62 = `ALTER TABLE schema1.employees ADD CONSTRAINT fk_dept FOREIGN KEY (dept_id) REFERENCES schema2.departments(dept_id);`

	// Additional type mapping test cases
	// Case 11: SMALLINT → INTEGER mismatch (testing int2 mapping)
	stmt63 = `CREATE TABLE small_users (id SMALLINT PRIMARY KEY);`
	stmt64 = `CREATE TABLE small_orders (order_id SERIAL PRIMARY KEY, user_id INTEGER);`
	stmt65 = `ALTER TABLE small_orders ADD CONSTRAINT fk_small_user FOREIGN KEY (user_id) REFERENCES small_users(id);`

	// Case 12: REAL → DOUBLE PRECISION mismatch (testing float4/float8 mapping)
	stmt66 = `CREATE TABLE measurements (id SERIAL PRIMARY KEY, value REAL);`
	stmt67 = `CREATE TABLE precise_measurements (id SERIAL PRIMARY KEY, value DOUBLE PRECISION);`
	stmt68 = `ALTER TABLE precise_measurements ADD CONSTRAINT fk_measurement FOREIGN KEY (value) REFERENCES measurements(value);`

	// Case 13: BOOLEAN → TEXT mismatch (testing bool mapping)
	stmt69 = `CREATE TABLE flags (id SERIAL PRIMARY KEY, is_active BOOLEAN);`
	stmt70 = `CREATE TABLE flag_logs (id SERIAL PRIMARY KEY, status TEXT);`
	stmt71 = `ALTER TABLE flag_logs ADD CONSTRAINT fk_flag_status FOREIGN KEY (status) REFERENCES flags(is_active);`

	// Case 14: SERIAL → BIGSERIAL mismatch (testing serial mapping)
	stmt72 = `CREATE TABLE simple_items (id SERIAL PRIMARY KEY);`
	stmt73 = `CREATE TABLE complex_items (id BIGSERIAL PRIMARY KEY);`
	stmt74 = `ALTER TABLE complex_items ADD CONSTRAINT fk_simple_item FOREIGN KEY (id) REFERENCES simple_items(id);`

	// Case 15: BIT(10) → BIT(8) mismatch
	stmt75 = `CREATE TABLE bit_flags (id SERIAL PRIMARY KEY, flags BIT(10));`
	stmt76 = `CREATE TABLE bit_logs (id SERIAL PRIMARY KEY, status_flags BIT(8));`
	stmt77 = `ALTER TABLE bit_logs ADD CONSTRAINT fk_bit_flags FOREIGN KEY (status_flags) REFERENCES bit_flags(flags);`

	// Case 16: TIMESTAMP(6) → TIMESTAMP(3) mismatch
	stmt78 = `CREATE TABLE precise_events (id SERIAL PRIMARY KEY, event_time TIMESTAMP(6));`
	stmt79 = `CREATE TABLE event_logs (id SERIAL PRIMARY KEY, log_time TIMESTAMP(3));`
	stmt80 = `ALTER TABLE event_logs ADD CONSTRAINT fk_event_time FOREIGN KEY (log_time) REFERENCES precise_events(event_time);`

	// Case 17: TIME(6) → TIME(3) mismatch
	stmt81 = `CREATE TABLE precise_schedules (id SERIAL PRIMARY KEY, start_time TIME(6));`
	stmt82 = `CREATE TABLE schedule_logs (id SERIAL PRIMARY KEY, log_time TIME(3));`
	stmt83 = `ALTER TABLE schedule_logs ADD CONSTRAINT fk_schedule_time FOREIGN KEY (log_time) REFERENCES precise_schedules(start_time);`

	// Case 18: INTERVAL(6) → INTERVAL(3) mismatch
	stmt84 = `CREATE TABLE precise_durations (id SERIAL PRIMARY KEY, duration INTERVAL(6));`
	stmt85 = `CREATE TABLE duration_logs (id SERIAL PRIMARY KEY, log_duration INTERVAL(3));`
	stmt86 = `ALTER TABLE duration_logs ADD CONSTRAINT fk_duration FOREIGN KEY (log_duration) REFERENCES precise_durations(duration);`

	// Case 19: TIMESTAMP WITH TIME ZONE precision mismatch
	stmt87 = `CREATE TABLE tz_events (id SERIAL PRIMARY KEY, event_time TIMESTAMP(6) WITH TIME ZONE);`
	stmt88 = `CREATE TABLE tz_logs (id SERIAL PRIMARY KEY, log_time TIMESTAMP(0) WITH TIME ZONE);`
	stmt89 = `ALTER TABLE tz_logs ADD CONSTRAINT fk_tz_event_time FOREIGN KEY (log_time) REFERENCES tz_events(event_time);`

	// Case 20: TIME WITH TIME ZONE precision mismatch
	stmt90 = `CREATE TABLE tz_schedules (id SERIAL PRIMARY KEY, start_time TIME(6) WITH TIME ZONE);`
	stmt91 = `CREATE TABLE tz_schedule_logs (id SERIAL PRIMARY KEY, log_time TIME(0) WITH TIME ZONE);`
	stmt92 = `ALTER TABLE tz_schedule_logs ADD CONSTRAINT fk_tz_schedule_time FOREIGN KEY (log_time) REFERENCES tz_schedules(start_time);`

	// Case 21: VARBIT(10) → VARBIT(8) mismatch
	stmt93 = `CREATE TABLE varbit_flags (id SERIAL PRIMARY KEY, flags VARBIT(10));`
	stmt94 = `CREATE TABLE varbit_logs (id SERIAL PRIMARY KEY, status_flags VARBIT(8));`
	stmt95 = `ALTER TABLE varbit_logs ADD CONSTRAINT fk_varbit_flags FOREIGN KEY (status_flags) REFERENCES varbit_flags(flags);`
)

func modifiedIssuesforPLPGSQL(issues []QueryIssue, objType string, objName string) []QueryIssue {
	return lo.Map(issues, func(i QueryIssue, _ int) QueryIssue {
		i.ObjectType = objType
		i.ObjectName = objName
		return i
	})
}
func TestAllIssues(t *testing.T) {
	requiredDDLs := []string{stmt12}
	parserIssueDetector := NewParserIssueDetector()
	stmtsWithExpectedIssues := map[string][]QueryIssue{
		stmt1: []QueryIssue{
			NewClusterONIssue("TABLE", "employees", "ALTER TABLE employees CLUSTER ON idx;"),
			NewAdvisoryLocksIssue("DML_QUERY", "", "SELECT pg_advisory_unlock(sender_id);"),
			NewAdvisoryLocksIssue("DML_QUERY", "", "SELECT pg_advisory_unlock(receiver_id);"),
			NewXmlFunctionsIssue("DML_QUERY", "", "SELECT id, xpath('/person/name/text()', data) AS name FROM test_xml_type;"),
			NewXmaxSystemColumnIssue("DML_QUERY", "", "SELECT * FROM employees e WHERE e.xmax = (SELECT MAX(xmax) FROM employees WHERE department = e.department);"),
		},
		stmt2: []QueryIssue{
			NewStorageParameterIssue("TABLE", "public.example", "ALTER TABLE ONLY public.example ADD CONSTRAINT example_email_key UNIQUE (email) WITH (fillfactor=70);"),
			NewMultiColumnGinIndexIssue("INDEX", "idx_example ON example_table", "CREATE INDEX idx_example ON example_table USING gin(name, name1);"),
			NewUnsupportedGistIndexMethodIssue("INDEX", "idx_example ON schema1.example_table", "CREATE INDEX idx_example ON schema1.example_table USING gist(name);"),
			NewAdvisoryLocksIssue("DML_QUERY", "", "SELECT pg_advisory_unlock(orderid);"),
		},
		stmt3: []QueryIssue{
			NewStorageParameterIssue("INDEX", "abc ON public.example", stmt3),
		},
		stmt4: []QueryIssue{
			NewAlterTableDisableRuleIssue("TABLE", "public.example", stmt4, "example_rule"),
		},
		stmt5: []QueryIssue{
			NewDeferrableConstraintIssue("TABLE", "abc", stmt5, "cnstr_id"),
		},
		stmt6: []QueryIssue{
			NewAdvisoryLocksIssue("DML_QUERY", "", stmt6),
		},
		stmt7: []QueryIssue{
			NewXminSystemColumnIssue("DML_QUERY", "", stmt7),
		},
		stmt8: []QueryIssue{
			NewXmlFunctionsIssue("DML_QUERY", "", stmt8),
		},
		stmt9: []QueryIssue{
			NewGeneratedColumnsIssue("TABLE", "order_details", stmt9, []string{"amount"}),
		},
		stmt10: []QueryIssue{
			NewMultiColumnListPartition("TABLE", "test_non_pk_multi_column_list", stmt10),
			NewInsufficientColumnInPKForPartition("TABLE", "test_non_pk_multi_column_list", stmt10, []string{"country_code", "record_type"}),
		},
		stmt11: []QueryIssue{
			NewExclusionConstraintIssue("TABLE", "Test", stmt11, "Test_room_id_time_range_excl"),
			NewExclusionConstraintIssue("TABLE", "Test", stmt11, "no_time_overlap_constr"),
			NewRangeLiveMigrationDatatypeIssue("TABLE", "Test", stmt11, "tsrange", "timerange"),
		},
		stmt13: []QueryIssue{
			NewIndexOnDaterangeDatatypeIssue("INDEX", "idx_on_daterange ON test_dt", stmt13),
		},
	}

	//Should modify it in similar way we do it actual code as the particular DDL issue in plpgsql can have different Details map on the basis of objectType
	stmtsWithExpectedIssues[stmt1] = modifiedIssuesforPLPGSQL(stmtsWithExpectedIssues[stmt1], "FUNCTION", "list_high_earners")

	stmtsWithExpectedIssues[stmt2] = modifiedIssuesforPLPGSQL(stmtsWithExpectedIssues[stmt2], "FUNCTION", "process_order")

	for _, stmt := range requiredDDLs {
		err := parserIssueDetector.ParseAndProcessDDL(stmt)
		assert.NoError(t, err, "Error parsing required ddl: %s", stmt)
	}

	parserIssueDetector.FinalizeTablesMetadata()

	for stmt, expectedIssues := range stmtsWithExpectedIssues {
		issues, err := parserIssueDetector.GetAllIssues(stmt, ybversion.V2024_2_3_1)
		assert.NoError(t, err, "Error detecting issues for statement: %s", stmt)

		assert.Equal(t, len(expectedIssues), len(issues), "Mismatch in issue count for statement: %s", stmt)
		for _, expectedIssue := range expectedIssues {
			found := slices.ContainsFunc(issues, func(queryIssue QueryIssue) bool {
				return cmp.Equal(expectedIssue, queryIssue)
			})
			assert.True(t, found, "Expected issue not found: %v in statement: %s", expectedIssue, stmt)
		}
	}

}

func TestDDLIssues(t *testing.T) {
	requiredDDLs := []string{stmt16, stmt28, stmt29, stmt30, stmt31, stmt32, stmt33, stmt34, stmt35, stmt36, stmt37, stmt38, stmt39, stmt40, stmt41, stmt42, stmt43, stmt44, stmt45, stmt46, stmt47, stmt48, stmt49, stmt50, stmt51, stmt52, stmt53, stmt54, stmt55, stmt56, stmt57, stmt58, stmt59, stmt60, stmt61, stmt62, stmt63, stmt64, stmt65, stmt66, stmt67, stmt68, stmt69, stmt70, stmt71, stmt72, stmt73, stmt74, stmt75, stmt76, stmt77, stmt78, stmt79, stmt80, stmt81, stmt82, stmt83, stmt84, stmt85, stmt86, stmt87, stmt88, stmt89, stmt90, stmt91, stmt92, stmt93, stmt94, stmt95}
	parserIssueDetector := NewParserIssueDetector()
	stmtsWithExpectedIssues := map[string][]QueryIssue{
		stmt14: []QueryIssue{
			NewAdvisoryLocksIssue("MVIEW", "public.sample_data_view", stmt14),
			NewCtidSystemColumnIssue("MVIEW", "public.sample_data_view", stmt14),
			NewXminSystemColumnIssue("MVIEW", "public.sample_data_view", stmt14),
			NewXmlFunctionsIssue("MVIEW", "public.sample_data_view", stmt14),
		},
		stmt15: []QueryIssue{
			NewAdvisoryLocksIssue("VIEW", "public.orders_view", stmt15),
			NewCtidSystemColumnIssue("VIEW", "public.orders_view", stmt15),
			NewXminSystemColumnIssue("VIEW", "public.orders_view", stmt15),
			NewXmlFunctionsIssue("VIEW", "public.orders_view", stmt15),
			//TODO: Add CHECK OPTION issue when we move it from regex to parser logic
		},
		stmt16: []QueryIssue{
			NewXmlFunctionsIssue("TABLE", "public.xml_data_example", stmt16),
			NewPrimaryOrUniqueConstraintOnDaterangeDatatypeIssue("TABLE", "public.xml_data_example", stmt16, "daterange", "xml_data_example_d_key"),
			NewMultiColumnListPartition("TABLE", "public.xml_data_example", stmt16),
			NewInsufficientColumnInPKForPartition("TABLE", "public.xml_data_example", stmt16, []string{"name"}),
			NewXMLDatatypeIssue("TABLE", "public.xml_data_example", stmt16, "XML", "description"),
			NewRangeLiveMigrationDatatypeIssue("TABLE", "public.xml_data_example", stmt16, "daterange", "d"),
		},
		stmt17: []QueryIssue{
			NewXmlFunctionsIssue("TABLE", "invoices", stmt17),
		},
		stmt18: []QueryIssue{
			NewXmlFunctionsIssue("INDEX", "idx_invoices ON invoices", stmt18),
		},
		stmt19: []QueryIssue{
			NewLODatatypeIssue("TABLE", "test_lo_default", stmt19, "LARGE OBJECT", "raster"),
			NewLOFuntionsIssue("TABLE", "test_lo_default", stmt19, []string{"lo_import"}),
		},
		stmt20: []QueryIssue{
			NewSecurityInvokerViewIssue("VIEW", "public.view_explicit_security_invoker", stmt20),
		},
		stmt21: []QueryIssue{
			NewNonDeterministicCollationIssue("COLLATION", "case_insensitive", stmt21),
		},
		stmt22: []QueryIssue{
			NewNonDeterministicCollationIssue("COLLATION", "new_schema.ignore_accents", stmt22),
		},
		stmt23: []QueryIssue{
			NewDeterministicOptionCollationIssue("COLLATION", "upperfirst", stmt23),
		},
		stmt24: []QueryIssue{},
		stmt25: []QueryIssue{
			NewUniqueNullsNotDistinctIssue("TABLE", "public.products", stmt25),
		},
		stmt26: []QueryIssue{
			NewUniqueNullsNotDistinctIssue("TABLE", "public.products", stmt26),
		},
		stmt27: []QueryIssue{
			NewUniqueNullsNotDistinctIssue("INDEX", "unique_email_idx ON users", stmt27),
		},
		stmt29: []QueryIssue{
			NewForeignKeyDatatypeMismatchIssue("TABLE", "orders", stmt29, "orders.user_id", "users.id", "bigint", "integer", ObjectUsageCategoryUnused),
		},
		stmt32: []QueryIssue{
			NewForeignKeyDatatypeMismatchIssue("TABLE", "invoices", stmt32, "invoices.payment_id", "payments.payment_id", "text", "uuid", ObjectUsageCategoryUnused),
		},
		stmt35: []QueryIssue{
			NewForeignKeyDatatypeMismatchIssue("TABLE", "delivery_tracking", stmt35, "delivery_tracking.shipment_code", "shipments.shipment_code", "varchar(10)", "char(5)", ObjectUsageCategoryUnused),
			NewForeignKeyDatatypeMismatchIssue("TABLE", "delivery_tracking", stmt35, "delivery_tracking.country_code", "shipments.country_code", "text", "integer", ObjectUsageCategoryUnused),
		},
		stmt38: []QueryIssue{},
		stmt41: []QueryIssue{},
		stmt44: []QueryIssue{
			NewForeignKeyDatatypeMismatchIssue("TABLE", "Sessions", stmt44, "Sessions.UserID", "Accounts.UserID", "bigint", "integer", ObjectUsageCategoryUnused),
		},
		stmt48: []QueryIssue{
			NewForeignKeyDatatypeMismatchIssue("TABLE", "orders_partitioned", stmt48, "orders_partitioned.customer_id", "customers_root.id", "bigint", "integer", ObjectUsageCategoryUnused),
		},
		stmt53: []QueryIssue{
			NewForeignKeyDatatypeMismatchIssue("TABLE", "sales", stmt53, "sales.product_id", "products_root.id", "bigint", "integer", ObjectUsageCategoryUnused),
		},
		stmt55: []QueryIssue{
			NewInheritanceIssue("TABLE", "derived_items_1", stmt55),
		},
		stmt56: []QueryIssue{
			NewInheritanceIssue("TABLE", "derived_items_2", stmt56),
		},
		stmt57: []QueryIssue{
			NewForeignKeyDatatypeMismatchIssue("TABLE", "derived_items_2", stmt57, "derived_items_2.item_id", "base_items.item_id", "bigint", "integer", ObjectUsageCategoryUnused),
		},
		stmt62: []QueryIssue{
			NewForeignKeyDatatypeMismatchIssue("TABLE", "schema1.employees", stmt62, "schema1.employees.dept_id", "schema2.departments.dept_id", "bigint", "integer", ObjectUsageCategoryUnused),
		},
		stmt65: []QueryIssue{
			NewForeignKeyDatatypeMismatchIssue("TABLE", "small_orders", stmt65, "small_orders.user_id", "small_users.id", "integer", "smallint", ObjectUsageCategoryUnused),
		},
		stmt68: []QueryIssue{
			NewForeignKeyDatatypeMismatchIssue("TABLE", "precise_measurements", stmt68, "precise_measurements.value", "measurements.value", "double precision", "real", ObjectUsageCategoryUnused),
		},
		stmt71: []QueryIssue{
			NewForeignKeyDatatypeMismatchIssue("TABLE", "flag_logs", stmt71, "flag_logs.status", "flags.is_active", "text", "boolean", ObjectUsageCategoryUnused),
		},
		stmt74: []QueryIssue{
			NewForeignKeyDatatypeMismatchIssue("TABLE", "complex_items", stmt74, "complex_items.id", "simple_items.id", "bigserial", "serial", ObjectUsageCategoryUnused),
		},
		stmt77: []QueryIssue{},
		stmt80: []QueryIssue{},
		stmt83: []QueryIssue{},
		stmt86: []QueryIssue{},
		stmt89: []QueryIssue{},
		stmt92: []QueryIssue{},
		stmt95: []QueryIssue{},
	}
	for _, stmt := range requiredDDLs {
		err := parserIssueDetector.ParseAndProcessDDL(stmt)
		assert.NoError(t, err, "Error parsing required ddl: %s", stmt)
	}

	parserIssueDetector.FinalizeTablesMetadata()

	for stmt, expectedIssues := range stmtsWithExpectedIssues {
		issues, err := parserIssueDetector.GetDDLIssues(stmt, ybversion.V2024_2_3_1)
		assert.NoError(t, err, "Error detecting issues for statement: %s", stmt)

		// Debug: Print all detected issues
		fmt.Printf("\n=== Statement: %s ===\n", stmt)
		fmt.Printf("Expected issues: %d, Actual issues: %d\n", len(expectedIssues), len(issues))
		for i, issue := range issues {
			fmt.Printf("Issue %d: %+v\n", i+1, issue)
		}
		if len(expectedIssues) > 0 {
			fmt.Printf("Expected issues:\n")
			for i, expectedIssue := range expectedIssues {
				fmt.Printf("Expected %d: %+v\n", i+1, expectedIssue)
			}
		}

		assert.Equal(t, len(expectedIssues), len(issues),
			"Mismatch in issue count for statement: %s", stmt)

		for _, expectedIssue := range expectedIssues {
			found := slices.ContainsFunc(issues, func(queryIssue QueryIssue) bool {
				return cmp.Equal(expectedIssue, queryIssue)
			})
			assert.True(t, found,
				"Expected issue not found: %v in statement: %s. \nFound: %v",
				expectedIssue, stmt, issues)
		}
	}
}

func TestUnloggedTableIssueReportedInOlderVersion(t *testing.T) {
	stmt := "CREATE UNLOGGED TABLE tbl_unlog (id int, val text);"
	parserIssueDetector := NewParserIssueDetector()
	// Not reported by default
	issues, err := parserIssueDetector.GetDDLIssues(stmt, ybversion.V2024_2_3_1)
	testutils.FatalIfError(t, err)
	assert.Equal(t, 0, len(issues))

	// older version should report the issue
	issues, err = parserIssueDetector.GetDDLIssues(stmt, ybversion.V2024_1_0_0)
	testutils.FatalIfError(t, err)
	assert.Equal(t, 1, len(issues))
	assert.True(t, cmp.Equal(issues[0], NewUnloggedTableIssue("TABLE", "tbl_unlog", stmt)))
}

func TestLargeObjectIssues(t *testing.T) {
	sqls := []string{
		`CREATE OR REPLACE FUNCTION manage_large_object(loid OID) RETURNS VOID AS $$
BEGIN
    IF loid IS NOT NULL THEN
        -- Unlink the large object to free up storage
        PERFORM lo_unlink(loid);
    END IF;
END;
$$ LANGUAGE plpgsql;`,
		`CREATE OR REPLACE FUNCTION import_file_to_table(file_path TEXT, doc_title TEXT)
RETURNS VOID AS $$
DECLARE
    loid OID;
BEGIN
    -- Import the file and get the large object OID
    loid := lo_import(file_path); -- NOT DETECTED 

    -- Insert the file metadata and OID into the table
    INSERT INTO documents (title, content_oid) VALUES (doc_title, lo_import(file_path));

    RAISE NOTICE 'File imported with OID % and linked to title %', loid, doc_title;
END;
$$ LANGUAGE plpgsql;
`,
		`CREATE OR REPLACE FUNCTION export_large_object(doc_title TEXT, file_path TEXT)
RETURNS VOID AS $$
DECLARE
    loid OID;
BEGIN
    -- Retrieve the OID of the large object associated with the given title
    SELECT content_oid INTO loid FROM documents WHERE title = doc_title;

    -- Check if the large object exists
    IF loid IS NULL THEN
        RAISE EXCEPTION 'No large object found for title %', doc_title;
    END IF;

    -- Export the large object to the specified file
    PERFORM lo_export(loid, file_path);

    RAISE NOTICE 'Large object with OID % exported to %', loid, file_path;
END;
$$ LANGUAGE plpgsql;
`,
		`CREATE OR REPLACE PROCEDURE read_large_object(doc_title TEXT)
AS $$
DECLARE
    loid OID;
    fd INTEGER;
    buffer BYTEA;
    content TEXT;
BEGIN
    -- Retrieve the OID of the large object associated with the given title
    SELECT content_oid INTO loid FROM documents WHERE title = doc_title;

    -- Check if the large object exists
    IF loid IS NULL THEN
        RAISE EXCEPTION 'No large object found for title %', doc_title;
    END IF;

    -- Open the large object for reading
    fd := lo_open(loid, 262144); -- 262144 = INV_READ

    -- Read data from the large object
    buffer := lo_get(fd);
    content := convert_from(buffer, 'UTF8');

    -- Close the large object
    PERFORM lo_close(fd);

END;
$$ LANGUAGE plpgsql;
`,
		`CREATE OR REPLACE FUNCTION write_to_large_object(doc_title TEXT, new_data TEXT)
RETURNS VOID AS $$
DECLARE
    loid OID;
    fd INTEGER;
BEGIN
    -- Create the table if it doesn't already exist
    EXECUTE 'CREATE TABLE IF NOT EXISTS test_large_objects(id INT, raster lo DEFAULT lo_import(3242));';

    -- Retrieve the OID of the large object associated with the given title
    SELECT content_oid INTO loid FROM documents WHERE title = doc_title;

    -- Check if the large object exists
    IF loid IS NULL THEN
        RAISE EXCEPTION 'No large object found for title %', doc_title;
    END IF;

    -- Open the large object for writing
    fd := lo_open(loid, 524288); -- 524288 = INV_WRITE

    -- Write new data to the large object
    PERFORM lo_put(fd, convert_to(new_data, 'UTF8'));

    -- Close the large object
    PERFORM lo_close(fd);

    RAISE NOTICE 'Data written to large object with OID %', loid;
END;
$$ LANGUAGE plpgsql;
`,
		`CREATE TRIGGER t_raster BEFORE UPDATE OR DELETE ON image
    FOR EACH ROW EXECUTE FUNCTION lo_manage(raster);`,
	}

	expectedSQLsWithIssues := map[string][]QueryIssue{
		sqls[0]: []QueryIssue{
			NewLOFuntionsIssue("DML_QUERY", "", "SELECT lo_unlink(loid);", []string{"lo_unlink"}),
		},
		sqls[1]: []QueryIssue{
			NewLOFuntionsIssue("DML_QUERY", "", "INSERT INTO documents (title, content_oid) VALUES (doc_title, lo_import(file_path));", []string{"lo_import"}),
		},
		sqls[2]: []QueryIssue{
			NewLOFuntionsIssue("DML_QUERY", "", "SELECT lo_export(loid, file_path);", []string{"lo_export"}),
		},
		sqls[3]: []QueryIssue{
			NewLOFuntionsIssue("DML_QUERY", "", "SELECT lo_close(fd);", []string{"lo_close"}),
		},
		sqls[4]: []QueryIssue{
			NewLOFuntionsIssue("DML_QUERY", "", "SELECT lo_put(fd, convert_to(new_data, 'UTF8'));", []string{"lo_put"}),
			NewLOFuntionsIssue("DML_QUERY", "", "SELECT lo_close(fd);", []string{"lo_close"}),
			NewLODatatypeIssue("TABLE", "test_large_objects", "CREATE TABLE IF NOT EXISTS test_large_objects(id INT, raster lo DEFAULT lo_import(3242));", "LARGE OBJECT", "raster"),
			NewLOFuntionsIssue("TABLE", "test_large_objects", "CREATE TABLE IF NOT EXISTS test_large_objects(id INT, raster lo DEFAULT lo_import(3242));", []string{"lo_import"}),
		},
		sqls[5]: []QueryIssue{
			NewLOFuntionsIssue("TRIGGER", "t_raster ON image", sqls[5], []string{"lo_manage"}),
		},
	}
	expectedSQLsWithIssues[sqls[0]] = modifiedIssuesforPLPGSQL(expectedSQLsWithIssues[sqls[0]], "FUNCTION", "manage_large_object")
	expectedSQLsWithIssues[sqls[1]] = modifiedIssuesforPLPGSQL(expectedSQLsWithIssues[sqls[1]], "FUNCTION", "import_file_to_table")
	expectedSQLsWithIssues[sqls[2]] = modifiedIssuesforPLPGSQL(expectedSQLsWithIssues[sqls[2]], "FUNCTION", "export_large_object")
	expectedSQLsWithIssues[sqls[3]] = modifiedIssuesforPLPGSQL(expectedSQLsWithIssues[sqls[3]], "PROCEDURE", "read_large_object")
	expectedSQLsWithIssues[sqls[4]] = modifiedIssuesforPLPGSQL(expectedSQLsWithIssues[sqls[4]], "FUNCTION", "write_to_large_object")

	parserIssueDetector := NewParserIssueDetector()

	for stmt, expectedIssues := range expectedSQLsWithIssues {
		issues, err := parserIssueDetector.GetAllIssues(stmt, ybversion.V2024_2_3_1)
		fmt.Printf("%v", issues)

		assert.NoError(t, err, "Error detecting issues for statement: %s", stmt)
		assert.Equal(t, len(expectedIssues), len(issues), "Mismatch in issue count for statement: %s", stmt)
		for _, expectedIssue := range expectedIssues {
			if g := CheckIssueSupportMaturityInTDBVersion(expectedIssue, ybversion.V2024_2_3_1); g != "" {
				expectedIssue.Description = utils.JoinSentences(expectedIssue.Description, g)
			}
			found := slices.ContainsFunc(issues, func(queryIssue QueryIssue) bool {
				return cmp.Equal(expectedIssue, queryIssue)
			})
			assert.True(t, found, "Expected issue not found: %v in statement: %s", expectedIssue, stmt)
		}
	}
}

// currently, both FuncCallDetector and XmlExprDetector can detect XMLFunctionsIssue
// statement below has both XML functions and XML expressions.
// but we want to only return one XMLFunctionsIssue from parserIssueDetector.getDMLIssues
// and there is some workaround in place to avoid returning multiple issues in .genericIssues method
func TestSingleXMLIssueIsDetected(t *testing.T) {
	stmt := `
	SELECT e.id, x.employee_xml
		FROM employees e
		JOIN (
			SELECT xmlelement(name "employee", xmlattributes(e.id AS "id"), e.name) AS employee_xml
			FROM employees e
		) x ON x.employee_xml IS NOT NULL
		WHERE xmlexists('//employee[name="John Doe"]' PASSING BY REF x.employee_xml);`

	parserIssueDetector := NewParserIssueDetector()
	issues, err := parserIssueDetector.getDMLIssues(stmt)
	testutils.FatalIfError(t, err)
	assert.Equal(t, 1, len(issues))
}

func TestJsonUnsupportedFeatures(t *testing.T) {
	sqls := []string{
		`SELECT department, JSON_ARRAYAGG(name) AS employees_json
	FROM employees
	GROUP BY department;`,
		`INSERT INTO movies (details)
VALUES (
    JSON_OBJECT('title' VALUE 'Dune', 'director' VALUE 'Denis Villeneuve', 'year' VALUE 2021)
);`,
		`SELECT json_objectagg(k VALUE v) AS json_result
	FROM (VALUES ('a', 1), ('b', 2), ('c', 3)) AS t(k, v);`,
		`SELECT JSON_OBJECT(
  'movie' VALUE JSON_OBJECT('code' VALUE 'P123', 'title' VALUE 'Jaws'),
  'director' VALUE 'Steven Spielberg'
) AS nested_json_object;`,
		`select JSON_ARRAYAGG('[1, "2", null]');`,
		`SELECT JSON_OBJECT(
    'code' VALUE 'P123',
    'title' VALUE 'Jaws',
    'price' VALUE 19.99,
    'available' VALUE TRUE
) AS json_obj;`,
		`SELECT id, JSON_QUERY(details, '$.author') AS author
FROM books;`,
		`SELECT jt.* FROM
 my_films,
 JSON_TABLE (js, '$.favorites[*]' COLUMNS (
   id FOR ORDINALITY,
   kind text PATH '$.kind',
   title text PATH '$.films[*].title' WITH WRAPPER,
   director text PATH '$.films[*].director' WITH WRAPPER)) AS jt;`,
		`SELECT jt.* FROM
 my_films,
 JSON_TABLE (js, $1 COLUMNS (
   id FOR ORDINALITY,
   kind text PATH '$.kind',
   title text PATH '$.films[*].title' WITH WRAPPER,
   director text PATH '$.films[*].director' WITH WRAPPER)) AS jt;`,
		`SELECT id, details
FROM books
WHERE JSON_EXISTS(details, '$.author');`,
		`SELECT id, JSON_QUERY(details, '$.author') AS author
FROM books;`,
		`SELECT 
    id, 
    JSON_VALUE(details, '$.title') AS title,
    JSON_VALUE(details, '$.price')::NUMERIC AS price
FROM books;`,
		`SELECT id, JSON_VALUE(details, '$.title') AS title
FROM books
WHERE JSON_EXISTS(details, '$.price ? (@ > $price)' PASSING 30 AS price);`,
		`SELECT js, js IS JSON "json?", js IS JSON SCALAR "scalar?", js IS JSON OBJECT "object?", js IS JSON ARRAY "array?" 
FROM (VALUES ('123'), ('"abc"'), ('{"a": "b"}'), ('[1,2]'),('abc')) foo(js);`,
		`SELECT js,
  js IS JSON OBJECT "object?",
  js IS JSON ARRAY "array?",
  js IS JSON ARRAY WITH UNIQUE KEYS "array w. UK?",
  js IS JSON ARRAY WITHOUT UNIQUE KEYS "array w/o UK?"
FROM (VALUES ('[{"a":"1"},
 {"b":"2","b":"3"}]')) foo(js);`,
		`SELECT js,
  js IS JSON OBJECT "object?"
  FROM (VALUES ('[{"a":"1"},
 {"b":"2","b":"3"}]')) foo(js); `,
		`CREATE MATERIALIZED VIEW public.test_jsonb_view AS
SELECT 
    id,
    data->>'name' AS name,
    JSON_VALUE(data, '$.age' RETURNING INTEGER) AS age,
    JSON_EXISTS(data, '$.skills[*] ? (@ == "JSON")') AS knows_json,
    jt.skill
FROM public.test_jsonb,
JSON_TABLE(data, '$.skills[*]' 
    COLUMNS (
        skill TEXT PATH '$'
    )
) AS jt;`,
		`SELECT JSON_ARRAY($1, 12, TRUE, $2) AS json_array;`,
		`CREATE TABLE sales.json_data (
    id int PRIMARY KEY,
    array_column TEXT CHECK (array_column IS JSON ARRAY),
    unique_keys_column TEXT CHECK (unique_keys_column IS JSON WITH UNIQUE KEYS)
);`,
	}
	sqlsWithExpectedIssues := map[string][]QueryIssue{
		sqls[0]: []QueryIssue{
			NewJsonConstructorFunctionIssue(DML_QUERY_OBJECT_TYPE, "", sqls[0], []string{JSON_ARRAYAGG}),
		},
		sqls[1]: []QueryIssue{
			NewJsonConstructorFunctionIssue(DML_QUERY_OBJECT_TYPE, "", sqls[1], []string{JSON_OBJECT}),
		},
		sqls[2]: []QueryIssue{
			NewJsonConstructorFunctionIssue(DML_QUERY_OBJECT_TYPE, "", sqls[2], []string{JSON_OBJECTAGG}),
		},
		sqls[3]: []QueryIssue{
			NewJsonConstructorFunctionIssue(DML_QUERY_OBJECT_TYPE, "", sqls[3], []string{JSON_OBJECT}),
		},
		sqls[4]: []QueryIssue{
			NewJsonConstructorFunctionIssue(DML_QUERY_OBJECT_TYPE, "", sqls[4], []string{JSON_ARRAYAGG}),
		},
		sqls[5]: []QueryIssue{
			NewJsonConstructorFunctionIssue(DML_QUERY_OBJECT_TYPE, "", sqls[5], []string{JSON_OBJECT}),
		},
		sqls[6]: []QueryIssue{
			NewJsonQueryFunctionIssue(DML_QUERY_OBJECT_TYPE, "", sqls[6], []string{JSON_QUERY}),
		},
		sqls[7]: []QueryIssue{
			NewJsonQueryFunctionIssue(DML_QUERY_OBJECT_TYPE, "", sqls[7], []string{JSON_TABLE}),
		},
		// sqls[8]: []QueryIssue{
		// 	NewJsonQueryFunctionIssue(DML_QUERY_OBJECT_TYPE, "", sqls[8]),
		//NOT REPORTED YET because of PARSER failing if JSON_TABLE has a parameterized values $1, $2 ...
		//https://github.com/pganalyze/pg_query_go/issues/127
		// },
		sqls[9]: []QueryIssue{
			NewJsonQueryFunctionIssue(DML_QUERY_OBJECT_TYPE, "", sqls[9], []string{JSON_EXISTS}),
		},
		sqls[10]: []QueryIssue{
			NewJsonQueryFunctionIssue(DML_QUERY_OBJECT_TYPE, "", sqls[10], []string{JSON_QUERY}),
		},
		sqls[11]: []QueryIssue{
			NewJsonQueryFunctionIssue(DML_QUERY_OBJECT_TYPE, "", sqls[11], []string{JSON_VALUE}),
		},
		sqls[12]: []QueryIssue{
			NewJsonQueryFunctionIssue(DML_QUERY_OBJECT_TYPE, "", sqls[12], []string{JSON_VALUE, JSON_EXISTS}),
		},
		sqls[13]: []QueryIssue{
			NewJsonPredicateIssue(DML_QUERY_OBJECT_TYPE, "", sqls[13]),
		},
		sqls[14]: []QueryIssue{
			NewJsonPredicateIssue(DML_QUERY_OBJECT_TYPE, "", sqls[14]),
		},
		sqls[15]: []QueryIssue{
			NewJsonPredicateIssue(DML_QUERY_OBJECT_TYPE, "", sqls[15]),
		},
		sqls[16]: []QueryIssue{
			NewJsonQueryFunctionIssue("MVIEW", "public.test_jsonb_view", sqls[16], []string{JSON_VALUE, JSON_EXISTS, JSON_TABLE}),
		},
		sqls[17]: []QueryIssue{
			NewJsonConstructorFunctionIssue(DML_QUERY_OBJECT_TYPE, "", sqls[17], []string{JSON_ARRAY}),
		},
		sqls[18]: []QueryIssue{
			NewJsonPredicateIssue("TABLE", "sales.json_data", sqls[18]),
		},
	}
	parserIssueDetector := NewParserIssueDetector()
	for stmt, expectedIssues := range sqlsWithExpectedIssues {
		issues, err := parserIssueDetector.GetAllIssues(stmt, ybversion.V2024_2_3_1)
		assert.NoError(t, err, "Error detecting issues for statement: %s", stmt)
		assert.Equal(t, len(expectedIssues), len(issues), "Mismatch in issue count for statement: %s", stmt)
		for _, expectedIssue := range expectedIssues {
			if g := CheckIssueSupportMaturityInTDBVersion(expectedIssue, ybversion.V2024_2_3_1); g != "" {
				expectedIssue.Description = utils.JoinSentences(expectedIssue.Description, g)
			}
			found := slices.ContainsFunc(issues, func(queryIssue QueryIssue) bool {
				return cmp.Equal(expectedIssue, queryIssue)
			})
			assert.True(t, found, "Expected issue not found: %v in statement: %s", expectedIssue, stmt)
		}
	}
}

func TestJsonbSubscriptingIssue(t *testing.T) {
	ddlSqls := []string{
		`CREATE TABLE test_jsonb1 (                                                                                                                                                                         
    id SERIAL PRIMARY KEY,
    data JSONB
);`,
		`CREATE TABLE users (
    id SERIAL PRIMARY KEY,
    name TEXT,
    email TEXT,
    active BOOLEAN
);`,
		`CREATE TABLE test_json_chk (
    id int,
    data1 jsonb,
    CHECK (data1['key']<>'')
);`,
		`CREATE OR REPLACE FUNCTION get_user_info(user_id INT)
RETURNS JSONB AS $$
BEGIN
    RETURN (
        SELECT jsonb_build_object(
            'id', id,
            'name', name,
            'email', email,
            'active', active
        )
        FROM users
        WHERE id = user_id
    );
END;
$$ LANGUAGE plpgsql;`,
	}
	sqls := []string{

		`CREATE TABLE test_json_chk (
    id int,
    data1 jsonb,
    CHECK (data1['key']<>'')
);`,
		`SELECT 
    data->>'name' AS name, 
    data['scores'][1] AS second_score
FROM test_jsonb1;`,
		`SELECT ('[{"key": "value1"}, {"key": "value2"}]'::jsonb)[1]['key'] AS object_in_array; `,
		`SELECT (JSON_OBJECT(
  'movie' VALUE JSON_OBJECT('code' VALUE 'P123', 'title' VALUE 'Jaws'),
  'director' VALUE 'Steven Spielberg'
)::JSONB)['movie'] AS nested_json_object;`,
		`SELECT (jsonb_build_object('name', 'PostgreSQL', 'version', 14, 'open_source', TRUE))['name'] AS json_obj;`,
		`SELECT ('{"key": "value1"}'::jsonb || '{"key": "value2"}'::jsonb)['key'] AS object_in_array;`,
		`SELECT ('{"key": "value1"}'::jsonb || '{"key": "value2"}')['key'] AS object_in_array;`,
		`SELECT (data || '{"new_key": "new_value"}' )['name'] FROM test_jsonb;`,
		`SELECT (jsonb_build_object('name', 'PostgreSQL', 'version', 14, 'open_source', TRUE))['name'] AS json_obj;`,
		`SELECT (jsonb_build_object('name', 'PostgreSQL', 'version', 14, 'open_source', TRUE) || '{"key": "value2"}')['name'] AS json_obj;`,
		`SELECT (ROW('Alice', 'Smith', 25))['0'] ;`,
		`SELECT (get_user_info(2))['name'] AS user_info;`,
	}

	stmtsWithExpectedIssues := map[string][]QueryIssue{
		sqls[0]: []QueryIssue{
			NewJsonbSubscriptingIssue(TABLE_OBJECT_TYPE, "test_json_chk", sqls[0]),
		},
		sqls[1]: []QueryIssue{
			NewJsonbSubscriptingIssue(DML_QUERY_OBJECT_TYPE, "", sqls[1]),
		},
		sqls[2]: []QueryIssue{
			NewJsonbSubscriptingIssue(DML_QUERY_OBJECT_TYPE, "", sqls[2]),
		},
		sqls[3]: []QueryIssue{
			NewJsonbSubscriptingIssue(DML_QUERY_OBJECT_TYPE, "", sqls[3]),
			NewJsonConstructorFunctionIssue(DML_QUERY_OBJECT_TYPE, "", sqls[3], []string{JSON_OBJECT}),
		},
		sqls[4]: []QueryIssue{
			NewJsonbSubscriptingIssue(DML_QUERY_OBJECT_TYPE, "", sqls[4]),
		},
		sqls[5]: []QueryIssue{
			NewJsonbSubscriptingIssue(DML_QUERY_OBJECT_TYPE, "", sqls[5]),
		},
		sqls[6]: []QueryIssue{
			NewJsonbSubscriptingIssue(DML_QUERY_OBJECT_TYPE, "", sqls[6]),
		},
		sqls[7]: []QueryIssue{
			NewJsonbSubscriptingIssue(DML_QUERY_OBJECT_TYPE, "", sqls[7]),
		},
		sqls[8]: []QueryIssue{
			NewJsonbSubscriptingIssue(DML_QUERY_OBJECT_TYPE, "", sqls[8]),
		},
		sqls[9]: []QueryIssue{
			NewJsonbSubscriptingIssue(DML_QUERY_OBJECT_TYPE, "", sqls[9]),
		},
		sqls[10]: []QueryIssue{},
		sqls[11]: []QueryIssue{
			NewJsonbSubscriptingIssue(DML_QUERY_OBJECT_TYPE, "", sqls[11]),
		},
	}

	parserIssueDetector := NewParserIssueDetector()
	for _, stmt := range ddlSqls {
		err := parserIssueDetector.ParseAndProcessDDL(stmt)
		assert.NoError(t, err, "Error parsing required ddl: %s", stmt)
	}

	// Finalize column metadata after processing all DDLs
	parserIssueDetector.FinalizeTablesMetadata()

	for stmt, expectedIssues := range stmtsWithExpectedIssues {
		issues, err := parserIssueDetector.GetAllIssues(stmt, ybversion.V2024_2_3_1)
		assert.NoError(t, err, "Error detecting issues for statement: %s", stmt)
		assert.Equal(t, len(expectedIssues), len(issues), "Mismatch in issue count for statement: %s", stmt)
		for _, expectedIssue := range expectedIssues {
			if g := CheckIssueSupportMaturityInTDBVersion(expectedIssue, ybversion.V2024_2_3_1); g != "" {
				expectedIssue.Description = utils.JoinSentences(expectedIssue.Description, g)
			}
			found := slices.ContainsFunc(issues, func(queryIssue QueryIssue) bool {
				return cmp.Equal(expectedIssue, queryIssue)
			})
			assert.True(t, found, "Expected issue not found: %v in statement: %s", expectedIssue, stmt)
		}
	}
}
func TestAggregateFunctions(t *testing.T) {
	sqls := []string{
		`SELECT
		department,
		any_value(employee_name) AS any_employee
	FROM employees
	GROUP BY department;`,
		`SELECT range_intersect_agg(multi_event_range) AS intersection_of_multiranges
FROM multiranges;`,
		`SELECT range_agg(multi_event_range) AS union_of_multiranges
FROM multiranges;`,
		`CREATE OR REPLACE FUNCTION aggregate_ranges()
RETURNS INT4MULTIRANGE AS $$
DECLARE
    aggregated_range INT4MULTIRANGE;
BEGIN
    SELECT range_agg(range_value) INTO aggregated_range FROM ranges;
	SELECT
		department,
		any_value(employee_name) AS any_employee
	FROM employees
	GROUP BY department;
    RETURN aggregated_range;
END;
$$ LANGUAGE plpgsql;`,
	}
	aggregateSqls := map[string][]QueryIssue{
		sqls[0]: []QueryIssue{
			NewAnyValueAggregateFunctionIssue(DML_QUERY_OBJECT_TYPE, "", sqls[0]),
		},
		sqls[1]: []QueryIssue{
			NewRangeAggregateFunctionIssue(DML_QUERY_OBJECT_TYPE, "", sqls[1], []string{"range_intersect_agg"}),
		},
		sqls[2]: []QueryIssue{
			NewRangeAggregateFunctionIssue(DML_QUERY_OBJECT_TYPE, "", sqls[2], []string{"range_agg"}),
		},
		sqls[3]: []QueryIssue{
			NewRangeAggregateFunctionIssue(DML_QUERY_OBJECT_TYPE, "", "SELECT range_agg(range_value)                       FROM ranges;", []string{"range_agg"}),
			NewAnyValueAggregateFunctionIssue(DML_QUERY_OBJECT_TYPE, "", sqls[0]),
		},
	}
	aggregateSqls[sqls[3]] = modifiedIssuesforPLPGSQL(aggregateSqls[sqls[3]], "FUNCTION", "aggregate_ranges")

	parserIssueDetector := NewParserIssueDetector()
	for stmt, expectedIssues := range aggregateSqls {
		issues, err := parserIssueDetector.GetAllIssues(stmt, ybversion.V2024_2_3_1)
		assert.NoError(t, err, "Error detecting issues for statement: %s", stmt)
		assert.Equal(t, len(expectedIssues), len(issues), "Mismatch in issue count for statement: %s", stmt)
		for _, expectedIssue := range expectedIssues {
			if g := CheckIssueSupportMaturityInTDBVersion(expectedIssue, ybversion.V2024_2_3_1); g != "" {
				expectedIssue.Description = utils.JoinSentences(expectedIssue.Description, g)
			}
			found := slices.ContainsFunc(issues, func(queryIssue QueryIssue) bool {
				return cmp.Equal(expectedIssue, queryIssue)
			})
			assert.True(t, found, "Expected issue not found: %v in statement: %s", expectedIssue, stmt)
		}
	}
}

func TestRegexFunctionsIssue(t *testing.T) {
	dmlStmts := []string{
		`SELECT regexp_count('This is an example. Another example. Example is a common word.', 'example')`,
		`SELECT regexp_instr('This is an example. Another example. Example is a common word.', 'example')`,
		`SELECT regexp_like('This is an example. Another example. Example is a common word.', 'example')`,
		`SELECT regexp_count('abc','abc'), regexp_instr('abc','abc'), regexp_like('abc','abc')`,
	}

	ddlStmts := []string{
		`CREATE TABLE x (id INT PRIMARY KEY, id2 INT DEFAULT regexp_count('This is an example. Another example. Example is a common word.', 'example'))`,
	}

	parserIssueDetector := NewParserIssueDetector()

	for _, stmt := range dmlStmts {
		issues, err := parserIssueDetector.getDMLIssues(stmt)
		testutils.FatalIfError(t, err)
		assert.Equal(t, 1, len(issues))
		assert.Equal(t, NewRegexFunctionsIssue(DML_QUERY_OBJECT_TYPE, "", stmt), issues[0])
	}

	for _, stmt := range ddlStmts {
		issues, err := parserIssueDetector.getDDLIssues(stmt)
		testutils.FatalIfError(t, err)
		assert.Equal(t, 1, len(issues))
		assert.Equal(t, NewRegexFunctionsIssue(TABLE_OBJECT_TYPE, "x", stmt), issues[0])
	}

}

func TestFetchWithTiesInSelect(t *testing.T) {

	stmt1 := `
	SELECT * FROM employees
		ORDER BY salary DESC
		FETCH FIRST 2 ROWS WITH TIES;`

	// subquery
	stmt2 := `SELECT *
	FROM (
		SELECT * FROM employees
		ORDER BY salary DESC
		FETCH FIRST 2 ROWS WITH TIES
	) AS top_employees;`

	stmt3 := `CREATE VIEW top_employees_view AS
		SELECT *
		FROM (
			SELECT * FROM employees
			ORDER BY salary DESC
			FETCH FIRST 2 ROWS WITH TIES
		) AS top_employees;`

	expectedIssues := map[string][]QueryIssue{
		stmt1: []QueryIssue{NewFetchWithTiesIssue("DML_QUERY", "", stmt1)},
		stmt2: []QueryIssue{NewFetchWithTiesIssue("DML_QUERY", "", stmt2)},
	}
	expectedDDLIssues := map[string][]QueryIssue{
		stmt3: []QueryIssue{NewFetchWithTiesIssue("VIEW", "top_employees_view", stmt3)},
	}

	parserIssueDetector := NewParserIssueDetector()

	for stmt, expectedIssues := range expectedIssues {
		issues, err := parserIssueDetector.GetDMLIssues(stmt, ybversion.V2024_2_3_1)

		assert.NoError(t, err, "Error detecting issues for statement: %s", stmt)

		assert.Equal(t, len(expectedIssues), len(issues), "Mismatch in issue count for statement: %s", stmt)
		for _, expectedIssue := range expectedIssues {
			found := slices.ContainsFunc(issues, func(queryIssue QueryIssue) bool {
				return cmp.Equal(expectedIssue, queryIssue)
			})
			assert.True(t, found, "Expected issue not found: %v in statement: %s", expectedIssue, stmt)
		}
	}

	for stmt, expectedIssues := range expectedDDLIssues {
		issues, err := parserIssueDetector.GetDDLIssues(stmt, ybversion.V2024_2_3_1)

		assert.NoError(t, err, "Error detecting issues for statement: %s", stmt)

		assert.Equal(t, len(expectedIssues), len(issues), "Mismatch in issue count for statement: %s", stmt)
		for _, expectedIssue := range expectedIssues {
			if g := CheckIssueSupportMaturityInTDBVersion(expectedIssue, ybversion.V2024_2_3_1); g != "" {
				expectedIssue.Description = utils.JoinSentences(expectedIssue.Description, g)
			}
			found := slices.ContainsFunc(issues, func(queryIssue QueryIssue) bool {
				return cmp.Equal(expectedIssue, queryIssue)
			})
			assert.True(t, found, "Expected issue not found: %v in statement: %s", expectedIssue, stmt)
		}
	}
}

func TestCopyUnsupportedConstructIssuesDetected(t *testing.T) {
	expectedIssues := map[string][]QueryIssue{
		`COPY my_table FROM '/path/to/data.csv' WHERE col1 > 100;`:                {NewCopyFromWhereIssue("DML_QUERY", "", `COPY my_table FROM '/path/to/data.csv' WHERE col1 > 100;`)},
		`COPY my_table(col1, col2) FROM '/path/to/data.csv' WHERE col2 = 'test';`: {NewCopyFromWhereIssue("DML_QUERY", "", `COPY my_table(col1, col2) FROM '/path/to/data.csv' WHERE col2 = 'test';`)},
		`COPY my_table FROM '/path/to/data.csv' WHERE TRUE;`:                      {NewCopyFromWhereIssue("DML_QUERY", "", `COPY my_table FROM '/path/to/data.csv' WHERE TRUE;`)},
		`COPY employees (id, name, age)
		FROM STDIN WITH (FORMAT csv)
		WHERE age > 30;`: {NewCopyFromWhereIssue("DML_QUERY", "", `COPY employees (id, name, age)
		FROM STDIN WITH (FORMAT csv)
		WHERE age > 30;`)},

		`COPY table_name (name, age) FROM '/path/to/data.csv' WITH (FORMAT csv, HEADER true, ON_ERROR IGNORE);`: {NewCopyOnErrorIssue("DML_QUERY", "", `COPY table_name (name, age) FROM '/path/to/data.csv' WITH (FORMAT csv, HEADER true, ON_ERROR IGNORE);`)},
		`COPY table_name (name, age) FROM '/path/to/data.csv' WITH (FORMAT csv, HEADER true, ON_ERROR STOP);`:   {NewCopyOnErrorIssue("DML_QUERY", "", `COPY table_name (name, age) FROM '/path/to/data.csv' WITH (FORMAT csv, HEADER true, ON_ERROR STOP);`)},

		`COPY table_name (name, age) FROM '/path/to/data.csv' WITH (FORMAT csv, HEADER true, ON_ERROR IGNORE) WHERE age > 18;`:     {NewCopyFromWhereIssue("DML_QUERY", "", `COPY table_name (name, age) FROM '/path/to/data.csv' WITH (FORMAT csv, HEADER true, ON_ERROR IGNORE) WHERE age > 18;`), NewCopyOnErrorIssue("DML_QUERY", "", `COPY table_name (name, age) FROM '/path/to/data.csv' WITH (FORMAT csv, HEADER true, ON_ERROR IGNORE) WHERE age > 18;`)},
		`COPY table_name (name, age) FROM '/path/to/data.csv' WITH (FORMAT csv, HEADER true, ON_ERROR STOP) WHERE name = 'Alice';`: {NewCopyFromWhereIssue("DML_QUERY", "", `COPY table_name (name, age) FROM '/path/to/data.csv' WITH (FORMAT csv, HEADER true, ON_ERROR STOP) WHERE name = 'Alice';`), NewCopyOnErrorIssue("DML_QUERY", "", `COPY table_name (name, age) FROM '/path/to/data.csv' WITH (FORMAT csv, HEADER true, ON_ERROR STOP) WHERE name = 'Alice';`)},

		`COPY my_table FROM '/path/to/data.csv' WITH (FORMAT csv);`:                          {},
		`COPY my_table FROM '/path/to/data.csv' WITH (FORMAT text);`:                         {},
		`COPY my_table FROM '/path/to/data.csv';`:                                            {},
		`COPY my_table FROM '/path/to/data.csv' WITH (DELIMITER ',');`:                       {},
		`COPY my_table(col1, col2) FROM '/path/to/data.csv' WITH (FORMAT csv, HEADER true);`: {},
	}

	parserIssueDetector := NewParserIssueDetector()

	for stmt, expectedIssues := range expectedIssues {
		issues, err := parserIssueDetector.getDMLIssues(stmt)
		testutils.FatalIfError(t, err)
		assert.Equal(t, len(expectedIssues), len(issues))

		for _, expectedIssue := range expectedIssues {
			found := slices.ContainsFunc(issues, func(queryIssue QueryIssue) bool {
				return cmp.Equal(expectedIssue, queryIssue)
			})
			assert.True(t, found, "Expected issue not found: %v in statement: %s", expectedIssue, stmt)
		}
	}
}

func TestForeignKeyReferencesPartitionedTableIssues(t *testing.T) {
	requiredDDLs := []string{
		`CREATE TABLE abc1(id int PRIMARY KEY, val text) PARTITION BY RANGE (id);`,
		`CREATE TABLE schema1.abc(id int PRIMARY KEY, val text) PARTITION BY RANGE (id);`,
	}
	stmt1 := `CREATE TABLE abc_fk(id int PRIMARY KEY, abc_id INT REFERENCES abc1(id), val text) ;`
	stmt2 := `ALTER TABLE schema1.abc_fk1
ADD CONSTRAINT fk FOREIGN KEY (abc1_id)
REFERENCES schema1.abc (id);
`
	stmt3 := `CREATE TABLE abc_fk (
    id INT PRIMARY KEY,
    abc_id INT,
    val TEXT,
    CONSTRAINT fk_abc FOREIGN KEY (abc_id) REFERENCES abc1(id)
);`

	stmt4 := `CREATE TABLE schema1.abc_fk(id int PRIMARY KEY, abc_id INT, val text, FOREIGN KEY (abc_id) REFERENCES schema1.abc(id));`

	ddlStmtsWithIssues := map[string][]QueryIssue{
		stmt1: []QueryIssue{
			NewForeignKeyReferencesPartitionedTableIssue(TABLE_OBJECT_TYPE, "abc_fk", stmt1, "abc_fk_abc_id_fkey"),
		},
		stmt2: []QueryIssue{
			NewForeignKeyReferencesPartitionedTableIssue(TABLE_OBJECT_TYPE, "schema1.abc_fk1", stmt2, "fk"),
		},
		stmt3: []QueryIssue{
			NewForeignKeyReferencesPartitionedTableIssue(TABLE_OBJECT_TYPE, "abc_fk", stmt3, "fk_abc"),
		},
		stmt4: []QueryIssue{
			NewForeignKeyReferencesPartitionedTableIssue(TABLE_OBJECT_TYPE, "schema1.abc_fk", stmt4, "abc_fk_abc_id_fkey"),
		},
	}
	parserIssueDetector := NewParserIssueDetector()
	for _, stmt := range requiredDDLs {
		err := parserIssueDetector.ParseAndProcessDDL(stmt)
		assert.NoError(t, err, "Error parsing required ddl: %s", stmt)
	}

	parserIssueDetector.FinalizeTablesMetadata()

	for stmt, expectedIssues := range ddlStmtsWithIssues {
		issues, err := parserIssueDetector.GetDDLIssues(stmt, ybversion.V2024_2_3_1)
		assert.NoError(t, err, "Error detecting issues for statement: %s", stmt)

		// Debug: Print all detected issues
		fmt.Printf("\n=== Statement: %s ===\n", stmt)
		fmt.Printf("Expected issues: %d, Actual issues: %d\n", len(expectedIssues), len(issues))
		for i, issue := range issues {
			fmt.Printf("Issue %d: %+v\n", i+1, issue)
		}
		if len(expectedIssues) > 0 {
			fmt.Printf("Expected issues:\n")
			for i, expectedIssue := range expectedIssues {
				fmt.Printf("Expected %d: %+v\n", i+1, expectedIssue)
			}
		}

		assert.Equal(t, len(expectedIssues), len(issues),
			"Mismatch in issue count for statement: %s", stmt)

		for _, expectedIssue := range expectedIssues {
			found := slices.ContainsFunc(issues, func(queryIssue QueryIssue) bool {
				return cmp.Equal(expectedIssue, queryIssue)
			})
			assert.True(t, found,
				"Expected issue not found: %v in statement: %s. \nFound: %v",
				expectedIssue, stmt, issues)
		}
	}
}

func TestNonDecimalIntegerLiteralsIssues(t *testing.T) {
	sql1 := `SELECT 5678901234, 0x1527D27F2 as hex;`
	sql2 := `SELECT 5678901234, 0o52237223762 as octal;`
	sql3 := `SELECT 5678901234, 0b101010010011111010010011111110010 as binary;`
	sql4 := `CREATE VIEW zz AS
    SELECT
        5678901234 AS DEC,
        0x1527D27F2 AS hex,
        0o52237223762 AS oct,
        0b10101001001111101001001111111`
	sql5 := `SELECT 5678901234, 0O52237223762 as octal;` // captial "0O" case
	sqls := map[string]QueryIssue{
		sql1: NewNonDecimalIntegerLiteralIssue("DML_QUERY", "", sql1),
		sql2: NewNonDecimalIntegerLiteralIssue("DML_QUERY", "", sql2),
		sql3: NewNonDecimalIntegerLiteralIssue("DML_QUERY", "", sql3),
		sql4: NewNonDecimalIntegerLiteralIssue("VIEW", "zz", sql4),
		sql5: NewNonDecimalIntegerLiteralIssue("DML_QUERY", "", sql5),
	}
	parserIssueDetector := NewParserIssueDetector()
	for sql, expectedIssue := range sqls {
		issues, err := parserIssueDetector.GetAllIssues(sql, ybversion.V2024_2_3_1)
		assert.NoError(t, err)
		assert.Equal(t, 1, len(issues))
		cmp.Equal(issues[0], expectedIssue)
	}
	sqlsWithoutIssues := []string{
		`SELECT 1234, '0x4D2';`,    //string constant starting with 0x
		`SELECT $1, $2 as binary;`, // parameterised strings for constant data
		//DEFAULT and check constraints are not reported because parse tree doesn't the info of non-decimal integer literal usage as it converts it to decimal
		`CREATE TABLE bitwise_example (
    id SERIAL PRIMARY KEY,
    flags INT DEFAULT 0x0F CHECK (flags & 0x01 = 0x01) -- Hexadecimal bitwise check
);`,
		`CREATE TABLE bin_default(id int, bin_int int DEFAULT 0b1010010101 CHECK (bin_int<>0b1000010101));`,
		/*
		   similarly this insert is also can't be reported as parser changes them to decimal integers while giving parseTree
		   insert_stmt:{relation:{relname:"non_decimal_table" inh:true relpersistence:"p" location:12} cols:{res_target:{name:"binary_value" ...
		   select_stmt:{select_stmt:{values_lists:{list:{items:{a_const:{ival:{ival:10} location:81}} items:{a_const:{ival:{ival:10} location:89}} items:{a_const:{ival:{ival:10} location:96}}}}
		*/
		`INSERT INTO non_decimal_table (binary_value, octal_value, hex_value)
    VALUES (0b1010, 0o012, 0xA);`,
	}
	for _, sql := range sqlsWithoutIssues {
		issues, err := parserIssueDetector.GetAllIssues(sql, ybversion.V2024_2_3_1)
		assert.NoError(t, err)
		assert.Equal(t, 0, len(issues))
	}
}
func TestCTEIssues(t *testing.T) {
	sqls := []string{
		`WITH w AS (
    SELECT key, very_expensive_function(val) as f FROM some_table
)
SELECT * FROM w AS w1 JOIN w AS w2 ON w1.f = w2.f;`,
		`WITH w AS NOT MATERIALIZED (
    SELECT * FROM big_table
)
SELECT * FROM w AS w1 JOIN w AS w2 ON w1.key = w2.ref
WHERE w2.key = 123;`,
		`WITH moved_rows AS MATERIALIZED (
    DELETE FROM products
    WHERE
        "date" >= '2010-10-01' AND
        "date" < '2010-11-01'
    RETURNING *
)
INSERT INTO products_log
SELECT * FROM moved_rows;`,
		`CREATE VIEW view1 AS
WITH data_cte AS NOT MATERIALIZED (
    SELECT 
        generate_series(1, 5) AS id,
        'Name ' || generate_series(1, 5) AS name
)
SELECT * FROM data_cte;`,
		`CREATE VIEW view2 AS
WITH data_cte AS MATERIALIZED (
    SELECT 
        generate_series(1, 5) AS id,
        'Name ' || generate_series(1, 5) AS name
)
SELECT * FROM data_cte;`,
		`CREATE VIEW view3 AS
WITH data_cte AS (
    SELECT 
        generate_series(1, 5) AS id,
        'Name ' || generate_series(1, 5) AS name
)
SELECT * FROM data_cte;`,
	}

	stmtsWithExpectedIssues := map[string][]QueryIssue{
		sqls[0]: []QueryIssue{},
		sqls[1]: []QueryIssue{
			NewCTEWithMaterializedIssue(DML_QUERY_OBJECT_TYPE, "", sqls[1]),
		},
		sqls[2]: []QueryIssue{
			NewCTEWithMaterializedIssue(DML_QUERY_OBJECT_TYPE, "", sqls[2]),
		},
		sqls[3]: []QueryIssue{
			NewCTEWithMaterializedIssue("VIEW", "view1", sqls[3]),
		},
		sqls[4]: []QueryIssue{
			NewCTEWithMaterializedIssue("VIEW", "view2", sqls[4]),
		},
		sqls[5]: []QueryIssue{},
	}

	parserIssueDetector := NewParserIssueDetector()
	for stmt, expectedIssues := range stmtsWithExpectedIssues {
		issues, err := parserIssueDetector.GetAllIssues(stmt, ybversion.V2024_2_3_1)
		assert.NoError(t, err, "Error detecting issues for statement: %s", stmt)

		assert.Equal(t, len(expectedIssues), len(issues), "Mismatch in issue count for statement: %s", stmt)
		for _, expectedIssue := range expectedIssues {
			found := slices.ContainsFunc(issues, func(queryIssue QueryIssue) bool {
				return cmp.Equal(expectedIssue, queryIssue)
			})
			assert.True(t, found, "Expected issue not found: %v in statement: %s", expectedIssue, stmt)
		}
	}

}

func TestSQLBodyIssues(t *testing.T) {
	sqls := []string{
		`CREATE OR REPLACE FUNCTION asterisks(n int)
  RETURNS text
  LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
RETURN repeat('*', n);`,
		`CREATE OR REPLACE FUNCTION asterisks(n int)
  RETURNS SETOF text
  LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
BEGIN ATOMIC
SELECT repeat('*', g) FROM generate_series (1, n) g;
END;`,
		`CREATE OR REPLACE FUNCTION asterisks(n int)
  RETURNS SETOF text
  LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS
$func$
SELECT repeat('*', g) FROM generate_series (1, n) g;
$func$;`,
	}

	stmtsWithExpectedIssues := map[string][]QueryIssue{
		sqls[0]: []QueryIssue{
			NewSqlBodyInFunctionIssue("FUNCTION", "asterisks", sqls[0]),
		},
		sqls[1]: []QueryIssue{
			NewSqlBodyInFunctionIssue("FUNCTION", "asterisks", sqls[1]),
		},
		sqls[2]: []QueryIssue{},
	}
	parserIssueDetector := NewParserIssueDetector()
	for stmt, expectedIssues := range stmtsWithExpectedIssues {
		issues, err := parserIssueDetector.GetDDLIssues(stmt, ybversion.V2024_2_3_1)
		assert.NoError(t, err, "Error detecting issues for statement: %s", stmt)

		assert.Equal(t, len(expectedIssues), len(issues), "Mismatch in issue count for statement: %s", stmt)
		for _, expectedIssue := range expectedIssues {
			if g := CheckIssueSupportMaturityInTDBVersion(expectedIssue, ybversion.V2024_2_3_1); g != "" {
				expectedIssue.Description = utils.JoinSentences(expectedIssue.Description, g)
			}
			found := slices.ContainsFunc(issues, func(queryIssue QueryIssue) bool {
				return cmp.Equal(expectedIssue, queryIssue)
			})
			assert.True(t, found, "Expected issue not found: %v in statement: %s", expectedIssue, stmt)
		}
	}
}

func TestDatabaseOptions(t *testing.T) {
	sqls := []string{
		` CREATE DATABASE locale_example
    WITH LOCALE = 'en_US.UTF-8'
         TEMPLATE = template0;`,
		`CREATE DATABASE locale_provider_example
    WITH ICU_LOCALE = 'en_US'
         LOCALE_PROVIDER = 'icu'
         TEMPLATE = template0;`,
		`CREATE DATABASE oid_example
    WITH OID = 123456;`,
		`CREATE DATABASE collation_version_example
    WITH COLLATION_VERSION = '153.128';`,
		`CREATE DATABASE icu_rules_example
    WITH ICU_RULES = '&a < b < c';`,
		`CREATE DATABASE builtin_locale_example
    WITH BUILTIN_LOCALE = 'C';`,
		`CREATE DATABASE strategy_example
    WITH STRATEGY = 'wal_log';`,
	}
	stmtsWithExpectedIssues := map[string][]QueryIssue{
		sqls[0]: []QueryIssue{
			NewDatabaseOptionsPG15Issue("DATABASE", "locale_example", sqls[0], []string{"locale"}),
		},
		sqls[1]: []QueryIssue{
			NewDatabaseOptionsPG15Issue("DATABASE", "locale_provider_example", sqls[1], []string{"icu_locale", "locale_provider"}),
		},
		sqls[2]: []QueryIssue{
			NewDatabaseOptionsPG15Issue("DATABASE", "oid_example", sqls[2], []string{"oid"}),
		},
		sqls[3]: []QueryIssue{
			NewDatabaseOptionsPG15Issue("DATABASE", "collation_version_example", sqls[3], []string{"collation_version"}),
		},
		sqls[4]: []QueryIssue{
			NewDatabaseOptionsPG17Issue("DATABASE", "icu_rules_example", sqls[4], []string{"icu_rules"}),
		},
		sqls[5]: []QueryIssue{
			NewDatabaseOptionsPG17Issue("DATABASE", "builtin_locale_example", sqls[5], []string{"builtin_locale"}),
		},
		sqls[6]: []QueryIssue{
			NewDatabaseOptionsPG15Issue("DATABASE", "strategy_example", sqls[6], []string{"strategy"}),
		},
	}
	parserIssueDetector := NewParserIssueDetector()
	for stmt, expectedIssues := range stmtsWithExpectedIssues {
		issues, err := parserIssueDetector.GetAllIssues(stmt, ybversion.V2024_2_3_1)
		assert.NoError(t, err, "Error detecting issues for statement: %s", stmt)

		assert.Equal(t, len(expectedIssues), len(issues), "Mismatch in issue count for statement: %s", stmt)
		for _, expectedIssue := range expectedIssues {

			if g := CheckIssueSupportMaturityInTDBVersion(expectedIssue, ybversion.V2024_2_3_1); g != "" {
				expectedIssue.Description = utils.JoinSentences(expectedIssue.Description, g)
			}
			found := slices.ContainsFunc(issues, func(queryIssue QueryIssue) bool {
				return cmp.Equal(expectedIssue, queryIssue)
			})
			assert.True(t, found, "Expected issue not found: %v in statement: %s", expectedIssue, stmt)
		}
	}
}
func TestListenNotifyIssues(t *testing.T) {
	sqls := []string{
		`LISTEN my_table_changes;`,
		`NOTIFY my_table_changes, 'Row inserted: id=1, name=Alice';`,
		`UNLISTEN my_notification;`,
		`SELECT pg_notify('my_notification', 'Payload from pg_notify');`,
		`CREATE OR REPLACE FUNCTION notify_on_insert()
RETURNS TRIGGER AS $$
BEGIN
  PERFORM pg_notify('row_inserted', 'New row added with id: ' || NEW.id);
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;`,
		`CREATE OR REPLACE FUNCTION notify_and_insert()
RETURNS VOID AS $$
BEGIN
	LISTEN my_table_changes;
    INSERT INTO my_table (name) VALUES ('Charlie');
	NOTIFY my_table_changes, 'New row added with name: Charlie';
    PERFORM pg_notify('my_table_changes', 'New row added with name: Charlie');
	UNLISTEN my_table_changes;
END;
$$ LANGUAGE plpgsql;`,
	}

	stmtsWithExpectedIssues := map[string][]QueryIssue{
		sqls[0]: []QueryIssue{
			NewListenNotifyIssue(DML_QUERY_OBJECT_TYPE, "", sqls[0]),
		},
		sqls[1]: []QueryIssue{
			NewListenNotifyIssue(DML_QUERY_OBJECT_TYPE, "", sqls[1]),
		},
		sqls[2]: []QueryIssue{
			NewListenNotifyIssue(DML_QUERY_OBJECT_TYPE, "", sqls[2]),
		},
		sqls[3]: []QueryIssue{
			NewListenNotifyIssue(DML_QUERY_OBJECT_TYPE, "", sqls[3]),
		},
		sqls[4]: []QueryIssue{
			NewListenNotifyIssue(FUNCTION_OBJECT_TYPE, "notify_on_insert", "SELECT pg_notify('row_inserted', 'New row added with id: ' || NEW.id);"),
		},
		sqls[5]: []QueryIssue{
			NewListenNotifyIssue(FUNCTION_OBJECT_TYPE, "notify_and_insert", "LISTEN my_table_changes;"),
			NewListenNotifyIssue(FUNCTION_OBJECT_TYPE, "notify_and_insert", "NOTIFY my_table_changes, 'New row added with name: Charlie';"),
			NewListenNotifyIssue(FUNCTION_OBJECT_TYPE, "notify_and_insert", "SELECT pg_notify('my_table_changes', 'New row added with name: Charlie');"),
			NewListenNotifyIssue(FUNCTION_OBJECT_TYPE, "notify_and_insert", "UNLISTEN my_table_changes;"),
		},
	}
	parserIssueDetector := NewParserIssueDetector()
	for stmt, expectedIssues := range stmtsWithExpectedIssues {
		issues, err := parserIssueDetector.GetAllIssues(stmt, ybversion.V2024_2_3_1)
		assert.NoError(t, err, "Error detecting issues for statement: %s", stmt)

		assert.Equal(t, len(expectedIssues), len(issues), "Mismatch in issue count for statement: %s", stmt)
		for _, expectedIssue := range expectedIssues {
			if g := CheckIssueSupportMaturityInTDBVersion(expectedIssue, ybversion.V2024_2_3_1); g != "" {
				expectedIssue.Description = utils.JoinSentences(expectedIssue.Description, g)
			}
			found := slices.ContainsFunc(issues, func(queryIssue QueryIssue) bool {
				return cmp.Equal(expectedIssue, queryIssue)
			})
			assert.True(t, found, "Expected issue not found: %v in statement: %s", expectedIssue, stmt)
		}
	}
}

func TestTwoPhaseCommit(t *testing.T) {
	sqls := []string{
		`PREPARE TRANSACTION 'tx1';`,
		`CREATE OR REPLACE PROCEDURE transfer_money(sender_id INT, receiver_id INT, amount NUMERIC)
LANGUAGE plpgsql
AS $$
BEGIN
    -- Deduct amount from sender in db1
    UPDATE accounts SET balance = balance - amount WHERE id = sender_id;
    PREPARE TRANSACTION 'txn_db1';

    -- Insert transaction record in db2
    PERFORM dblink_exec('dbname=db2 user=postgres password=your_password',
        'INSERT INTO transactions (sender_id, receiver_id, amount) 
         VALUES (' || sender_id || ', ' || receiver_id || ', ' || amount || ');
         PREPARE TRANSACTION ''txn_db2'';');

    -- Commit both transactions
    EXECUTE 'COMMIT PREPARED ''txn_db1''';

    PERFORM dblink_exec('dbname=db2 user=postgres password=your_password', 
        'COMMIT PREPARED ''txn_db2'';');

    RAISE NOTICE 'Transaction committed successfully';

EXCEPTION
    WHEN OTHERS THEN
        -- Rollback in case of failure
        EXECUTE 'ROLLBACK PREPARED ''txn_db1''';
        PERFORM dblink_exec('dbname=db2 user=postgres password=your_password', 
            'ROLLBACK PREPARED ''txn_db2'';');
        RAISE EXCEPTION 'Transaction failed: %', SQLERRM;
END;
$$;`,
	}

	stmtsWithExpectedIssues := map[string][]QueryIssue{
		sqls[0]: []QueryIssue{
			NewTwoPhaseCommitIssue(DML_QUERY_OBJECT_TYPE, "", sqls[0]),
		},
		sqls[1]: []QueryIssue{
			NewTwoPhaseCommitIssue("PROCEDURE", "transfer_money", "PREPARE TRANSACTION 'txn_db1';"),
			NewTwoPhaseCommitIssue("PROCEDURE", "transfer_money", "COMMIT PREPARED 'txn_db1';"),
			NewTwoPhaseCommitIssue("PROCEDURE", "transfer_money", "ROLLBACK PREPARED 'txn_db1';"),
		},
	}
	parserIssueDetector := NewParserIssueDetector()
	for stmt, expectedIssues := range stmtsWithExpectedIssues {
		issues, err := parserIssueDetector.GetAllIssues(stmt, ybversion.V2024_2_3_1)
		assert.NoError(t, err, "Error detecting issues for statement: %s", stmt)

		assert.Equal(t, len(expectedIssues), len(issues), "Mismatch in issue count for statement: %s", stmt)
		for _, expectedIssue := range expectedIssues {
			found := slices.ContainsFunc(issues, func(queryIssue QueryIssue) bool {
				return cmp.Equal(expectedIssue, queryIssue)
			})
			assert.True(t, found, "Expected issue not found: %v in statement: %s", expectedIssue, stmt)
		}
	}

	_, err := parserIssueDetector.GetAllIssues(`PREPARE TRANSACTION $1`, ybversion.V2024_2_3_1)
	assert.Error(t, err, `syntax error at or near "$1"`)

}

func TestSavepointDetection(t *testing.T) {
	sqls := []string{
		`SAVEPOINT my_savepoint;`,
		`ROLLBACK TO SAVEPOINT my_savepoint;`,
		`RELEASE SAVEPOINT my_savepoint;`,
		`BEGIN;
		INSERT INTO accounts (id, balance) VALUES (1, 1000);
		SAVEPOINT sp1;
		UPDATE accounts SET balance = balance - 100 WHERE id = 1;
		ROLLBACK TO SAVEPOINT sp1;
		COMMIT;`,
	}

	// Test that individual queries are detected
	parserIssueDetector := NewParserIssueDetector()
	for _, sql := range sqls {
		_, err := parserIssueDetector.GetDMLIssues(sql, ybversion.V2024_2_3_1)
		assert.NoError(t, err, "Error detecting issues for statement: %s", sql)
	}

	// Verify that savepoint usage was tracked
	assert.True(t, parserIssueDetector.IsSavepointUsed(), "Savepoint usage should be detected")
}

func TestNoSavepointDetection(t *testing.T) {
	sqls := []string{
		`SELECT * FROM accounts;`,
		`BEGIN; INSERT INTO accounts (id, balance) VALUES (1, 1000); COMMIT;`,
		`UPDATE accounts SET balance = balance - 100 WHERE id = 1;`,
	}

	parserIssueDetector := NewParserIssueDetector()
	for _, sql := range sqls {
		_, err := parserIssueDetector.GetDMLIssues(sql, ybversion.V2024_2_3_1)
		assert.NoError(t, err, "Error detecting issues for statement: %s", sql)
	}

	// Verify that savepoint usage was NOT tracked
	assert.False(t, parserIssueDetector.IsSavepointUsed(), "Savepoint usage should not be detected")
}

func TestCompressionClause(t *testing.T) {
	stmts := []string{
		`CREATE TABLE tbl_comp1(id int, v text COMPRESSION pglz);`,
		`ALTER TABLE ONLY public.tbl_comp ALTER COLUMN v SET COMPRESSION pglz;`,
	}
	sqlsWithExpectedIssues := map[string][]QueryIssue{
		stmts[0]: []QueryIssue{
			NewCompressionClauseForToasting("TABLE", "tbl_comp1", stmts[0]),
		},
		stmts[1]: []QueryIssue{
			NewCompressionClauseForToasting("TABLE", "public.tbl_comp", stmts[1]),
		},
	}
	parserIssueDetector := NewParserIssueDetector()
	for stmt, expectedIssues := range sqlsWithExpectedIssues {
		issues, err := parserIssueDetector.GetAllIssues(stmt, ybversion.V2024_2_3_1)
		assert.NoError(t, err, "Error detecting issues for statement: %s", stmt)
		assert.Equal(t, len(expectedIssues), len(issues), "Mismatch in issue count for statement: %s", stmt)
		for _, expectedIssue := range expectedIssues {
			found := slices.ContainsFunc(issues, func(queryIssue QueryIssue) bool {
				return cmp.Equal(expectedIssue, queryIssue)
			})
			assert.True(t, found, "Expected issue not found: %v in statement: %s", expectedIssue, stmt)
		}
	}

}

func TestTimestampOrDateHotspotsIssues(t *testing.T) {
	stmts := []string{
		`CREATE TABLE test(id int PRIMARY KEY, created_at timestamp with time zone, val text, ordered_date date);`,
		`CREATE INDEX idx_val on test(val); `,
		`CREATE INDEX idx_id_created_at on test(id, created_at);`,
		`CREATE INDEX idx_created_at on test(created_at);`,
		`CREATE INDEX idx_id_created_at1 on test(id, created_at ASC);`,
		`CREATE INDEX idx_created_at_ordered_date on test(created_at, ordered_date);`,
		`CREATE INDEX idx_id_created_at_ordered_date on test(id, created_at, ordered_date);`,
		`CREATE TABLE test_pk_timestamp(id int, created_at timestamp PRIMARY KEY);`,
		`CREATE TABLE test_pk_second_col_timestamp(id int, created_at timestamp with time zone, PRIMARY KEY(id, created_at));`,
		`CREATE TABLE test_pk_timestamp_alter(id int, createdat date);`,
		`ALTER TABLE test_pk_timestamp_alter ADD CONSTRAINT pk1 PRIMARY KEY(createdat, id);`,
		`ALTER TABLE test_pk_timestamp_alter ADD CONSTRAINT pk2 PRIMARY KEY(id, createdat);`,
		`CREATE TABLE schema2.test_uk_timestamp(id int, created_at timestamp UNIQUE);`,
		`CREATE TABLE test_uk_second_col_timestamp(id int, created_at timestamp with time zone, UNIQUE(id, created_at));`,
		`CREATE TABLE "Test_uk_timestamp_alter"(id int, createdat date);`,
		`ALTER TABLE "Test_uk_timestamp_alter" ADD CONSTRAINT pk1 UNIQUE(createdat, id);`,
		`ALTER TABLE "Test_uk_timestamp_alter" ADD CONSTRAINT pk2 UNIQUE(id, createdat);`,
	}
	sqlsWithExpectedIssues := map[string][]QueryIssue{
		stmts[1]: []QueryIssue{},
		stmts[2]: []QueryIssue{},
		stmts[3]: []QueryIssue{
			NewHotspotOnTimestampIndexIssue(INDEX_OBJECT_TYPE, "idx_created_at ON test", stmts[3], "created_at", ObjectUsageCategoryUnused),
		},
		stmts[4]: []QueryIssue{},
		stmts[5]: []QueryIssue{
			NewHotspotOnTimestampIndexIssue(INDEX_OBJECT_TYPE, "idx_created_at_ordered_date ON test", stmts[5], "created_at", ObjectUsageCategoryUnused),
		},
		stmts[6]: []QueryIssue{},
		stmts[7]: []QueryIssue{
			NewHotspotOnTimestampPKOrUKIssue(TABLE_OBJECT_TYPE, "test_pk_timestamp", stmts[7], "created_at", ObjectUsageCategoryUnused),
		},
		stmts[8]: []QueryIssue{},
		stmts[10]: []QueryIssue{
			NewHotspotOnDatePKOrUKIssue(TABLE_OBJECT_TYPE, "test_pk_timestamp_alter", stmts[10], "createdat", ObjectUsageCategoryUnused),
		},
		stmts[11]: []QueryIssue{},
		stmts[12]: []QueryIssue{
			NewHotspotOnTimestampPKOrUKIssue(TABLE_OBJECT_TYPE, "schema2.test_uk_timestamp", stmts[12], "created_at", ObjectUsageCategoryUnused),
		},
		stmts[13]: []QueryIssue{},
		stmts[15]: []QueryIssue{
			NewHotspotOnDatePKOrUKIssue(TABLE_OBJECT_TYPE, "Test_uk_timestamp_alter", stmts[15], "createdat", ObjectUsageCategoryUnused),
		},
		stmts[16]: []QueryIssue{},
	}
	parserIssueDetector := NewParserIssueDetector()
	statementsToParseFirst := []string{
		stmts[0],
		stmts[7],
		stmts[8],
		stmts[9],
		stmts[12],
		stmts[14],
	}
	for _, stmt := range statementsToParseFirst {
		err := parserIssueDetector.ParseAndProcessDDL(stmt)
		assert.Nil(t, err)
	}

	parserIssueDetector.FinalizeTablesMetadata()

	for stmt, expectedIssues := range sqlsWithExpectedIssues {
		issues, err := parserIssueDetector.GetAllIssues(stmt, ybversion.V2024_2_3_1)
		assert.NoError(t, err, "Error detecting issues for statement: %s", stmt)
		assert.Equal(t, len(expectedIssues), len(issues), "Mismatch in issue count for statement: %s", stmt)
		for _, expectedIssue := range expectedIssues {
			if g := CheckIssueSupportMaturityInTDBVersion(expectedIssue, ybversion.V2024_2_3_1); g != "" {
				expectedIssue.Description = utils.JoinSentences(expectedIssue.Description, g)
			}
			found := slices.ContainsFunc(issues, func(queryIssue QueryIssue) bool {
				return cmp.Equal(expectedIssue, queryIssue)
			})
			assert.True(t, found, "Expected issue not found: %v in statement: %s", expectedIssue, stmt)
		}
	}
}

// Test missing foreign key index detection
func TestMissingForeignKeyIndexDetection(t *testing.T) {
	// Helper function to set up a basic parent-child relationship
	setupBasicFK := func(parentTable, childTable string) *ParserIssueDetector {
		detector := NewParserIssueDetector()
		err := detector.ParseAndProcessDDL(parentTable)
		assert.NoError(t, err)
		err = detector.ParseAndProcessDDL(childTable)
		assert.NoError(t, err)
		detector.FinalizeTablesMetadata()
		return detector
	}

	// Helper function to set up parent-child with index
	setupBasicFKWithIndex := func(parentTable, childTable, indexStmt string) *ParserIssueDetector {
		detector := NewParserIssueDetector()
		err := detector.ParseAndProcessDDL(parentTable)
		assert.NoError(t, err)
		err = detector.ParseAndProcessDDL(childTable)
		assert.NoError(t, err)
		if indexStmt != "" {
			err = detector.ParseAndProcessDDL(indexStmt)
			assert.NoError(t, err)
		}
		detector.FinalizeTablesMetadata()
		return detector
	}

	// Test Case 1: Basic FK in CREATE TABLE, no index
	t.Run("Basic FK in CREATE TABLE - No Index", func(t *testing.T) {
		const (
			stmt_parent = `CREATE TABLE public.customers_1 (
				id SERIAL PRIMARY KEY,
				name VARCHAR(100)
			);`
			stmt_child = `CREATE TABLE public.orders_1 (
				id SERIAL PRIMARY KEY,
				customer_id SERIAL,
				order_date DATE,
				FOREIGN KEY (customer_id) REFERENCES public.customers_1(id)
			);`
		)

		expectedIssue := NewMissingForeignKeyIndexIssue("TABLE", "public.orders_1", "", "public.orders_1.customer_id", "public.customers_1", ObjectUsageCategoryUnused)

		detector := setupBasicFK(stmt_parent, stmt_child)
		issues := detector.DetectMissingForeignKeyIndexes()

		// Debug: Print expected and actual issues
		fmt.Printf("\n=== Test Case 1: Basic FK - No Index ===\n")
		fmt.Printf("Expected issue: %+v\n", expectedIssue)
		if len(issues) > 0 {
			fmt.Printf("Actual issue: %+v\n", issues[0])
		} else {
			fmt.Printf("No issues detected\n")
		}

		assert.Equal(t, 1, len(issues))
		assert.True(t, cmp.Equal(expectedIssue, issues[0]), "Expected issue not found: %v\nFound: %v", expectedIssue, issues[0])
	})

	// Test Case 2: Basic FK in CREATE TABLE, with proper index
	t.Run("Basic FK in CREATE TABLE - With Index", func(t *testing.T) {
		const (
			stmt_parent = `CREATE TABLE public.customers_2 (
				id SERIAL PRIMARY KEY,
				name VARCHAR(100)
			);`
			stmt_child = `CREATE TABLE public.orders_2 (
				id SERIAL PRIMARY KEY,
				customer_id SERIAL,
				order_date DATE,
				FOREIGN KEY (customer_id) REFERENCES public.customers_2(id)
			);`
			stmt_index = `CREATE INDEX idx_orders_2_customer ON public.orders_2(customer_id);`
		)

		detector := setupBasicFKWithIndex(stmt_parent, stmt_child, stmt_index)
		issues := detector.DetectMissingForeignKeyIndexes()
		assert.Equal(t, 0, len(issues))
	})

	// Test Case 3: Composite FK in CREATE TABLE, no index
	t.Run("Composite FK in CREATE TABLE - No Index", func(t *testing.T) {
		const (
			stmt_parent = `CREATE TABLE public.orders_3 (
				id SERIAL,
				product_id INTEGER,
				PRIMARY KEY (id, product_id)
			);`
			stmt_child = `CREATE TABLE public.order_items_3 (
				id SERIAL PRIMARY KEY,
				order_id SERIAL,
				product_id INTEGER,
				quantity INTEGER,
				FOREIGN KEY (order_id, product_id) REFERENCES public.orders_3(id, product_id)
			);`
		)

		expectedIssue := NewMissingForeignKeyIndexIssue("TABLE", "public.order_items_3", "", "public.order_items_3.order_id, public.order_items_3.product_id", "public.orders_3", ObjectUsageCategoryUnused)

		detector := setupBasicFK(stmt_parent, stmt_child)
		issues := detector.DetectMissingForeignKeyIndexes()

		// Debug: Print expected and actual issues
		fmt.Printf("\n=== Test Case 3: Composite FK - No Index ===\n")
		fmt.Printf("Expected issue: %+v\n", expectedIssue)
		if len(issues) > 0 {
			fmt.Printf("Actual issue: %+v\n", issues[0])
		} else {
			fmt.Printf("No issues detected\n")
		}

		assert.Equal(t, 1, len(issues))
		assert.True(t, cmp.Equal(expectedIssue, issues[0]), "Expected issue not found: %v\nFound: %v", expectedIssue, issues[0])
	})

	// Test Case 4: Composite FK in CREATE TABLE, with proper index
	t.Run("Composite FK in CREATE TABLE - With Index", func(t *testing.T) {
		const (
			stmt_parent = `CREATE TABLE orders_4 (
				id SERIAL,
				product_id INTEGER,
				PRIMARY KEY (id, product_id)
			);`
			stmt_child = `CREATE TABLE order_items_4 (
				id SERIAL PRIMARY KEY,
				order_id SERIAL,
				product_id INTEGER,
				quantity INTEGER,
				FOREIGN KEY (order_id, product_id) REFERENCES orders_4(id, product_id)
			);`
			stmt_index = `CREATE INDEX idx_order_items_4_fk ON order_items_4(order_id, product_id);`
		)

		detector := setupBasicFKWithIndex(stmt_parent, stmt_child, stmt_index)
		issues := detector.DetectMissingForeignKeyIndexes()
		assert.Equal(t, 0, len(issues))
	})

	// Test Case 5: FK via ALTER TABLE, no index
	t.Run("FK via ALTER TABLE - No Index", func(t *testing.T) {
		const (
			stmt_parent = `CREATE TABLE public.customers_5 (
				id SERIAL PRIMARY KEY,
				name VARCHAR(100)
			);`
			stmt_child = `CREATE TABLE public.orders_5 (
				id SERIAL PRIMARY KEY,
				customer_id SERIAL,
				order_date DATE
			);`
			stmt_alter = `ALTER TABLE public.orders_5 ADD CONSTRAINT fk_orders_5_customer 
				FOREIGN KEY (customer_id) REFERENCES public.customers_5(id);`
		)

		expectedIssue := NewMissingForeignKeyIndexIssue("TABLE", "public.orders_5", "", "public.orders_5.customer_id", "public.customers_5", ObjectUsageCategoryUnused)

		detector := NewParserIssueDetector()
		err := detector.ParseAndProcessDDL(stmt_parent)
		assert.NoError(t, err)
		err = detector.ParseAndProcessDDL(stmt_child)
		assert.NoError(t, err)
		err = detector.ParseAndProcessDDL(stmt_alter)
		assert.NoError(t, err)
		detector.FinalizeTablesMetadata()

		issues := detector.DetectMissingForeignKeyIndexes()

		// Debug: Print expected and actual issues
		fmt.Printf("\n=== Test Case 5: ALTER TABLE FK - No Index ===\n")
		fmt.Printf("Expected issue: %+v\n", expectedIssue)
		if len(issues) > 0 {
			fmt.Printf("Actual issue: %+v\n", issues[0])
		} else {
			fmt.Printf("No issues detected\n")
		}

		assert.Equal(t, 1, len(issues))
		assert.True(t, cmp.Equal(expectedIssue, issues[0]), "Expected issue not found: %v\nFound: %v", expectedIssue, issues[0])
	})

	// Test Case 6: FK via ALTER TABLE, with index
	t.Run("FK via ALTER TABLE - With Index", func(t *testing.T) {
		const (
			stmt_parent = `CREATE TABLE public.customers_6 (
				id SERIAL PRIMARY KEY,
				name VARCHAR(100)
			);`
			stmt_child = `CREATE TABLE public.orders_6 (
				id SERIAL PRIMARY KEY,
				customer_id SERIAL,
				order_date DATE
			);`
			stmt_index = `CREATE INDEX idx_orders_6_customer ON public.orders_6(customer_id);`
			stmt_alter = `ALTER TABLE public.orders_6 ADD CONSTRAINT fk_orders_6_customer 
				FOREIGN KEY (customer_id) REFERENCES public.customers_6(id);`
		)

		detector := NewParserIssueDetector()
		err := detector.ParseAndProcessDDL(stmt_parent)
		assert.NoError(t, err)
		err = detector.ParseAndProcessDDL(stmt_child)
		assert.NoError(t, err)
		err = detector.ParseAndProcessDDL(stmt_index)
		assert.NoError(t, err)
		err = detector.ParseAndProcessDDL(stmt_alter)
		assert.NoError(t, err)
		detector.FinalizeTablesMetadata()

		issues := detector.DetectMissingForeignKeyIndexes()
		assert.Equal(t, 0, len(issues))
	})

	// Test Case 7: Index with FK columns in different order (should cover FK)
	t.Run("Index with FK Columns in Different Order", func(t *testing.T) {
		const (
			stmt_parent = `CREATE TABLE public.orders_7 (
				id SERIAL,
				product_id INTEGER,
				PRIMARY KEY (id, product_id)
			);`
			stmt_child = `CREATE TABLE public.order_items_7 (
				id SERIAL PRIMARY KEY,
				order_id SERIAL,
				product_id INTEGER,
				quantity INTEGER,
				FOREIGN KEY (order_id, product_id) REFERENCES public.orders_7(id, product_id)
			);`
			stmt_different_order_index = `CREATE INDEX idx_order_items_7_diff_order ON public.order_items_7(product_id, order_id);`
		)

		detector := setupBasicFKWithIndex(stmt_parent, stmt_child, stmt_different_order_index)
		issues := detector.DetectMissingForeignKeyIndexes()
		assert.Equal(t, 0, len(issues))
	})

	// Test Case 8: Index with FK columns not as prefix (should NOT cover FK)
	t.Run("Index with FK Columns Not as Prefix", func(t *testing.T) {
		const (
			stmt_parent = `CREATE TABLE public.orders_8 (
				id SERIAL,
				product_id INTEGER,
				PRIMARY KEY (id, product_id)
			);`
			stmt_child = `CREATE TABLE public.order_items_8 (
				id SERIAL PRIMARY KEY,
				order_id SERIAL,
				product_id INTEGER,
				quantity INTEGER,
				FOREIGN KEY (order_id, product_id) REFERENCES public.orders_8(id, product_id)
			);`
			stmt_wrong_prefix_index = `CREATE INDEX idx_order_items_8_wrong_prefix ON public.order_items_8(quantity, order_id, product_id);`
		)

		expectedIssue := NewMissingForeignKeyIndexIssue("TABLE", "public.order_items_8", "", "public.order_items_8.order_id, public.order_items_8.product_id", "public.orders_8", ObjectUsageCategoryUnused)

		detector := setupBasicFKWithIndex(stmt_parent, stmt_child, stmt_wrong_prefix_index)
		issues := detector.DetectMissingForeignKeyIndexes()

		// Debug: Print expected and actual issues
		fmt.Printf("\n=== Test Case 8: FK Columns Not as Prefix ===\n")
		fmt.Printf("Expected issue: %+v\n", expectedIssue)
		if len(issues) > 0 {
			fmt.Printf("Actual issue: %+v\n", issues[0])
		} else {
			fmt.Printf("No issues detected\n")
		}

		assert.Equal(t, 1, len(issues))
		assert.True(t, cmp.Equal(expectedIssue, issues[0]), "Expected issue not found: %v\nFound: %v", expectedIssue, issues[0])
	})

	// Test Case 9: Index with extra columns (superset index - should cover FK)
	t.Run("Index with Extra Columns (Superset)", func(t *testing.T) {
		const (
			stmt_parent = `CREATE TABLE public.customers_9 (
				id SERIAL PRIMARY KEY,
				name VARCHAR(100)
			);`
			stmt_child = `CREATE TABLE public.orders_9 (
				id SERIAL PRIMARY KEY,
				customer_id SERIAL,
				order_date DATE,
				FOREIGN KEY (customer_id) REFERENCES public.customers_9(id)
			);`
			stmt_superset_index = `CREATE INDEX idx_orders_9_superset ON public.orders_9(customer_id, order_date);`
		)

		detector := setupBasicFKWithIndex(stmt_parent, stmt_child, stmt_superset_index)
		issues := detector.DetectMissingForeignKeyIndexes()
		assert.Equal(t, 0, len(issues))
	})

	// Test Case 10: Expression index (should not cover FK)
	t.Run("Expression Index (Should Not Cover FK)", func(t *testing.T) {
		const (
			stmt_parent = `CREATE TABLE public.customers_10 (
				id SERIAL PRIMARY KEY,
				name VARCHAR(100)
			);`
			stmt_child = `CREATE TABLE public.orders_10 (
				id SERIAL PRIMARY KEY,
				customer_id SERIAL,
				order_date DATE,
				FOREIGN KEY (customer_id) REFERENCES public.customers_10(id)
			);`
			stmt_expr_index = `CREATE INDEX idx_orders_10_expr ON public.orders_10((customer_id + 1));`
		)

		expectedIssue := NewMissingForeignKeyIndexIssue("TABLE", "public.orders_10", "", "public.orders_10.customer_id", "public.customers_10", ObjectUsageCategoryUnused)

		detector := setupBasicFKWithIndex(stmt_parent, stmt_child, stmt_expr_index)
		issues := detector.DetectMissingForeignKeyIndexes()

		// Debug: Print expected and actual issues
		fmt.Printf("\n=== Test Case 10: Expression Index ===\n")
		fmt.Printf("Expected issue: %+v\n", expectedIssue)
		if len(issues) > 0 {
			fmt.Printf("Actual issue: %+v\n", issues[0])
		} else {
			fmt.Printf("No issues detected\n")
		}

		assert.Equal(t, 1, len(issues))
		assert.True(t, cmp.Equal(expectedIssue, issues[0]), "Expected issue not found: %v\nFound: %v", expectedIssue, issues[0])
	})

	// Test Case 11: Unique index (should cover FK)
	t.Run("Unique Index (Should Cover FK)", func(t *testing.T) {
		const (
			stmt_parent = `CREATE TABLE public.customers_11 (
				id SERIAL PRIMARY KEY,
				name VARCHAR(100)
			);`
			stmt_child = `CREATE TABLE public.orders_11 (
				id SERIAL PRIMARY KEY,
				customer_id SERIAL,
				order_date DATE,
				FOREIGN KEY (customer_id) REFERENCES public.customers_11(id)
			);`
			stmt_unique_index = `CREATE UNIQUE INDEX idx_orders_11_unique ON public.orders_11(customer_id);`
		)

		detector := setupBasicFKWithIndex(stmt_parent, stmt_child, stmt_unique_index)
		issues := detector.DetectMissingForeignKeyIndexes()
		assert.Equal(t, 0, len(issues))
	})

	// Test Case 12: Index with FK columns in reverse order (should cover FK)
	t.Run("Index with FK Columns in Reverse Order", func(t *testing.T) {
		const (
			stmt_parent = `CREATE TABLE public.orders_12 (
				id SERIAL,
				product_id INTEGER,
				PRIMARY KEY (id, product_id)
			);`
			stmt_child = `CREATE TABLE public.order_items_12 (
				id SERIAL PRIMARY KEY,
				order_id SERIAL,
				product_id INTEGER,
				quantity INTEGER,
				FOREIGN KEY (order_id, product_id) REFERENCES public.orders_12(id, product_id)
			);`
			stmt_reverse_index = `CREATE INDEX idx_order_items_12_reverse ON public.order_items_12(product_id, order_id);`
		)

		detector := setupBasicFKWithIndex(stmt_parent, stmt_child, stmt_reverse_index)
		issues := detector.DetectMissingForeignKeyIndexes()
		assert.Equal(t, 0, len(issues))
	})

	// Test Case 13: Index with FK columns as subset (should cover FK)
	t.Run("Index with FK Columns as Subset", func(t *testing.T) {
		const (
			stmt_parent = `CREATE TABLE public.orders_13 (
				id SERIAL,
				product_id INTEGER,
				PRIMARY KEY (id, product_id)
			);`
			stmt_child = `CREATE TABLE public.order_items_13 (
				id SERIAL PRIMARY KEY,
				order_id SERIAL,
				product_id INTEGER,
				quantity INTEGER,
				FOREIGN KEY (order_id, product_id) REFERENCES public.orders_13(id, product_id)
			);`
			stmt_subset_index = `CREATE INDEX idx_order_items_13_subset ON public.order_items_13(order_id, product_id, quantity);`
		)

		detector := setupBasicFKWithIndex(stmt_parent, stmt_child, stmt_subset_index)
		issues := detector.DetectMissingForeignKeyIndexes()
		assert.Equal(t, 0, len(issues))
	})

	// Test Case 14: Index with FK columns in wrong position (should NOT cover FK)
	t.Run("Index with FK Columns in Wrong Position", func(t *testing.T) {
		const (
			stmt_parent = `CREATE TABLE public.orders_14 (
				id SERIAL,
				product_id INTEGER,
				PRIMARY KEY (id, product_id)
			);`
			stmt_child = `CREATE TABLE public.order_items_14 (
				id SERIAL PRIMARY KEY,
				order_id SERIAL,
				product_id INTEGER,
				quantity INTEGER,
				FOREIGN KEY (order_id, product_id) REFERENCES public.orders_14(id, product_id)
			);`
			stmt_wrong_pos_index = `CREATE INDEX idx_order_items_14_wrong_pos ON public.order_items_14(quantity, order_id, product_id);`
		)

		expectedIssue := NewMissingForeignKeyIndexIssue("TABLE", "public.order_items_14", "", "public.order_items_14.order_id, public.order_items_14.product_id", "public.orders_14", ObjectUsageCategoryUnused)

		detector := setupBasicFKWithIndex(stmt_parent, stmt_child, stmt_wrong_pos_index)
		issues := detector.DetectMissingForeignKeyIndexes()

		// Debug: Print expected and actual issues
		fmt.Printf("\n=== Test Case 14: Wrong Position ===\n")
		fmt.Printf("Expected issue: %+v\n", expectedIssue)
		if len(issues) > 0 {
			fmt.Printf("Actual issue: %+v\n", issues[0])
		} else {
			fmt.Printf("No issues detected\n")
		}

		assert.Equal(t, 1, len(issues))
		assert.True(t, cmp.Equal(expectedIssue, issues[0]), "Expected issue not found: %v\nFound: %v", expectedIssue, issues[0])
	})

	// Test Case 15: Index missing one FK column (should NOT cover FK)
	t.Run("Index Missing One FK Column", func(t *testing.T) {
		const (
			stmt_parent = `CREATE TABLE public.orders_15 (
				id SERIAL,
				product_id INTEGER,
				PRIMARY KEY (id, product_id)
			);`
			stmt_child = `CREATE TABLE public.order_items_15 (
				id SERIAL PRIMARY KEY,
				order_id SERIAL,
				product_id INTEGER,
				quantity INTEGER,
				FOREIGN KEY (order_id, product_id) REFERENCES public.orders_15(id, product_id)
			);`
			stmt_missing_col_index = `CREATE INDEX idx_order_items_15_missing ON public.order_items_15(order_id);`
		)

		expectedIssue := NewMissingForeignKeyIndexIssue("TABLE", "public.order_items_15", "", "public.order_items_15.order_id, public.order_items_15.product_id", "public.orders_15", ObjectUsageCategoryUnused)

		detector := setupBasicFKWithIndex(stmt_parent, stmt_child, stmt_missing_col_index)
		issues := detector.DetectMissingForeignKeyIndexes()

		// Debug: Print expected and actual issues
		fmt.Printf("\n=== Test Case 15: Missing Column ===\n")
		fmt.Printf("Expected issue: %+v\n", expectedIssue)
		if len(issues) > 0 {
			fmt.Printf("Actual issue: %+v\n", issues[0])
		} else {
			fmt.Printf("No issues detected\n")
		}

		assert.Equal(t, 1, len(issues))
		assert.True(t, cmp.Equal(expectedIssue, issues[0]), "Expected issue not found: %v\nFound: %v", expectedIssue, issues[0])
	})

	// Test Case 16: Expression index with composite FK (expression in prefix - should NOT cover FK)
	t.Run("Expression Index with Composite FK - Expression in Prefix", func(t *testing.T) {
		const (
			stmt_parent = `CREATE TABLE public.orders_16 (
				id SERIAL,
				product_id INTEGER,
				PRIMARY KEY (id, product_id)
			);`
			stmt_child = `CREATE TABLE public.order_items_16 (
				id SERIAL PRIMARY KEY,
				order_id SERIAL,
				product_id INTEGER,
				quantity INTEGER,
				FOREIGN KEY (order_id, product_id) REFERENCES public.orders_16(id, product_id)
			);`
			stmt_expr_prefix_index = `CREATE INDEX idx_order_items_16_expr_prefix ON public.order_items_16((order_id + 1), product_id);`
		)

		expectedIssue := NewMissingForeignKeyIndexIssue("TABLE", "public.order_items_16", "", "public.order_items_16.order_id, public.order_items_16.product_id", "public.orders_16", ObjectUsageCategoryUnused)

		detector := setupBasicFKWithIndex(stmt_parent, stmt_child, stmt_expr_prefix_index)
		issues := detector.DetectMissingForeignKeyIndexes()

		// Debug: Print expected and actual issues
		fmt.Printf("\n=== Test Case 16: Expression in Prefix ===\n")
		fmt.Printf("Expected issue: %+v\n", expectedIssue)
		if len(issues) > 0 {
			fmt.Printf("Actual issue: %+v\n", issues[0])
		} else {
			fmt.Printf("No issues detected\n")
		}

		assert.Equal(t, 1, len(issues))
		assert.True(t, cmp.Equal(expectedIssue, issues[0]), "Expected issue not found: %v\nFound: %v", expectedIssue, issues[0])
	})

	// Test Case 17: Expression index with composite FK (expression after prefix - should cover FK)
	t.Run("Expression Index with Composite FK - Expression After Prefix", func(t *testing.T) {
		const (
			stmt_parent = `CREATE TABLE public.orders_17 (
				id SERIAL,
				product_id INTEGER,
				PRIMARY KEY (id, product_id)
			);`
			stmt_child = `CREATE TABLE public.order_items_17 (
				id SERIAL PRIMARY KEY,
				order_id SERIAL,
				product_id INTEGER,
				quantity INTEGER,
				FOREIGN KEY (order_id, product_id) REFERENCES public.orders_17(id, product_id)
			);`
			stmt_expr_after_index = `CREATE INDEX idx_order_items_17_expr_after ON public.order_items_17(order_id, product_id, (quantity + 1));`
		)

		detector := setupBasicFKWithIndex(stmt_parent, stmt_child, stmt_expr_after_index)
		issues := detector.DetectMissingForeignKeyIndexes()
		assert.Equal(t, 0, len(issues))
	})

	// Test Case 18: No index but PK constraint on FK columns (should cover FK)
	t.Run("No Index but PK Constraint on FK Columns", func(t *testing.T) {
		const (
			stmt_parent = `CREATE TABLE public.customers_18 (
				id SERIAL PRIMARY KEY,
				name VARCHAR(100)
			);`
			stmt_child = `CREATE TABLE public.orders_18 (
				id SERIAL PRIMARY KEY,
				customer_id SERIAL,
				order_date DATE,
				PRIMARY KEY (customer_id),
				FOREIGN KEY (customer_id) REFERENCES public.customers_18(id)
			);`
		)

		detector := setupBasicFKWithIndex(stmt_parent, stmt_child, "")
		issues := detector.DetectMissingForeignKeyIndexes()
		assert.Equal(t, 0, len(issues))
	})

	// Test Case 19: No index but UK constraint on FK columns (should cover FK)
	t.Run("No Index but UK Constraint on FK Columns", func(t *testing.T) {
		const (
			stmt_parent = `CREATE TABLE public.customers_19 (
				id SERIAL PRIMARY KEY,
				name VARCHAR(100)
			);`
			stmt_child = `CREATE TABLE public.orders_19 (
				id SERIAL PRIMARY KEY,
				customer_id SERIAL,
				order_date DATE,
				UNIQUE (customer_id),
				FOREIGN KEY (customer_id) REFERENCES public.customers_19(id)
			);`
		)

		detector := setupBasicFKWithIndex(stmt_parent, stmt_child, "")
		issues := detector.DetectMissingForeignKeyIndexes()
		assert.Equal(t, 0, len(issues))
	})

	// Test Case 20: No index but composite PK constraint on FK columns (should cover FK)
	t.Run("No Index but Composite PK Constraint on FK Columns", func(t *testing.T) {
		const (
			stmt_parent = `CREATE TABLE public.orders_20 (
				id SERIAL,
				product_id INTEGER,
				PRIMARY KEY (id, product_id)
			);`
			stmt_child = `CREATE TABLE public.order_items_20 (
				id SERIAL,
				order_id SERIAL,
				product_id INTEGER,
				quantity INTEGER,
				PRIMARY KEY (order_id, product_id),
				FOREIGN KEY (order_id, product_id) REFERENCES public.orders_20(id, product_id)
			);`
		)

		detector := setupBasicFKWithIndex(stmt_parent, stmt_child, "")
		issues := detector.DetectMissingForeignKeyIndexes()
		assert.Equal(t, 0, len(issues))
	})

	// Test Case 21: Expression index with expression in middle of prefix (should NOT cover FK)
	t.Run("Expression Index with Expression in Middle of Prefix", func(t *testing.T) {
		const (
			stmt_parent = `CREATE TABLE public.orders_21 (
				id SERIAL,
				product_id INTEGER,
				category_id INTEGER,
				PRIMARY KEY (id, product_id, category_id)
			);`
			stmt_child = `CREATE TABLE public.order_items_21 (
				id SERIAL PRIMARY KEY,
				order_id SERIAL,
				product_id INTEGER,
				category_id INTEGER,
				quantity INTEGER,
				FOREIGN KEY (order_id, product_id, category_id) REFERENCES public.orders_21(id, product_id, category_id)
			);`
			stmt_expr_middle_index = `CREATE INDEX idx_order_items_21_expr_middle ON public.order_items_21(order_id, (quantity + 1), product_id, category_id);`
		)

		expectedIssue := NewMissingForeignKeyIndexIssue("TABLE", "public.order_items_21", "", "public.order_items_21.order_id, public.order_items_21.product_id, public.order_items_21.category_id", "public.orders_21", ObjectUsageCategoryUnused)

		detector := setupBasicFKWithIndex(stmt_parent, stmt_child, stmt_expr_middle_index)
		issues := detector.DetectMissingForeignKeyIndexes()

		// Debug: Print expected and actual issues
		fmt.Printf("\n=== Test Case 21: Expression in Middle of Prefix ===\n")
		fmt.Printf("Expected issue: %+v\n", expectedIssue)
		if len(issues) > 0 {
			fmt.Printf("Actual issue: %+v\n", issues[0])
		} else {
			fmt.Printf("No issues detected\n")
		}

		assert.Equal(t, 1, len(issues))
		assert.True(t, cmp.Equal(expectedIssue, issues[0]), "Expected issue not found: %v\nFound: %v", expectedIssue, issues[0])
	})
}

// ====== Primary Key Recommendation Testing - Checks for missing PK when UNIQUE and NOT NULL columns are available ======

func runPKRec(t *testing.T, name string, ddls []string, expected []QueryIssue) {
	// Helper function to build parser issue detector from DDL statements
	pkrecBuild := func(ddls ...string) *ParserIssueDetector {
		d := NewParserIssueDetector()
		for _, s := range ddls {
			if s == "" {
				continue
			}
			_ = d.ParseAndProcessDDL(s)
		}
		d.FinalizeTablesMetadata()
		return d
	}

	// Helper function to sort QueryIssues for consistent comparison
	pkrecSort := func(issues []QueryIssue) []QueryIssue {
		out := append([]QueryIssue(nil), issues...)
		// Sort the PrimaryKeyColumnOptions within each QueryIssue for consistency
		for i := range out {
			if opt, ok := out[i].Details["PrimaryKeyColumnOptions"].([][]string); ok {
				sortedOpt := make([][]string, len(opt))
				copy(sortedOpt, opt)
				slices.SortFunc(sortedOpt, func(a, b []string) int {
					if len(a) != len(b) {
						return len(a) - len(b)
					}
					return strings.Compare(strings.Join(a, ","), strings.Join(b, ","))
				})
				out[i].Details["PrimaryKeyColumnOptions"] = sortedOpt
			}
		}
		// Sort the QueryIssues by ObjectName for consistency
		slices.SortFunc(out, func(a, b QueryIssue) int {
			return strings.Compare(a.ObjectName, b.ObjectName)
		})
		return out
	}

	t.Helper()
	t.Run(name, func(t *testing.T) {
		d := pkrecBuild(ddls...)
		got := d.DetectPrimaryKeyRecommendations()

		// Sort both expected and actual results for consistent comparison
		gotSorted := pkrecSort(got)
		expectedSorted := pkrecSort(expected)

		assert.Equal(t, expectedSorted, gotSorted)
	})
}

func TestPKRec_CommonRunner(t *testing.T) {
	cases := []struct {
		name     string
		ddls     []string
		expected []QueryIssue
	}{
		// ===== REGULAR TABLE TESTS =====
		{
			name:     "PKREC: Simple UNIQUE(a) with a NOT NULL, no PK",
			ddls:     []string{`CREATE TABLE t1 (a int NOT NULL, b text, UNIQUE(a));`},
			expected: []QueryIssue{NewMissingPrimaryKeyWhenUniqueNotNullIssue("TABLE", "public.t1", [][]string{{"public.t1.a"}}, ObjectUsageCategoryUnused)},
		},
		{
			name:     "PKREC: Composite UNIQUE(a,b) both NOT NULL",
			ddls:     []string{`CREATE TABLE t2 (a int NOT NULL, b text NOT NULL, c text, UNIQUE(a,b));`},
			expected: []QueryIssue{NewMissingPrimaryKeyWhenUniqueNotNullIssue("TABLE", "public.t2", [][]string{{"public.t2.a", "public.t2.b"}}, ObjectUsageCategoryUnused)},
		},
		{
			name: "PKREC: Multiple ALTER SET NOT NULL then UNIQUE(a,b)",
			ddls: []string{
				`CREATE TABLE t3 (a int, b int);`,
				`ALTER TABLE t3 ALTER COLUMN a SET NOT NULL;`,
				`ALTER TABLE t3 ALTER COLUMN b SET NOT NULL;`,
				`ALTER TABLE t3 ADD CONSTRAINT uq_t3 UNIQUE (a,b);`,
			},
			expected: []QueryIssue{NewMissingPrimaryKeyWhenUniqueNotNullIssue("TABLE", "public.t3", [][]string{{"public.t3.a", "public.t3.b"}}, ObjectUsageCategoryUnused)},
		},
		{
			name: "PKREC: DROP NOT NULL cancels composite UNIQUE(a,b)",
			ddls: []string{
				`CREATE TABLE t4 (a int, b int);`,
				`ALTER TABLE t4 ALTER COLUMN a SET NOT NULL;`,
				`ALTER TABLE t4 ALTER COLUMN b SET NOT NULL;`,
				`ALTER TABLE t4 ALTER COLUMN b DROP NOT NULL;`,
				`ALTER TABLE t4 ADD CONSTRAINT uq_t4 UNIQUE (a,b);`,
			},
			expected: nil,
		},
		{
			name:     "PKREC: No recommendation if PK exists",
			ddls:     []string{`CREATE TABLE t5 (a int NOT NULL, UNIQUE(a), PRIMARY KEY(a));`},
			expected: nil,
		},
		{
			name:     "PKREC: Aggregate all qualifying UNIQUE sets",
			ddls:     []string{`CREATE TABLE t6 (a int NOT NULL, b int NOT NULL, UNIQUE(a,b), UNIQUE(a));`},
			expected: []QueryIssue{NewMissingPrimaryKeyWhenUniqueNotNullIssue("TABLE", "public.t6", [][]string{{"public.t6.a"}, {"public.t6.a", "public.t6.b"}}, ObjectUsageCategoryUnused)},
		},
		{
			name:     "PKREC: UNIQUE with nullable column -> no recommendation",
			ddls:     []string{`CREATE TABLE t7 (a int NOT NULL, b int, UNIQUE(a,b));`},
			expected: nil,
		},
		{
			name:     "PKREC: UNIQUE on separate column when PK exists on different column",
			ddls:     []string{`CREATE TABLE t8 (a int NOT NULL, b int NOT NULL, PRIMARY KEY(a), UNIQUE(b));`},
			expected: nil,
		},

		// ===== PARTITIONED TABLE TESTS =====
		{
			name: "PKREC: Child partition table - no recommendation (skipped)",
			ddls: []string{
				`CREATE TABLE parent_partitioned (id int NOT NULL, region text NOT NULL, data text) PARTITION BY LIST (region);`,
				`CREATE TABLE child_partition (id int NOT NULL, region text NOT NULL, data text, UNIQUE(id, region)) PARTITION OF parent_partitioned FOR VALUES IN ('US');`,
			},
			expected: nil,
		},
		{
			name: "PKREC: Multi-level partitioning - only root gets PK recommendation",
			ddls: []string{
				`CREATE TABLE sales (id int NOT NULL, region text NOT NULL, year int NOT NULL, amount numeric, UNIQUE(id, region, year)) PARTITION BY RANGE (year);`,
				`CREATE TABLE sales_2023 PARTITION OF sales FOR VALUES FROM (2023) TO (2024) PARTITION BY LIST (region);`,
				`CREATE TABLE sales_2023_us PARTITION OF sales_2023 FOR VALUES IN ('US');`,
				`CREATE TABLE sales_2024 PARTITION OF sales FOR VALUES FROM (2024) TO (2025) PARTITION BY LIST (region);`,
				`CREATE TABLE sales_2024_eu PARTITION OF sales_2024 FOR VALUES IN ('EU');`,
			},
			expected: []QueryIssue{NewMissingPrimaryKeyWhenUniqueNotNullIssue("TABLE", "public.sales", [][]string{{"public.sales.id", "public.sales.region", "public.sales.year"}}, ObjectUsageCategoryUnused)},
		},

		{
			name: "PKREC: Root partitioned table with UNIQUE missing hierarchy partition columns - no recommendation",
			ddls: []string{
				`CREATE TABLE sales (id int NOT NULL, region text NOT NULL, year int NOT NULL, amount numeric, UNIQUE(id, year)) PARTITION BY RANGE (year);`,
				`CREATE TABLE sales_2023 PARTITION OF sales FOR VALUES FROM (2023) TO (2024) PARTITION BY LIST (region);`,
				`CREATE TABLE sales_2023_us PARTITION OF sales_2023 FOR VALUES IN ('US');`,
			},
			expected: nil, // No recommendation because UNIQUE(id, year) doesn't include 'region' from hierarchy
		},
		{
			name: "PKREC: Root partitioned table with UNIQUE containing all hierarchy partition columns",
			ddls: []string{
				`CREATE TABLE sales (id int NOT NULL, region text NOT NULL, year int NOT NULL, amount numeric, UNIQUE(id, region, year)) PARTITION BY RANGE (year);`,
				`CREATE TABLE sales_2023 PARTITION OF sales FOR VALUES FROM (2023) TO (2024) PARTITION BY LIST (region);`,
				`CREATE TABLE sales_2023_us PARTITION OF sales_2023 FOR VALUES IN ('US');`,
			},
			expected: []QueryIssue{NewMissingPrimaryKeyWhenUniqueNotNullIssue("TABLE", "public.sales", [][]string{{"public.sales.id", "public.sales.region", "public.sales.year"}}, ObjectUsageCategoryUnused)},
		},
		{
			name: "PKREC: Root and mid-level both have qualifying UNIQUE constraints - only root gets recommendation",
			ddls: []string{
				`CREATE TABLE sales (id int NOT NULL, region text NOT NULL, year int NOT NULL, amount numeric, UNIQUE(id, region, year)) PARTITION BY RANGE (year);`,
				`CREATE TABLE sales_2023 (id int NOT NULL, region text NOT NULL, year int NOT NULL, amount numeric, UNIQUE(id, region, year)) PARTITION OF sales FOR VALUES FROM (2023) TO (2024) PARTITION BY LIST (region);`,
				`CREATE TABLE sales_2023_us PARTITION OF sales_2023 FOR VALUES IN ('US');`,
			},
			expected: []QueryIssue{NewMissingPrimaryKeyWhenUniqueNotNullIssue("TABLE", "public.sales", [][]string{{"public.sales.id", "public.sales.region", "public.sales.year"}}, ObjectUsageCategoryUnused)},
		},
		{
			name: "PKREC: Multiple mid-level tables with qualifying UNIQUE constraints - only root gets recommendation",
			ddls: []string{
				`CREATE TABLE sales (id int NOT NULL, region text NOT NULL, year int NOT NULL, amount numeric, UNIQUE(id, region, year)) PARTITION BY RANGE (year);`,
				`CREATE TABLE sales_2023 (id int NOT NULL, region text NOT NULL, year int NOT NULL, amount numeric, UNIQUE(id, region, year)) PARTITION OF sales FOR VALUES FROM (2023) TO (2024) PARTITION BY LIST (region);`,
				`CREATE TABLE sales_2024 (id int NOT NULL, region text NOT NULL, year int NOT NULL, amount numeric, UNIQUE(id, region, year)) PARTITION OF sales FOR VALUES FROM (2024) TO (2025) PARTITION BY LIST (region);`,
				`CREATE TABLE sales_2023_us PARTITION OF sales_2023 FOR VALUES IN ('US');`,
				`CREATE TABLE sales_2023_eu PARTITION OF sales_2023 FOR VALUES IN ('EU');`,
				`CREATE TABLE sales_2024_us PARTITION OF sales_2024 FOR VALUES IN ('US');`,
			},
			expected: []QueryIssue{NewMissingPrimaryKeyWhenUniqueNotNullIssue("TABLE", "public.sales", [][]string{{"public.sales.id", "public.sales.region", "public.sales.year"}}, ObjectUsageCategoryUnused)},
		},
		{
			name: "PKREC: Root partitioned table with UNIQUE constraint including all partition columns - should not get recommendation",
			ddls: []string{
				`CREATE TABLE public.sales_with_mid_pk (id integer NOT NULL, sale_date date NOT NULL, region text NOT NULL, amount numeric, UNIQUE(id, sale_date, region)) PARTITION BY RANGE (sale_date);`,
				`CREATE TABLE public.sales_with_mid_pk_2024 PARTITION OF public.sales_with_mid_pk FOR VALUES FROM ('2024-01-01') TO ('2025-01-01') PARTITION BY LIST (region);`,
				`CREATE TABLE public.sales_with_mid_pk_2024_asia PARTITION OF public.sales_with_mid_pk_2024 FOR VALUES IN ('Asia');`,
				`ALTER TABLE public.sales_with_mid_pk_2024 ADD CONSTRAINT sales_with_mid_pk_2024_pk PRIMARY KEY (id, region);`,
			},
			expected: nil,
		},
		// ===== UNIQUE INDEX TESTS =====
		{
			name:     "PKREC: Simple UNIQUE INDEX(a) with a NOT NULL, no PK",
			ddls:     []string{`CREATE TABLE t_ui1 (a int NOT NULL, b text);`, `CREATE UNIQUE INDEX idx_ui1 ON t_ui1(a);`},
			expected: []QueryIssue{NewMissingPrimaryKeyWhenUniqueNotNullIssue("TABLE", "public.t_ui1", [][]string{{"public.t_ui1.a"}}, ObjectUsageCategoryUnused)},
		},
		{
			name:     "PKREC: Composite UNIQUE INDEX(a,b) both NOT NULL",
			ddls:     []string{`CREATE TABLE t_ui2 (a int NOT NULL, b text NOT NULL, c text);`, `CREATE UNIQUE INDEX idx_ui2 ON t_ui2(a,b);`},
			expected: []QueryIssue{NewMissingPrimaryKeyWhenUniqueNotNullIssue("TABLE", "public.t_ui2", [][]string{{"public.t_ui2.a", "public.t_ui2.b"}}, ObjectUsageCategoryUnused)},
		},
		{
			name: "PKREC: Multiple ALTER SET NOT NULL then UNIQUE INDEX(a,b)",
			ddls: []string{
				`CREATE TABLE t_ui3 (a int, b int);`,
				`ALTER TABLE t_ui3 ALTER COLUMN a SET NOT NULL;`,
				`ALTER TABLE t_ui3 ALTER COLUMN b SET NOT NULL;`,
				`CREATE UNIQUE INDEX idx_ui3 ON t_ui3(a,b);`,
			},
			expected: []QueryIssue{NewMissingPrimaryKeyWhenUniqueNotNullIssue("TABLE", "public.t_ui3", [][]string{{"public.t_ui3.a", "public.t_ui3.b"}}, ObjectUsageCategoryUnused)},
		},
		{
			name:     "PKREC: UNIQUE INDEX with nullable column -> no recommendation",
			ddls:     []string{`CREATE TABLE t_ui4 (a int NOT NULL, b int);`, `CREATE UNIQUE INDEX idx_ui4 ON t_ui4(a,b);`},
			expected: nil,
		},
		{
			name:     "PKREC: No recommendation if PK exists with UNIQUE INDEX",
			ddls:     []string{`CREATE TABLE t_ui5 (a int NOT NULL, PRIMARY KEY(a));`, `CREATE UNIQUE INDEX idx_ui5 ON t_ui5(a);`},
			expected: nil,
		},
		{
			name:     "PKREC: Aggregate all qualifying UNIQUE INDEX sets",
			ddls:     []string{`CREATE TABLE t_ui6 (a int NOT NULL, b int NOT NULL);`, `CREATE UNIQUE INDEX idx_ui6_1 ON t_ui6(a,b);`, `CREATE UNIQUE INDEX idx_ui6_2 ON t_ui6(a);`},
			expected: []QueryIssue{NewMissingPrimaryKeyWhenUniqueNotNullIssue("TABLE", "public.t_ui6", [][]string{{"public.t_ui6.a"}, {"public.t_ui6.a", "public.t_ui6.b"}}, ObjectUsageCategoryUnused)},
		},
		// ===== MIXED UNIQUE CONSTRAINTS AND UNIQUE INDEXES TESTS =====
		{
			name:     "PKREC: Mix UNIQUE constraint and UNIQUE INDEX - both qualify",
			ddls:     []string{`CREATE TABLE t_mix1 (a int NOT NULL, b int NOT NULL, UNIQUE(a));`, `CREATE UNIQUE INDEX idx_mix1 ON t_mix1(b);`},
			expected: []QueryIssue{NewMissingPrimaryKeyWhenUniqueNotNullIssue("TABLE", "public.t_mix1", [][]string{{"public.t_mix1.a"}, {"public.t_mix1.b"}}, ObjectUsageCategoryUnused)},
		},
		{
			name:     "PKREC: Mix UNIQUE constraint and UNIQUE INDEX - composite and simple",
			ddls:     []string{`CREATE TABLE t_mix2 (a int NOT NULL, b int NOT NULL, c int NOT NULL, UNIQUE(a,b));`, `CREATE UNIQUE INDEX idx_mix2 ON t_mix2(c);`},
			expected: []QueryIssue{NewMissingPrimaryKeyWhenUniqueNotNullIssue("TABLE", "public.t_mix2", [][]string{{"public.t_mix2.a", "public.t_mix2.b"}, {"public.t_mix2.c"}}, ObjectUsageCategoryUnused)},
		},
		{
			name:     "PKREC: Mix UNIQUE constraint and UNIQUE INDEX - some nullable",
			ddls:     []string{`CREATE TABLE t_mix3 (a int NOT NULL, b int, c int NOT NULL, UNIQUE(a,b));`, `CREATE UNIQUE INDEX idx_mix3 ON t_mix3(c);`},
			expected: []QueryIssue{NewMissingPrimaryKeyWhenUniqueNotNullIssue("TABLE", "public.t_mix3", [][]string{{"public.t_mix3.c"}}, ObjectUsageCategoryUnused)},
		},
		{
			name:     "PKREC: Mix UNIQUE constraint and UNIQUE INDEX - same columns (should deduplicate)",
			ddls:     []string{`CREATE TABLE t_mix4 (a int NOT NULL, b int NOT NULL, UNIQUE(a,b));`, `CREATE UNIQUE INDEX idx_mix4 ON t_mix4(a,b);`},
			expected: []QueryIssue{NewMissingPrimaryKeyWhenUniqueNotNullIssue("TABLE", "public.t_mix4", [][]string{{"public.t_mix4.a", "public.t_mix4.b"}}, ObjectUsageCategoryUnused)},
		},
		// ===== PARTITIONED TABLE WITH UNIQUE INDEX TESTS =====
		{
			name: "PKREC: Root partitioned table with UNIQUE INDEX including all partition columns",
			ddls: []string{
				`CREATE TABLE sales_ui (id int NOT NULL, region text NOT NULL, year int NOT NULL, amount numeric) PARTITION BY RANGE (year);`,
				`CREATE UNIQUE INDEX idx_sales_ui ON sales_ui(id, region, year);`,
				`CREATE TABLE sales_ui_2023 PARTITION OF sales_ui FOR VALUES FROM (2023) TO (2024) PARTITION BY LIST (region);`,
				`CREATE TABLE sales_ui_2023_us PARTITION OF sales_ui_2023 FOR VALUES IN ('US');`,
			},
			expected: []QueryIssue{NewMissingPrimaryKeyWhenUniqueNotNullIssue("TABLE", "public.sales_ui", [][]string{{"public.sales_ui.id", "public.sales_ui.region", "public.sales_ui.year"}}, ObjectUsageCategoryUnused)},
		},
		{
			name: "PKREC: Root partitioned table with UNIQUE INDEX missing partition columns - no recommendation",
			ddls: []string{
				`CREATE TABLE sales_ui2 (id int NOT NULL, region text NOT NULL, year int NOT NULL, amount numeric) PARTITION BY RANGE (year);`,
				`CREATE UNIQUE INDEX idx_sales_ui2 ON sales_ui2(id, year);`,
				`CREATE TABLE sales_ui2_2023 PARTITION OF sales_ui2 FOR VALUES FROM (2023) TO (2024) PARTITION BY LIST (region);`,
				`CREATE TABLE sales_ui2_2023_us PARTITION OF sales_ui2_2023 FOR VALUES IN ('US');`,
			},
			expected: nil,
		},
		{
			name: "PKREC: Expression-based UNIQUE INDEX should be excluded from PK recommendations",
			ddls: []string{
				`CREATE TABLE public.users (id integer NOT NULL, email text NOT NULL, name text NOT NULL);`,
				`CREATE UNIQUE INDEX idx_users_email_upper ON public.users ((UPPER(email)));`, // Expression-based unique index
				`CREATE UNIQUE INDEX idx_users_name_lower ON public.users ((LOWER(name)));`,   // Another expression-based unique index
			},
			expected: nil, // Should not get PK recommendation because expression-based indexes cannot be used as PKs
		},
		{
			name: "PKREC: Mixed column and expression UNIQUE INDEX should be excluded from PK recommendations",
			ddls: []string{
				`CREATE TABLE public.orders (id integer NOT NULL, customer_id integer NOT NULL, order_date date NOT NULL, status text NOT NULL);`,
				`CREATE UNIQUE INDEX idx_orders_mixed ON public.orders (id, (customer_id + 1000), order_date);`, // Mixed column and expression
			},
			expected: nil, // Should not get PK recommendation because mixed indexes cannot be used as PKs
		},
		{
			name: "PKREC: Pure column-based UNIQUE INDEX should be considered for PK recommendations",
			ddls: []string{
				`CREATE TABLE public.products (id integer NOT NULL, sku text NOT NULL, name text NOT NULL);`,
				`CREATE UNIQUE INDEX idx_products_sku ON public.products (sku);`,          // Pure column-based unique index
				`CREATE UNIQUE INDEX idx_products_id_name ON public.products (id, name);`, // Another pure column-based unique index
			},
			expected: []QueryIssue{
				NewMissingPrimaryKeyWhenUniqueNotNullIssue("TABLE", "public.products", [][]string{
					{"public.products.sku"},
					{"public.products.id", "public.products.name"},
				}, ObjectUsageCategoryUnused),
			},
		},
	}

	for _, tc := range cases {
		runPKRec(t, tc.name, tc.ddls, tc.expected)
	}
}

func TestRecommendedSqlMultipleIssues(t *testing.T) {
	// Register a test-only fix generator for STORAGE_PARAMETERS that removes
	// the WITH (...) clause. The other two generators (NULL_VALUE_INDEXES and
	// MOST_FREQUENT_VALUE_INDEXES) are real and already registered.
	sqlFixGenerators[STORAGE_PARAMETERS] = func(parseTree *pg_query.ParseResult, issue QueryIssue) (*pg_query.ParseResult, error) {
		indexNode, ok := queryparser.GetCreateIndexStmtNode(parseTree)
		if !ok {
			return parseTree, fmt.Errorf("not a CREATE INDEX statement")
		}
		indexNode.IndexStmt.Options = nil
		return parseTree, nil
	}
	defer delete(sqlFixGenerators, STORAGE_PARAMETERS)

	const (
		tableStmt = `CREATE TABLE public.test_combined (
			id SERIAL PRIMARY KEY,
			status TEXT
		);`
		indexStmt = `CREATE INDEX idx_combined ON public.test_combined (status) WITH (fillfactor = 70);`
	)

	detector := NewParserIssueDetector()
	err := detector.ParseAndProcessDDL(tableStmt)
	testutils.FatalIfError(t, err)
	err = detector.ParseAndProcessDDL(indexStmt)
	testutils.FatalIfError(t, err)
	detector.FinalizeTablesMetadata()

	// NullFraction=0.40 triggers NULL_VALUE_INDEXES (threshold 40%)
	// MostCommonFrequency=0.60 triggers MOST_FREQUENT_VALUE_INDEXES (threshold 60%)
	detector.SetColumnStatistics([]utils.ColumnStatistics{
		{
			DBType:              "postgresql",
			SchemaName:          "public",
			TableName:           "test_combined",
			ColumnName:          "status",
			NullFraction:        0.40,
			DistinctValues:      2,
			MostCommonFrequency: 0.60,
			MostCommonValue:     "active",
		},
	})

	issues, err := detector.GetDDLIssues(indexStmt, ybversion.V2024_2_3_1)
	testutils.FatalIfError(t, err)

	var storageIssue, nullIssue, freqIssue *QueryIssue
	for i := range issues {
		switch issues[i].Type {
		case STORAGE_PARAMETERS:
			storageIssue = &issues[i]
		case NULL_VALUE_INDEXES:
			nullIssue = &issues[i]
		case MOST_FREQUENT_VALUE_INDEXES:
			freqIssue = &issues[i]
		}
	}

	assert.NotNil(t, storageIssue, "expected STORAGE_PARAMETERS issue to be detected")
	assert.NotNil(t, nullIssue, "expected NULL_VALUE_INDEXES issue to be detected")
	assert.NotNil(t, freqIssue, "expected MOST_FREQUENT_VALUE_INDEXES issue to be detected")
	if storageIssue == nil || nullIssue == nil || freqIssue == nil {
		return
	}

	storageRecommended, ok1 := storageIssue.Details[RECOMMENDED_SQL].(string)
	nullRecommended, ok2 := nullIssue.Details[RECOMMENDED_SQL].(string)
	freqRecommended, ok3 := freqIssue.Details[RECOMMENDED_SQL].(string)
	assert.True(t, ok1, "STORAGE_PARAMETERS issue should have RecommendedSQL")
	assert.True(t, ok2, "NULL_VALUE_INDEXES issue should have RecommendedSQL")
	assert.True(t, ok3, "MOST_FREQUENT_VALUE_INDEXES issue should have RecommendedSQL")

	assert.Equal(t, storageRecommended, nullRecommended,
		"all three issues should share the same combined recommended SQL")
	assert.Equal(t, nullRecommended, freqRecommended,
		"all three issues should share the same combined recommended SQL")

	t.Logf("Recommended SQL: %s", freqRecommended)

	assert.Equal(t, "CREATE INDEX idx_combined ON public.test_combined USING btree (status) WHERE status <> 'active' AND status IS NOT NULL;", freqRecommended)
}

func TestGetSupportedVersions(t *testing.T) {
	gaMap := map[string]*ybversion.YBVersion{ybversion.SERIES_2025_2: ybversion.V2025_2_0_0}
	eaMap := map[string]*ybversion.YBVersion{ybversion.SERIES_2025_1: ybversion.V2025_1_0_0}
	tpMap := map[string]*ybversion.YBVersion{ybversion.SERIES_2024_2: ybversion.V2024_2_0_0}

	// All three tiers, deterministic (sorted) output. GA is untagged; TP/EA are tagged.
	assert.Equal(t,
		">=2024.2.0.0 (2024.2 series) (TP), >=2025.1.0.0 (2025.1 series) (EA), >=2025.2.0.0 (2025.2 series)",
		GetSupportedVersions(gaMap, eaMap, tpMap))

	// Only an EA entry.
	assert.Equal(t, ">=2025.1.0.0 (2025.1 series) (EA)", GetSupportedVersions(nil, eaMap, nil))

	// All empty -> empty string.
	assert.Equal(t, "", GetSupportedVersions(nil, nil, nil))
}

func TestBuildExperimentalMaturityAnnotation(t *testing.T) {
	// TP, with flags.
	assert.Equal(t,
		fmt.Sprintf("This feature is available as Tech Preview (TP) in the target version — %s, and not enabled by default. Enable with the flag(s): yb_enable_foo=true, yb_bar=64.", constants.TP_MATURITY_CAVEAT),
		buildExperimentalMaturityAnnotation(constants.MATURITY_TP, []string{"yb_enable_foo=true", "yb_bar=64"}))

	// EA, no flags -> no "Enable with" sentence.
	assert.Equal(t,
		fmt.Sprintf("This feature is available as Early Access (EA) in the target version — %s.", constants.EA_MATURITY_CAVEAT),
		buildExperimentalMaturityAnnotation(constants.MATURITY_EA, nil))

	// Non-experimental maturities produce no annotation.
	assert.Empty(t, buildExperimentalMaturityAnnotation(constants.MATURITY_GA, nil))
	assert.Empty(t, buildExperimentalMaturityAnnotation(constants.MATURITY_UNSUPPORTED, nil))
}

func TestBuildNativeResolutionRecommendation(t *testing.T) {
	flags := []string{"yb_enable_derived_saops=true", "yb_max_saop_merge_streams=64"}

	// Resolution is TP in the target version.
	assert.Equal(t,
		fmt.Sprintf("Consider using bucket-based indexes — available as Tech Preview (TP) in the target version — %s, and is not enabled by default. Enable with the flag(s): yb_enable_derived_saops=true, yb_max_saop_merge_streams=64.", constants.TP_MATURITY_CAVEAT),
		buildNativeResolutionRecommendation("bucket-based indexes", constants.MATURITY_TP, "", flags))

	// Resolution not in target yet, but available later (UNSUPPORTED maturity + supportedVersions).
	assert.Equal(t,
		"Consider using bucket-based indexes — available in >=2025.2.1.0 (2025.2 series) (TP). Enable with the flag(s): yb_enable_derived_saops=true, yb_max_saop_merge_streams=64.",
		buildNativeResolutionRecommendation("bucket-based indexes", constants.MATURITY_UNSUPPORTED, ">=2025.2.1.0 (2025.2 series) (TP)", flags))

	// No resolution name, or unsupported with no later versions -> empty.
	assert.Empty(t, buildNativeResolutionRecommendation("", constants.MATURITY_TP, "", flags))
	assert.Empty(t, buildNativeResolutionRecommendation("bucket-based indexes", constants.MATURITY_UNSUPPORTED, "", flags))
}

func TestCheckIssueSupportMaturityInTDBVersionFeature(t *testing.T) {
	// Unsupported feature that is Tech Preview in the 2025.2 target version, behind a flag.
	qi := QueryIssue{
		Issue: issue.Issue{
			Type:          "SOME_TP_FEATURE",
			Name:          "Some TP Feature",
			Description:   "Base description.",
			Impact:        constants.IMPACT_LEVEL_1,
			EnablingFlags: []string{"yb_enable_some_tp_feature=true"},
			MinimumVersionsFixedInTP: map[string]*ybversion.YBVersion{
				ybversion.SERIES_2025_2: ybversion.V2025_2_0_0,
			},
		},
		ObjectType: "TABLE",
		ObjectName: "public.t",
	}

	// TP-in-target -> experimental annotation (composed via the same helper).
	assert.Equal(t,
		buildExperimentalMaturityAnnotation(constants.MATURITY_TP, []string{"yb_enable_some_tp_feature=true"}),
		CheckIssueSupportMaturityInTDBVersion(qi, ybversion.V2025_2_0_0))

	// No target version -> nothing to add.
	assert.Empty(t, CheckIssueSupportMaturityInTDBVersion(qi, nil))
}

func TestCheckIssueSupportMaturityInTDBVersionPerf(t *testing.T) {
	// A performance optimization whose native resolution (bucket-based indexes) is TP in 2025.2.1;
	// the resolution name is seeded in InternalDetails.
	newQi := func() QueryIssue {
		return QueryIssue{
			Issue: issue.Issue{
				Type:        HOTSPOTS_ON_DATE_INDEX,
				Name:        "Hotspots with range sharded on date datatype index",
				Description: "Base perf description.",
				Impact:      constants.IMPACT_LEVEL_1,
				MinimumVersionsFixedInTP: map[string]*ybversion.YBVersion{
					ybversion.SERIES_2025_2: ybversion.V2025_2_1_0,
				},
				EnablingFlags: []string{"yb_enable_derived_saops=true", "yb_max_saop_merge_streams=64"},
			},
			ObjectType:      "INDEX",
			ObjectName:      "idx_x ON public.t",
			InternalDetails: map[string]interface{}{RECOMMENDED_RESOLUTION: "bucket-based indexes"},
		}
	}
	flags := []string{"yb_enable_derived_saops=true", "yb_max_saop_merge_streams=64"}
	supportedVersions := ">=2025.2.1.0 (2025.2 series) (TP)"

	// Resolution available (TP) in the target version: native-resolution recommendation.
	assert.Equal(t,
		buildNativeResolutionRecommendation("bucket-based indexes", constants.MATURITY_TP, supportedVersions, flags),
		CheckIssueSupportMaturityInTDBVersion(newQi(), ybversion.V2025_2_1_0))

	// Older target: resolution not in target yet, recommendation lists where it lands.
	assert.Equal(t,
		buildNativeResolutionRecommendation("bucket-based indexes", constants.MATURITY_UNSUPPORTED, supportedVersions, flags),
		CheckIssueSupportMaturityInTDBVersion(newQi(), ybversion.V2024_2_0_0))
}

// Every live-migration datatype issue that has an offline "unsupported datatype"
// counterpart. ShouldFilterOutIssue must drop the live caveat exactly when the
// offline issue survived target-version filtering (i.e. is present in the map).
// Keep in sync with the switch in ShouldFilterOutIssue — a pair added there
// without a case here (or vice versa) fails TestShouldFilterOutIssue.
var liveToOfflineDatatypePairs = map[string]string{
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_XML:            UNSUPPORTED_DATATYPE_XML,
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_LARGE_OBJECT:   UNSUPPORTED_DATATYPE_LARGE_OBJECT,
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_INT4MULTIRANGE: UNSUPPORTED_DATATYPE_INT4MULTIRANGE,
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_INT8MULTIRANGE: UNSUPPORTED_DATATYPE_INT8MULTIRANGE,
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_NUMMULTIRANGE:  UNSUPPORTED_DATATYPE_NUMMULTIRANGE,
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_TSMULTIRANGE:   UNSUPPORTED_DATATYPE_TSMULTIRANGE,
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_TSTZMULTIRANGE: UNSUPPORTED_DATATYPE_TSTZMULTIRANGE,
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_DATEMULTIRANGE: UNSUPPORTED_DATATYPE_DATEMULTIRANGE,
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_GEOMETRY:       UNSUPPORTED_DATATYPE_GEOMETRY,
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_GEOGRAPHY:      UNSUPPORTED_DATATYPE_GEOGRAPHY,
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_BOX2D:          UNSUPPORTED_DATATYPE_BOX2D,
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_BOX3D:          UNSUPPORTED_DATATYPE_BOX3D,
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_TOPOGEOMETRY:   UNSUPPORTED_DATATYPE_TOPOGEOMETRY,
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_RASTER:         UNSUPPORTED_DATATYPE_RASTER,
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_PG_LSN:         UNSUPPORTED_DATATYPE_PG_LSN,
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_TXID_SNAPSHOT:  UNSUPPORTED_DATATYPE_TXID_SNAPSHOT,
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_XID:            UNSUPPORTED_DATATYPE_XID,
	UNSUPPORTED_DATATYPE_LIVE_MIGRATION_XID8:           UNSUPPORTED_DATATYPE_XID8,
}

func issueOfType(issueType string) QueryIssue {
	return QueryIssue{Issue: issue.Issue{Type: issueType}}
}

func TestShouldFilterOutIssue(t *testing.T) {
	// Each pair: the live caveat is filtered iff its offline counterpart is present.
	for liveType, offlineType := range liveToOfflineDatatypePairs {
		t.Run(liveType, func(t *testing.T) {
			withOffline := map[string]bool{offlineType: true}
			assert.True(t, ShouldFilterOutIssue(issueOfType(liveType), withOffline),
				"live issue must be filtered when its offline counterpart is reported")

			assert.False(t, ShouldFilterOutIssue(issueOfType(liveType), map[string]bool{}),
				"live issue must be kept when the offline counterpart was version-filtered")

			// The offline issue itself must never be filtered.
			assert.False(t, ShouldFilterOutIssue(issueOfType(offlineType), withOffline))
		})
	}

	// A fully populated map of every offline type must not filter anything except
	// the paired live caveats.
	allOffline := make(map[string]bool)
	for _, offlineType := range liveToOfflineDatatypePairs {
		allOffline[offlineType] = true
	}

	// Live-migration-only datatypes (no offline counterpart) are never filtered.
	liveOnlyTypes := []string{
		UNSUPPORTED_DATATYPE_LIVE_MIGRATION_POINT,
		UNSUPPORTED_DATATYPE_LIVE_MIGRATION_LINE,
		UNSUPPORTED_DATATYPE_LIVE_MIGRATION_LSEG,
		UNSUPPORTED_DATATYPE_LIVE_MIGRATION_BOX,
		UNSUPPORTED_DATATYPE_LIVE_MIGRATION_PATH,
		UNSUPPORTED_DATATYPE_LIVE_MIGRATION_POLYGON,
		UNSUPPORTED_DATATYPE_LIVE_MIGRATION_CIRCLE,
		UNSUPPORTED_DATATYPE_LIVE_MIGRATION_VECTOR,
		UNSUPPORTED_DATATYPE_LIVE_MIGRATION_TIMETZ,
		UNSUPPORTED_DATATYPE_LIVE_MIGRATION_CID,
		UNSUPPORTED_DATATYPE_LIVE_MIGRATION_REFCURSOR,
		UNSUPPORTED_DATATYPE_LIVE_MIGRATION_RANGE,
	}
	for _, liveOnlyType := range liveOnlyTypes {
		assert.False(t, ShouldFilterOutIssue(issueOfType(liveOnlyType), allOffline),
			"live-only datatype %s must never be filtered", liveOnlyType)
	}

	// Non-datatype issues are never filtered.
	assert.False(t, ShouldFilterOutIssue(issueOfType(INHERITANCE), allOffline))

	// Pairing is per-type: an unrelated offline type must not filter a live caveat.
	assert.False(t, ShouldFilterOutIssue(issueOfType(UNSUPPORTED_DATATYPE_LIVE_MIGRATION_XML),
		map[string]bool{UNSUPPORTED_DATATYPE_GEOMETRY: true}))
}

func TestFinalizeIssues(t *testing.T) {
	offlineXML := issueOfType(UNSUPPORTED_DATATYPE_XML)
	liveXML := issueOfType(UNSUPPORTED_DATATYPE_LIVE_MIGRATION_XML)
	livePoint := issueOfType(UNSUPPORTED_DATATYPE_LIVE_MIGRATION_POINT)
	inheritance := issueOfType(INHERITANCE)

	// Offline xml survived version filtering: its live caveat is dropped,
	// everything else passes through in order.
	assert.Equal(t,
		[]QueryIssue{offlineXML, livePoint, inheritance},
		finalizeIssues([]QueryIssue{offlineXML, liveXML, livePoint, inheritance}))

	// Offline xml was version-filtered (target >= fixed-in): the live caveat stays.
	assert.Equal(t,
		[]QueryIssue{liveXML, livePoint},
		finalizeIssues([]QueryIssue{liveXML, livePoint}))

	// Dedupe is type-level: one surviving offline issue drops the live caveats of
	// all columns of that type in the statement.
	assert.Equal(t,
		[]QueryIssue{offlineXML},
		finalizeIssues([]QueryIssue{liveXML, offlineXML, liveXML}))

	// Empty input stays empty.
	assert.Empty(t, finalizeIssues(nil))
}

// End-to-end version gate through the public API: a version-gated datatype (xml,
// fixed-in 2026.1) is reported as the offline unsupported-datatype issue below the
// fixed-in version and only as the live-migration caveat from it.
func TestXMLDatatypeVersionGateThroughGetDDLIssues(t *testing.T) {
	stmt := `CREATE TABLE test_xml_gate(id int, data xml);`

	issues, err := NewParserIssueDetector().GetDDLIssues(stmt, ybversion.V2025_2_0_0)
	assert.NoError(t, err)
	assert.Equal(t, 1, len(issues))
	assert.True(t, cmp.Equal(NewXMLDatatypeIssue("TABLE", "test_xml_gate", stmt, "XML", "data"), issues[0]),
		"expected offline xml datatype issue below 2026.1, got: %v", issues[0])

	issues, err = NewParserIssueDetector().GetDDLIssues(stmt, ybversion.V2026_1_0_0)
	assert.NoError(t, err)
	assert.Equal(t, 1, len(issues))
	assert.True(t, cmp.Equal(NewXMLLiveMigrationDatatypeIssue("TABLE", "test_xml_gate", stmt, "XML", "data"), issues[0]),
		"expected live-migration xml caveat from 2026.1, got: %v", issues[0])
}

// xid and xid8 have an offline unsupported-datatype issue that hides their live
// caveat, while cid is unsupported only for live migration. The cidr column guards
// that datatype matching is exact: "cid" must not match "cidr".
func TestTransactionIDDatatypesThroughGetDDLIssues(t *testing.T) {
	testCases := []struct {
		name     string
		stmt     string
		expected func(stmt string) []QueryIssue
	}{
		{
			name: "xid reports only the offline issue",
			stmt: `CREATE TABLE xid_table (id int PRIMARY KEY, txn xid);`,
			expected: func(stmt string) []QueryIssue {
				return []QueryIssue{NewXIDDatatypeIssue("TABLE", "xid_table", stmt, "xid", "txn")}
			},
		},
		{
			name: "xid8 reports only the offline issue",
			stmt: `CREATE TABLE xid8_table (id int PRIMARY KEY, txn xid8);`,
			expected: func(stmt string) []QueryIssue {
				return []QueryIssue{NewXID8DatatypeIssue("TABLE", "xid8_table", stmt, "xid8", "txn")}
			},
		},
		{
			name: "cid reports only the live-migration issue",
			stmt: `CREATE TABLE cid_table (id int PRIMARY KEY, cmd cid);`,
			expected: func(stmt string) []QueryIssue {
				return []QueryIssue{NewCIDLiveMigrationDatatypeIssue("TABLE", "cid_table", stmt, "cid", "cmd")}
			},
		},
		{
			name: "cidr is not reported",
			stmt: `CREATE TABLE cidr_table (id int PRIMARY KEY, net cidr);`,
			expected: func(stmt string) []QueryIssue {
				return []QueryIssue{}
			},
		},
		{
			name: "all three in one table, in column order",
			stmt: `CREATE TABLE txn_ids_table (id int PRIMARY KEY, a xid, b xid8, c cid);`,
			expected: func(stmt string) []QueryIssue {
				return []QueryIssue{
					NewXIDDatatypeIssue("TABLE", "txn_ids_table", stmt, "xid", "a"),
					NewXID8DatatypeIssue("TABLE", "txn_ids_table", stmt, "xid8", "b"),
					NewCIDLiveMigrationDatatypeIssue("TABLE", "txn_ids_table", stmt, "cid", "c"),
				}
			},
		},
		{
			name: "foreign table reports the offline xid8 issue",
			stmt: `CREATE FOREIGN TABLE xid8_foreign (id int, txn xid8) SERVER remote_server OPTIONS (table_name 'xid8_remote');`,
			expected: func(stmt string) []QueryIssue {
				return []QueryIssue{
					NewForeignTableIssue("FOREIGN TABLE", "xid8_foreign", stmt, "remote_server"),
					NewXID8DatatypeIssue("FOREIGN TABLE", "xid8_foreign", stmt, "xid8", "txn"),
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			issues, err := NewParserIssueDetector().GetDDLIssues(tc.stmt, ybversion.LatestStable)
			assert.NoError(t, err)
			expected := tc.expected(tc.stmt)
			assert.True(t, cmp.Equal(expected, issues), "issues mismatch (-expected +actual):\n%s", cmp.Diff(expected, issues))
		})
	}
}

// refcursor has no offline unsupported-datatype issue, so only the live-migration
// issue is reported, whether or not the type is schema-qualified.
func TestRefcursorDatatypeThroughGetDDLIssues(t *testing.T) {
	testCases := []struct {
		name string
		stmt string
		obj  string
	}{
		{"unqualified", `CREATE TABLE refcursor_table (id int PRIMARY KEY, cur refcursor);`, "refcursor_table"},
		{"pg_catalog qualified", `CREATE TABLE refcursor_qualified_table (id int PRIMARY KEY, cur pg_catalog.refcursor);`, "refcursor_qualified_table"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			issues, err := NewParserIssueDetector().GetDDLIssues(tc.stmt, ybversion.LatestStable)
			assert.NoError(t, err)
			expected := []QueryIssue{NewRefCursorUnsupportedLiveMigrationDatatypeIssue("TABLE", tc.obj, tc.stmt, "refcursor", "cur")}
			assert.True(t, cmp.Equal(expected, issues), "issues mismatch (-expected +actual):\n%s", cmp.Diff(expected, issues))
		})
	}

	assert.Contains(t, UnsupportedDatatypesInLiveMigrationIssues, UNSUPPORTED_DATATYPE_LIVE_MIGRATION_REFCURSOR)
}

func TestTransactionIDDatatypesAreLiveMigrationIssues(t *testing.T) {
	for _, issueType := range []string{
		UNSUPPORTED_DATATYPE_LIVE_MIGRATION_XID,
		UNSUPPORTED_DATATYPE_LIVE_MIGRATION_XID8,
		UNSUPPORTED_DATATYPE_LIVE_MIGRATION_CID,
	} {
		assert.Contains(t, UnsupportedDatatypesInLiveMigrationIssues, issueType)
	}
}

// A column is checked against the unsupported datatype lists using every type it is built from,
// so it is reported the same way as a column of the unsupported type: through stacked domains,
// a domain over an array, an array of a domain, and composite fields at any depth. An unqualified
// name is matched as written. A domain over a supported type, or a composite whose fields are all
// supported, is not reported.
func TestDomainOverUnsupportedDatatypeThroughGetDDLIssues(t *testing.T) {
	domainDDLs := []string{
		`CREATE TYPE public.address AS (street text, city text);`,
		`CREATE TYPE public."Geo" AS (label text, lsn pg_lsn);`,
		`CREATE TYPE public.wrapper AS (name text, inner_geo public."Geo");`,
		`CREATE DOMAIN public.xid8_dom AS xid8;`,
		`CREATE DOMAIN public.lsn_dom AS pg_lsn;`,
		`CREATE DOMAIN public."LsnDomNested" AS public.lsn_dom NOT NULL;`,
		`CREATE DOMAIN public.cid_dom AS cid;`,
		`CREATE DOMAIN public.xid8_arr_dom AS xid8[];`,
		`CREATE DOMAIN public.address_dom AS public.address;`,
		`CREATE DOMAIN public.email_dom AS text CHECK (VALUE LIKE '%@%');`,
		`CREATE TYPE public.point AS (x int, y int);`,
		`CREATE DOMAIN public.xml AS text;`,
		`CREATE TYPE public.lo AS ENUM ('a', 'b');`,
		`CREATE TYPE public.audit AS (doc xml, last_seen pg_lsn, txn xid, raw_doc pg_catalog.xml);`,
		`CREATE TYPE public.contact AS (home public.address, note text);`,
		`CREATE TYPE public.float_range AS RANGE (subtype = float8);`,
		`CREATE TYPE "Sch"."Span" AS RANGE (subtype = int4, multirange_type_name = "Sch"."SpanSet");`,
		`CREATE DOMAIN public.tsrange_dom AS tsrange;`,
		`CREATE TYPE public.booking AS (room int, during tsrange);`,
	}
	newDetector := func(t *testing.T) *ParserIssueDetector {
		detector := NewParserIssueDetector()
		for _, ddl := range domainDDLs {
			assert.NoError(t, detector.ParseAndProcessDDL(ddl))
		}
		return detector
	}

	testCases := []struct {
		name     string
		stmt     string
		expected func(stmt string) []QueryIssue
	}{
		{
			name: "domain over xid8",
			stmt: `CREATE TABLE public.dom_xid8 (id int PRIMARY KEY, txn public.xid8_dom);`,
			expected: func(stmt string) []QueryIssue {
				return []QueryIssue{NewXID8DatatypeIssue("TABLE", "public.dom_xid8", stmt, "xid8", "txn")}
			},
		},
		{
			name: "case-sensitive domain stacked on a domain over pg_lsn",
			stmt: `CREATE TABLE public.dom_lsn (id int PRIMARY KEY, "LsnCol" public."LsnDomNested");`,
			expected: func(stmt string) []QueryIssue {
				return []QueryIssue{NewPgLsnDatatypeIssue("TABLE", "public.dom_lsn", stmt, "pg_lsn", "LsnCol")}
			},
		},
		{
			name: "domain over cid reports the live-migration issue",
			stmt: `CREATE TABLE public.dom_cid (id int PRIMARY KEY, cmd public.cid_dom);`,
			expected: func(stmt string) []QueryIssue {
				return []QueryIssue{NewCIDLiveMigrationDatatypeIssue("TABLE", "public.dom_cid", stmt, "cid", "cmd")}
			},
		},
		{
			name: "domain over an array and an array of a domain",
			stmt: `CREATE TABLE public.dom_arrays (id int PRIMARY KEY, a public.xid8_arr_dom, b public.xid8_dom[]);`,
			expected: func(stmt string) []QueryIssue {
				return []QueryIssue{
					NewXID8DatatypeIssue("TABLE", "public.dom_arrays", stmt, "xid8", "a"),
					NewXID8DatatypeIssue("TABLE", "public.dom_arrays", stmt, "xid8", "b"),
				}
			},
		},
		{
			name: "unqualified names are built-ins even when the table's schema defines types of those names",
			stmt: `CREATE TABLE public.builtins_shadowed (id int PRIMARY KEY, p point, x xml, l lo, txn xid8_dom);`,
			expected: func(stmt string) []QueryIssue {
				return []QueryIssue{
					NewPointDatatypeIssue("TABLE", "public.builtins_shadowed", stmt, "point", "p"),
					NewXMLLiveMigrationDatatypeIssue("TABLE", "public.builtins_shadowed", stmt, "xml", "x"),
					NewLODatatypeIssue("TABLE", "public.builtins_shadowed", stmt, "LARGE OBJECT", "l"),
				}
			},
		},
		{
			name: "domain over a composite of supported fields is not reported",
			stmt: `CREATE TABLE public.dom_composite (id int PRIMARY KEY, addr public.address_dom);`,
			expected: func(stmt string) []QueryIssue {
				return []QueryIssue{}
			},
		},
		{
			name: "composite with an unsupported field, an array of it, and a composite nesting it",
			stmt: `CREATE TABLE public.comp_fields (id int PRIMARY KEY, geo public."Geo", geos public."Geo"[], wrapped public.wrapper);`,
			expected: func(stmt string) []QueryIssue {
				return []QueryIssue{
					NewPgLsnDatatypeIssue("TABLE", "public.comp_fields", stmt, "pg_lsn", "geo"),
					NewPgLsnDatatypeIssue("TABLE", "public.comp_fields", stmt, "pg_lsn", "geos"),
					NewPgLsnDatatypeIssue("TABLE", "public.comp_fields", stmt, "pg_lsn", "wrapped"),
				}
			},
		},
		{
			name: "column built from several unsupported types reports each of them once",
			stmt: `CREATE TABLE public.orders (id int PRIMARY KEY, ship_to public.audit);`,
			expected: func(stmt string) []QueryIssue {
				return []QueryIssue{
					NewPgLsnDatatypeIssue("TABLE", "public.orders", stmt, "pg_lsn", "ship_to"),
					NewXIDDatatypeIssue("TABLE", "public.orders", stmt, "xid", "ship_to"),
					NewXMLLiveMigrationDatatypeIssue("TABLE", "public.orders", stmt, "xml", "ship_to"),
				}
			},
		},
		{
			name: "composite nesting a composite of supported fields is not reported",
			stmt: `CREATE TABLE public.contacts (id int PRIMARY KEY, c public.contact);`,
			expected: func(stmt string) []QueryIssue {
				return []QueryIssue{}
			},
		},
		{
			name: "case-sensitive typed table takes its columns from the composite's fields",
			stmt: `CREATE TABLE "Sales"."Typed" OF public."Geo" (label WITH OPTIONS NOT NULL);`,
			expected: func(stmt string) []QueryIssue {
				return []QueryIssue{
					NewPgLsnDatatypeIssue("TABLE", "Sales.Typed", stmt, "pg_lsn", "lsn"),
				}
			},
		},
		{
			name: "typed table of a composite nesting a composite",
			stmt: `CREATE TABLE public.typed_wrapper OF public.wrapper;`,
			expected: func(stmt string) []QueryIssue {
				return []QueryIssue{
					NewPgLsnDatatypeIssue("TABLE", "public.typed_wrapper", stmt, "pg_lsn", "inner_geo"),
				}
			},
		},
		{
			name: "typed table of a type not in the exported schema",
			stmt: `CREATE TABLE public.typed_unknown OF other.missing;`,
			expected: func(stmt string) []QueryIssue {
				return []QueryIssue{}
			},
		},
		{
			name: "composite of supported fields, and an array of it, are not reported",
			stmt: `CREATE TABLE public.comp_supported (id int PRIMARY KEY, addr public.address, addrs public.address[]);`,
			expected: func(stmt string) []QueryIssue {
				return []QueryIssue{}
			},
		},
		{
			name: "domain over a supported type is not reported",
			stmt: `CREATE TABLE public.dom_supported (id int PRIMARY KEY, email public.email_dom, emails public.email_dom[]);`,
			expected: func(stmt string) []QueryIssue {
				return []QueryIssue{}
			},
		},
		{
			name: "user-defined types named like unsupported datatypes are judged by what they are built from",
			stmt: `CREATE TABLE public.udt_named_like_builtin (id int PRIMARY KEY, p public.point, x public.xml, l public.lo);`,
			expected: func(stmt string) []QueryIssue {
				return []QueryIssue{}
			},
		},
		{
			name: "built-in and user-defined range and multirange types are live-migration issues",
			stmt: `CREATE TABLE public.ranges (id int PRIMARY KEY, during tsrange, days daterange[], tdom public.tsrange_dom, b public.booking, fr public.float_range, frm public.float_multirange, "Spans" "Sch"."Span", "SpanSets" "Sch"."SpanSet"[]);`,
			expected: func(stmt string) []QueryIssue {
				return []QueryIssue{
					NewRangeLiveMigrationDatatypeIssue("TABLE", "public.ranges", stmt, "tsrange", "during"),
					NewRangeLiveMigrationDatatypeIssue("TABLE", "public.ranges", stmt, "daterange", "days"),
					NewRangeLiveMigrationDatatypeIssue("TABLE", "public.ranges", stmt, "tsrange", "tdom"),
					NewRangeLiveMigrationDatatypeIssue("TABLE", "public.ranges", stmt, "tsrange", "b"),
					NewRangeLiveMigrationDatatypeIssue("TABLE", "public.ranges", stmt, "public.float_range", "fr"),
					NewRangeLiveMigrationDatatypeIssue("TABLE", "public.ranges", stmt, "public.float_multirange", "frm"),
					NewRangeLiveMigrationDatatypeIssue("TABLE", "public.ranges", stmt, "Sch.Span", "Spans"),
					NewRangeLiveMigrationDatatypeIssue("TABLE", "public.ranges", stmt, "Sch.SpanSet", "SpanSets"),
				}
			},
		},
		{
			name: "foreign table with a domain over xid8",
			stmt: `CREATE FOREIGN TABLE public.dom_foreign (id int, txn public.xid8_dom) SERVER remote_server OPTIONS (table_name 'remote');`,
			expected: func(stmt string) []QueryIssue {
				return []QueryIssue{
					NewForeignTableIssue("FOREIGN TABLE", "public.dom_foreign", stmt, "remote_server"),
					NewXID8DatatypeIssue("FOREIGN TABLE", "public.dom_foreign", stmt, "xid8", "txn"),
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			issues, err := newDetector(t).GetDDLIssues(tc.stmt, ybversion.LatestStable)
			assert.NoError(t, err)
			expected := tc.expected(tc.stmt)
			assert.True(t, cmp.Equal(expected, issues), "issues mismatch (-expected +actual):\n%s", cmp.Diff(expected, issues))
		})
	}
}

// A column's datatype issue is reported on every table whose DDL declares the column. pg_dump
// declares a partition's columns and attaches it with ALTER TABLE ... ATTACH PARTITION, so each
// dumped partition is reported along with its root.
func TestDatatypeIssuesInPartitionAndInheritanceHierarchy(t *testing.T) {
	const (
		ordersRoot        = `CREATE TABLE sales."Orders" (id int, "Region" text, "Lsn" types.lsn_dom, addr types.address, "During" types.period, PRIMARY KEY (id, "Region")) PARTITION BY LIST ("Region");`
		ordersMid         = `CREATE TABLE sales."Orders_EU" PARTITION OF sales."Orders" FOR VALUES IN ('EU') PARTITION BY HASH (id);`
		ordersLeaf        = `CREATE TABLE sales."Orders_EU_0" PARTITION OF sales."Orders_EU" FOR VALUES WITH (MODULUS 2, REMAINDER 0);`
		ordersDumpedLeaf  = `CREATE TABLE sales."Orders_US" (id int, "Region" text, "Lsn" types.lsn_dom, addr types.address, "During" types.period);`
		ordersAttachLeaf  = `ALTER TABLE ONLY sales."Orders" ATTACH PARTITION sales."Orders_US" FOR VALUES IN ('US');`
		eventsParent      = `CREATE TABLE sales.events (id int, "Lsn" types.lsn_dom);`
		eventsChild       = `CREATE TABLE sales.events_2024 () INHERITS (sales.events);`
		eventsChildOwnCol = `CREATE TABLE sales.events_2025 (extra types.lsn_dom) INHERITS (sales.events);`
	)
	detector := NewParserIssueDetector()
	for _, ddl := range []string{
		`CREATE DOMAIN types.lsn_dom AS pg_lsn;`,
		`CREATE TYPE types.address AS (street text, zip int, lsn pg_lsn);`,
		ordersRoot, ordersMid, ordersLeaf, ordersDumpedLeaf, ordersAttachLeaf, eventsParent, eventsChild, eventsChildOwnCol,
		`CREATE TYPE types.period AS RANGE (subtype = date);`,
	} {
		require.NoError(t, detector.ParseAndProcessDDL(ddl))
	}
	detector.FinalizeTablesMetadata()

	testCases := []struct {
		name     string
		stmt     string
		expected []QueryIssue
	}{
		{"case-sensitive partitioned root", ordersRoot, []QueryIssue{
			NewPgLsnDatatypeIssue("TABLE", "sales.Orders", ordersRoot, "pg_lsn", "Lsn"),
			NewPgLsnDatatypeIssue("TABLE", "sales.Orders", ordersRoot, "pg_lsn", "addr"),
			NewRangeLiveMigrationDatatypeIssue("TABLE", "sales.Orders", ordersRoot, "types.period", "During"),
		}},
		{"intermediate partition", ordersMid, nil},
		{"leaf partition", ordersLeaf, nil},
		{"leaf partition as pg_dump writes it", ordersDumpedLeaf, []QueryIssue{
			NewPgLsnDatatypeIssue("TABLE", "sales.Orders_US", ordersDumpedLeaf, "pg_lsn", "Lsn"),
			NewPgLsnDatatypeIssue("TABLE", "sales.Orders_US", ordersDumpedLeaf, "pg_lsn", "addr"),
			NewRangeLiveMigrationDatatypeIssue("TABLE", "sales.Orders_US", ordersDumpedLeaf, "types.period", "During"),
		}},
		{"attaching a partition", ordersAttachLeaf, nil},
		{"inheritance parent", eventsParent, []QueryIssue{
			NewPgLsnDatatypeIssue("TABLE", "sales.events", eventsParent, "pg_lsn", "Lsn"),
		}},
		{"inheritance child without columns of its own", eventsChild, nil},
		{"inheritance child reports only its own column", eventsChildOwnCol, []QueryIssue{
			NewPgLsnDatatypeIssue("TABLE", "sales.events_2025", eventsChildOwnCol, "pg_lsn", "extra"),
		}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			issues, err := detector.GetDDLIssues(tc.stmt, ybversion.LatestStable)
			require.NoError(t, err)
			datatypeIssues := lo.Filter(issues, func(issue QueryIssue, _ int) bool {
				return strings.HasPrefix(issue.Type, "UNSUPPORTED_DATATYPE")
			})
			assert.True(t, cmp.Equal(tc.expected, datatypeIssues, cmpopts.EquateEmpty()),
				"issues mismatch (-expected +actual):\n%s", cmp.Diff(tc.expected, datatypeIssues, cmpopts.EquateEmpty()))
		})
	}
}

func TestUserTypeNamedLikeDerivedMultirange(t *testing.T) {
	const (
		rangeType     = `CREATE TYPE public.float_range AS RANGE (subtype = float8);`
		compositeType = `CREATE TYPE public.float_multirange AS (doc xml, n int);`
		table         = `CREATE TABLE public.readings (id int, m public.float_multirange);`
	)
	for _, tc := range []struct {
		name string
		ddls []string
	}{
		{"composite before the range", []string{compositeType, rangeType, table}},
		{"composite after the range", []string{rangeType, compositeType, table}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			detector := NewParserIssueDetector()
			for _, ddl := range tc.ddls {
				require.NoError(t, detector.ParseAndProcessDDL(ddl))
			}
			detector.FinalizeTablesMetadata()
			issues, err := detector.GetDDLIssues(table, ybversion.LatestStable)
			require.NoError(t, err)
			datatypeIssues := lo.Filter(issues, func(issue QueryIssue, _ int) bool {
				return strings.HasPrefix(issue.Type, "UNSUPPORTED_DATATYPE")
			})
			expected := []QueryIssue{NewXMLLiveMigrationDatatypeIssue("TABLE", "public.readings", table, "xml", "m")}
			assert.True(t, cmp.Equal(expected, datatypeIssues, cmpopts.EquateEmpty()),
				"issues mismatch (-expected +actual):\n%s", cmp.Diff(expected, datatypeIssues, cmpopts.EquateEmpty()))
		})
	}
}

func TestIndexOnUserDefinedTypes(t *testing.T) {
	const (
		readings         = `CREATE TABLE public.readings (id int, bounds public.float8_range, "Spans" "Sch"."SpanSet", addr public.address, mood public.mood, "Bounds_Dom" public.range_dom, addr_dom public.address_dom, mood_dom public.mood_dom, CONSTRAINT readings_pk PRIMARY KEY (id, bounds));`
		rangeIdx         = `CREATE INDEX idx_bounds ON public.readings (bounds);`
		rangeDomainIdx   = `CREATE INDEX idx_bounds_dom ON public.readings ("Bounds_Dom");`
		compositeDomIdx  = `CREATE INDEX idx_addr_dom ON public.readings (addr_dom);`
		enumDomainIdx    = `CREATE INDEX idx_mood_dom ON public.readings (mood_dom);`
		domainCastIdx    = `CREATE INDEX idx_dom_cast ON public.readings ((id::text::public.range_dom));`
		multirangeIdx    = `CREATE INDEX idx_spans ON public.readings ("Spans");`
		compositeIdx     = `CREATE INDEX idx_addr ON public.readings (addr);`
		enumIdx          = `CREATE INDEX idx_mood ON public.readings (mood);`
		rangeCastExprIdx = `CREATE INDEX idx_cast ON public.readings ((id::text::public.float8_range));`
	)
	detector := NewParserIssueDetector()
	for _, ddl := range []string{
		`CREATE TYPE public.float8_range AS RANGE (subtype = float8, subtype_diff = float8mi);`,
		`CREATE TYPE "Sch"."Span" AS RANGE (subtype = int4, multirange_type_name = "Sch"."SpanSet");`,
		`CREATE TYPE public.address AS (street text, zip int);`,
		`CREATE TYPE public.mood AS ENUM ('happy', 'sad');`,
		`CREATE DOMAIN public.range_base_dom AS public.float8_range;`,
		`CREATE DOMAIN public.range_dom AS public.range_base_dom;`,
		`CREATE DOMAIN public.address_dom AS public.address;`,
		`CREATE DOMAIN public.mood_dom AS public.mood;`,
		readings,
	} {
		require.NoError(t, detector.ParseAndProcessDDL(ddl))
	}
	detector.FinalizeTablesMetadata()

	testCases := []struct {
		name     string
		stmt     string
		expected []QueryIssue
	}{
		{"primary key on a user-defined range", readings, []QueryIssue{
			NewPrimaryOrUniqueConstraintOnUserDefinedTypeIssue("TABLE", "public.readings", readings, "user_defined_type", "readings_pk"),
		}},
		{"index on a user-defined range", rangeIdx, []QueryIssue{
			NewIndexOnUserDefinedTypeIssue("INDEX", "idx_bounds ON public.readings", rangeIdx),
		}},
		{"index on a case-sensitive multirange", multirangeIdx, []QueryIssue{
			NewIndexOnUserDefinedTypeIssue("INDEX", "idx_spans ON public.readings", multirangeIdx),
		}},
		{"index on a composite", compositeIdx, []QueryIssue{
			NewIndexOnUserDefinedTypeIssue("INDEX", "idx_addr ON public.readings", compositeIdx),
		}},
		{"index on an enum", enumIdx, nil},
		{"expression index cast to a user-defined range", rangeCastExprIdx, []QueryIssue{
			NewIndexOnUserDefinedTypeIssue("INDEX", "idx_cast ON public.readings", rangeCastExprIdx),
		}},
		{"index on a case-sensitive domain over a domain over a range", rangeDomainIdx, []QueryIssue{
			NewIndexOnUserDefinedTypeIssue("INDEX", "idx_bounds_dom ON public.readings", rangeDomainIdx),
		}},
		{"index on a domain over a composite", compositeDomIdx, []QueryIssue{
			NewIndexOnUserDefinedTypeIssue("INDEX", "idx_addr_dom ON public.readings", compositeDomIdx),
		}},
		{"index on a domain over an enum", enumDomainIdx, nil},
		{"expression index cast to a domain over a range", domainCastIdx, []QueryIssue{
			NewIndexOnUserDefinedTypeIssue("INDEX", "idx_dom_cast ON public.readings", domainCastIdx),
		}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			issues, err := detector.GetDDLIssues(tc.stmt, ybversion.LatestStable)
			require.NoError(t, err)
			udtIssues := lo.Filter(issues, func(issue QueryIssue, _ int) bool {
				return issue.Type == INDEX_ON_USER_DEFINED_DATATYPE || issue.Type == PK_UK_ON_USER_DEFINED_DATATYPE
			})
			assert.True(t, cmp.Equal(tc.expected, udtIssues, cmpopts.EquateEmpty()),
				"issues mismatch (-expected +actual):\n%s", cmp.Diff(tc.expected, udtIssues, cmpopts.EquateEmpty()))
		})
	}
}

func TestForeignKeyDatatypeMismatchOnColumnsUnsupportedForIndex(t *testing.T) {
	const (
		parent = `CREATE TABLE public.p (id int PRIMARY KEY, doc jsonb UNIQUE, label text UNIQUE, addr public.address UNIQUE, ids int[] UNIQUE, "Doc_Dom" public.jsonb_dom UNIQUE);`
		child  = `CREATE TABLE public.c (id int, doc public.jsonb_dom REFERENCES public.p (doc), label public.text_dom REFERENCES public.p (label), addr public.address2 REFERENCES public.p (addr), ids bigint[] REFERENCES public.p (ids), same_ids int[] REFERENCES public.p (ids), raw_doc jsonb REFERENCES public.p ("Doc_Dom"));`
	)
	detector := NewParserIssueDetector()
	for _, ddl := range []string{
		`CREATE DOMAIN public.jsonb_dom AS jsonb;`,
		`CREATE DOMAIN public.text_dom AS text;`,
		`CREATE TYPE public.address AS (street text);`,
		`CREATE TYPE public.address2 AS (zip int);`,
		parent,
		child,
	} {
		require.NoError(t, detector.ParseAndProcessDDL(ddl))
	}
	detector.FinalizeTablesMetadata()

	issues, err := detector.GetDDLIssues(child, ybversion.LatestStable)
	require.NoError(t, err)
	mismatchIssues := lo.Filter(issues, func(issue QueryIssue, _ int) bool {
		return issue.Type == FOREIGN_KEY_DATATYPE_MISMATCH
	})
	expected := []QueryIssue{
		NewForeignKeyDatatypeMismatchIssue("TABLE", "public.c", child, "public.c.doc", "public.p.doc", "jsonb_dom", "jsonb", ObjectUsageCategoryUnused),
		NewForeignKeyDatatypeMismatchIssue("TABLE", "public.c", child, "public.c.label", "public.p.label", "text_dom", "text", ObjectUsageCategoryUnused),
		NewForeignKeyDatatypeMismatchIssue("TABLE", "public.c", child, "public.c.addr", "public.p.addr", "address2", "address", ObjectUsageCategoryUnused),
		NewForeignKeyDatatypeMismatchIssue("TABLE", "public.c", child, "public.c.ids", "public.p.ids", "bigint[]", "integer[]", ObjectUsageCategoryUnused),
		NewForeignKeyDatatypeMismatchIssue("TABLE", "public.c", child, "public.c.raw_doc", "public.p.Doc_Dom", "jsonb", "jsonb_dom", ObjectUsageCategoryUnused),
	}
	assert.ElementsMatch(t, expected, mismatchIssues)
}

func TestMostFrequentValueIndexColumnType(t *testing.T) {
	const table = `CREATE TABLE public.t (id int PRIMARY KEY, doc public.jsonb_dom, ids int[], n int);`
	detector := NewParserIssueDetector()
	for _, ddl := range []string{`CREATE DOMAIN public.jsonb_dom AS jsonb;`, table} {
		require.NoError(t, detector.ParseAndProcessDDL(ddl))
	}
	detector.FinalizeTablesMetadata()
	stat := func(column, value string) utils.ColumnStatistics {
		return utils.ColumnStatistics{DBType: "postgresql", SchemaName: "public", TableName: "t", ColumnName: column,
			DistinctValues: 2, MostCommonFrequency: 0.70, MostCommonValue: value}
	}
	detector.SetColumnStatistics([]utils.ColumnStatistics{stat("doc", `{"a": 1}`), stat("ids", "{1,2}"), stat("n", "7")})

	testCases := []struct {
		name               string
		stmt               string
		expectedColumnType string
	}{
		{"domain over a type unsupported for index keeps the domain", `CREATE INDEX idx_doc ON public.t (doc);`, "jsonb_dom"},
		{"array is not typed by its element", `CREATE INDEX idx_ids ON public.t (ids);`, ""},
		{"built-in", `CREATE INDEX idx_n ON public.t (n);`, "int4"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			issues, err := detector.GetDDLIssues(tc.stmt, ybversion.LatestStable)
			require.NoError(t, err)
			freqIssues := lo.Filter(issues, func(issue QueryIssue, _ int) bool {
				return issue.Type == MOST_FREQUENT_VALUE_INDEXES
			})
			require.Len(t, freqIssues, 1)
			assert.Equal(t, tc.expectedColumnType, freqIssues[0].InternalDetails[COLUMN_TYPE])
		})
	}
}

func TestIndexOnDomainOverUnsupportedIndexDatatype(t *testing.T) {
	const (
		spans          = `CREATE TABLE public.spans (id int PRIMARY KEY, span public.i4r_dom, "Span_Nested" public.i4r_dom_nested, doc public.jsonb_dom, label public.text_dom, CONSTRAINT spans_uk UNIQUE (span));`
		domainIdx      = `CREATE INDEX idx_span ON public.spans (span);`
		nestedIdx      = `CREATE INDEX idx_span_nested ON public.spans ("Span_Nested");`
		jsonbDomainIdx = `CREATE INDEX idx_doc ON public.spans (doc);`
		textDomainIdx  = `CREATE INDEX idx_label ON public.spans (label);`
		domainCastIdx  = `CREATE INDEX idx_doc_cast ON public.spans ((label::public.jsonb_dom));`
	)
	detector := NewParserIssueDetector()
	for _, ddl := range []string{
		`CREATE DOMAIN public.i4r_dom AS int4range;`,
		`CREATE DOMAIN public.i4r_dom_nested AS public.i4r_dom;`,
		`CREATE DOMAIN public.jsonb_dom AS jsonb;`,
		`CREATE DOMAIN public.text_dom AS text;`,
		spans,
	} {
		require.NoError(t, detector.ParseAndProcessDDL(ddl))
	}
	detector.FinalizeTablesMetadata()

	testCases := []struct {
		name     string
		stmt     string
		expected []QueryIssue
	}{
		{"unique constraint on a domain over int4range", spans, []QueryIssue{
			NewPrimaryOrUniqueConstraintOnInt4rangeDatatypeIssue("TABLE", "public.spans", spans, "int4range", "spans_uk"),
		}},
		{"index on a domain over int4range", domainIdx, []QueryIssue{
			NewIndexOnInt4rangeDatatypeIssue("INDEX", "idx_span ON public.spans", domainIdx),
		}},
		{"index on a case-sensitive domain over a domain over int4range", nestedIdx, []QueryIssue{
			NewIndexOnInt4rangeDatatypeIssue("INDEX", "idx_span_nested ON public.spans", nestedIdx),
		}},
		{"index on a domain over jsonb", jsonbDomainIdx, []QueryIssue{
			NewIndexOnJsonbDatatypeIssue("INDEX", "idx_doc ON public.spans", jsonbDomainIdx),
		}},
		{"index on a domain over text", textDomainIdx, nil},
		{"expression index cast to a domain over jsonb", domainCastIdx, []QueryIssue{
			NewIndexOnJsonbDatatypeIssue("INDEX", "idx_doc_cast ON public.spans", domainCastIdx),
		}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			issues, err := detector.GetDDLIssues(tc.stmt, ybversion.LatestStable)
			require.NoError(t, err)
			indexIssues := lo.Filter(issues, func(issue QueryIssue, _ int) bool {
				return strings.HasPrefix(issue.Type, "INDEX_ON_") || strings.HasPrefix(issue.Type, "PK_UK_ON_")
			})
			assert.True(t, cmp.Equal(tc.expected, indexIssues, cmpopts.EquateEmpty()),
				"issues mismatch (-expected +actual):\n%s", cmp.Diff(tc.expected, indexIssues, cmpopts.EquateEmpty()))
		})
	}
}

func TestGetUnderlyingTypes(t *testing.T) {
	detector := NewParserIssueDetector()
	for _, ddl := range []string{
		`CREATE DOMAIN public.xid8_dom AS xid8;`,
		`CREATE DOMAIN public.xid8_dom_nested AS public.xid8_dom;`,
		`CREATE DOMAIN public.xml AS text;`,
		`CREATE TYPE public."Geo" AS (label text, lsn pg_lsn, tags text[]);`,
		`CREATE TYPE public.wrapper AS (name text, inner_geo public."Geo", geos public."Geo"[]);`,
		`CREATE TYPE public.status AS ENUM ('active', 'inactive');`,
		`CREATE DOMAIN public.geo_dom AS public."Geo";`,
		`CREATE TYPE public."Span" AS RANGE (subtype = int4, multirange_type_name = public."SpanSet");`,
		`CREATE DOMAIN public.span_dom AS public."Span";`,
	} {
		assert.NoError(t, detector.ParseAndProcessDDL(ddl))
	}
	domain := func(name string) UnderlyingType { return UnderlyingType{Name: name, Kind: TypeKindDomain} }
	composite := func(name string) UnderlyingType { return UnderlyingType{Name: name, Kind: TypeKindComposite} }
	other := func(name string) UnderlyingType { return UnderlyingType{Name: name, Kind: TypeKindBuiltIn} }
	rangeType := func(name string) UnderlyingType { return UnderlyingType{Name: name, Kind: TypeKindRange} }

	testCases := []struct {
		name     string
		typeName string
		expected []UnderlyingType
	}{
		{"qualified domain", "public.xid8_dom", []UnderlyingType{domain("public.xid8_dom"), other("xid8")}},
		{"stacked domain", "public.xid8_dom_nested", []UnderlyingType{domain("public.xid8_dom_nested"), domain("public.xid8_dom"), other("xid8")}},
		{"array of a domain", "public.xid8_dom[]", []UnderlyingType{domain("public.xid8_dom"), other("xid8")}},
		{"unqualified name is a built-in even when a schema defines a type of that name", "xml", []UnderlyingType{other("xml")}},
		{"user type shadowing a built-in, qualified", "public.xml", []UnderlyingType{domain("public.xml"), other("text")}},
		{"unqualified name is never qualified with a schema", "xid8_dom", []UnderlyingType{other("xid8_dom")}},
		{"built-in", "xid8", []UnderlyingType{other("xid8")}},
		{"built-in reported by its SQL name", "time with time zone", []UnderlyingType{other("time with time zone")}},
		{"case-sensitive composite and its fields", "public.Geo", []UnderlyingType{composite("public.Geo"), other("text"), other("pg_lsn")}},
		{"array of a composite", "public.Geo[]", []UnderlyingType{composite("public.Geo"), other("text"), other("pg_lsn")}},
		{"composite nesting a composite and an array of it", "public.wrapper", []UnderlyingType{composite("public.wrapper"), other("text"), composite("public.Geo"), other("pg_lsn")}},
		{"domain over a composite", "public.geo_dom", []UnderlyingType{domain("public.geo_dom"), composite("public.Geo"), other("text"), other("pg_lsn")}},
		{"enum", "public.status", []UnderlyingType{{Name: "public.status", Kind: TypeKindEnum}}},
		{"case-sensitive range", "public.Span", []UnderlyingType{rangeType("public.Span")}},
		{"multirange of a range", "public.SpanSet", []UnderlyingType{rangeType("public.SpanSet")}},
		{"domain over a range", "public.span_dom", []UnderlyingType{domain("public.span_dom"), rangeType("public.Span")}},
		{"built-in range", "tsrange", []UnderlyingType{other("tsrange")}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, detector.GetUnderlyingTypes(tc.typeName))
		})
	}
}

func TestVectorExtensionSupportByTargetVersion(t *testing.T) {
	const createVector = `CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public;`
	const createPostgis = `CREATE EXTENSION IF NOT EXISTS postgis WITH SCHEMA public;`
	testCases := []struct {
		name           string
		stmt           string
		targetVersion  *ybversion.YBVersion
		expectedIssues []QueryIssue
	}{
		{"vector before 2026.1.1.0", createVector, ybversion.V2026_1_0_0, []QueryIssue{NewVectorExtensionIssue("EXTENSION", "vector", createVector)}},
		{"vector from 2026.1.1.0", createVector, ybversion.V2026_1_1_0, nil},
		{"vector before 2025.2.6.0", createVector, ybversion.V2025_2_3_0, []QueryIssue{NewVectorExtensionIssue("EXTENSION", "vector", createVector)}},
		{"vector from 2025.2.6.0", createVector, ybversion.V2025_2_6_0, nil},
		{"vector in an older series", createVector, ybversion.V2025_1_4_0, []QueryIssue{NewVectorExtensionIssue("EXTENSION", "vector", createVector)}},
		{"other extensions stay unsupported", createPostgis, ybversion.V2026_1_1_0, []QueryIssue{NewExtensionsIssue("EXTENSION", "postgis", createPostgis)}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			detector := NewParserIssueDetector()
			issues, err := detector.GetDDLIssues(tc.stmt, tc.targetVersion)
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.expectedIssues, issues)
		})
	}
}

func TestVectorIndexIssues(t *testing.T) {
	const (
		table            = `CREATE TABLE public."Docs" (id int PRIMARY KEY, tenant int, "Emb" public.vector(3), h public.halfvec(3), b bit(3), s public.sparsevec(3));`
		partitionedTable = `CREATE TABLE public.parted (id int, v public.vector(3)) PARTITION BY RANGE (id);`

		hnswWithOptions  = `CREATE INDEX hnsw_opts ON public."Docs" USING hnsw ("Emb" public.vector_l2_ops) WITH (m='16', ef_construction='64');`
		hnswIp           = `CREATE INDEX hnsw_ip ON public."Docs" USING hnsw ("Emb" public.vector_ip_ops);`
		ivfflat          = `CREATE INDEX ivf ON public."Docs" USING ivfflat ("Emb" public.vector_cosine_ops) WITH (lists='1');`
		hnswHalfvec      = `CREATE INDEX "Half_Idx" ON public."Docs" USING hnsw (h public.halfvec_l2_ops);`
		hnswBit          = `CREATE INDEX bit_idx ON public."Docs" USING hnsw (b public.bit_hamming_ops);`
		hnswSparse       = `CREATE INDEX sparse_idx ON public."Docs" USING hnsw (s public.sparsevec_l2_ops);`
		hnswL1           = `CREATE INDEX l1_idx ON public."Docs" USING hnsw ("Emb" public.vector_l1_ops);`
		hnswExprHalfvec  = `CREATE INDEX expr_idx ON public."Docs" USING hnsw ((("Emb")::public.halfvec(3)) public.halfvec_cosine_ops);`
		hnswMOutOfRange  = `CREATE INDEX m4_idx ON public."Docs" USING hnsw ("Emb" public.vector_cosine_ops) WITH (m='4', ef_construction='2000');`
		hnswHexAndSpaces = `CREATE INDEX hex_idx ON public."Docs" USING hnsw ("Emb" public.vector_l2_ops) WITH (m='0x4', ef_construction=' 1001 ');`
		hnswFloatM       = `CREATE INDEX float_idx ON public."Docs" USING hnsw ("Emb" public.vector_l2_ops) WITH (m='64.6');`
		hnswOctalM       = `CREATE INDEX octal_idx ON public."Docs" USING hnsw ("Emb" public.vector_l2_ops) WITH (m='070');`
		hnswPartial      = `CREATE INDEX partial_idx ON public."Docs" USING hnsw ("Emb" public.vector_l2_ops) WHERE (tenant = 1);`
		hnswOnPartitions = `CREATE INDEX parted_idx ON ONLY public.parted USING hnsw (v public.vector_l1_ops);`
		btreeWithOptions = `CREATE INDEX btree_idx ON public."Docs" USING btree (tenant) WITH (fillfactor='70');`
	)
	detector := NewParserIssueDetector()
	for _, ddl := range []string{table, partitionedTable} {
		require.NoError(t, detector.ParseAndProcessDDL(ddl))
	}
	detector.FinalizeTablesMetadata()

	testCases := []struct {
		stmt           string
		expectedIssues []QueryIssue
	}{
		{hnswWithOptions, nil},
		{hnswIp, nil},
		{ivfflat, []QueryIssue{NewUnsupportedIvfflatIndexMethodIssue("INDEX", "ivf ON public.Docs", ivfflat)}},
		{hnswHalfvec, []QueryIssue{NewHnswIndexUnsupportedOperatorClassIssue("INDEX", "Half_Idx ON public.Docs", hnswHalfvec, "halfvec_l2_ops")}},
		{hnswBit, []QueryIssue{NewHnswIndexUnsupportedOperatorClassIssue("INDEX", "bit_idx ON public.Docs", hnswBit, "bit_hamming_ops")}},
		{hnswSparse, []QueryIssue{NewHnswIndexUnsupportedOperatorClassIssue("INDEX", "sparse_idx ON public.Docs", hnswSparse, "sparsevec_l2_ops")}},
		{hnswL1, []QueryIssue{NewHnswIndexUnsupportedOperatorClassIssue("INDEX", "l1_idx ON public.Docs", hnswL1, "vector_l1_ops")}},
		{hnswExprHalfvec, []QueryIssue{NewHnswIndexUnsupportedOperatorClassIssue("INDEX", "expr_idx ON public.Docs", hnswExprHalfvec, "halfvec_cosine_ops")}},
		{hnswMOutOfRange, []QueryIssue{NewHnswIndexOptionOutOfRangeIssue("INDEX", "m4_idx ON public.Docs", hnswMOutOfRange,
			[]string{"m = 4 (allowed 5 to 64)", "ef_construction = 2000 (allowed 50 to 1000)"})}},
		{hnswHexAndSpaces, []QueryIssue{NewHnswIndexOptionOutOfRangeIssue("INDEX", "hex_idx ON public.Docs", hnswHexAndSpaces,
			[]string{"m = 4 (allowed 5 to 64)", "ef_construction = 1001 (allowed 50 to 1000)"})}},
		{hnswFloatM, []QueryIssue{NewHnswIndexOptionOutOfRangeIssue("INDEX", "float_idx ON public.Docs", hnswFloatM, []string{"m = 65 (allowed 5 to 64)"})}},
		// octal 070 is 56, in range
		{hnswOctalM, nil},
		{hnswPartial, []QueryIssue{NewPartialVectorIndexIssue("INDEX", "partial_idx ON public.Docs", hnswPartial)}},
		{hnswOnPartitions, []QueryIssue{NewHnswIndexUnsupportedOperatorClassIssue("INDEX", "parted_idx ON public.parted", hnswOnPartitions, "vector_l1_ops")}},
		{btreeWithOptions, []QueryIssue{NewStorageParameterIssue("INDEX", "btree_idx ON public.Docs", btreeWithOptions)}},
	}
	for _, tc := range testCases {
		t.Run(tc.stmt, func(t *testing.T) {
			for _, targetVersion := range []*ybversion.YBVersion{ybversion.V2026_1_1_0, ybversion.V2025_2_6_0} {
				issues, err := detector.GetDDLIssues(tc.stmt, targetVersion)
				require.NoError(t, err)
				assert.ElementsMatch(t, tc.expectedIssues, issues, "target %s", targetVersion)
			}

			// a target without the vector extension reports none of these, only the extension itself
			var expectedWithoutVector []QueryIssue
			if tc.stmt == btreeWithOptions {
				expectedWithoutVector = tc.expectedIssues
			}
			for _, targetVersion := range []*ybversion.YBVersion{ybversion.V2026_1_0_0, ybversion.V2025_2_3_0} {
				issues, err := detector.GetDDLIssues(tc.stmt, targetVersion)
				require.NoError(t, err)
				assert.ElementsMatch(t, expectedWithoutVector, issues, "target %s", targetVersion)
			}
		})
	}
}

func TestParseIntReloption(t *testing.T) {
	testCases := []struct {
		value    string
		expected int
	}{
		{"16", 16},
		{"+16", 16},
		{" 16 ", 16},
		{"0x10", 16},
		{"020", 16},
		{"16.4", 16},
		{"15.5", 16},
		{"16.5", 16},
		{"1.6e1", 16},
	}
	for _, tc := range testCases {
		t.Run(tc.value, func(t *testing.T) {
			actual, err := parseIntReloption(tc.value)
			require.NoError(t, err)
			assert.Equal(t, tc.expected, actual)
		})
	}

	_, err := parseIntReloption("abc")
	assert.ErrorContains(t, err, `parsing "abc": invalid syntax`)
}
