package util

import (
	"errors"
	"fmt"

	"github.com/spf13/pflag"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	proxyv1alpha1 "open-cluster-management.io/cluster-proxy/pkg/apis/proxy/v1alpha1"
)

// ValidateProxyServerEntrypoint keeps hub status and agent manifest generation
// consistent about how the agent can reach the proxy-server.
func ValidateProxyServerEntrypoint(entrypoint *proxyv1alpha1.ManagedProxyConfigurationProxyServerEntrypoint) error {
	if entrypoint == nil {
		return nil
	}
	switch entrypoint.Type {
	case proxyv1alpha1.EntryPointTypeHostname:
		if entrypoint.Hostname == nil || entrypoint.Hostname.Value == "" {
			return fmt.Errorf("entrypoint type Hostname requires hostname.value")
		}
	case proxyv1alpha1.EntryPointTypeLoadBalancerService:
		if entrypoint.LoadBalancerService == nil {
			return fmt.Errorf("entrypoint type LoadBalancerService requires loadBalancerService")
		}
	}
	return nil
}

// ErrLoadBalancerPort indicates a mismatch that a Service update can resolve.
var ErrLoadBalancerPort = errors.New("incompatible load balancer port")

// ProxyServerAgentPort resolves the ANP listener and checks that the
// configured entrypoint routes to it before either workload is updated.
func ProxyServerAgentPort(server *proxyv1alpha1.ManagedProxyConfigurationProxyServer, loadBalancer *corev1.Service) (int32, error) {
	flags := pflag.NewFlagSet("proxy-server", pflag.ContinueOnError)
	flags.ParseErrorsAllowlist.UnknownFlags = true
	port := flags.Int32("agent-port", 8091, "")
	if err := flags.Parse(server.AdditionalArgs); err != nil {
		return 0, fmt.Errorf("proxy-server flags: %w", err)
	}
	if *port < 1024 || *port > 49151 {
		return 0, fmt.Errorf("proxy-server --agent-port=%d outside ANP range 1024-49151", *port)
	}
	return *port, validateAgentPort(server.Entrypoint, loadBalancer, *port)
}

func validateAgentPort(entrypoint *proxyv1alpha1.ManagedProxyConfigurationProxyServerEntrypoint, loadBalancer *corev1.Service, agentPort int32) error {
	if entrypoint != nil && entrypoint.Type == proxyv1alpha1.EntryPointTypeHostname {
		return nil
	}
	if entrypoint != nil && loadBalancer != nil {
		port := entrypoint.Port
		if port == 0 {
			port = 8091
		}
		for _, servicePort := range loadBalancer.Spec.Ports {
			if servicePort.Port != port || (servicePort.Protocol != "" && servicePort.Protocol != corev1.ProtocolTCP) {
				continue
			}
			target := servicePort.TargetPort
			if target.Type == intstr.Int && target.IntVal == 0 {
				target = intstr.FromInt32(port)
			}
			if target == intstr.FromInt32(agentPort) {
				return nil
			}
			return fmt.Errorf("%w: Service %s port %d targets %s, expected --agent-port=%d", ErrLoadBalancerPort, loadBalancer.Name, port, target.String(), agentPort)
		}
		return fmt.Errorf("%w: Service %s has no TCP port %d", ErrLoadBalancerPort, loadBalancer.Name, port)
	}
	if agentPort != 8091 {
		return fmt.Errorf("--agent-port=%d must match the Service or PortForward target port 8091", agentPort)
	}
	return nil
}
