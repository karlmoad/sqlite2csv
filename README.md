# sqlite2csv


sqlite2csv exports every table in a SQLite database file to its own CSV file.
Each output file is named after the table it came from: \<table\>.csv

Usage:
```
    sqlite2csv [-out DIR] [-blob hex|base64|raw] [-null TEXT] [-header=true] database.db
```


Build:

```
    go build -o sqlite2csv .
```