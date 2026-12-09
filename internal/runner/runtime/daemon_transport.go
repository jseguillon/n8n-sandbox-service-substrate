// This file selects the authenticated daemon transport for remote runtimes.
package runtime

import "net/http"

// DaemonTransport selects the same route for file requests, execs and reconnects.
// Runtimes that reach the daemon directly keep using NoProxyTransport.
func DaemonTransport(rt Runtime) http.RoundTripper {
	if provider, ok := rt.(interface{ DaemonTransport() http.RoundTripper }); ok {
		return provider.DaemonTransport()
	}
	return NoProxyTransport
}
