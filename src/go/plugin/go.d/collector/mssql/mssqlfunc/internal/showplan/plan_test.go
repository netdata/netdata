// SPDX-License-Identifier: GPL-3.0-or-later

package showplan

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func parseTestPlan(t *testing.T, name string, options Options) *Plan {
	t.Helper()
	text, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	options.Database = "shop"
	plan, err := Parse(string(text), options)
	require.NoError(t, err)
	return plan
}

// The plans come from SQL Server 2022.
func TestParse(t *testing.T) {
	const customerOrders = "(@customer int)SELECT o.id, o.created, SUM(i.qty * i.price) AS amount FROM dbo.orders o " +
		"JOIN dbo.order_items i ON i.order_id = o.id WHERE o.customer_id = @customer AND o.status = 1 " +
		"GROUP BY o.id, o.created ORDER BY o.created DESC"

	tests := map[string]struct {
		file           string
		literals       Literals
		want           []string // lines of operators
		index          string
		compiledValues []string
	}{
		"joins, a scan and a missing index": {
			file:     "customer_orders.xml",
			literals: LiteralsOf(customerOrders),
			want: []string{
				"SELECT ! Missing index, estimated improvement 53%: dbo.orders (customer_id, status)",
				"  Sort [20.4%, 14147 rows]",
				"    Merge Join (Inner Join) [7.5%, 14147 rows] | Join: i.order_id = o.id",
				"      Stream Aggregate (Aggregate) [3.8%, 100000 rows]",
				"        Compute Scalar [0.5%, 200000 rows]",
				"          Index Scan [16.2%, 200000 rows] dbo.order_items ix_items_order",
				"      Clustered Index Scan [51.6%, 14147 rows] dbo.orders pk_orders | Filter: o.customer_id = @customer AND o.status = 1",
			},
		},
		"the value of the first compile": {
			file:     "find_customer.xml",
			literals: AllLiterals(),
			want: []string{
				"SELECT ! Type conversion can prevent an index seek",
				"  Nested Loops (Inner Join) [11.3%, 1 rows]",
				"    Index Scan [85.6%, 1 rows] dbo.customers ix_customers_email | Filter: CONVERT_IMPLICIT(nvarchar(100),customers.email,0) = @email",
				"    Key Lookup [3.2%, 1 rows] dbo.customers PK__customer__3213E83F0DAC3A3E | Seek: customers.id = customers.id",
			},
			compiledValues: []string{"@email = N'user99@example.com'"},
		},
		"a parameter value in a condition": {
			file: "recompile.xml",
			literals: LiteralsOf(
				"SELECT MAX(id) FROM dbo.customers WHERE name = @secret AND region < 20 OPTION (RECOMPILE)",
			),
			want: []string{
				"SELECT ! Missing index, estimated improvement 98%: dbo.customers (name, region)",
				"  Stream Aggregate (Aggregate) [10.2%, 1 rows]",
				"    Clustered Index Scan [89.8%, 1 rows] dbo.customers PK__customer__3213E83F0DAC3A3E | Filter: customers.region < 20 AND customers.name = ?",
			},
		},
		"values of all kinds in conditions": {
			file: "constants.xml",
			literals: LiteralsOf(
				"SELECT COUNT(*) FROM dbo.payments WHERE (amount = @amount OR amount > $7.5 OR account = @account OR note = @note " +
					"OR node = @node OR paid < @paid OR code = @nothing) AND CONVERT(varchar(30), paid, 120) <> code + @code",
			),
			want: []string{
				"SELECT ! Type conversion can skew row estimates",
				"  Compute Scalar [0.0%, 1 rows]",
				"    Stream Aggregate (Aggregate) [5.3%, 1 rows]",
				"      Filter [26.4%, 4500 rows] | Filter: payments.amount = ? OR payments.amount > $7.5000 OR payments.account = ? OR payments.note = ? OR payments.node = ? OR payments.paid < ? OR ?",
				"        Clustered Index Scan [68.3%, 4500 rows] dbo.payments PK__payments__3213E83F536A8488 | Filter: CONVERT(varchar(30),payments.paid,120) <> (payments.code+?)",
			},
		},
		"IF EXISTS": {
			file:     "condition.xml",
			literals: LiteralsOf("IF EXISTS (SELECT 1 FROM dbo.payments WHERE customer_id = 12345)"),
			want: []string{
				"IF or WHILE ! Missing index, estimated improvement 90%: dbo.payments (customer_id)",
				"  Compute Scalar [0.0%, 1 rows]",
				"    Nested Loops (Left Semi Join) [6.5%, 1 rows]",
				"      Constant Scan [0.0%, 1 rows]",
				"      Clustered Index Scan [93.5%, 1 rows] dbo.payments PK__payments__3213E83F536A8488 | Filter: payments.customer_id = 12345",
			},
		},
		"an index spool": {
			file:     "index_spool.xml",
			literals: AllLiterals(),
			want: []string{
				"SELECT",
				"  Compute Scalar [0.0%, 1 rows]",
				"    Stream Aggregate (Aggregate) [0.0%, 1 rows]",
				"      Nested Loops (Inner Join) [0.0%, 2000 rows]",
				"        Table Scan [0.0%, 2000 rows] dbo.customers ",
				"        Sort (TopN Sort) [96.7%, 2000 rows in 2000 runs]",
				"          Index Spool (Eager Spool) [3.1%, 2000 rows in 2000 runs] | Seek: p.customer_id = c.id AND p.code = 'card'",
				"            Clustered Index Scan [0.1%, 5000 rows] dbo.payments PK__payments__3213E83F536A8488",
			},
		},
		"a key lookup for each row": {
			file:     "lookup.xml",
			literals: AllLiterals(),
			want: []string{
				"SELECT",
				"  Nested Loops (Inner Join) [0.1%, 5 rows]",
				"    Clustered Index Seek [16.5%, 1 rows] dbo.customers PK__customer__3213E83F0DAC3A3E | Seek: c.id = 77 | Filter: c.name like N'Cust%' AND (c.region = 3 OR c.region = 7 OR c.region = 9)",
				"    Nested Loops (Inner Join) [0.1%, 5 rows]",
				"      Index Seek [16.5%, 5 rows] dbo.orders ix_orders_customer | Seek: o.customer_id = 77",
				"      Key Lookup [66.8%, 5 rows in 5 runs] dbo.orders pk_orders | Seek: o.id = o.id | Filter: o.total >= 10.5",
			},
		},
		"a cursor has two trees": {
			file:     "cursor.xml",
			literals: AllLiterals(),
			want: []string{
				"DECLARE CURSOR",
				"  Open the cursor ! Missing index, estimated improvement 81%: dbo.customers (region)",
				"    Clustered Index Insert (Insert) [15.2%, 2000 rows]  CWT_PrimaryKey",
				"      Sequence Project (Compute Scalar) [4.0%, 2000 rows]",
				"        Segment [1.0%, 2000 rows]",
				"          Clustered Index Scan [78.2%, 2000 rows] dbo.customers PK__customer__3213E83F0DAC3A3E | Filter: customers.region = 5",
				"  Fetch from the cursor",
				"    Clustered Index Seek [1.7%, 1 rows]  CWT_PrimaryKey | Seek: CWT.ROWID = FETCH_RANGE(0)",
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			plan := parseTestPlan(t, tc.file, Options{
				Literals: tc.literals,
			})
			total := plan.TotalCost()
			got := make([]string, len(plan.Operators))
			for i, o := range plan.Operators {
				assert.Equal(t, i+1, o.ID)
				line := strings.Repeat("  ", o.Depth) + o.Name
				if o.Estimated {
					line += fmt.Sprintf(" [%.1f%%, %.0f rows", 100*o.SelfCost/total, o.Rows)
					if o.Executions > 1 {
						line += fmt.Sprintf(" in %.0f runs", o.Executions)
					}
					line += "]"
				}
				if o.Object+o.Index != "" {
					line += " " + o.Object + " " + o.Index
				}
				for _, condition := range o.Conditions {
					line += " | " + condition
				}
				for _, warning := range o.Warnings {
					line += " ! " + warning
				}
				got[i] = line
			}
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.compiledValues, plan.CompiledValues)
			assert.Equal(t, tc.file == "cursor.xml", plan.Cursor)
		})
	}
}

