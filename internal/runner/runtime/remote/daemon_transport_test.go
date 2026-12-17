package remote

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDaemonTransportPinsTLSOriginAndConnectsToWorkspace(t *testing.T) {
	router := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, req *http.Request) {
		if len(req.TLS.PeerCertificates) != 1 || req.Method != http.MethodConnect || req.Host != "actor-a:8081" ||
			req.Header.Get("X-Workspace-Route") != "lab/actor-a" || req.Header.Get("Authorization") != "" {
			t.Errorf("wrong CONNECT method, host, routing header or client authentication")
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		connection, buffers, err := http.NewResponseController(writer).Hijack()
		if err != nil {
			t.Errorf("hijack CONNECT: %v", err)
			return
		}
		defer connection.Close()
		if _, err = buffers.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
		if err = buffers.Flush(); err != nil {
			return
		}
		workspace, err := http.ReadRequest(buffers.Reader)
		if err != nil {
			t.Errorf("read workspace request: %v", err)
			return
		}
		if workspace.URL.Path != "/healthz" || workspace.Header.Get(connectAuthorityHeader) != "" || workspace.Header.Get("X-Workspace-Route") != "" {
			t.Errorf("wrong workspace request path or leaked tunnel metadata")
		}
		_, _ = fmt.Fprint(connection, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
	}))
	router.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	router.StartTLS()
	defer router.Close()
	caFile, bundleFile := daemonTestCredentials(t, router)
	transport, err := newDaemonTransport(Config{DaemonOrigin: router.URL, DaemonCAFile: caFile, DaemonClientBundle: bundleFile, DaemonConnect: true, DaemonConnectHeader: "X-Workspace-Route"})
	if err != nil {
		t.Fatal(err)
	}
	wrongOrigin, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://wrong.example/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = transport.RoundTrip(wrongOrigin); err == nil {
		t.Fatal("wrong origin accepted")
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, router.URL+"/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(connectAuthorityHeader, "actor-a:8081")
	if _, err = transport.RoundTrip(req); err == nil {
		t.Fatal("missing CONNECT routing header accepted")
	}
	req.Header.Set("X-Workspace-Route", "lab/actor-a")
	req.Header.Set("Authorization", "must-not-reach-router")
	response, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || string(body) != "ok" {
		t.Fatalf("round trip: %q, %v", body, err)
	}
}

func daemonTestCredentials(t *testing.T, server *httptest.Server) (string, string) {
	t.Helper()
	directory := t.TempDir()
	caFile := filepath.Join(directory, "ca.pem")
	bundleFile := filepath.Join(directory, "client.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	raw, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyBytes, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	data := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: raw}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyBytes})...)
	if err = os.WriteFile(bundleFile, data, 0600); err != nil {
		t.Fatal(err)
	}
	return caFile, bundleFile
}

func TestDaemonTransportUsesDirectHTTPSWithClientCertificate(t *testing.T) {
	daemon := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.Path != "/healthz" || len(request.TLS.PeerCertificates) != 1 {
			t.Error("expected direct HTTPS with a client certificate")
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	}))
	daemon.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	daemon.StartTLS()
	defer daemon.Close()

	caFile, bundleFile := daemonTestCredentials(t, daemon)
	transport, err := newDaemonTransport(Config{DaemonOrigin: daemon.URL, DaemonCAFile: caFile, DaemonClientBundle: bundleFile})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, daemon.URL+"/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("direct HTTPS returned HTTP %d", response.StatusCode)
	}
}
