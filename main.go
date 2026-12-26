package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/thekuwayama/el-mcp-server/tools"
)

// defaultHTTPAddr is the default listen address for the HTTP transport. It is
// bound to loopback only: the server has no authentication and set_property
// changes real device state, so exposing it to the LAN must be an explicit
// choice (e.g. -addr :8080).
const defaultHTTPAddr = "127.0.0.1:8080"

// version is the server version reported to MCP clients. Release builds set
// it with -ldflags "-X main.version=<VERSION>" (see the Makefile); plain
// go build / go install leave it as "dev".
var version = "dev"

func main() {
	transport := flag.String("transport", "stdio", "Transport type: stdio or http")
	addr := flag.String("addr", defaultHTTPAddr, "Listen address for HTTP transport (use :8080 to listen on all interfaces; there is no authentication)")
	flag.Parse()

	server := tools.NewServer(version)

	switch *transport {
	case "stdio":
		log.SetOutput(os.Stderr)
		if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
			log.Fatalf("server error: %v", err)
		}

	case "http":
		handler := newHTTPHandler(server)
		log.Printf("el-mcp-server listening on %s (HTTP/Streamable)", *addr)
		if err := http.ListenAndServe(*addr, handler); err != nil {
			log.Fatalf("http server error: %v", err)
		}

	default:
		fmt.Fprintf(os.Stderr, "unknown transport: %s (use stdio or http)\n", *transport)
		os.Exit(1)
	}
}

// statelessProtocolVersion is the first MCP protocol version without sessions.
// The SDK serves it only in stateless mode. Older clients keep using sessions,
// without which set_property could not ask them to confirm a write.
const statelessProtocolVersion = "2026-07-28"

// newHTTPHandler returns the Streamable HTTP handler wrapped with cross-origin
// protection. Binding to loopback is not an authentication boundary: without
// this, a web page open in the user's browser could send cross-origin requests
// to the local server (and e.g. call set_property). The SDK's built-in DNS
// rebinding protection only checks the Host header, so Origin /
// Sec-Fetch-Site is verified here.
func newHTTPHandler(server *mcp.Server) http.Handler {
	getServer := func(*http.Request) *mcp.Server { return server }
	stateful := mcp.NewStreamableHTTPHandler(getServer, nil)
	stateless := mcp.NewStreamableHTTPHandler(getServer, &mcp.StreamableHTTPOptions{Stateless: true})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Protocol versions are dates, so they compare as strings.
		if r.Header.Get("Mcp-Protocol-Version") >= statelessProtocolVersion {
			stateless.ServeHTTP(w, r)
			return
		}
		stateful.ServeHTTP(w, r)
	})
	return http.NewCrossOriginProtection().Handler(handler)
}
