package sqlstore

import (
	"database/sql"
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
	// bigText is the column type of the chunk map (up to a few MB of ASCII).
	bigText string
	// bindText wraps a large string for binding (Oracle needs a CLOB value).
	bindText func(string) any
	// scanText returns a scan destination for a large text column and a
	// function that reads the scanned string.
	scanText func() (any, func() string)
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

var postgres = &dialect{
	bigText: "TEXT",
	kind:    "postgres",
	driver:  "pgx",
	quote:   dq,
	ph:      func(i int) string { return "$" + strconv.Itoa(i) },
	varchar: func(n int) string { return fmt.Sprintf("VARCHAR(%d)", n) },
	bigint:  "BIGINT",
	limit:   func(q string, n int) string { return q + " LIMIT " + strconv.Itoa(n) },
	createSchema: func(name string) string {
		return "CREATE SCHEMA IF NOT EXISTS " + dq(name)
	},
	duplicate: func(err error) bool { return errHas(err, "23505", "duplicate key") },
	exists:    func(err error) bool { return errHas(err, "42p07", "already exists") },
}

func bq(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }

var mysqlDialect = &dialect{
	bigText: "LONGTEXT CHARACTER SET ascii COLLATE ascii_bin",
	kind:    "mysql",
	driver:  "mysql",
	quote:   bq,
	ph:      func(int) string { return "?" },
	// ASCII keeps keys small enough for InnoDB's index limit.
	varchar:     func(n int) string { return fmt.Sprintf("VARCHAR(%d) CHARACTER SET ascii COLLATE ascii_bin", n) },
	bigint:      "BIGINT",
	limit:       func(q string, n int) string { return q + " LIMIT " + strconv.Itoa(n) },
	tableSuffix: " ENGINE=InnoDB",
	createSchema: func(name string) string {
		return "CREATE DATABASE IF NOT EXISTS " + bq(name)
	},
	duplicate: func(err error) bool { return errHas(err, "1062", "duplicate entry") },
	exists:    func(err error) bool { return errHas(err, "1050", "1061", "already exists", "duplicate key name") },
}

// Oracle folds unquoted names to upper case; quoting upper-case names keeps
// them usable unquoted by people querying the tables.
func oq(s string) string { return dq(strings.ToUpper(s)) }

var oracle = &dialect{
	bigText: "CLOB",
	kind:    "oracle",
	driver:  "oracle",
	quote:   oq,
	ph:      func(i int) string { return ":" + strconv.Itoa(i) },
	varchar: func(n int) string { return fmt.Sprintf("VARCHAR2(%d)", n) },
	bigint:  "NUMBER(19)",
	limit: func(q string, n int) string {
		return q + " FETCH FIRST " + strconv.Itoa(n) + " ROWS ONLY"
	},
	duplicate: func(err error) bool { return errHas(err, "ora-00001") },
	exists:    func(err error) bool { return errHas(err, "ora-00955", "ora-01408") },
}

func sq(s string) string { return "[" + strings.ReplaceAll(s, "]", "]]") + "]" }

var sqlserver = &dialect{
	bigText: "VARCHAR(MAX)",
	kind:    "sqlserver",
	driver:  "sqlserver",
	quote:   sq,
	ph:      func(i int) string { return "@p" + strconv.Itoa(i) },
	varchar: func(n int) string { return fmt.Sprintf("VARCHAR(%d)", n) },
	bigint:  "BIGINT",
	limit: func(q string, n int) string {
		return q + " OFFSET 0 ROWS FETCH NEXT " + strconv.Itoa(n) + " ROWS ONLY"
	},
	createSchema: func(name string) string {
		lit := strings.ReplaceAll(name, "'", "''")
		return "IF SCHEMA_ID(N'" + lit + "') IS NULL EXEC(N'CREATE SCHEMA " + strings.ReplaceAll(sq(name), "'", "''") + "')"
	},
	duplicate: func(err error) bool { return errHas(err, "2627", "2601", "duplicate key", "violation of primary key") },
	exists:    func(err error) bool { return errHas(err, "2714", "1913", "already an object named", "already exists") },
}

var sqlite = &dialect{
	bigText:   "TEXT",
	kind:      "sqlite",
	driver:    "sqlite",
	quote:     dq,
	ph:        func(int) string { return "?" },
	varchar:   func(n int) string { return "TEXT" },
	bigint:    "INTEGER",
	limit:     func(q string, n int) string { return q + " LIMIT " + strconv.Itoa(n) },
	duplicate: func(err error) bool { return errHas(err, "unique constraint", "constraint failed: unique") },
	exists:    func(err error) bool { return errHas(err, "already exists") },
}

func plainText(v string) any { return v }

func scanString() (any, func() string) {
	var ns sql.NullString
	return &ns, func() string { return ns.String }
}

func init() {
	for _, d := range []*dialect{postgres, mysqlDialect, sqlserver, sqlite} {
		d.bindText, d.scanText = plainText, scanString
	}
	if oracle.bindText == nil { // set by driver_oracle.go when the driver is compiled in
		oracle.bindText, oracle.scanText = plainText, scanString
	}
}
