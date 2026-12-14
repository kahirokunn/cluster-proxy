package controllers

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"testing"
	"time"

	"github.com/openshift/library-go/pkg/operator/events"
	"github.com/stretchr/testify/assert"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	corev1listers "k8s.io/client-go/listers/core/v1"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	proxyv1alpha1 "open-cluster-management.io/cluster-proxy/pkg/apis/proxy/v1alpha1"
	"open-cluster-management.io/cluster-proxy/pkg/common"
	"open-cluster-management.io/cluster-proxy/pkg/constant"
	"open-cluster-management.io/cluster-proxy/pkg/proxyserver/operator/authentication/selfsigned"
)

func TestProxyServerRolloutAfterHostnameCertificateRotation(t *testing.T) {
	r, config, native := newCertificateRolloutReconciler(t)
	ctx := context.Background()
	// The old controller issued certificates without the load balancer's DNS SAN.
	_, err := r.ensureRotation(ctx, config, "")
	requireNoError(t, err)
	syncCertificateCache(t, r)
	oldDeployment := testProxyServerDeployment(t, config, r.imagePullPolicy)
	created, _, err := r.ensure(config, appsv1.SchemeGroupVersion.WithKind("Deployment"), oldDeployment)
	requireNoError(t, err)
	assert.True(t, created)

	// An existing Deployment without the fingerprint is updated once, even with an unchanged image and generation.
	modified, err := r.deployProxyServer(config, nil)
	requireNoError(t, err)
	assert.True(t, modified)
	before := getCertificateRolloutDeployment(t, r, config)
	assert.NotEmpty(t, before.Spec.Template.Annotations[common.AnnotationKeyServingCertHash])
	modified, err = r.deployProxyServer(config, nil)
	requireNoError(t, err)
	assert.False(t, modified)

	address, _, err := r.ensureEntrypoint(config)
	requireNoError(t, err)
	_, err = r.ensureRotation(ctx, config, address)
	requireNoError(t, err)
	for _, name := range []string{
		config.Spec.Authentication.Dump.Secrets.SigningProxyServerSecretName,
		config.Spec.Authentication.Dump.Secrets.SigningAgentServerSecretName,
	} {
		secret, err := native.CoreV1().Secrets(config.Spec.ProxyServer.Namespace).Get(context.Background(), name, metav1.GetOptions{})
		requireNoError(t, err)
		certificate := servingLeaf(t, secret)
		requireNoError(t, certificate.VerifyHostname(address))
	}

	// Keep the informer stale: deployment must use the certificates just written to the API.
	modified, err = r.deployProxyServer(config, nil)
	requireNoError(t, err)
	assert.True(t, modified)
	after := getCertificateRolloutDeployment(t, r, config)
	assert.NotEqual(t, before.Spec.Template.Annotations, after.Spec.Template.Annotations)
	assert.Equal(t, before.Spec.Template.Spec, after.Spec.Template.Spec)
	assert.Equal(t, before.Spec.Strategy, after.Spec.Strategy)
	assert.Equal(t, int64(1), config.Generation)

	syncCertificateCache(t, r)
	_, err = r.ensureRotation(ctx, config, address)
	requireNoError(t, err)
	modified, err = r.deployProxyServer(config, nil)
	requireNoError(t, err)
	assert.False(t, modified)
	assert.Equal(t, after, getCertificateRolloutDeployment(t, r, config))
}

