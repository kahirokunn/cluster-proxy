package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
	"k8s.io/klog/v2/textlogger"

	"open-cluster-management.io/addon-framework/pkg/lease"
	"open-cluster-management.io/cluster-proxy/pkg/common"
	"open-cluster-management.io/cluster-proxy/pkg/util"

	ctrl "sigs.k8s.io/controller-runtime"
)

var (
	hubKubeconfig               string
	clusterName                 string
	proxyServerNamespace        string
	enablePortForwardProxy      bool
	enableProxyAgentHealthCheck bool
	proxyAgentHealthPort        int
)

// envKeyPodNamespace represents the environment variable key for the addon agent namespace.
const envKeyPodNamespace = "POD_NAMESPACE"

// Lease updates optionally follow the same readiness endpoint as the kubelet.
func checkProxyAgentReadiness(port int) func() bool {
	url := fmt.Sprintf("http://localhost:%d/readyz", port)
	client := &http.Client{Timeout: 5 * time.Second}
	return func() bool {
		resp, err := client.Get(url)
		if err != nil {
			klog.V(4).Infof("Failed to check proxy-agent readiness: %v", err)
			return false
		}
		defer resp.Body.Close()

		if resp.StatusCode == http.StatusOK {
			return true
		}
		klog.V(4).Infof("Proxy-agent not ready, status code: %d", resp.StatusCode)
		return false
	}
}

func main() {

	logger := textlogger.NewLogger(textlogger.NewConfig())
	klog.SetOutput(os.Stdout)
	klog.InitFlags(flag.CommandLine)
	flag.StringVar(&hubKubeconfig, "hub-kubeconfig", "",
		"The kubeconfig to talk to hub cluster")
	flag.StringVar(&clusterName, "cluster-name", "",
		"The name of the managed cluster")
	flag.StringVar(&proxyServerNamespace, "proxy-server-namespace", "open-cluster-management-addon",
		"The namespace where proxy-server pod lives")
	flag.BoolVar(&enablePortForwardProxy, "enable-port-forward-proxy", false,
		"If true, running a local server forwarding tunnel shakes to proxy-server pods")
	flag.BoolVar(&enableProxyAgentHealthCheck, "enable-proxy-agent-health-check", true,
		"If true, check proxy-agent connection status before updating lease")
	flag.IntVar(&proxyAgentHealthPort, "proxy-agent-health-port", 8093, "Health port of the proxy-agent in this Pod")
	flag.Parse()

	// pipe controller-runtime logs to klog
	ctrl.SetLogger(logger)

	cfg, err := clientcmd.BuildConfigFromFlags("", hubKubeconfig)
	if err != nil {
		panic(err)
	}
	cfg.UserAgent = "proxy-agent-addon-agent"

	spokeClient, err := kubernetes.NewForConfig(ctrl.GetConfigOrDie())
	if err != nil {
		panic(fmt.Errorf("failed to create spoke client, err: %w", err))
	}
	addonAgentNamespace := os.Getenv("POD_NAMESPACE")
	if len(addonAgentNamespace) == 0 {
		panic(fmt.Sprintf("Pod namespace is empty, please set the ENV for %s", envKeyPodNamespace))
	}

	var healthCheckFuncs []func() bool
	if enableProxyAgentHealthCheck {
		klog.Infof("Proxy-agent health check enabled, lease will only update when proxy-agent is connected")
		healthCheckFuncs = []func() bool{checkProxyAgentReadiness(proxyAgentHealthPort)}
	}
	leaseUpdater := lease.NewLeaseUpdater(
		spokeClient,
		common.AddonName,
		addonAgentNamespace,
		healthCheckFuncs...,
	).WithHubLeaseConfig(cfg, clusterName)

	ctx := ctrl.SetupSignalHandler()

	readiness := &atomic.Value{}
	readiness.Store(true)
	var stopPortForward func()
	if enablePortForwardProxy {
		readiness.Store(false)
		klog.Infof("Running local port-forward proxy")
		rr := util.NewRoundRobinLocalProxy(
			cfg,
			readiness,
			proxyServerNamespace,
			common.LabelKeyComponentName+"="+common.ComponentNameProxyServer,
			8091,
		)
		stopPortForward, err = rr.Listen(ctx)
		if err != nil {
			panic(err)
		}
	}

	go leaseUpdater.Start(ctx)
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		if ctx.Err() == nil && !readiness.Load().(bool) {
			http.Error(w, "local listener stopped", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if ctx.Err() != nil || !readiness.Load().(bool) {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	server := &http.Server{Addr: ":8888", Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	context.AfterFunc(ctx, func() {
		// Keep liveness available and readiness false while existing tunnels drain.
		if stopPortForward != nil {
			stopPortForward()
		}
		server.Close()
	})
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		klog.Fatalf("serving addon-agent probes: %v", err)
	}
}
