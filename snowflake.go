package main

// Generation of Snowflake-compatible DDL from a SQLite table definition.
//
// The DDL is rebuilt from SQLite's catalog (PRAGMA table_xinfo, index_list,
// foreign_key_list) rather than copied from sqlite_master.sql, because SQLite's
// own CREATE TABLE text can contain syntax Snowflake rejects (AUTOINCREMENT
// placement, CHECK constraints, function-call defaults, COLLATE NOCASE,
// WITHOUT ROWID, STRICT, ...). Anything that cannot be carried over is listed
// as a "-- NOTE:" comment at the top of the generated file.

import (
	"database/sql"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var (
	autoincRe    = regexp.MustCompile(`(?i)\bAUTOINCREMENT\b`)
	checkRe      = regexp.MustCompile(`(?i)\bCHECK\s*\(`)
	plainIdentRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_$]*$`)
	numberRe     = regexp.MustCompile(`^[+-]?(\d+(\.\d*)?|\.\d+)([eE][+-]?\d+)?$`)
	typeArgsRe   = regexp.MustCompile(`\(\s*(\d+)\s*(?:,\s*(\d+)\s*)?\)`)
	stringLitRe  = regexp.MustCompile(`^'(?:[^']|'')*'$`)
)

// Snowflake reserved keywords: identifiers matching these must be quoted.
var sfReserved = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`ACCOUNT ALL ALTER AND ANY AS BETWEEN BY CASE CAST
		CHECK COLUMN CONNECT CONNECTION CONSTRAINT CREATE CROSS CURRENT CURRENT_DATE
		CURRENT_TIME CURRENT_TIMESTAMP CURRENT_USER DATABASE DELETE DISTINCT DROP ELSE
		EXISTS FALSE FOLLOWING FOR FROM FULL GRANT GROUP GSCLUSTER HAVING ILIKE IN
		INCREMENT INNER INSERT INTERSECT INTO IS ISSUE JOIN LATERAL LEFT LIKE LOCALTIME
		LOCALTIMESTAMP MINUS NATURAL NOT NULL OF ON OR ORDER ORGANIZATION QUALIFY REGEXP
		REVOKE RIGHT RLIKE ROW ROWS SAMPLE SCHEMA SELECT SET SOME START TABLE TABLESAMPLE
		THEN TO TRIGGER TRUE TRY_CAST UNION UNIQUE UPDATE USING VALUES VIEW WHEN WHENEVER
		WHERE WITH`) {
		sfReserved[w] = true
	}
}

