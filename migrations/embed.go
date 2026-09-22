// Package migrations carries the numbered schema files, embedded so a
// release is one binary. Forward-only: recovery from a bad migration is
// restore-from-backup, which is one file copy.
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
