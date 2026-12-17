// This file configures mTLS for the runner's HTTP connection to the daemon.
// The adapter's gRPC connection only manages the workspace lifecycle. It
// returns an endpoint and routing headers, but does not carry workspace I/O.
package remote

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

// daemonOriginTransport restricts both direct HTTPS and CONNECT to the
// configured origin before the next transport can present client credentials.
type daemonOriginTransport struct {
	origin *url.URL
	next   http.RoundTripper
}

func newDaemonTransport(cfg Config) (http.RoundTripper, error) {
	if cfg.DaemonOrigin == "" && cfg.DaemonCAFile == "" && cfg.DaemonClientBundle == "" && !cfg.DaemonConnect && cfg.DaemonConnectHeader == "" {
		return runnerruntime.NoProxyTransport, nil
	}
	connectHeader, err := validateDaemonConnectHeader(cfg.DaemonConnect, cfg.DaemonConnectHeader)
	if err != nil {
		return nil, err
	}
	origin, err := url.Parse(cfg.DaemonOrigin)
	if err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil ||
		(origin.Path != "" && origin.Path != "/") || origin.RawQuery != "" || origin.Fragment != "" || cfg.DaemonCAFile == "" || cfg.DaemonClientBundle == "" {
		return nil, errors.New("set daemon HTTPS origin, CA file and client certificate bundle together")
	}
	contents, err := os.ReadFile(cfg.DaemonCAFile)
	if err != nil {
		return nil, fmt.Errorf("read daemon CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(contents) {
		return nil, errors.New("invalid daemon CA bundle")
	}
	// Clone the shared default: only this runtime should offer a client certificate.
	base := runnerruntime.NoProxyTransport.Clone()
	// The projected bundle can rotate. Read it on each new TLS handshake; an
	// existing connection keeps its negotiated identity.
	base.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12, GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
		data, err := os.ReadFile(cfg.DaemonClientBundle)
		if err != nil {
			return nil, err
		}
		identity, err := tls.X509KeyPair(data, data)
		return &identity, err
	}}
	var next http.RoundTripper = base
	if cfg.DaemonConnect {
		next = &daemonConnectTransport{origin: origin, tlsTransport: base, routeHeader: connectHeader}
	}
	return &daemonOriginTransport{origin: origin, next: next}, nil
}

func (t *daemonOriginTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Scheme != "https" || !strings.EqualFold(request.URL.Host, t.origin.Host) || request.URL.User != nil {
		return nil, errors.New("daemon endpoint does not match the configured TLS origin")
	}
	return t.next.RoundTrip(request)
}
