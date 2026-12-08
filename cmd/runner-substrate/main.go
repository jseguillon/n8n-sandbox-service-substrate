// The Substrate runner hosts the standard sandbox-service runner endpoints.
package main

import (
	"github.com/n8n-io/sandbox-service/internal/runner/app"
	"github.com/n8n-io/sandbox-service/internal/runner/runtime/substrate"
)

func main() { app.Main("substrate", substrate.New) }
