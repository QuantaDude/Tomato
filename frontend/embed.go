// Package frontend embeds the web app's templates and static assets so the
// web binary ships as one file with no external files to lose.
package frontend

import "embed"

//go:embed templates static
var files embed.FS

// Files returns the embedded frontend tree for the webapp package.
func Files() embed.FS { return files }