func TestProxyServerRolloutForServingCertificateChanges(t *testing.T) {
	testcases := []struct {
		name        string
		secretName  string
		key         string
		metadata    bool
		changeCA    bool
		wantRollout bool
	}{
		{name: "proxy server certificate", secretName: "proxy-server", key: corev1.TLSCertKey, wantRollout: true},
		{name: "proxy server key", secretName: "proxy-server", key: corev1.TLSPrivateKeyKey, wantRollout: true},
		{name: "agent server certificate", secretName: "agent-server", key: corev1.TLSCertKey, wantRollout: true},
		{name: "agent server key", secretName: "agent-server", key: corev1.TLSPrivateKeyKey, wantRollout: true},
		{name: "CA certificate", changeCA: true, wantRollout: true},
		{name: "secret metadata", secretName: "proxy-server", metadata: true},
		{name: "unmounted data", secretName: "proxy-server", key: "unmounted"},
	}
	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			r, config, native := newCertificateRolloutReconciler(t)
			modified, err := r.deployProxyServer(config, nil)
			requireNoError(t, err)
			assert.True(t, modified)
			before := getCertificateRolloutDeployment(t, r, config)

			if tc.changeCA {
				r.SelfSigner, err = selfsigned.NewGeneratedSelfSigner()
				requireNoError(t, err)
			} else {
				secret, err := native.CoreV1().Secrets(config.Spec.ProxyServer.Namespace).Get(context.Background(), tc.secretName, metav1.GetOptions{})
				requireNoError(t, err)
				if tc.metadata {
					secret.Labels = map[string]string{"example.com/label": "updated"}
					secret.Annotations = map[string]string{"example.com/annotation": "updated"}
					secret.ResourceVersion = "2"
				} else {
					secret.Data[tc.key] = []byte("updated")
				}
				_, err = native.CoreV1().Secrets(config.Spec.ProxyServer.Namespace).Update(context.Background(), secret, metav1.UpdateOptions{})
				requireNoError(t, err)
			}

			modified, err = r.deployProxyServer(config, nil)
			requireNoError(t, err)
			assert.Equal(t, tc.wantRollout, modified)
			after := getCertificateRolloutDeployment(t, r, config)
			if tc.wantRollout {
				assert.NotEqual(t, before.Spec.Template.Annotations, after.Spec.Template.Annotations)
				assert.Equal(t, before.Spec.Template.Spec, after.Spec.Template.Spec)
			} else {
				assert.Equal(t, before, after)
			}
			modified, err = r.deployProxyServer(config, nil)
			requireNoError(t, err)
			assert.False(t, modified)
		})
	}
}

func TestMalformedEntrypointRecoversServingNamesFromLegacySecret(t *testing.T) {
	config := newCertificateConfig("west")
	config.Spec.ProxyServer.Entrypoint = &proxyv1alpha1.ManagedProxyConfigurationProxyServerEntrypoint{
		Type: proxyv1alpha1.EntryPointTypeHostname, Hostname: &proxyv1alpha1.EntryPointHostname{Value: "proxy.example.test"},
	}
	r, native := newCertificateReconciler(t, config)
	_, err := r.ensureRotation(t.Context(), config, "")
	requireNoError(t, err)
	_, err = r.deployProxyServer(config, nil)
	requireNoError(t, err)
	before := getCertificateRolloutDeployment(t, r, config)
	requireNoError(t, native.Tracker().Add(before.DeepCopy()))

	key := types.NamespacedName{Name: config.Name}
	requireNoError(t, r.Get(t.Context(), key, config))
	config.Spec.ProxyServer.Entrypoint.Hostname = nil
	config.Generation++
	requireNoError(t, r.Update(t.Context(), config))
	secrets := native.CoreV1().Secrets(config.Spec.ProxyServer.Namespace)
	legacy, err := secrets.Get(t.Context(), "proxy-server", metav1.GetOptions{})
	requireNoError(t, err)
	legacy.OwnerReferences = nil
	_, err = secrets.Update(t.Context(), legacy, metav1.UpdateOptions{})
	requireNoError(t, err)
	requireNoError(t, secrets.Delete(t.Context(), "agent-server", metav1.DeleteOptions{}))
	syncCertificateCache(t, r)
	_, err = r.Reconcile(t.Context(), reconcile.Request{NamespacedName: key})
	assert.ErrorIs(t, err, reconcile.TerminalError(nil))
	requireNoError(t, r.Get(t.Context(), key, config))
	condition := meta.FindStatusCondition(config.Status.Conditions, proxyv1alpha1.ConditionTypeProxyServerDeployed)
	if assert.NotNil(t, condition) {
		assert.Equal(t, metav1.ConditionFalse, condition.Status)
		assert.Contains(t, condition.Message, "entrypoint type Hostname requires hostname.value")
	}
	secret, err := secrets.Get(t.Context(), "agent-server", metav1.GetOptions{})
	requireNoError(t, err)
	assert.True(t, ownedByConfiguration(secret, config))
	leaf := servingLeaf(t, secret)
	requireNoError(t, leaf.VerifyHostname("proxy.example.test"))
	requireNoError(t, leaf.VerifyHostname("127.0.0.1"))
	after := getCertificateRolloutDeployment(t, r, config)
	assert.NotEqual(t, before.Spec.Template.Annotations, after.Spec.Template.Annotations)
	assert.Equal(t, before.Spec.Template.Spec, after.Spec.Template.Spec)
}

