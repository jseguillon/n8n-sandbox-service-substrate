// This file keeps daemon TLS separate from the remote adapter's gRPC credentials.
package remote

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"

	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
)

const connectAuthorityHeader = "X-N8n-Remote-Connect-Authority"

var workspaceAuthority = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}:8081$`)

type daemonTransport struct {
	origin        *url.URL
	direct        *http.Transport
	connect       bool
	connectHeader string
}

func newDaemonTransport(cfg Config) (http.RoundTripper, error) {
	if cfg.DaemonOrigin == "" && cfg.DaemonCAFile == "" && cfg.DaemonClientBundle == "" && !cfg.DaemonConnect && cfg.DaemonConnectHeader == "" {
		return runnerruntime.NoProxyTransport, nil
	}
	connectHeader := http.CanonicalHeaderKey(cfg.DaemonConnectHeader)
	if connectHeader != "" {
		_, refused := refusedHeaders[connectHeader]
		if !cfg.DaemonConnect || !httpguts.ValidHeaderFieldName(connectHeader) || refused ||
			connectHeader == http.CanonicalHeaderKey(connectAuthorityHeader) || connectHeader == "Authorization" ||
			connectHeader == "Cookie" || connectHeader == "X-Api-Key" {
			return nil, errors.New("invalid daemon CONNECT routing header")
		}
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
	base := runnerruntime.NoProxyTransport.Clone()
	base.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12, GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
		data, err := os.ReadFile(cfg.DaemonClientBundle)
		if err != nil {
			return nil, err
		}
		identity, err := tls.X509KeyPair(data, data)
		return &identity, err
	}}
	return &daemonTransport{origin: origin, direct: base, connect: cfg.DaemonConnect, connectHeader: connectHeader}, nil
}

func (t *daemonTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Scheme != "https" || !strings.EqualFold(request.URL.Host, t.origin.Host) || request.URL.User != nil {
		return nil, errors.New("daemon endpoint does not match the configured TLS origin")
	}
	if !t.connect {
		return t.direct.RoundTrip(request)
	}
	authority := request.Header.Get(connectAuthorityHeader)
	if !workspaceAuthority.MatchString(authority) {
		return nil, errors.New("invalid workspace CONNECT authority")
	}
	routeValue := ""
	if t.connectHeader != "" {
		routeValue = request.Header.Get(t.connectHeader)
		if routeValue == "" {
			return nil, errors.New("missing daemon CONNECT routing header")
		}
	}
	outbound := request.Clone(request.Context())
	outbound.URL.Scheme = "http"
	outbound.URL.Host = authority
	outbound.Host = authority
	outbound.Header.Del(connectAuthorityHeader)
	if t.connectHeader != "" {
		outbound.Header.Del(t.connectHeader)
	}
	// A fresh tunnel per request avoids accidentally reusing another Actor's connection.
	inner := &http.Transport{DisableKeepAlives: true, ResponseHeaderTimeout: t.direct.ResponseHeaderTimeout,
		DialContext: func(ctx context.Context, _ string, _ string) (net.Conn, error) {
			return t.dialTunnel(ctx, authority, routeValue)
		},
	}
	return inner.RoundTrip(outbound)
}

func (t *daemonTransport) dialTunnel(ctx context.Context, authority, routeValue string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	address := t.origin.Host
	if t.origin.Port() == "" {
		address = net.JoinHostPort(t.origin.Hostname(), "443")
	}
	tlsConfig := t.direct.TLSClientConfig.Clone()
	tlsConfig.ServerName = t.origin.Hostname()
	dialer := tls.Dialer{Config: tlsConfig}
	connection, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	stopCancel := context.AfterFunc(ctx, func() { _ = connection.Close() })
	established := false
	defer func() {
		stopCancel()
		if !established {
			_ = connection.Close()
		}
	}()
	request := &http.Request{Method: http.MethodConnect, URL: &url.URL{Host: authority}, Host: authority, Header: make(http.Header)}
	// Forward only trusted endpoint headers to CONNECT, never workspace request data.
	if t.connectHeader != "" {
		request.Header.Set(t.connectHeader, routeValue)
	}
	if err = request.Write(connection); err != nil {
		return nil, err
	}
	reader := bufio.NewReader(connection)
	response, err := http.ReadResponse(reader, request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("daemon CONNECT rejected: %d", response.StatusCode)
	}
	if !stopCancel() {
		return nil, ctx.Err()
	}
	established = true
	return &bufferedTunnel{Conn: connection, reader: reader}, nil
}

type bufferedTunnel struct {
	net.Conn
	reader *bufio.Reader
}

func (tunnel *bufferedTunnel) Read(data []byte) (int, error) { return tunnel.reader.Read(data) }
