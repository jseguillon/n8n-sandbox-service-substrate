// Command substrate-adapter serves a single-runner, offline Agent Substrate POC.
package main

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"

	"github.com/n8n-io/sandbox-service/internal/runner/runtime/remote/pb"
	"github.com/n8n-io/sandbox-service/internal/substrateadapter"
	ate "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type tokenFile string

func (token tokenFile) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	raw, err := os.ReadFile(string(token))
	if err != nil {
		return nil, err
	}
	value := strings.TrimSpace(string(raw))
	if value == "" {
		return nil, errors.New("empty ATE token projection")
	}
	return map[string]string{"authorization": "Bearer " + value}, nil
}

func (tokenFile) RequireTransportSecurity() bool { return true }

func main() {
	if err := run(); err != nil {
		slog.Error("substrate adapter stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	if os.Getenv("SUBSTRATE_ADAPTER_TRUSTED_LAB") != "true" {
		return errors.New("set SUBSTRATE_ADAPTER_TRUSTED_LAB=true only for a dedicated trusted lab; not a production-conformant runtime")
	}
	token := os.Getenv("SUBSTRATE_ADAPTER_TOKEN")
	if len(token) < 32 || strings.TrimSpace(token) != token {
		return errors.New("set an adapter bearer token of at least 32 characters")
	}
	expected := "Bearer " + token
	capacity, err := strconv.ParseInt(os.Getenv("SUBSTRATE_ADAPTER_CAPACITY"), 10, 32)
	if err != nil || capacity < 1 {
		return errors.New("set SUBSTRATE_ADAPTER_CAPACITY to a positive integer")
	}
	address := os.Getenv("SUBSTRATE_API_ENDPOINT")
	if _, _, err = net.SplitHostPort(address); err != nil {
		return errors.New("set SUBSTRATE_API_ENDPOINT to host:port")
	}
	raw, err := os.ReadFile(os.Getenv("SUBSTRATE_CA_FILE"))
	if err != nil {
		return fmt.Errorf("read ATE CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(raw) {
		return errors.New("invalid ATE CA")
	}
	tokenPath := os.Getenv("SUBSTRATE_TOKEN_FILE")
	if tokenPath == "" {
		return errors.New("set SUBSTRATE_TOKEN_FILE")
	}
	controlConn, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12})), grpc.WithPerRPCCredentials(tokenFile(tokenPath)))
	if err != nil {
		return err
	}
	defer controlConn.Close()
	adapter, err := substrateadapter.New(ate.NewControlClient(controlConn), os.Getenv("SUBSTRATE_ATESPACE"), os.Getenv("SUBSTRATE_ACTOR_TEMPLATE"), os.Getenv("SUBSTRATE_ADAPTER_RUNNER_ID"), os.Getenv("SUBSTRATE_ROUTER_CONNECT_ORIGIN"), int32(capacity))
	if err != nil {
		return err
	}
	cert, err := tls.LoadX509KeyPair(os.Getenv("SUBSTRATE_ADAPTER_TLS_CERT_FILE"), os.Getenv("SUBSTRATE_ADAPTER_TLS_KEY_FILE"))
	if err != nil {
		return fmt.Errorf("load adapter server TLS key pair: %w", err)
	}
	authenticate := func(ctx context.Context, request any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		values := metadata.ValueFromIncomingContext(ctx, "authorization")
		if len(values) != 1 || subtle.ConstantTimeCompare([]byte(values[0]), []byte(expected)) != 1 {
			return nil, status.Error(codes.Unauthenticated, "invalid adapter bearer token")
		}
		return next(ctx, request)
	}
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13})), grpc.UnaryInterceptor(authenticate), grpc.StreamInterceptor(func(_ any, _ grpc.ServerStream, _ *grpc.StreamServerInfo, _ grpc.StreamHandler) error {
		return status.Error(codes.Unimplemented, "volume uploads are unsupported")
	}))
	pb.RegisterRemoteRuntimeServer(server, adapter)
	listenAddress := os.Getenv("SUBSTRATE_ADAPTER_LISTEN_ADDR")
	if listenAddress == "" {
		listenAddress = ":9443"
	}
	listener, err := net.Listen("tcp", listenAddress)
	if err != nil {
		return err
	}
	defer listener.Close()
	return server.Serve(listener)
}
