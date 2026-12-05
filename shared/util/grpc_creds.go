package util

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

// TLSConfig holds the files needed to secure inter-service gRPC traffic.
// CertFile and KeyFile are used by servers; CAFile is used by clients to verify
// the server certificate (when empty, the system roots are used).
type TLSConfig struct {
	CertFile string
	KeyFile  string
	CAFile   string
}

// TLSRequired reports whether gRPC must use TLS in the given environment.
// Development runs without TLS; every other environment does not.
func TLSRequired(environment string) bool {
	return environment != "development"
}

// ServerOptions returns the gRPC server options needed for the environment.
// Outside development it requires a certificate and key, so a misconfigured
// deployment fails at startup instead of serving plaintext.
func ServerOptions(environment string, cfg TLSConfig) ([]grpc.ServerOption, error) {
	if !TLSRequired(environment) {
		return nil, nil
	}

	if cfg.CertFile == "" || cfg.KeyFile == "" {
		return nil, fmt.Errorf("gRPC TLS is required outside development: set GRPC_TLS_CERT_FILE and GRPC_TLS_KEY_FILE")
	}

	creds, err := credentials.NewServerTLSFromFile(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("failed to load gRPC server TLS credentials: %w", err)
	}

	return []grpc.ServerOption{grpc.Creds(creds)}, nil
}

// ClientCredentials returns the transport credentials for the environment.
// Outside development it verifies the server against cfg.CAFile, or the system
// roots when it isn't set.
func ClientCredentials(environment string, cfg TLSConfig) (credentials.TransportCredentials, error) {
	if !TLSRequired(environment) {
		return insecure.NewCredentials(), nil
	}

	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		roots = x509.NewCertPool()
	}

	if cfg.CAFile != "" {
		pem, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("failed to read gRPC CA file: %w", err)
		}
		if !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no certificates found in gRPC CA file %s", cfg.CAFile)
		}
	}

	return credentials.NewTLS(&tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}), nil
}
