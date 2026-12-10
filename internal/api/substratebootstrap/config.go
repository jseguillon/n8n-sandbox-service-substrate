// This file configures the bootstrap Job's ATE credentials and template.
package substratebootstrap

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/n8n-io/sandbox-service/internal/substratetemplate"
	ate "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

type config struct {
	space, templateName, member               string
	endpoint, ownerToken, runnerToken, bundle string
	router                                    *url.URL
	roots                                     *x509.CertPool
	template                                  *ate.ActorTemplate
}

func loadConfig() (config, error) {
	get := func(key string) string { return strings.TrimSpace(os.Getenv("SANDBOX_API_SUBSTRATE_" + key)) }
	cfg := config{
		space: get("ATESPACE"), templateName: get("ACTOR_TEMPLATE"),
		endpoint: get("API_ENDPOINT"), ownerToken: get("BOOTSTRAP_TOKEN_FILE"), runnerToken: get("RUNNER_TOKEN_FILE"), bundle: get("ROUTER_CREDENTIAL_FILE"),
	}
	namespace, account := get("RUNNER_NAMESPACE"), get("RUNNER_SERVICE_ACCOUNT")
	if cfg.space == "" || cfg.templateName == "" || namespace == "" || account == "" || cfg.ownerToken == "" || cfg.runnerToken == "" || cfg.bundle == "" {
		return config{}, errors.New("set the Atespace, template, runner identity and credential files")
	}
	cfg.member = "user:system:serviceaccount:" + namespace + ":" + account
	template, err := substratetemplate.FromSettings(get)
	if err != nil {
		return config{}, err
	}
	cfg.template = template
	if host, port, err := net.SplitHostPort(cfg.endpoint); err != nil || host == "" || port == "" {
		return config{}, errors.New("SANDBOX_API_SUBSTRATE_API_ENDPOINT must be host:port")
	}
	router, err := url.Parse(get("ROUTER_URL"))
	if err != nil || router.Scheme != "https" || router.Hostname() == "" || router.User != nil || (router.Path != "" && router.Path != "/") || router.RawQuery != "" || router.ForceQuery || router.Fragment != "" {
		return config{}, errors.New("SANDBOX_API_SUBSTRATE_ROUTER_URL must be an HTTPS origin")
	}
	cfg.router = router
	ca, err := os.ReadFile(get("CA_FILE"))
	if err != nil {
		return config{}, fmt.Errorf("load Substrate CA: %w", err)
	}
	cfg.roots = x509.NewCertPool()
	if !cfg.roots.AppendCertsFromPEM(ca) {
		return config{}, errors.New("invalid Substrate CA bundle")
	}
	return cfg, nil
}

// tokenFile rereads the credential because the runner token is a Kubernetes projection.
type tokenFile string

func (file tokenFile) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	data, err := os.ReadFile(string(file))
	if err != nil {
		return nil, err
	}
	return map[string]string{"authorization": "Bearer " + strings.TrimSpace(string(data))}, nil
}

func (tokenFile) RequireTransportSecurity() bool { return true }

func (cfg config) control(token string) (ate.ControlClient, func() error, error) {
	conn, err := grpc.NewClient("dns:///"+cfg.endpoint,
		grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: cfg.roots, MinVersion: tls.VersionTLS12})),
		grpc.WithPerRPCCredentials(tokenFile(token)))
	if err != nil {
		return nil, nil, err
	}
	return ate.NewControlClient(conn), conn.Close, nil
}

func (cfg config) checkRouter(ctx context.Context, ref *ate.ObjectRef) error {
	bundle, err := os.ReadFile(cfg.bundle)
	if err != nil {
		return fmt.Errorf("read runner PodIdentity bundle: %w", err)
	}
	cert, err := tls.X509KeyPair(bundle, bundle)
	if err != nil {
		return fmt.Errorf("parse runner PodIdentity bundle: %w", err)
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: cfg.roots, MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	target := *cfg.router
	target.Path = "/healthz"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("ate-target-actor", ref.Atespace+"/"+ref.Name)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("router TLS or connectivity check failed; verify the runner SPIFFE allowlist and router trust: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("router probe returned HTTP %d; verify the runner SPIFFE allowlist and Actor health", resp.StatusCode)
	}
	var health struct{ Status string }
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&health); err != nil || health.Status != "ok" {
		return errors.New("router probe did not return the sandbox daemon health response")
	}
	return nil
}
