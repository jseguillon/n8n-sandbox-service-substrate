// This file opens an mTLS CONNECT tunnel to a router and then sends plain HTTP
// inside it. The workspace daemon does not need its own TLS listener.
package remote

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"golang.org/x/net/http/httpguts"
)

// connectAuthorityHeader carries tunnel setup metadata from the adapter. It is
// not an application header and must not reach the workspace daemon.
const connectAuthorityHeader = "X-N8n-Remote-Connect-Authority"

var workspaceAuthority = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}:8081$`)

type daemonConnectTransport struct {
	origin       *url.URL
	tlsTransport *http.Transport
	routeHeader  string
}

func validateDaemonConnectHeader(enabled bool, rawHeader string) (string, error) {
	connectHeader := http.CanonicalHeaderKey(rawHeader)
	if connectHeader != "" {
		_, refused := refusedHeaders[connectHeader]
		if !enabled || !httpguts.ValidHeaderFieldName(connectHeader) || refused ||
			connectHeader == http.CanonicalHeaderKey(connectAuthorityHeader) || connectHeader == "Authorization" ||
			connectHeader == "Cookie" || connectHeader == "X-Api-Key" {
			return "", errors.New("invalid daemon CONNECT routing header")
		}
	}
	return connectHeader, nil
}

func (t *daemonConnectTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	authority := request.Header.Get(connectAuthorityHeader)
	if !workspaceAuthority.MatchString(authority) {
		return nil, errors.New("invalid workspace CONNECT authority")
	}
	routeValue := ""
	if t.routeHeader != "" {
		routeValue = request.Header.Get(t.routeHeader)
		if routeValue == "" {
			return nil, errors.New("missing daemon CONNECT routing header")
		}
	}
	// The outer request is CONNECT to the router. The cloned request below is
	// ordinary HTTP to the daemon inside that tunnel. Routing headers stay on
	// the outer request; do not forward them to workspace code.
	outbound := request.Clone(request.Context())
	outbound.URL.Scheme = "http"
	outbound.URL.Host = authority
	outbound.Host = authority
	outbound.Header.Del(connectAuthorityHeader)
	if t.routeHeader != "" {
		outbound.Header.Del(t.routeHeader)
	}
	// A fresh tunnel per request avoids accidentally reusing another Actor's connection.
	inner := &http.Transport{DisableKeepAlives: true, ResponseHeaderTimeout: t.tlsTransport.ResponseHeaderTimeout,
		DialContext: func(ctx context.Context, _ string, _ string) (net.Conn, error) {
			return t.dialTunnel(ctx, authority, routeValue)
		},
	}
	return inner.RoundTrip(outbound)
}

// dialTunnel establishes the outer mTLS connection and asks the router to
// connect it to the workspace. The setup timeout does not limit an established
// stream, such as a long-running command.
func (t *daemonConnectTransport) dialTunnel(ctx context.Context, authority, routeValue string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	address := t.origin.Host
	if t.origin.Port() == "" {
		address = net.JoinHostPort(t.origin.Hostname(), "443")
	}
	tlsConfig := t.tlsTransport.TLSClientConfig.Clone()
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
	if t.routeHeader != "" {
		request.Header.Set(t.routeHeader, routeValue)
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

// bufferedTunnel preserves any tunnel bytes buffered while reading the router's
// CONNECT response, and keeps the original connection's deadlines and close.
type bufferedTunnel struct {
	net.Conn
	reader *bufio.Reader
}

func (tunnel *bufferedTunnel) Read(data []byte) (int, error) { return tunnel.reader.Read(data) }
