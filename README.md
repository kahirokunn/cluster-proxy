# Cluster Proxy

[![License](https://img.shields.io/:license-apache-blue.svg)](http://www.apache.org/licenses/LICENSE-2.0.html)
[![Go](https://github.com/open-cluster-management-io/cluster-proxy/actions/workflows/go-presubmit.yml/badge.svg)](https://github.com/open-cluster-management-io/cluster-proxy/actions/workflows/go-presubmit.yml)

## Overview

Cluster Proxy enables secure network connectivity between hub clusters and managed clusters in Open Cluster Management (OCM) environments. It provides a solution for accessing services in managed clusters from the hub cluster, even when clusters are deployed in different networks or VPCs.

## What is Cluster Proxy?

Cluster Proxy is a pluggable addon for Open Cluster Management (OCM) built on the extensibility
provided by [addon-framework](https://github.com/open-cluster-management-io/addon-framework) 
that automates the installation of [apiserver-network-proxy](https://github.com/kubernetes-sigs/apiserver-network-proxy)
on both hub cluster and managed clusters. The network proxy establishes
reverse proxy tunnels from the managed cluster to the hub cluster, enabling 
clients from the hub network to access services in the managed clusters'
network even when all the clusters are isolated in different VPCs.

Cluster Proxy always deploys two components:

- **Addon-Manager**: Manages the installation of proxy servers (proxy ingress)
  in the hub cluster.
  
- **Addon-Agent**: Manages the installation of proxy agents for each managed 
  cluster.

When service proxying is enabled, cluster-proxy also deploys:

- **User-Server**: Accepts authenticated HTTP requests on the hub and sends
  them through the cluster-proxy tunnel.

- **Service-Proxy**: Runs beside the proxy agent on each managed cluster,
  authenticates Kubernetes API requests, and supports managed-cluster tokens,
  hub-token impersonation, and optional external OIDC ID tokens.

The overall architecture is shown below:

![Arch](./hack/picture/arch.png)

### What a Ready Pod tells you

Each container has its own startup, readiness, and liveness probes. A Pod is
Ready when all its containers are ready. For example, an agent that loses
its last tunnel makes the Pod unready while it reconnects. The kubelet can
restart a stalled container independently of its neighbors.

The [probe comparison](./hack/picture/probe-targets.svg) shows which
container answers each check. The [connection diagram](./hack/picture/probe-topology.svg)
shows which container opens each connection, and the [outage diagram](./hack/picture/probe-recovery.svg)
shows how Pod readiness changes as proxy-server replicas go offline and recover.

| Container | Default readiness endpoint | What it checks |
| --- | --- | --- |
| `proxy-server` | `8092/healthz` | The process responds after binding both gRPC listeners. The Service stays available to the first agent and to reconnecting agents. |
| `proxy-agent` | `8093/readyz` | At least one healthy connection to a proxy-server. |
| `addon-agent` | `8888/readyz` | Local initialization and, in PortForward mode, the local listener. |
| `user-server` | `8000/readyz` | Initial cache sync, a fresh TLS handshake on the HTTPS listener, and a new mTLS gRPC connection to the proxy-server Service. |
| `service-proxy` | `8000/readyz` | Authentication setup and a fresh TLS handshake on the HTTPS listener. |
| `manager` and `controllers` | `58081/readyz` and `8081/readyz` | Initial synchronization of the Secret informer and controller caches, including on standby replicas. |

The hub serves multiple managed clusters. Its readiness cannot guarantee that
a particular cluster or backend Service is reachable. The proxy-agent reports
connectivity for its own managed cluster. The kubelet probes every two
seconds to detect loss of the last tunnel quickly. During an outage, ANP
v0.37.3 logs an INFO message for each failed check, about 30 per minute
per agent at that interval. The optional Lease check uses the same endpoint.

The `controllers` and `user-server` containers share a Pod. The Service
waits for both containers to be ready. The certificate controller syncs
the signer and serving Secrets before its first successful readiness check.
Externally supplied HTTPS serving certificates must be valid for server
authentication and include a verifiable DNS or IP subject alternative name.

Startup and liveness use each container's `/healthz`. The two HTTPS proxies
become unready before draining requests on shutdown. The proxy-agent reloads
its certificate, key, and CA for new connections without restarting.

The `proxy-agent` image must support `--enable-tls-certificate-reload` and
the ANP health endpoints provided by ANP v0.37.3. The `addon-agent` image
must provide `/agent` with `--proxy-agent-health-port` and `/readyz`.
When the manager uses `spec.proxyAgent.image` for both containers, that
image must meet both requirements.

Each `spec.proxyAgent.additionalArgs` entry is one argument, for example
`--health-server-port=8088`. The agent runs as a non-root user, so choose
ports it can bind without extra capabilities. For compatibility with older
charts, the manager interprets surrounding whitespace, outer quotes and
trailing YAML comments before using an argument for the probes and the
agent. For example, `--keepalive-time=30s # tuned` sets a 30-second interval.

For a loopback-only health listener, set `--health-server-host=127.0.0.1`
in `spec.proxyAgent.additionalArgs` for the agent or `--health-bind-address=127.0.0.1`
in `spec.proxyServer.additionalArgs` for the server. The kubelet runs BusyBox
`wget` inside that ANP container. The bundled image includes it.

The proxy-server health port defaults to 8092. `spec.deploy.ports.healthServer`
changes that default, and `--health-port` in `spec.proxyServer.additionalArgs`
takes precedence. The other `spec.deploy.ports` fields do not change the
listener or Service ports. The in-cluster Service forwards proxy traffic
to port 8090. The default Services and PortForward use port 8091 for agent
connections. In PortForward mode, the agent chart checks that the final
`serviceEntryPointPort` is 8091 after applying any cluster-specific overrides
from AddOnDeploymentConfig. A `Hostname` entrypoint can route to a custom
`--agent-port`.
For an existing LoadBalancer Service, `entrypoint.port` selects the Service
port and `--agent-port` must match its TCP target. For example, a Service
that forwards port 443 to 9091 uses `entrypoint.port: 443` and `--agent-port=9091`.
The hub controller rechecks a missing LoadBalancer address or a mismatched
target port every 30 seconds. The add-on framework retries agent ManifestWork
updates independently. An agent may wait several minutes for the next retry
or the framework's 10-minute informer resync.
With `networkPolicies.enabled=true`, the chart's hub NetworkPolicy allows
ingress to proxy-server Pods on TCP ports 8090 and 8091. Both `Hostname`
and `LoadBalancerService` entrypoints need an additional ingress rule
when agents connect to a custom Pod port such as 9091.

When `spec.proxyServer.entrypoint` is omitted, agents use the in-cluster
Service, for example `proxy-entrypoint.open-cluster-management-addon:8091`.

If the entrypoint cannot be resolved, the manager renews the proxy-server,
agent-server and proxy-client certificates using the SANs from a serving
certificate mounted by that configuration's Deployment. The manager checks
the issuing CA and Service names before reusing those SANs. The certificate
does not distinguish the entrypoint address from additional SANs. Changes
to `spec.authentication.signer.selfSigned.additionalSANs`
take effect when the entrypoint resolves. If no previous names can be
verified, renewal waits. The user-server certificate has its own names and
can still be renewed.

Each ManagedProxyConfiguration owns the certificate Secrets it creates.
If two configurations request the same Secret, the current owner keeps it
while it still requests it. Otherwise the oldest configuration takes over,
with ties broken by name. This also lets a named configuration take over a
legacy Secret owned by `cluster-proxy` once the default configuration no
longer requests it. The manager repairs ownership even while waiting for a
LoadBalancer address. It adopts an ownerless TLS Secret only if the current
CA signed its leaf certificate.

Within one configuration, two certificates can share a Secret only when
their key usage and SANs match. For example, setting
`signingProxyServerSecretName` to `cluster-proxy-user-serving-cert` while
user-server is enabled causes a conflict if their SANs differ. The manager
reports `SecretConflict`, leaves the shared Secret and Deployment unchanged,
and retries after one minute. Other certificates can still rotate. If the
SAN comparison needs a pending LoadBalancer address, the manager leaves
the shared Secret untouched and rechecks the address every 30 seconds.

## Getting started

### Prerequisites

- Open Cluster Management (OCM) registration component installed
- A Kubernetes cluster serving as the hub cluster
- One or more managed Kubernetes clusters registered with the hub

### Steps

#### Installing via Helm Chart

1. Add the OCM Helm repository:

```shell
helm repo add ocm https://open-cluster-management.io/helm-charts/
helm repo update
helm search repo ocm/cluster-proxy
```

Expected output:
```
NAME                        CHART VERSION   APP VERSION   DESCRIPTION
ocm/cluster-proxy           <chart-version> <app-version> A Helm chart for Cluster-Proxy
```

2. Install the Helm chart:

```shell
helm install \
    -n open-cluster-management-addon --create-namespace \
    cluster-proxy ocm/cluster-proxy 
```

3. Verify the installation:

```shell
kubectl get pods -n open-cluster-management-addon
```

Expected output:
```
NAME                                           READY   STATUS        RESTARTS   AGE
cluster-proxy-5d8db7ddf4-265tm                 1/1     Running       0          12s
cluster-proxy-addon-manager-778f6d679f-9pndv   1/1     Running       0          33s
...
```

4. The addon will be automatically installed to your registered clusters. 
   Verify the addon installation:

```shell
kubectl get managedclusteraddon -A | grep cluster-proxy
```

Expected output:
```
NAMESPACE         NAME                     AVAILABLE   DEGRADED   PROGRESSING
<your cluster>    cluster-proxy            True                   
```

### Usage

By default, the proxy servers are running in gRPC mode so the proxy clients 
are expected to proxy through the tunnels by the [konnectivity-client](https://github.com/kubernetes-sigs/apiserver-network-proxy#clients).
Konnectivity is the underlying technique of Kubernetes' [egress-selector](https://kubernetes.io/docs/tasks/extend-kubernetes/setup-konnectivity/)
feature and an example of konnectivity client is visible [here](https://github.com/open-cluster-management-io/cluster-proxy/tree/main/examples/test-client).

In code, proxying to the managed cluster is simply a matter of overriding the 
dialer of the Kubernetes client config object, e.g.:

```go
  // Set this to the proxy entrypoint address for your deployment.
  proxyServiceAddress := "proxy-entrypoint.open-cluster-management-addon.svc:8090"

  // instantiate a gRPC proxy dialer
  tunnel, err := konnectivity.CreateSingleUseGrpcTunnel(
      context.TODO(),
      proxyServiceAddress,
      grpc.WithTransportCredentials(grpccredentials.NewTLS(proxyTLSCfg)),
  )
  cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
  if err != nil {
      return err
  }
  // The managed cluster's name.
  cfg.Host = clusterName
  // Override the default TCP dialer
  cfg.Dial = tunnel.DialContext 
```

#### HTTP service proxy and OIDC authentication

The optional user-server and service-proxy provide an HTTPS endpoint for
proxying HTTP traffic to managed cluster Services through the tunnel.
Kubernetes API requests can authenticate with a managed cluster token, a hub
token that is impersonated on the managed cluster, or a per-cluster external
OIDC issuer.

Service proxying is disabled by default. Enable it with the Helm value
`enableServiceProxy=true`; use `userServer.enabled=true` when the controller
should generate and rotate the user-server serving certificate.

These Helm values enable the shared proxy infrastructure only. OIDC must be
configured per managed cluster through an `AddOnDeploymentConfig` referenced by
that cluster's `ManagedClusterAddOn`.

See the [service-proxy authentication and impersonation guide](./pkg/serviceproxy/readme.md)
for the complete OpenShift LDAP and OIDC configuration procedures. See the
[Helm chart documentation](./charts/cluster-proxy/README.md) for installation
and certificate options.

### Performance

The following table shows network bandwidth benchmarking results via [goben](https://github.com/udhos/goben)
comparing direct connections with connections through Cluster-Proxy (Apiserver-Network-Proxy). 
The proxying through the tunnel involves approximately 50% performance overhead, so it's recommended 
to avoid transferring data-intensive traffic over the proxy when possible.

|  Bandwidth  |   Direct   | over Cluster-Proxy |
|-------------|------------|--------------------|
|  Read/Mbps  |  902 Mbps  |     461 Mbps       |
|  Write/Mbps |  889 Mbps  |     428 Mbps       |



## References

- Design: [https://github.com/open-cluster-management-io/enhancements/tree/main/enhancements/sig-architecture/14-addon-cluster-proxy](https://github.com/open-cluster-management-io/enhancements/tree/main/enhancements/sig-architecture/14-addon-cluster-proxy)
- Addon-Framework: [https://github.com/open-cluster-management-io/addon-framework](https://github.com/open-cluster-management-io/addon-framework)
- Service-proxy impersonation: [pkg/serviceproxy/readme.md](./pkg/serviceproxy/readme.md)
