// Command runtime-manager is the single runtime management binary for the
// Multica container: render-config (Milestone 1), web-init and serve (Milestone
// 2 Web admin service). The symlink /usr/local/bin/render-config keeps
// compatibility with existing callers.
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/yaofeng/multica-agent/internal/render"
	"github.com/yaofeng/multica-agent/internal/web"
)

func main() {
	program := filepath.Base(os.Args[0])
	if program == "render-config" {
		os.Exit(render.Run(render.LoadConfig()))
	}
	if program == "multica-codex-wrapper" {
		os.Exit(web.RunToolWrapper("codex", os.Args[1:]))
	}
	if program == "multica-dsh-wrapper" {
		os.Exit(web.RunToolWrapper("dsh", os.Args[1:]))
	}
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: runtime-manager <render-config|serve|web-init|runtime-gate|install-cli|harness-init|version>")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "render-config":
		os.Exit(render.Run(render.LoadConfig()))
	case "serve":
		os.Exit(web.RunServe(web.LoadConfig()))
	case "web-init":
		os.Exit(web.RunInit(web.LoadConfig(), os.Args[2:]))
	case "runtime-gate":
		os.Exit(web.RunGate(web.LoadConfig(), os.Args[2:]))
	case "install-cli":
		os.Exit(web.RunInstallCLI(web.LoadConfig(), os.Args[2:]))
	case "harness-init":
		os.Exit(web.RunHarnessInit(web.LoadConfig()))
	case "version":
		fmt.Println(web.VersionLabel(web.CurrentVersion()))
	case "web-upgrade-helper":
		os.Exit(web.RunUpgradeHelper(web.LoadConfig(), os.Args[2:]))
	default:
		fmt.Fprintf(os.Stderr, "runtime-manager: unknown command %q\n", os.Args[1])
		os.Exit(2)
	}
}
