// Package walpin holds project-wide metadata.
package walpin

import (
	_ "embed"
	"strings"
)

//go:embed VERSION
var versionFile string

// Version is the released version, read from the VERSION file.
var Version = strings.TrimSpace(versionFile)
