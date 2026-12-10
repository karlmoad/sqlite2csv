// sqlite2csv exports every table in a SQLite database file to its own CSV file.
// Each output file is named after the table it came from: <table>.csv
//
// Usage:
//
//	sqlite2csv [-out DIR] [-blob hex|base64|raw] [-null TEXT] [-header=true] [-schema] database.db
//
// With -schema, a Snowflake-compatible CREATE TABLE statement for each table
// is also written to <table>.sql.
package main

import (
	"database/sql"
	"encoding/base64"
	"encoding/csv"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver, no cgo needed
)

type options struct {
	outDir   string
	blobMode string
	nullText string
	header   bool
	schema   bool
}

func main() {
	var opt options
	flag.StringVar(&opt.outDir, "out", ".", "directory to write CSV files into (created if missing)")
	flag.StringVar(&opt.blobMode, "blob", "hex", "how to write BLOB values: hex, base64 or raw")
	flag.StringVar(&opt.nullText, "null", "", "text to write for NULL values")
	flag.BoolVar(&opt.header, "header", true, "write a header row of column names")
	flag.BoolVar(&opt.schema, "schema", false, "also write each table's Snowflake-compatible CREATE TABLE statement to <out>/<table>.sql")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(),
			"Usage: %s [options] <database.db>\n\nExports every table to <out>/<table>.csv.\n\nOptions:\n",
			filepath.Base(os.Args[0]))
		flag.PrintDefaults()
	}
	flag.Parse()

	if flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}
	switch opt.blobMode {
	case "hex", "base64", "raw":
	default:
		fatalf("invalid -blob value %q (use hex, base64 or raw)", opt.blobMode)
	}

	if err := run(flag.Arg(0), opt); err != nil {
		fatalf("%v", err)
	}
}

func run(dbPath string, opt options) error {
	if _, err := os.Stat(dbPath); err != nil {
		return fmt.Errorf("cannot open database: %w", err)
	}

	// Open read-only so the source file is never modified.
	dsn := "file:" + filepath.ToSlash(dbPath) + "?mode=ro"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer db.Close()

	if err := db.Ping(); err != nil {
		return fmt.Errorf("open database: %w", err)
	}

	tables, err := listTables(db)
	if err != nil {
		return err
	}
	if len(tables) == 0 {
		fmt.Println("No tables found.")
		return nil
	}

	if err := os.MkdirAll(opt.outDir, 0o755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}

	var failed []string
	for _, t := range tables {
		path := filepath.Join(opt.outDir, fileNameFor(t)+".csv")
		n, err := exportTable(db, t, path, opt)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: table %q: %v\n", t, err)
			failed = append(failed, t)
			continue
		}
		fmt.Printf("%-30s -> %s (%d rows)\n", t, path, n)

		if opt.schema {
			sqlPath := filepath.Join(opt.outDir, fileNameFor(t)+".sql")
			if err := exportSchema(db, t, sqlPath); err != nil {
				fmt.Fprintf(os.Stderr, "error: table %q schema: %v\n", t, err)
				failed = append(failed, t)
				continue
			}
			fmt.Printf("%-30s -> %s\n", "", sqlPath)
		}
	}

	if len(failed) > 0 {
		return fmt.Errorf("%d of %d tables failed: %s", len(failed), len(tables), strings.Join(failed, ", "))
	}
	return nil
}

// listTables returns all user tables, skipping SQLite's internal sqlite_* tables.
func listTables(db *sql.DB) ([]string, error) {
	rows, err := db.Query(`SELECT name FROM sqlite_master
		WHERE type = 'table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\'
		ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list tables: %w", err)
	}
	defer rows.Close()

	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

func exportTable(db *sql.DB, table, path string, opt options) (count int, err error) {
	rows, err := db.Query("SELECT * FROM " + quoteIdent(table))
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return 0, err
	}

	f, err := os.Create(path)
	if err != nil {
		return 0, err
	}
	defer func() {
		if cerr := f.Close(); err == nil && cerr != nil {
			err = cerr
		}
	}()

	w := csv.NewWriter(f)

	if opt.header {
		if err := w.Write(cols); err != nil {
			return 0, err
		}
	}

	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	record := make([]string, len(cols))

	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return count, err
		}
		for i, v := range vals {
			record[i] = formatValue(v, opt)
		}
		if err := w.Write(record); err != nil {
			return count, err
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return count, err
	}

	w.Flush()
	return count, w.Error()
}

// exportSchema writes a Snowflake-compatible CREATE TABLE statement for the
// table to path (see snowflake.go).
func exportSchema(db *sql.DB, table, path string) error {
	ddl, err := snowflakeDDL(db, table)
	if err != nil {
		return err
	}
	return os.WriteFile(path, []byte(ddl), 0o644)
}

func formatValue(v any, opt options) string {
	switch x := v.(type) {
	case nil:
		return opt.nullText
	case []byte:
		switch opt.blobMode {
		case "base64":
			return base64.StdEncoding.EncodeToString(x)
		case "raw":
			return string(x)
		default:
			return hex.EncodeToString(x)
		}
	case string:
		return x
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case bool:
		if x {
			return "1"
		}
		return "0"
	case time.Time:
		return x.Format(time.RFC3339Nano)
	default:
		return fmt.Sprint(x)
	}
}

// quoteIdent safely quotes a SQLite identifier (handles spaces, quotes, keywords).
func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// fileNameFor returns the table name for use as a file name. The name is kept
// as-is; only characters that no file system allows (path separators, control
// characters and the few that Windows forbids) are replaced with '_'.
func fileNameFor(table string) string {
	var b strings.Builder
	for _, r := range table {
		switch {
		case r < 0x20, strings.ContainsRune(`/\:*?"<>|`, r):
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}
	name := b.String()
	if name == "" || name == "." || name == ".." {
		name = "_" + name
	}
	return name
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "sqlite2csv: "+format+"\n", args...)
	os.Exit(1)
}
