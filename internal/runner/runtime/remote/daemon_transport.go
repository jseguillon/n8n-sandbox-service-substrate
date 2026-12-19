// This file configures mTLS for the runner's HTTP connection to the daemon.
// The adapter's gRPC connection only manages the workspace lifecycle. It
// returns an endpoint and routing headers, but does not carry workspace I/O.
package remote

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/n8n-io/sandbox-service/internal/grpctls"
	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

// An HTTP endpoint must not silently bypass configured client authentication.
type daemonMTLSTransport struct {
	next http.RoundTripper
}

// The adapter selects each sandbox's endpoint. The runner supplies the trust
// roots and client identity, and verifies the hostname from that endpoint.
func newDaemonTransport(cfg Config) (http.RoundTripper, error) {
	if !cfg.daemonMTLSConfigured() {
		return runnerruntime.NoProxyTransport, nil
	}
	tlsConfig, err := grpctls.NewClientTLSConfig(cfg.DaemonCAFile, cfg.DaemonCertFile, cfg.DaemonKeyFile, "")
	if err != nil {
		return nil, fmt.Errorf("daemon mTLS: %w", err)
	}
	// Only this runtime should offer a client certificate.
	direct := runnerruntime.NoProxyTransport.Clone()
	direct.TLSClientConfig = tlsConfig
	return &daemonMTLSTransport{next: direct}, nil
}

func (t *daemonMTLSTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Scheme != "https" {
		if request.Body != nil {
			_ = request.Body.Close()
		}
		return nil, errors.New("daemon mTLS requires an HTTPS endpoint from the adapter")
	}
	return t.next.RoundTrip(request)
}