func renewDuringOutage(t *testing.T, r *ManagedProxyConfigurationReconciler, config *proxyv1alpha1.ManagedProxyConfiguration) ([]metav1.Condition, error) {
	t.Helper()
	secrets, err := r.ensureCertificateOwners(t.Context(), config)
	requireNoError(t, err)
	return r.renewServingCertificates(t.Context(), config, secrets)
}

func TestNamedConfigurationRecoversCertificatesOwnedByTheDefaultConfiguration(t *testing.T) {
	original, config := newCertificateConfig(constant.AddonName), newCertificateConfig("proxy-b")
	original.Spec.Authentication.Dump.Secrets = proxyv1alpha1.CertificateSigningSecrets{
		SigningProxyServerSecretName: "other-proxy", SigningAgentServerSecretName: "other-agent", SigningProxyClientSecretName: "other-client",
	}
	r, native := newCertificateReconciler(t, original, config)
	_, err := r.ensureRotation(t.Context(), config, "old.example.test")
	requireNoError(t, err)
	secrets := native.CoreV1().Secrets(config.Spec.ProxyServer.Namespace)
	legacy, err := secrets.Get(t.Context(), "proxy-server", metav1.GetOptions{})
	requireNoError(t, err)
	legacy.OwnerReferences = []metav1.OwnerReference{newOwnerReference(original)}
	_, err = secrets.Update(t.Context(), legacy, metav1.UpdateOptions{})
	requireNoError(t, err)
	requireNoError(t, secrets.Delete(t.Context(), "agent-server", metav1.DeleteOptions{}))
	syncCertificateCache(t, r)

	// Ownership can be repaired before there is a Deployment to verify the SANs against.
	for range 2 {
		_, err = renewDuringOutage(t, r, config)
		requireNoError(t, err)
		adopted, err := secrets.Get(t.Context(), "proxy-server", metav1.GetOptions{})
		requireNoError(t, err)
		assert.True(t, metav1.IsControlledBy(adopted, config))
		assert.Equal(t, legacy.Data, adopted.Data)
		_, err = secrets.Get(t.Context(), "agent-server", metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(err))
	}
	deployment := testProxyServerDeployment(t, config, r.imagePullPolicy)
	_, err = native.AppsV1().Deployments(config.Spec.ProxyServer.Namespace).Create(t.Context(), deployment, metav1.CreateOptions{})
	requireNoError(t, err)
	_, err = renewDuringOutage(t, r, config)
	requireNoError(t, err)
	restored, err := secrets.Get(t.Context(), "agent-server", metav1.GetOptions{})
	requireNoError(t, err)
	assert.True(t, ownedByConfiguration(restored, config))
	requireNoError(t, servingLeaf(t, restored).VerifyHostname("old.example.test"))
}

