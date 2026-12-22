// Command runtime-manager is the single runtime management binary for the
// Multica container. Milestone 1 provides the render-config subcommand; the
// symlink /usr/local/bin/render-config keeps compatibility with existing
// callers.
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/yaofeng/multica-agent/internal/render"
)

func main() {
	program := filepath.Base(os.Args[0])
	if program == "render-config" {
		os.Exit(render.Run(render.LoadConfig()))
	}
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: runtime-manager <render-config>")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "render-config":
		os.Exit(render.Run(render.LoadConfig()))
	default:
		fmt.Fprintf(os.Stderr, "runtime-manager: unknown command %q\n", os.Args[1])
		os.Exit(2)
	}
}
