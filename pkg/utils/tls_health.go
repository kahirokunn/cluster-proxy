package utils

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
)

// Verify the listener with the leaf loaded at startup. A read of the Secret
// alone cannot tell whether this process can complete a TLS handshake.
func servingTLSCheck(addr string, cert tls.Certificate) (healthz.Checker, error) {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	name, err := probeServerName(leaf)
	if err != nil {
		// Keep liveness and the config watcher running until the certificate is replaced.
		klog.Warningf("Serving TLS readiness unavailable: %v", err)
		return func(*http.Request) error { return err }, nil
	}
	dialer := tls.Dialer{Config: &tls.Config{
		MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: name,
	}}
	target := net.JoinHostPort("127.0.0.1", port)
	return func(req *http.Request) error {
		// Avoid sending repeated TLS alerts to the public listener when we
		// already know this handshake cannot pass certificate verification.
		now := time.Now()
		if now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) {
			return fmt.Errorf("serving TLS certificate is outside its validity period (%s to %s)", leaf.NotBefore, leaf.NotAfter)
		}
		ctx, cancel := context.WithTimeout(req.Context(), 500*time.Millisecond)
		defer cancel()
		conn, err := dialer.DialContext(ctx, "tcp", target)
		if err != nil {
			return fmt.Errorf("serving TLS handshake: %w", err)
		}
		conn.Close()
		return nil
	}, nil
}

// An externally issued serving certificate may omit loopback or list an
// IP literal as a DNS SAN. Verify the candidate as the TLS client will.
func probeServerName(leaf *x509.Certificate) (string, error) {
	if leaf.VerifyHostname("127.0.0.1") == nil {
		return "127.0.0.1", nil
	}
	for _, dns := range leaf.DNSNames {
		if strings.HasPrefix(dns, "*.") {
			dns = "probe" + dns[1:]
		}
		if dns != "" && !strings.Contains(dns, "*") && leaf.VerifyHostname(dns) == nil {
			return dns, nil
		}
	}
	for _, ip := range leaf.IPAddresses {
		if name := ip.String(); leaf.VerifyHostname(name) == nil {
			return name, nil
		}
	}
	return "", fmt.Errorf("serving certificate has no verifiable DNS or IP SAN")
}
