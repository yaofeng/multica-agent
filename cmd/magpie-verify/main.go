// Command magpie-verify is the in-container verification helper for
// tests/verify-image.sh. It is built by the Docker build stage and copied into
// the isolated verification container; it is never shipped in the runtime image.
package main

import (
	"fmt"
	"os"
)

func usage() {
	fmt.Fprintln(os.Stderr, "usage: magpie-verify <check | refresh-models <source.json> <dest.json>>")
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "check":
		os.Exit(runCheck())
	case "refresh-models":
		if len(os.Args) != 4 {
			usage()
			os.Exit(2)
		}
		if err := runRefreshModels(os.Args[2], os.Args[3]); err != nil {
			fmt.Fprintf(os.Stderr, "refresh-models: %v\n", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintf(os.Stderr, "magpie-verify: unknown command %q\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}
