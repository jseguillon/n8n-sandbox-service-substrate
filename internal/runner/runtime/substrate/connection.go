// Package substrate runs sandbox daemons as Actors on an ATE worker pool.
package substrate

import (
	"context"
	"crypto/sha256"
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

	"github.com/google/uuid"
	ate "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/n8n-io/sandbox-service/internal/runner/config"
	rt "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	"github.com/n8n-io/sandbox-service/internal/substratetemplate"
)

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// tokenFile reads the projected token for each RPC so rotation needs no restart.
type tokenFile string

func (t tokenFile) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	b, err := os.ReadFile(string(t))
	if err != nil {
		return nil, err
	}
	return map[string]string{"authorization": "Bearer " + strings.TrimSpace(string(b))}, nil
}
func (tokenFile) RequireTransportSecurity() bool { return true }

// routerTransport resolves only runner-created logical daemon URLs. Never dial the logical host.
type routerTransport struct {
	host      string
	space     string
	prefix    string
	transport *http.Transport
}

// RoundTrip uses the logical host to select an Actor on the configured router.
// Build fresh headers so neither caller credentials nor a caller's target reach the router.
func (t *routerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	id, ok := strings.CutPrefix(req.URL.Host, t.prefix)
	id = strings.TrimPrefix(id, "web-")
	parsed, err := uuid.Parse(id)
	if !ok || err != nil || parsed.String() != id || req.URL.Scheme != "https" || req.URL.User != nil {
		return nil, errors.New("invalid Substrate daemon target")
	}
	out := req.Clone(req.Context())
	out.URL.Host = t.host
	out.Host = t.host
	out.Header = make(http.Header)
	if ct := req.Header.Get("Content-Type"); ct != "" {
		out.Header.Set("Content-Type", ct)
	}
	out.Trailer = nil
	out.Header.Set("ate-target-actor", t.space+"/"+req.URL.Host)
	return t.transport.RoundTrip(out)
}

// New configures token authentication for the Control API and client TLS for the router.
// Both trust the configured CA bundle. Prepare checks the template separately.
func New(cfg *config.Config) (rt.Runtime, error) {
	if cfg.SandboxKinds.Has(rt.KindCode) {
		return nil, rt.ErrCodeSandboxesUnsupported
	}
	get := func(k string) string { return strings.TrimSpace(os.Getenv("SUBSTRATE_" + k)) }
	space, template := get("ATESPACE"), get("ACTOR_TEMPLATE")
	if !dnsLabel.MatchString(space) || !dnsLabel.MatchString(template) || cfg.RunnerID == "" {
		return nil, errors.New("set a Substrate Atespace, ActorTemplate and stable runner ID")
	}
	var expected *ate.ActorTemplate
	if get("VERIFY_MANAGED_TEMPLATE") == "true" {
		var err error
		expected, err = substratetemplate.FromSettings(get)
		if err != nil {
			return nil, fmt.Errorf("load managed ActorTemplate configuration: %w", err)
		}
	}
	endpoint := get("API_ENDPOINT")
	var hosts []string
	for host := range strings.SplitSeq(get("PUBLIC_WEB_HOSTS"), ",") {
		host = strings.TrimSpace(host)
		if host == "" {
			continue
		}
		if host == "*" && get("PUBLIC_WEB_HOSTS") == "*" {
			hosts = append(hosts, host)
			continue
		}
		if len(host) > 253 || !strings.Contains(host, ".") || net.ParseIP(host) != nil {
			return nil, errors.New("expected exact public DNS hostnames")
		}
		for label := range strings.SplitSeq(host, ".") {
			if !dnsLabel.MatchString(label) {
				return nil, errors.New("invalid public DNS hostname")
			}
		}
		hosts = append(hosts, host)
	}
	if _, _, err := net.SplitHostPort(endpoint); err != nil {
		return nil, errors.New("SUBSTRATE_API_ENDPOINT must be host:port")
	}
	router, err := url.Parse(get("ROUTER_URL"))
	if err != nil || router.Scheme != "https" || router.Hostname() == "" || router.User != nil || router.Path != "" && router.Path != "/" || router.RawQuery != "" || router.Fragment != "" {
		return nil, errors.New("SUBSTRATE_ROUTER_URL must be an HTTPS origin")
	}
	ca, err := os.ReadFile(get("CA_FILE"))
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("invalid Substrate CA bundle")
	}
	bundle := get("ROUTER_CREDENTIAL_FILE")
	token := get("TOKEN_FILE")
	if bundle == "" || token == "" {
		return nil, errors.New("mount the Substrate token and router credential files")
	}
	conn, err := grpc.NewClient("dns:///"+endpoint, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12})), grpc.WithPerRPCCredentials(tokenFile(token)))
	if err != nil {
		return nil, err
	}
	// Read the certificate and key from one projection so a handshake uses a matching pair.
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12, GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
		data, err := os.ReadFile(bundle) // #nosec G304 -- The operator selects this projected credential file at startup.
		if err != nil {
			return nil, err
		}
		cert, err := tls.X509KeyPair(data, data)
		return &cert, err
	}}, IdleConnTimeout: 30 * time.Second, TLSHandshakeTimeout: 10 * time.Second}
	// A stable prefix lets a restarted runner find its Actors. Leave room for the sandbox UUID.
	prefix := fmt.Sprintf("sb-%x-", sha256.Sum256([]byte(cfg.RunnerID)))[:19] + "-"
	return &Runtime{client: ate.NewControlClient(conn), conn: conn, space: space, template: template, expectedTemplate: expected, previousTemplate: get("PREVIOUS_ACTOR_TEMPLATE"), total: cfg.CapacityTotal, router: &routerTransport{host: router.Host, space: space, prefix: prefix, transport: transport}, ready: make(chan struct{}), publicHosts: hosts}, nil
}
