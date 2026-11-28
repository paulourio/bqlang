// Command rulegen regenerates the bqlint rule reference docs and the [lint]
// JSON Schema from the canonical rule registry. It runs through
// `go generate ./linter/...`.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/paulourio/bqlang/internal/rulegen"
)

func main() {
	root := flag.String("root", ".", "repository root that receives the generated files")
	flag.Parse()

	files, err := rulegen.Generate(*root)
	if err == nil {
		err = rulegen.Write(*root, files)
	}

	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
