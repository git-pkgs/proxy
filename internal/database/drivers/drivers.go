// Package drivers registers the SQL drivers the proxy's database can use:
// modernc.org/sqlite as "sqlite" and github.com/lib/pq as "postgres".
//
// internal/database opens connections by driver name and imports no driver,
// so packages that use it build for targets the drivers don't support.
// A program that opens a database imports this package for its side effect.
package drivers

import (
	_ "github.com/lib/pq"
	_ "modernc.org/sqlite"
)