func TestParse_Details(t *testing.T) {
	plan := parseTestPlan(t, "customer_orders.xml", Options{
		Literals: LiteralsOf(""),
	})

	assert.Equal(t, []string{
		"Order by: o.created DESC",
		"Average row size: 36 bytes",
		"Estimated I/O cost: 0.0112613",
		"Estimated CPU cost: 0.895418",
		"Output: o.id, o.created, Expr1002",
	}, plan.Operators[1].Details)
}

func TestParse_MissingIndexWithIncludedColumns(t *testing.T) {
	const xml = `<ShowPlanXML><Statements><StmtSimple><CursorPlan><Operation OperationType="FetchQuery">
        <QueryPlan><MissingIndexes><MissingIndexGroup Impact="45.2">
          <MissingIndex Schema="[dbo]" Table="[orders]">
            <ColumnGroup Usage="EQUALITY"><Column Name="[customer]" /></ColumnGroup>
            <ColumnGroup Usage="INEQUALITY"><Column Name="[created]" /></ColumnGroup>
            <ColumnGroup Usage="INCLUDE"><Column Name="[total]" /><Column Name="[status]" /></ColumnGroup>
          </MissingIndex>
        </MissingIndexGroup></MissingIndexes></QueryPlan>
    </Operation></CursorPlan></StmtSimple></Statements></ShowPlanXML>`
	plan, err := Parse(xml, Options{})
	require.NoError(t, err)
	require.Len(t, plan.Operators, 2)
	assert.Empty(t, plan.Operators[0].Warnings)
	assert.Equal(t, "Fetch from the cursor", plan.Operators[1].Name)
	assert.Equal(t, []string{
		"Missing index, estimated improvement 45%: dbo.orders (customer, created) INCLUDE (total, status)",
	}, plan.Operators[1].Warnings)
}