func TestUserServerRotationWithoutRecoverableEntrypointNames(t *testing.T) {
	ctx := t.Context()
	config := newCertificateConfig("east")
	config.Spec.UserServer = &proxyv1alpha1.ManagedProxyConfigurationUserServer{}
	r, native := newCertificateReconciler(t, config)
	_, err := renewDuringOutage(t, r, config)
	requireNoError(t, err)
	config.Spec.UserServer.AdditionalSANs = []string{"users.example.test"}
	requireNoError(t, r.Update(ctx, config))
	_, err = renewDuringOutage(t, r, config)
	requireNoError(t, err)
	secrets := native.CoreV1().Secrets(config.Spec.ProxyServer.Namespace)
	secret, err := secrets.Get(ctx, constant.UserServerSecretName, metav1.GetOptions{})
	requireNoError(t, err)
	leaf := servingLeaf(t, secret)
	requireNoError(t, leaf.VerifyHostname("users.example.test"))
	requireNoError(t, leaf.VerifyHostname(constant.UserServerServiceName))
	_, err = secrets.Get(ctx, "proxy-server", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
}

func TestEntrypointOutageDoesNotBypassServingSecretConflict(t *testing.T) {
	ctx := t.Context()
	config := newCertificateConfig("east")
	config.Spec.UserServer = &proxyv1alpha1.ManagedProxyConfigurationUserServer{}
	r, native := newCertificateReconciler(t, config)
	_, err := r.ensureRotation(ctx, config, "old.example.test")
	requireNoError(t, err)
	requireNoError(t, native.Tracker().Add(testProxyServerDeployment(t, config, r.imagePullPolicy)))
	config.Spec.Authentication.Dump.Secrets.SigningAgentServerSecretName = constant.UserServerSecretName
	config.Generation++
	requireNoError(t, r.Update(ctx, config))
	native.ClearActions()
	conditions, err := renewDuringOutage(t, r, config)
	requireNoError(t, err)
	for _, name := range []string{proxyv1alpha1.ConditionTypeAgentServerSecretSigned, proxyv1alpha1.ConditionTypeUserServerSecretSigned} {
		condition := meta.FindStatusCondition(conditions, name)
		if assert.NotNil(t, condition) {
			assert.Equal(t, secretConflictReason, condition.Reason)
		}
	}
	for _, action := range native.Actions() {
		assert.Equal(t, "get", action.GetVerb())
	}
}

func servingLeaf(t *testing.T, secret *corev1.Secret) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(secret.Data[corev1.TLSCertKey])
	if block == nil {
		t.Fatal("serving certificate is not PEM encoded")
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	requireNoError(t, err)
	return leaf
}

func TestPendingLoadBalancerRenewsCertificatesAndReportsStatusUntilProvisioned(t *testing.T) {
	r, config, native := newCertificateRolloutReconciler(t)
	config.Spec.UserServer = &proxyv1alpha1.ManagedProxyConfigurationUserServer{}
	requireNoError(t, r.Update(t.Context(), config))
	_, err := r.ensureRotation(t.Context(), config, "old.example.test")
	requireNoError(t, err)
	syncCertificateCache(t, r)
	config.Spec.UserServer.AdditionalSANs = []string{"users.example.test"}
	requireNoError(t, r.Update(t.Context(), config))
	services := native.CoreV1().Services(config.Spec.ProxyServer.Namespace)
	lb, err := services.Get(t.Context(), config.Spec.ProxyServer.Entrypoint.LoadBalancerService.Name, metav1.GetOptions{})
	requireNoError(t, err)
	lb.Status.LoadBalancer.Ingress = nil
	lb, err = services.UpdateStatus(t.Context(), lb, metav1.UpdateOptions{})
	requireNoError(t, err)
	req := reconcile.Request{NamespacedName: types.NamespacedName{Name: config.Name}}
	result, err := r.Reconcile(t.Context(), req)
	requireNoError(t, err)
	assert.Equal(t, 30*time.Second, result.RequeueAfter)
	requireNoError(t, r.Get(t.Context(), req.NamespacedName, config))
	condition := meta.FindStatusCondition(config.Status.Conditions, proxyv1alpha1.ConditionTypeProxyServerDeployed)
	if assert.NotNil(t, condition) {
		assert.Equal(t, metav1.ConditionFalse, condition.Status)
		assert.Equal(t, "EntrypointUnavailable", condition.Reason)
	}
	verifyName := func(name, host string) {
		t.Helper()
		secret, err := native.CoreV1().Secrets(config.Spec.ProxyServer.Namespace).Get(t.Context(), name, metav1.GetOptions{})
		requireNoError(t, err)
		requireNoError(t, servingLeaf(t, secret).VerifyHostname(host))
	}
	verifyName(constant.UserServerSecretName, "users.example.test")
	verifyName("agent-server", "old.example.test")

	syncCertificateCache(t, r)
	lb.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{Hostname: "new.example.test"}}
	lb, err = services.UpdateStatus(t.Context(), lb, metav1.UpdateOptions{})
	requireNoError(t, err)
	lb.Spec.Ports[0].Port = 9091
	lb, err = services.Update(t.Context(), lb, metav1.UpdateOptions{})
	requireNoError(t, err)
	result, err = r.Reconcile(t.Context(), req)
	requireNoError(t, err)
	assert.Equal(t, 30*time.Second, result.RequeueAfter)
	requireNoError(t, r.Get(t.Context(), req.NamespacedName, config))
	condition = meta.FindStatusCondition(config.Status.Conditions, proxyv1alpha1.ConditionTypeProxyServerDeployed)
	if assert.NotNil(t, condition) {
		assert.Contains(t, condition.Message, "8091")
	}

	syncCertificateCache(t, r)
	lb.Spec.Ports[0].Port = 8091
	_, err = services.Update(t.Context(), lb, metav1.UpdateOptions{})
	requireNoError(t, err)
	result, err = r.Reconcile(t.Context(), req)
	requireNoError(t, err)
	assert.Zero(t, result.RequeueAfter)
	verifyName("agent-server", "new.example.test")
	requireNoError(t, r.Get(t.Context(), req.NamespacedName, config))
	condition = meta.FindStatusCondition(config.Status.Conditions, proxyv1alpha1.ConditionTypeProxyServerDeployed)
	if assert.NotNil(t, condition) {
		assert.NotEqual(t, "EntrypointUnavailable", condition.Reason)
	}
}

