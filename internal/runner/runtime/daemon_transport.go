// This file selects the authenticated daemon transport for remote runtimes.
package runtime

import "net/http"

// DaemonTransport is shared by file requests and execution stream reconnects.
func DaemonTransport(rt Runtime) http.RoundTripper {
	if provider, ok := rt.(interface{ DaemonTransport() http.RoundTripper }); ok {
		return provider.DaemonTransport()
	}
	return NoProxyTransport
}