func TestParse_CompiledValues(t *testing.T) {
	const xml = `<ShowPlanXML><Statements><StmtSimple><QueryPlan><ParameterList>
        <ColumnReference Column="@missing" />
        <ColumnReference Column="@empty" ParameterCompiledValue="" />
        <ColumnReference Column="@id" ParameterCompiledValue="(42)" />
        <ColumnReference Column="@name" ParameterCompiledValue="N'test'" />
    </ParameterList></QueryPlan></StmtSimple></Statements></ShowPlanXML>`
	plan, err := Parse(xml, Options{
		Literals: LiteralsOf("SELECT 42"),
	})
	require.NoError(t, err)
	assert.Empty(t, plan.CompiledValues)

	plan, err = Parse(xml, Options{
		Literals: AllLiterals(),
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"@id = 42", "@name = N'test'"}, plan.CompiledValues)
}

func TestParse_ConversionWarnings(t *testing.T) {
	const xml = `<ShowPlanXML><Statements><StmtSimple><QueryPlan><Warnings>
        <PlanAffectingConvert ConvertIssue="Seek Plan" Expression="CONVERT(int,[secret],0)" />
        <PlanAffectingConvert ConvertIssue="Seek Plan" Expression="CONVERT(int,[other],0)" />
        <PlanAffectingConvert ConvertIssue="Cardinality Estimate" Expression="CONVERT(int,[secret],0)" />
    </Warnings></QueryPlan></StmtSimple></Statements></ShowPlanXML>`
	for _, literals := range []Literals{{}, AllLiterals()} {
		plan, err := Parse(xml, Options{
			Literals: literals,
		})
		require.NoError(t, err)
		require.Len(t, plan.Operators, 1)
		assert.Equal(t, []string{
			"Type conversion can prevent an index seek",
			"Type conversion can skew row estimates",
		}, plan.Operators[0].Warnings)
	}
}

func TestParse_OtherDatabase(t *testing.T) {
	text, err := os.ReadFile(filepath.Join("testdata", "recompile.xml"))
	require.NoError(t, err)

	plan, err := Parse(string(text), Options{
		Database: "reports",
	})

	require.NoError(t, err)
	assert.Equal(t, "shop.dbo.customers", plan.Operators[2].Object)
}

func TestParse_Unusable(t *testing.T) {
	for name, text := range map[string]string{
		"empty":        "",
		"cut off":      `<ShowPlanXML><BatchSequence><Batch><Statements><StmtSimple StatementType="SELECT">`,
		"no statement": `<ShowPlanXML><BatchSequence><Batch><Statements/></Batch></BatchSequence></ShowPlanXML>`,
		"not XML":      "a plan",
		"damaged":      `<ShowPlanXML><Const ConstValue="&secret;"/></ShowPlanXML>`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(text, Options{})
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "secret")
		})
	}
}

func TestPlan_MostExpensive(t *testing.T) {
	plan := parseTestPlan(t, "lookup.xml", Options{})

	all, omitted := plan.MostExpensive(len(plan.Operators))
	assert.Len(t, all, 6)
	assert.Zero(t, omitted)

	// The key lookup costs most. The operators above it stay, so that it keeps its place in the tree.
	some, omitted := plan.MostExpensive(1)
	var ids []int
	for _, operator := range some {
		ids = append(ids, operator.ID)
	}
	assert.Equal(t, []int{1, 2, 4, 6}, ids)
	assert.Equal(t, 2, omitted)
}
