// Package examples holds the agent images that `wakron init` sets up.
package examples

import "embed"

//go:embed */Dockerfile */agent-run claude-agent/CLAUDE.md
var FS embed.FS
