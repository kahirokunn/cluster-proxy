package controllers

import (
	"crypto/tls"
	"testing"

	"github.com/stretchr/testify/assert"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	proxyv1alpha1 "open-cluster-management.io/cluster-proxy/pkg/apis/proxy/v1alpha1"
	"open-cluster-management.io/cluster-proxy/pkg/util"
	sdktls "open-cluster-management.io/sdk-go/pkg/tls"
)

func newTestConfig(replicas int32, additionalArgs ...string) *proxyv1alpha1.ManagedProxyConfiguration {
	return &proxyv1alpha1.ManagedProxyConfiguration{
		Spec: proxyv1alpha1.ManagedProxyConfigurationSpec{
			ProxyServer: proxyv1alpha1.ManagedProxyConfigurationProxyServer{
				Replicas:       replicas,
				AdditionalArgs: additionalArgs,
			},
		},
	}
}

var baseArgs = []string{
	"--server-count=3",
	"--proxy-strategies=destHost",
	"--server-ca-cert=/etc/server-ca-pki/ca.crt",
	"--server-cert=/etc/server-pki/tls.crt",
	"--server-key=/etc/server-pki/tls.key",
	"--cluster-ca-cert=/etc/server-ca-pki/ca.crt",
	"--cluster-cert=/etc/agent-pki/tls.crt",
	"--cluster-key=/etc/agent-pki/tls.key",
}

func TestProxyServerArgs_NilTLSConfig(t *testing.T) {
	args := proxyServerArgs(newTestConfig(3), nil)
	assert.Equal(t, baseArgs, args)
}

func TestProxyServerArgs_EmptyCipherSuites(t *testing.T) {
	args := proxyServerArgs(newTestConfig(3), &sdktls.TLSConfig{})
	assert.Equal(t, baseArgs, args)
}

func TestProxyServerArgs_WithCipherSuites(t *testing.T) {
	tlsConfig := &sdktls.TLSConfig{
		CipherSuites: []uint16{
			tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
		},
	}
	args := proxyServerArgs(newTestConfig(3), tlsConfig)

	expected := append(append([]string{}, baseArgs...),
		"--cipher-suites="+sdktls.CipherSuitesToString(tlsConfig.CipherSuites),
	)
	assert.Equal(t, expected, args)
}

func TestProxyServerArgs_WithAdditionalArgs(t *testing.T) {
	config := newTestConfig(3, "--extra-flag=value")
	args := proxyServerArgs(config, nil)

	expected := append(append([]string{}, baseArgs...), "--extra-flag=value")
	assert.Equal(t, expected, args)
}

func TestProxyServerArgs_WithAdditionalArgsAndCipherSuites(t *testing.T) {
	config := newTestConfig(3, "--extra-flag=value")
	tlsConfig := &sdktls.TLSConfig{
		CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256},
	}
	args := proxyServerArgs(config, tlsConfig)

	expected := append(append([]string{}, baseArgs...),
		"--extra-flag=value",
		"--cipher-suites="+sdktls.CipherSuitesToString(tlsConfig.CipherSuites),
	)
	assert.Equal(t, expected, args)
}

func TestProxyServerArgs_WithGroups(t *testing.T) {
	tlsConfig := &sdktls.TLSConfig{
		Groups: []tls.CurveID{tls.X25519, tls.CurveP256},
	}
	args := proxyServerArgs(newTestConfig(3), tlsConfig)

	expected := append(append([]string{}, baseArgs...),
		"--tls-groups="+sdktls.GroupsToString(tlsConfig.Groups),
	)
	assert.Equal(t, expected, args)
}

func TestNewProxyServerDeployment_SetsPodSecurityContext(t *testing.T) {
	config := newTestConfig(3)
	config.Name = "cluster-proxy"
	config.Spec.ProxyServer.Namespace = "test"
	config.Spec.ProxyServer.Image = "quay.io/open-cluster-management/cluster-proxy:test"

	deploy := testProxyServerDeployment(t, config, "IfNotPresent")

	expected := &corev1.PodSecurityContext{
		RunAsNonRoot: ptr.To(true),
		SeccompProfile: &corev1.SeccompProfile{
			Type: corev1.SeccompProfileTypeRuntimeDefault,
		},
	}
	assert.Equal(t, expected, deploy.Spec.Template.Spec.SecurityContext)
}

func TestTLSConfigHash_Nil(t *testing.T) {
	assert.Equal(t, "", tlsConfigHash(nil))
}

