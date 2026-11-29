// gen-app-info prints, as NDJSON sorted by tool name, the MCP Apps UI metadata
// (tool name, ui:// resource URI and its MIME type) that the render_*_ui tools
// declare. It reads the registration table directly instead of going through
// the MCP protocol, so its output is the expected value that the inspect-apps
// target in the Makefile compares with what MCP Inspector observes over the
// wire.
//
// Run from the repository root:
//
//	go run ./cmd/gen-app-info
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/thekuwayama/el-mcp-server/tools"
)

func main() {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	for _, t := range tools.AppTools() {
		if err := enc.Encode(t); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
}
