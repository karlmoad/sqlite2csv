# sqlite2csv


sqlite2csv exports every table in a SQLite database file to its own CSV file.
Each output file is named after the table it came from: \<table\>.csv

Usage:
```
    sqlite2csv [-out DIR] [-blob hex|base64|raw] [-null TEXT] [-header=true] [-schema] database.db
```

Options:

- out DIR: sets where the CSV files go. The default is the current folder.
- blob hex|base64|raw: sets how binary columns are written. The default is hex.
- null TEXT: sets what to write for NULL values. The default is an empty cell.
- header=false: leaves out the header row.
- schema: outputs a Snowflake compatible DDL statement for the table alongside the data file 


Dependencies:
 Golang 1.27

Build:

clone this repository

run:

```
    cd <dir>
    go mod tidy
    go build -o sqlite2csv .
```