func TestTLSConfigHash_Deterministic(t *testing.T) {
	tlsConfig := &sdktls.TLSConfig{
		CipherSuites: []uint16{
			tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
		},
		MinVersion: tls.VersionTLS12,
	}
	hash1 := tlsConfigHash(tlsConfig)
	hash2 := tlsConfigHash(tlsConfig)
	assert.Equal(t, hash1, hash2)
	assert.Len(t, hash1, 16)
}

func TestTLSConfigHash_DiffersOnChange(t *testing.T) {
	config1 := &sdktls.TLSConfig{
		CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256},
	}
	config2 := &sdktls.TLSConfig{
		CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384},
	}
	assert.NotEqual(t, tlsConfigHash(config1), tlsConfigHash(config2))
}

func TestProxyServerArgs_WithUnnameableGroup(t *testing.T) {
	// A numeric code point the profile loader accepts but the bundled
	// proxy-server cannot parse: the flag must be dropped entirely rather
	// than rendered as a 0x-prefixed value that fails startup.
	tlsConfig := &sdktls.TLSConfig{
		Groups: []tls.CurveID{tls.CurveID(0x1234)},
	}
	args := proxyServerArgs(newTestConfig(3), tlsConfig)
	assert.Equal(t, baseArgs, args)
}

func TestProxyServerArgs_WithNamedAndUnnameableGroups(t *testing.T) {
	tlsConfig := &sdktls.TLSConfig{
		Groups: []tls.CurveID{tls.X25519, tls.CurveID(0x1234)},
	}
	args := proxyServerArgs(newTestConfig(3), tlsConfig)

	expected := append(append([]string{}, baseArgs...),
		"--tls-groups=x25519",
	)
	assert.Equal(t, expected, args)
}

func TestTLSConfigHash_IgnoresDroppedGroups(t *testing.T) {
	// Dropped groups must not affect the hash: the rendered args are
	// identical, so the deployment must not roll.
	namedOnly := &sdktls.TLSConfig{Groups: []tls.CurveID{tls.X25519}}
	withUnnameable := &sdktls.TLSConfig{Groups: []tls.CurveID{tls.X25519, tls.CurveID(0x1234)}}
	assert.Equal(t, tlsConfigHash(namedOnly), tlsConfigHash(withUnnameable))
}

func TestTLSConfigHash_DiffersOnGroupsOnly(t *testing.T) {
	withoutGroups := &sdktls.TLSConfig{MinVersion: tls.VersionTLS12}
	withGroups := &sdktls.TLSConfig{
		MinVersion: tls.VersionTLS12,
		Groups:     []tls.CurveID{tls.X25519, tls.CurveP256},
	}
	assert.NotEqual(t, tlsConfigHash(withoutGroups), tlsConfigHash(withGroups))
}

func TestTLSConfigHash_EmptyConfig(t *testing.T) {
	hash := tlsConfigHash(&sdktls.TLSConfig{})
	assert.NotEmpty(t, hash)
	assert.Len(t, hash, 16)
}

func TestProxyServerArgs_WithMinVersion(t *testing.T) {
	tests := []struct {
		name       string
		minVersion uint16
		expected   string
	}{
		{
			name:       "TLS12",
			minVersion: tls.VersionTLS12,
			expected:   "--tls-min-version=VersionTLS12",
		},
		{
			name:       "TLS13",
			minVersion: tls.VersionTLS13,
			expected:   "--tls-min-version=VersionTLS13",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tlsConfig := &sdktls.TLSConfig{
				MinVersion: tt.minVersion,
			}
			args := proxyServerArgs(newTestConfig(3), tlsConfig)

			expected := append(append([]string{}, baseArgs...), tt.expected)
			assert.Equal(t, expected, args)
		})
	}
}

func TestProxyServerArgs_WithMinVersionAndCipherSuites(t *testing.T) {
	tlsConfig := &sdktls.TLSConfig{
		CipherSuites: []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256},
		MinVersion:   tls.VersionTLS13,
	}
	args := proxyServerArgs(newTestConfig(3), tlsConfig)

	expected := append(append([]string{}, baseArgs...),
		"--cipher-suites="+sdktls.CipherSuitesToString(tlsConfig.CipherSuites),
		"--tls-min-version="+sdktls.VersionToString(tlsConfig.MinVersion),
	)
	assert.Equal(t, expected, args)
}

func testProxyServerDeployment(t *testing.T, config *proxyv1alpha1.ManagedProxyConfiguration, policy string) *appsv1.Deployment {
	t.Helper()
	deploy, err := newProxyServerDeployment(config, policy, nil, nil)
	requireNoError(t, err)
	return deploy
}