func TestInvalidListenerDoesNotBlockServingCertificateRotation(t *testing.T) {
	ctx := t.Context()
	r, config, native := newCertificateRolloutReconciler(t)
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(config)}
	_, err := r.Reconcile(ctx, req)
	requireNoError(t, err)
	before := getCertificateRolloutDeployment(t, r, config)

	requireNoError(t, r.Get(ctx, req.NamespacedName, config))
	config.Spec.ProxyServer.AdditionalArgs = []string{"--health-port=8095"}
	config.Generation++
	requireNoError(t, r.Update(ctx, config))
	secrets := native.CoreV1().Secrets(config.Spec.ProxyServer.Namespace)
	requireNoError(t, secrets.Delete(ctx, "proxy-server", metav1.DeleteOptions{}))
	_, err = r.Reconcile(ctx, req)
	assert.ErrorContains(t, err, "8095")
	assert.ErrorIs(t, err, reconcile.TerminalError(nil))
	after := getCertificateRolloutDeployment(t, r, config)
	assert.NotEqual(t, before.Spec.Template.Annotations[common.AnnotationKeyServingCertHash], after.Spec.Template.Annotations[common.AnnotationKeyServingCertHash])
	assert.Equal(t, before.Spec.Template.Spec, after.Spec.Template.Spec)

	requireNoError(t, r.Get(ctx, req.NamespacedName, config))
	assert.Equal(t, metav1.ConditionTrue, statusCondition(t, config, proxyv1alpha1.ConditionTypeProxyServerSecretSigned).Status)
	assert.Equal(t, "InvalidProxyServerConfiguration", statusCondition(t, config, proxyv1alpha1.ConditionTypeProxyServerDeployed).Reason)
	version := config.ResourceVersion
	_, err = r.Reconcile(ctx, req)
	assert.ErrorIs(t, err, reconcile.TerminalError(nil))
	assert.Equal(t, after, getCertificateRolloutDeployment(t, r, config))
	requireNoError(t, r.Get(ctx, req.NamespacedName, config))
	assert.Equal(t, version, config.ResourceVersion)
}

