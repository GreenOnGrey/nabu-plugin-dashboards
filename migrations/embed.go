package migrations

import "embed"

// FS holds the goose migrations of the plugin database.
//
//go:embed *.sql
var FS embed.FS
