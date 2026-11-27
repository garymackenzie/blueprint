// Command bp-agent is the Blueprint edge agent (node and cluster modes).
// It is a skeleton until the P0 issues land; see docs/PLAN.md.
package main

import (
	"fmt"
	"os"

	"github.com/garymackenzie/blueprint/internal/version"
)

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "version") {
		fmt.Println("bp-agent", version.Get())
		return
	}
	fmt.Fprintln(os.Stderr, "bp-agent: not implemented yet (see docs/PLAN.md)")
	os.Exit(2)
}