func TestDeletedConfigurationIgnoresLateSecretEvents(t *testing.T) {
	ctx := t.Context()
	config := newCertificateConfig("deleted")
	r, _ := newCertificateReconciler(t, config)
	requireNoError(t, r.Delete(ctx, config))
	result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(config)})
	requireNoError(t, err)
	assert.True(t, result.IsZero())
}

func TestProxyServerCertificateReadFailurePreservesDeployment(t *testing.T) {
	testcases := []struct {
		name       string
		secretName string
		key        string
		denyRead   bool
		wantError  string
	}{
		{name: "missing proxy server secret", secretName: "proxy-server", wantError: "not found"},
		{name: "missing agent server secret", secretName: "agent-server", wantError: "not found"},
		{name: "missing certificate", secretName: "proxy-server", key: corev1.TLSCertKey, wantError: "has no tls.crt"},
		{name: "empty private key", secretName: "agent-server", key: corev1.TLSPrivateKeyKey, wantError: "has no tls.key"},
		{name: "API failure", denyRead: true, wantError: "API unavailable"},
	}
	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			r, config, native := newCertificateRolloutReconciler(t)
			_, err := r.deployProxyServer(config, nil)
			requireNoError(t, err)
			before := getCertificateRolloutDeployment(t, r, config)
			if tc.denyRead {
				native.PrependReactor("get", "secrets", func(ktesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("API unavailable")
				})
			} else if tc.key == "" {
				requireNoError(t, native.CoreV1().Secrets(config.Spec.ProxyServer.Namespace).Delete(context.Background(), tc.secretName, metav1.DeleteOptions{}))
			} else {
				secret, err := native.CoreV1().Secrets(config.Spec.ProxyServer.Namespace).Get(context.Background(), tc.secretName, metav1.GetOptions{})
				requireNoError(t, err)
				secret.Data[tc.key] = nil
				_, err = native.CoreV1().Secrets(config.Spec.ProxyServer.Namespace).Update(context.Background(), secret, metav1.UpdateOptions{})
				requireNoError(t, err)
			}

			modified, err := r.deployProxyServer(config, nil)
			assert.ErrorContains(t, err, tc.wantError)
			assert.False(t, modified)
			assert.Equal(t, before, getCertificateRolloutDeployment(t, r, config))
		})
	}
}

func newCertificateRolloutReconciler(t *testing.T) (*ManagedProxyConfigurationReconciler, *proxyv1alpha1.ManagedProxyConfiguration, *kubefake.Clientset) {
	t.Helper()
	config := newCertificateConfig("cluster-proxy")
	r, native := newCertificateReconciler(t, config)
	var objects []runtime.Object
	for _, name := range []string{"proxy-server", "agent-server"} {
		objects = append(objects, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:       config.Spec.ProxyServer.Namespace,
				Name:            name,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(config, proxyConfigKind)},
			},
			Type: corev1.SecretTypeTLS,
			Data: map[string][]byte{
				corev1.TLSCertKey:       []byte(name + " certificate"),
				corev1.TLSPrivateKeyKey: []byte(name + " key"),
			},
		})
	}
	objects = append(objects, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: config.Spec.ProxyServer.Namespace, Name: "proxy-agent-entrypoint"},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 8091}}},
		Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{
			Ingress: []corev1.LoadBalancerIngress{{Hostname: "proxy.elb.ap-northeast-1.amazonaws.com"}},
		}},
	})
	for _, object := range objects {
		requireNoError(t, native.Tracker().Add(object))
	}
	return r, config, native
}

