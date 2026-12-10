// Package version says which build of the API is running.
package version

import "time"

// Revision is set at build time (deploy/update.sh):
//
//	go build -ldflags "-X github.com/nikenesx/aura-server/internal/version.Revision=..."
//
// "dev" for a build without it.
var Revision = "dev"

// Started is when this process started.
var Started = time.Now()
