package remote

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	runnerruntime "github.com/n8n-io/sandbox-service/internal/runner/runtime"
	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
)

func startDaemonMTLS(t *testing.T, server *httptest.Server) (separate, combined Config) {
	t.Helper()
	directory := t.TempDir()
	serverPair, caFile := testCA(t, directory, "daemon")
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	client := &x509.Certificate{
		SerialNumber: big.NewInt(2), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	certificate, err := x509.CreateCertificate(rand.Reader, client, client, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyBytes, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyBytes})
	writePEM := func(name string, data []byte) string {
		t.Helper()
		path := filepath.Join(directory, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	clients := x509.NewCertPool()
	if !clients.AppendCertsFromPEM(certPEM) {
		t.Fatal("load client certificate")
	}
	server.TLS = &tls.Config{Certificates: []tls.Certificate{serverPair}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clients}
	server.StartTLS()
	separate = Config{DaemonCAFile: caFile, DaemonCertFile: writePEM("tls.crt", certPEM), DaemonKeyFile: writePEM("tls.key", keyPEM)}
	bundle := writePEM("credential-bundle.pem", append(keyPEM, certPEM...))
	combined = Config{DaemonCAFile: caFile, DaemonCertFile: bundle, DaemonKeyFile: bundle}
	return separate, combined
}

func TestDaemonTransportDirectMTLS(t *testing.T) {
	serverFor := func(workspace string) *httptest.Server {
		return httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.URL.Path != "/"+workspace+"/healthz" || request.Header.Get("X-Workspace-Route") != workspace {
				t.Error("health check did not use the adapter's endpoint and headers")
			}
			writer.WriteHeader(http.StatusOK)
		}))
	}
	first := serverFor("first")
	defer first.Close()
	separate, combined := startDaemonMTLS(t, first)
	second := serverFor("second")
	defer second.Close()
	second.TLS = first.TLS.Clone()
	second.StartTLS()
	for name, cfg := range map[string]Config{"separate files": separate, "projected bundle": combined} {
		t.Run(name, func(t *testing.T) {
			checkDaemonEndpoints(t, cfg, first.URL, second.URL)
		})
	}
}

func checkDaemonEndpoints(t *testing.T, cfg Config, firstURL, secondURL string) {
	t.Helper()
	transport, err := newDaemonTransport(cfg)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, firstURL+"/healthz", nil)
	checkDaemonMTLS(t, transport, request)
	runtime := &Runtime{daemonClient: &http.Client{Transport: transport, CheckRedirect: runnerruntime.RefuseRedirect}}
	for workspace, address := range map[string]string{"first": firstURL, "second": secondURL} {
		endpoint, err := parseEndpoint(&pb.DaemonEndpoint{
			BaseUrl: address + "/" + workspace,
			Headers: map[string]string{"X-Workspace-Route": workspace},
		})
		if err != nil {
			t.Fatal(err)
		}
		if status, err := runtime.probeDaemon(t.Context(), endpoint); err != nil || status != http.StatusOK {
			t.Fatalf("probe %s: HTTP %d, %v", workspace, status, err)
		}
	}
}

func checkDaemonMTLS(t *testing.T, transport http.RoundTripper, request *http.Request) {
	t.Helper()
	wrongScheme := request.Clone(t.Context())
	wrongScheme.URL.Scheme = "http"
	response, err := transport.RoundTrip(wrongScheme)
	if response != nil {
		response.Body.Close()
	}
	if err == nil || err.Error() != "daemon mTLS requires an HTTPS endpoint from the adapter" {
		t.Fatalf("expected rejection before dialing an HTTP endpoint, got %v", err)
	}
	// The same server presents a certificate valid only for 127.0.0.1.
	wrongHost := request.Clone(t.Context())
	wrongHost.URL.Host = net.JoinHostPort("localhost", request.URL.Port())
	response, err = transport.RoundTrip(wrongHost)
	if response != nil {
		response.Body.Close()
	}
	if _, ok := errors.AsType[x509.HostnameError](err); !ok {
		t.Fatalf("expected a hostname mismatch, got %v", err)
	}
}

func TestDaemonTransportDefaultsAndPartialSettings(t *testing.T) {
	transport, err := newDaemonTransport(Config{})
	if err != nil || transport != runnerruntime.NoProxyTransport {
		t.Fatalf("expected shared transport, got %T, %v", transport, err)
	}
	for _, cfg := range []Config{
		{DaemonCAFile: "ca.pem"},
		{DaemonCertFile: "cert.pem"},
		{DaemonKeyFile: "key.pem"},
	} {
		if _, err := newDaemonTransport(cfg); err == nil {
			t.Error("accepted partial daemon TLS settings")
		}
	}
}