// sfIdent renders a SQLite identifier for Snowflake. Simple names that are not
// reserved words are left unquoted (Snowflake stores them upper-cased and
// matches them case-insensitively); anything else is double-quoted, which
// preserves its exact spelling and case.
func sfIdent(name string) string {
	if plainIdentRe.MatchString(name) && !sfReserved[strings.ToUpper(name)] {
		return name
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// sfType maps a SQLite declared column type to a Snowflake data type.
// Specific names (DATE, BOOLEAN, DECIMAL(p,s), ...) are matched first, then
// SQLite's own type-affinity rules decide the rest.
func sfType(decl string) string {
	t := strings.ToUpper(strings.TrimSpace(decl))
	base := t
	if i := strings.IndexByte(t, '('); i >= 0 {
		base = strings.TrimSpace(t[:i])
	}

	switch base {
	case "POINT", "INTERVAL": // contain "INT" but are not integers
		return "VARCHAR"
	case "BOOLEAN", "BOOL":
		return "BOOLEAN"
	case "DATE":
		return "DATE"
	case "DATETIME", "TIMESTAMP":
		return "TIMESTAMP_NTZ"
	case "TIME":
		return "TIME"
	case "DECIMAL", "NUMERIC", "NUMBER":
		if m := typeArgsRe.FindStringSubmatch(t); m != nil {
			p, _ := strconv.Atoi(m[1])
			s := 0
			if m[2] != "" {
				s, _ = strconv.Atoi(m[2])
			}
			if p >= 1 && p <= 38 && s <= p {
				return fmt.Sprintf("NUMBER(%d,%d)", p, s)
			}
		}
		// SQLite's bare NUMERIC can hold integers or decimals of any scale.
		return "FLOAT"
	}

	// SQLite affinity rules (https://www.sqlite.org/datatype3.html §3.1).
	switch {
	case strings.Contains(t, "INT"):
		return "NUMBER(38,0)"
	case strings.Contains(t, "CHAR"), strings.Contains(t, "CLOB"), strings.Contains(t, "TEXT"):
		// No length: SQLite never enforces declared lengths, so the data may
		// be longer than VARCHAR(n) says.
		return "VARCHAR"
	case strings.Contains(t, "BLOB"):
		return "BINARY"
	case strings.Contains(t, "REAL"), strings.Contains(t, "FLOA"), strings.Contains(t, "DOUB"):
		return "FLOAT"
	default:
		// Untyped columns and unfamiliar type names (JSON, UUID, ...) can
		// hold anything in SQLite; VARCHAR is the type that always loads.
		return "VARCHAR"
	}
}

// sfDefault translates a SQLite default expression to a Snowflake one.
// ok is false when the expression has no Snowflake equivalent.
func sfDefault(expr, colType string) (out string, ok bool) {
	e := strings.TrimSpace(expr)
	for strings.HasPrefix(e, "(") && strings.HasSuffix(e, ")") {
		e = strings.TrimSpace(e[1 : len(e)-1])
	}
	up := strings.ToUpper(strings.Join(strings.Fields(e), ""))

	switch {
	case up == "NULL":
		return "NULL", true
	case up == "CURRENT_TIMESTAMP", up == "DATETIME('NOW')", up == "DATETIME('NOW','LOCALTIME')":
		return "CURRENT_TIMESTAMP", true
	case up == "CURRENT_DATE", up == "DATE('NOW')", up == "DATE('NOW','LOCALTIME')":
		return "CURRENT_DATE", true
	case up == "CURRENT_TIME", up == "TIME('NOW')", up == "TIME('NOW','LOCALTIME')":
		return "CURRENT_TIME", true
	case up == "TRUE", up == "FALSE":
		if colType == "BOOLEAN" {
			return up, true
		}
		if up == "TRUE" {
			return "1", true
		}
		return "0", true
	case numberRe.MatchString(e):
		if colType == "BOOLEAN" {
			if f, err := strconv.ParseFloat(e, 64); err == nil {
				if f != 0 {
					return "TRUE", true
				}
				return "FALSE", true
			}
		}
		return e, true
	case stringLitRe.MatchString(e):
		// Snowflake treats backslash as an escape character in string
		// literals; SQLite does not, so double any backslashes.
		return strings.ReplaceAll(e, `\`, `\\`), true
	}
	return "", false
}

type sfCol struct {
	name, typ string
	notNull   bool
	dflt      sql.NullString
	pk        int
}

// snowflakeDDL builds a Snowflake CREATE TABLE statement for one SQLite table.
func snowflakeDDL(db *sql.DB, table string) (string, error) {
	var notes []string

	// Original CREATE text, used only to spot features PRAGMAs don't expose.
	var origSQL string
	if err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`,
		table).Scan(&origSQL); err != nil {
		return "", fmt.Errorf("read table definition: %w", err)
	}

	// Columns. table_xinfo (not table_info) is used so generated columns are
	// included, since SELECT * — and therefore the CSV — includes them.
	rows, err := db.Query(`SELECT name, type, "notnull", dflt_value, pk, hidden
		FROM pragma_table_xinfo(?) ORDER BY cid`, table)
	if err != nil {
		return "", fmt.Errorf("read columns: %w", err)
	}
	var cols []sfCol
	for rows.Next() {
		var c sfCol
		var decl string
		var notNull, hidden int
		if err := rows.Scan(&c.name, &decl, &notNull, &c.dflt, &c.pk, &hidden); err != nil {
			rows.Close()
			return "", err
		}
		if hidden == 1 { // hidden column of a virtual table; not in SELECT *
			continue
		}
		if hidden == 2 || hidden == 3 {
			notes = append(notes, fmt.Sprintf(
				"column %s is a generated column in SQLite; it is created here as a plain column holding the exported values.", c.name))
		}
		c.typ = sfType(decl)
		c.notNull = notNull != 0
		cols = append(cols, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(cols) == 0 {
		return "", fmt.Errorf("table has no columns")
	}

	// Primary key, in key order.
	var pkCols []sfCol
	for _, c := range cols {
		if c.pk > 0 {
			pkCols = append(pkCols, c)
		}
	}
	sort.Slice(pkCols, func(i, j int) bool { return pkCols[i].pk < pkCols[j].pk })

	// AUTOINCREMENT applies only to a single INTEGER PRIMARY KEY column.
	autoCol, autoStart := "", int64(1)
	if autoincRe.MatchString(origSQL) && len(pkCols) == 1 && pkCols[0].typ == "NUMBER(38,0)" {
		autoCol = pkCols[0].name
		var seq sql.NullInt64
		// sqlite_sequence exists whenever any table uses AUTOINCREMENT.
		_ = db.QueryRow(`SELECT seq FROM sqlite_sequence WHERE name = ?`, table).Scan(&seq)
		if seq.Valid {
			autoStart = seq.Int64 + 1
		}
	}

	var lines []string
	for _, c := range cols {
		line := "    " + sfIdent(c.name) + " " + c.typ
		if c.name == autoCol {
			line += fmt.Sprintf(" AUTOINCREMENT START %d INCREMENT 1", autoStart)
		} else if c.dflt.Valid {
			if d, ok := sfDefault(c.dflt.String, c.typ); ok {
				if d != "NULL" {
					line += " DEFAULT " + d
				}
			} else {
				notes = append(notes, fmt.Sprintf(
					"default for column %s (%s) has no Snowflake equivalent and was left out.", c.name, c.dflt.String))
			}
		}
		if c.notNull {
			line += " NOT NULL"
		}
		lines = append(lines, line)
	}

	pkSet := ""
	if len(pkCols) > 0 {
		names := make([]string, len(pkCols))
		for i, c := range pkCols {
			names[i] = sfIdent(c.name)
		}
		pkSet = strings.Join(names, ", ")
		lines = append(lines, "    PRIMARY KEY ("+pkSet+")")
	}

	// Indexes: unique ones become UNIQUE constraints; Snowflake standard
	// tables have no indexes, so the rest are noted and skipped.
	type idx struct {
		name, origin    string
		unique, partial bool
	}
	var idxs []idx
	irows, err := db.Query(`SELECT name, "unique", origin, partial FROM pragma_index_list(?)`, table)
	if err != nil {
		return "", fmt.Errorf("read indexes: %w", err)
	}
	for irows.Next() {
		var x idx
		var u, p int
		if err := irows.Scan(&x.name, &u, &x.origin, &p); err != nil {
			irows.Close()
			return "", err
		}
		x.unique, x.partial = u != 0, p != 0
		idxs = append(idxs, x)
	}
	irows.Close()
	if err := irows.Err(); err != nil {
		return "", err
	}
	sort.Slice(idxs, func(i, j int) bool { return idxs[i].name < idxs[j].name })

	seenUnique := map[string]bool{pkSet: true}
	for _, x := range idxs {
		if x.origin == "pk" {
			continue
		}
		var names []string
		hasExpr := false
		crow, err := db.Query(`SELECT name FROM pragma_index_info(?) ORDER BY seqno`, x.name)
		if err != nil {
			return "", fmt.Errorf("read index %s: %w", x.name, err)
		}
		for crow.Next() {
			var n sql.NullString
			if err := crow.Scan(&n); err != nil {
				crow.Close()
				return "", err
			}
			if !n.Valid {
				hasExpr = true
				continue
			}
			names = append(names, sfIdent(n.String))
		}
		crow.Close()

		switch {
		case x.unique && !x.partial && !hasExpr && len(names) > 0:
			set := strings.Join(names, ", ")
			if !seenUnique[set] {
				seenUnique[set] = true
				lines = append(lines, "    UNIQUE ("+set+")")
			}
		case x.unique:
			notes = append(notes, fmt.Sprintf(
				"unique index %s uses an expression or WHERE clause, which Snowflake cannot express; it was left out.", x.name))
		default:
			notes = append(notes, fmt.Sprintf(
				"index %s was left out; Snowflake standard tables do not use indexes.", x.name))
		}
	}

	// Foreign keys, grouped by constraint id.
	frows, err := db.Query(`SELECT id, "table", "from", "to" FROM pragma_foreign_key_list(?) ORDER BY id, seq`, table)
	if err != nil {
		return "", fmt.Errorf("read foreign keys: %w", err)
	}
	type fk struct {
		parent   string
		from, to []string
		toAll    bool
	}
	var fks []*fk
	lastID := -1
	for frows.Next() {
		var id int
		var parent, from string
		var to sql.NullString
		if err := frows.Scan(&id, &parent, &from, &to); err != nil {
			frows.Close()
			return "", err
		}
		if id != lastID {
			fks = append(fks, &fk{parent: parent, toAll: true})
			lastID = id
		}
		f := fks[len(fks)-1]
		f.from = append(f.from, sfIdent(from))
		if to.Valid {
			f.to = append(f.to, sfIdent(to.String))
		} else {
			f.toAll = false // references the parent's primary key
		}
	}
	frows.Close()
	if err := frows.Err(); err != nil {
		return "", err
	}
	for _, f := range fks {
		line := "    FOREIGN KEY (" + strings.Join(f.from, ", ") + ") REFERENCES " + sfIdent(f.parent)
		if f.toAll && len(f.to) > 0 {
			line += " (" + strings.Join(f.to, ", ") + ")"
		}
		lines = append(lines, line)
	}

	// Features with no Snowflake equivalent.
	if checkRe.MatchString(origSQL) {
		notes = append(notes, "CHECK constraints were left out; Snowflake does not support them.")
	}
	trows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'trigger' AND tbl_name = ? ORDER BY name`, table)
	if err != nil {
		return "", fmt.Errorf("read triggers: %w", err)
	}
	for trows.Next() {
		var n string
		if err := trows.Scan(&n); err != nil {
			trows.Close()
			return "", err
		}
		notes = append(notes, fmt.Sprintf("trigger %s was left out; Snowflake does not support triggers.", n))
	}
	trows.Close()
	if err := trows.Err(); err != nil {
		return "", err
	}
	for _, c := range cols {
		if c.typ == "BINARY" {
			notes = append(notes, "BINARY columns load from hex by default (matches -blob hex); with -blob base64 set BINARY_FORMAT = BASE64 in the file format.")
			break
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "-- Snowflake DDL for SQLite table %s\n", quoteIdent(table))
	b.WriteString("-- PRIMARY KEY, UNIQUE and FOREIGN KEY are recorded but not enforced by Snowflake; NOT NULL is enforced.\n")
	for _, n := range notes {
		b.WriteString("-- NOTE: " + n + "\n")
	}
	b.WriteString("\nCREATE TABLE IF NOT EXISTS " + sfIdent(table) + " (\n")
	b.WriteString(strings.Join(lines, ",\n"))
	b.WriteString("\n);\n")
	return b.String(), nil
}