func newCertificateConfig(name string) *proxyv1alpha1.ManagedProxyConfiguration {
	config := newTestConfig(1)
	config.Name = name
	config.UID = types.UID(name + "-uid")
	config.Generation = 1
	config.Spec.ProxyServer.Namespace = "proxy-system"
	config.Spec.ProxyServer.InClusterServiceName = "proxy-entrypoint"
	config.Spec.ProxyServer.Image = "example.invalid/cluster-proxy:unchanged"
	config.Spec.ProxyServer.Entrypoint = &proxyv1alpha1.ManagedProxyConfigurationProxyServerEntrypoint{
		Type:                proxyv1alpha1.EntryPointTypeLoadBalancerService,
		LoadBalancerService: &proxyv1alpha1.EntryPointLoadBalancerService{Name: "proxy-agent-entrypoint"},
		Port:                8091,
	}
	config.Spec.Authentication.Dump.Secrets = proxyv1alpha1.CertificateSigningSecrets{
		SigningProxyServerSecretName: "proxy-server",
		SigningAgentServerSecretName: "agent-server",
		SigningProxyClientSecretName: "proxy-client",
	}
	return config
}

func newCertificateReconciler(t *testing.T, configs ...client.Object) (*ManagedProxyConfigurationReconciler, *kubefake.Clientset) {
	t.Helper()
	native := kubefake.NewClientset()
	scheme := runtime.NewScheme()
	requireNoError(t, clientgoscheme.AddToScheme(scheme))
	requireNoError(t, proxyv1alpha1.AddToScheme(scheme))
	signer, err := selfsigned.NewGeneratedSelfSigner()
	requireNoError(t, err)
	r := &ManagedProxyConfigurationReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).
			WithStatusSubresource(&proxyv1alpha1.ManagedProxyConfiguration{}).WithObjects(configs...).Build(),
		SelfSigner:                 signer,
		CAPair:                     signer.CA(),
		SecretGetter:               native.CoreV1(),
		DeploymentGetter:           native.AppsV1(),
		configuredCertificateOwner: selfsigned.NewOwnerReferenceFromConfig(newCertificateConfig("cluster-proxy")),
		ServiceGetter:              native.CoreV1(),
		EventRecorder:              events.NewInMemoryRecorder("certificate-rollout-test", clock.RealClock{}),
		imagePullPolicy:            string(corev1.PullIfNotPresent),
	}
	r.configReader = r.Client
	syncCertificateCache(t, r)
	return r, native
}

func syncCertificateCache(t *testing.T, r *ManagedProxyConfigurationReconciler) {
	t.Helper()
	secrets, err := r.SecretGetter.Secrets(metav1.NamespaceAll).List(context.Background(), metav1.ListOptions{})
	requireNoError(t, err)
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for i := range secrets.Items {
		requireNoError(t, indexer.Add(&secrets.Items[i]))
	}
	r.SecretLister = corev1listers.NewSecretLister(indexer)
}

func getCertificateRolloutDeployment(t *testing.T, r *ManagedProxyConfigurationReconciler, config *proxyv1alpha1.ManagedProxyConfiguration) *appsv1.Deployment {
	t.Helper()
	deployment := &appsv1.Deployment{}
	requireNoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: config.Spec.ProxyServer.Namespace, Name: config.Name}, deployment))
	return deployment
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Supply the address directly in tests that exercise certificates without a Service.
func (c *ManagedProxyConfigurationReconciler) ensureRotation(ctx context.Context, config *proxyv1alpha1.ManagedProxyConfiguration, entrypoint string) ([]metav1.Condition, error) {
	secrets, err := c.ensureCertificateOwners(ctx, config)
	if err != nil {
		return secrets.conflicts, err
	}
	return c.rotateCertificates(ctx, config, certificateTargets(config, entrypoint), secrets)
}
