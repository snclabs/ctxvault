package sqlstore

import (
	"fmt"
	"strconv"
	"strings"
)

// dialect captures what differs between SQL databases.
type dialect struct {
	kind   string // naming rule and backend kind
	driver string // database/sql driver name
	// quote quotes an identifier (and folds its case where the database
	// expects it).
	quote func(string) string
	// ph is the placeholder for the i-th argument, 1-based.
	ph func(i int) string
	// varchar and bigint are column types.
	varchar func(n int) string
	bigint  string
	// limit appends a row limit to a query that ends with ORDER BY.
	limit func(q string, n int) string
	// insertRows builds one statement inserting n rows into table.
	insertRows func(table string, cols []string, n, from int) string
	// maxRows is the most rows one insert statement carries.
	maxRows int
	// createSchema creates a schema or database when missing; "" when the
	// database has no such notion.
	createSchema func(name string) string
	// tableSuffix is appended to CREATE TABLE.
	tableSuffix string
	// duplicate reports a unique-key violation.
	duplicate func(error) bool
	// exists reports "object already exists" errors from CREATE.
	exists func(error) bool
}

func dq(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func errHas(err error, subs ...string) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, s := range subs {
		if strings.Contains(msg, strings.ToLower(s)) {
			return true
		}
	}
	return false
}

func valuesRows(table string, cols []string, n, from int, ph func(int) string, q func(string) string) string {
	var b strings.Builder
	b.WriteString("INSERT INTO ")
	b.WriteString(table)
	b.WriteString(" (")
	for i, c := range cols {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(q(c))
	}
	b.WriteString(") VALUES ")
	k := from
	for r := 0; r < n; r++ {
		if r > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('(')
		for c := range cols {
			if c > 0 {
				b.WriteString(", ")
			}
			k++
			b.WriteString(ph(k))
		}
		b.WriteByte(')')
	}
	return b.String()
}

var postgres = &dialect{
	kind:    "postgres",
	driver:  "pgx",
	quote:   dq,
	ph:      func(i int) string { return "$" + strconv.Itoa(i) },
	varchar: func(n int) string { return fmt.Sprintf("VARCHAR(%d)", n) },
	bigint:  "BIGINT",
	limit:   func(q string, n int) string { return q + " LIMIT " + strconv.Itoa(n) },
	maxRows: 500,
	createSchema: func(name string) string {
		return "CREATE SCHEMA IF NOT EXISTS " + dq(name)
	},
	duplicate: func(err error) bool { return errHas(err, "23505", "duplicate key") },
	exists:    func(err error) bool { return errHas(err, "42p07", "already exists") },
}

func init() {
	postgres.insertRows = func(t string, cols []string, n, from int) string {
		return valuesRows(t, cols, n, from, postgres.ph, postgres.quote)
	}
}

func bq(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }

var mysqlDialect = &dialect{
	kind:   "mysql",
	driver: "mysql",
	quote:  bq,
	ph:     func(int) string { return "?" },
	// ASCII keeps keys small enough for InnoDB's index limit.
	varchar:     func(n int) string { return fmt.Sprintf("VARCHAR(%d) CHARACTER SET ascii COLLATE ascii_bin", n) },
	bigint:      "BIGINT",
	limit:       func(q string, n int) string { return q + " LIMIT " + strconv.Itoa(n) },
	maxRows:     500,
	tableSuffix: " ENGINE=InnoDB",
	createSchema: func(name string) string {
		return "CREATE DATABASE IF NOT EXISTS " + bq(name)
	},
	duplicate: func(err error) bool { return errHas(err, "1062", "duplicate entry") },
	exists:    func(err error) bool { return errHas(err, "1050", "1061", "already exists", "duplicate key name") },
}

func init() {
	mysqlDialect.insertRows = func(t string, cols []string, n, from int) string {
		return valuesRows(t, cols, n, from, mysqlDialect.ph, mysqlDialect.quote)
	}
}

// Oracle folds unquoted names to upper case; quoting upper-case names keeps
// them usable unquoted by people querying the tables.
func oq(s string) string { return dq(strings.ToUpper(s)) }

var oracle = &dialect{
	kind:    "oracle",
	driver:  "oracle",
	quote:   oq,
	ph:      func(i int) string { return ":" + strconv.Itoa(i) },
	varchar: func(n int) string { return fmt.Sprintf("VARCHAR2(%d)", n) },
	bigint:  "NUMBER(19)",
	limit: func(q string, n int) string {
		return q + " FETCH FIRST " + strconv.Itoa(n) + " ROWS ONLY"
	},
	insertRows: func(t string, cols []string, n, from int) string {
		var b strings.Builder
		b.WriteString("INSERT ALL")
		k := from
		for r := 0; r < n; r++ {
			b.WriteString(" INTO ")
			b.WriteString(t)
			b.WriteString(" (")
			for i, c := range cols {
				if i > 0 {
					b.WriteString(", ")
				}
				b.WriteString(oq(c))
			}
			b.WriteString(") VALUES (")
			for i := range cols {
				if i > 0 {
					b.WriteString(", ")
				}
				k++
				b.WriteString(":" + strconv.Itoa(k))
			}
			b.WriteByte(')')
		}
		b.WriteString(" SELECT 1 FROM DUAL")
		return b.String()
	},
	maxRows:   100,
	duplicate: func(err error) bool { return errHas(err, "ora-00001") },
	exists:    func(err error) bool { return errHas(err, "ora-00955", "ora-01408") },
}

func sq(s string) string { return "[" + strings.ReplaceAll(s, "]", "]]") + "]" }

var sqlserver = &dialect{
	kind:    "sqlserver",
	driver:  "sqlserver",
	quote:   sq,
	ph:      func(i int) string { return "@p" + strconv.Itoa(i) },
	varchar: func(n int) string { return fmt.Sprintf("VARCHAR(%d)", n) },
	bigint:  "BIGINT",
	limit: func(q string, n int) string {
		return q + " OFFSET 0 ROWS FETCH NEXT " + strconv.Itoa(n) + " ROWS ONLY"
	},
	// 2100 parameters per statement at most: 7 columns x 250 rows.
	maxRows: 250,
	createSchema: func(name string) string {
		lit := strings.ReplaceAll(name, "'", "''")
		return "IF SCHEMA_ID(N'" + lit + "') IS NULL EXEC(N'CREATE SCHEMA " + strings.ReplaceAll(sq(name), "'", "''") + "')"
	},
	duplicate: func(err error) bool { return errHas(err, "2627", "2601", "duplicate key", "violation of primary key") },
	exists:    func(err error) bool { return errHas(err, "2714", "1913", "already an object named", "already exists") },
}

func init() {
	sqlserver.insertRows = func(t string, cols []string, n, from int) string {
		return valuesRows(t, cols, n, from, sqlserver.ph, sqlserver.quote)
	}
}

var sqlite = &dialect{
	kind:      "sqlite",
	driver:    "sqlite",
	quote:     dq,
	ph:        func(int) string { return "?" },
	varchar:   func(n int) string { return "TEXT" },
	bigint:    "INTEGER",
	limit:     func(q string, n int) string { return q + " LIMIT " + strconv.Itoa(n) },
	maxRows:   500,
	duplicate: func(err error) bool { return errHas(err, "unique constraint", "constraint failed: unique") },
	exists:    func(err error) bool { return errHas(err, "already exists") },
}

func init() {
	sqlite.insertRows = func(t string, cols []string, n, from int) string {
		return valuesRows(t, cols, n, from, sqlite.ph, sqlite.quote)
	}
}
