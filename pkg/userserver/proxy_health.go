package userserver

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
)

// Check that a new tunnel can establish its mTLS gRPC transport. A pooled
// connection can outlive its credentials. No managed cluster is dialed.
func proxyServerReadiness(addr string, config *tls.Config) healthz.Checker {
	return func(req *http.Request) error {
		ctx, cancel := context.WithTimeout(req.Context(), time.Second)
		defer cancel()
		conn, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(credentials.NewTLS(config)))
		if err != nil {
			return err
		}
		defer conn.Close()
		conn.Connect()
		for {
			state := conn.GetState()
			switch state {
			case connectivity.Ready:
				return nil
			case connectivity.TransientFailure, connectivity.Shutdown:
				return fmt.Errorf("proxy-server connection state %s", state)
			}
			if !conn.WaitForStateChange(ctx, state) {
				return fmt.Errorf("proxy-server gRPC connection: %w", ctx.Err())
			}
		}
	}
}