func TestServerProbesFollowHealthPortOverrides(t *testing.T) {
	config := newTestConfig(1)
	config.Spec.Deploy = &proxyv1alpha1.ManagedProxyConfigurationDeploy{
		Ports: proxyv1alpha1.ManagedProxyConfigurationDeployPorts{HealthServer: 8900},
	}
	deploy := testProxyServerDeployment(t, config, "IfNotPresent")
	server := deploy.Spec.Template.Spec.Containers[0]
	assert.Contains(t, server.Args, "--health-port=8900")
	assert.Equal(t, 8900, server.LivenessProbe.HTTPGet.Port.IntValue())

	config.Spec.ProxyServer.AdditionalArgs = []string{"--health-port", "8910"}
	deploy = testProxyServerDeployment(t, config, "IfNotPresent")
	server = deploy.Spec.Template.Spec.Containers[0]
	assert.Equal(t, 8910, server.LivenessProbe.HTTPGet.Port.IntValue())
	assert.Equal(t, 8910, server.StartupProbe.HTTPGet.Port.IntValue())
	assert.Equal(t, 8910, server.ReadinessProbe.HTTPGet.Port.IntValue())

	config.Spec.ProxyServer.Entrypoint = &proxyv1alpha1.ManagedProxyConfigurationProxyServerEntrypoint{Type: proxyv1alpha1.EntryPointTypeHostname}
	config.Spec.ProxyServer.AdditionalArgs = []string{"--health-bind-address=127.0.0.1", "--agent-port=9091"}
	server = testProxyServerDeployment(t, config, "IfNotPresent").Spec.Template.Spec.Containers[0]
	assert.Contains(t, server.Args, "--agent-port=9091")
	assert.Contains(t, server.ReadinessProbe.Exec.Command, "http://127.0.0.1:8900/healthz")
	assert.Equal(t, server.ReadinessProbe.Exec, server.StartupProbe.Exec)
	assert.Equal(t, server.ReadinessProbe.Exec, server.LivenessProbe.Exec)

	config.Spec.ProxyServer.AdditionalArgs = []string{"--agent-port=49152"}
	_, err := newProxyServerDeployment(config, "IfNotPresent", nil, nil)
	assert.ErrorContains(t, err, "49152")
	config.Spec.ProxyServer.AdditionalArgs = []string{"--agent-port=9091"}
	for _, mode := range []proxyv1alpha1.EntryPointType{proxyv1alpha1.EntryPointTypePortForward, proxyv1alpha1.EntryPointTypeLoadBalancerService} {
		config.Spec.ProxyServer.Entrypoint.Type = mode
		_, err := newProxyServerDeployment(config, "IfNotPresent", nil, nil)
		assert.ErrorContains(t, err, "8091")
	}

	for _, arg := range []string{
		"--health-port=0", "--health-port=8090", "--health-port=8091",
		"--admin-port=80", "--admin-port=8092", "--admin-port=8091",
		"--server-port=8095", "--server-port=8091", "--server-port=9090", "--agent-port=9091",
	} {
		_, err := newProxyServerDeployment(newTestConfig(1, arg), "IfNotPresent", nil, nil)
		assert.Error(t, err, arg)
	}
}

func TestAgentListenerMatchesExistingLoadBalancerTarget(t *testing.T) {
	config := newTestConfig(1, "--agent-port=9091")
	config.Spec.ProxyServer.Entrypoint = &proxyv1alpha1.ManagedProxyConfigurationProxyServerEntrypoint{
		Type: proxyv1alpha1.EntryPointTypeLoadBalancerService, Port: 443,
	}
	service := &corev1.Service{Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{
		{Port: 8090}, {Port: 443, TargetPort: intstr.FromInt32(9091)},
	}}}
	deployment, err := newProxyServerDeployment(config, "IfNotPresent", nil, service)
	requireNoError(t, err)
	assert.Contains(t, deployment.Spec.Template.Spec.Containers[0].Args, "--agent-port=9091")

	service.Spec.Ports[1].TargetPort = intstr.FromInt32(8091)
	_, err = newProxyServerDeployment(config, "IfNotPresent", nil, service)
	assert.ErrorIs(t, err, util.ErrLoadBalancerPort)
	service.Spec.Ports[1].Port = 8443
	_, err = newProxyServerDeployment(config, "IfNotPresent", nil, service)
	assert.ErrorContains(t, err, "no TCP port 443")
}
