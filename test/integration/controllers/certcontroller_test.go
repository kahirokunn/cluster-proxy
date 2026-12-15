package controllers

import (
	"context"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/cert"

	proxyv1alpha1 "open-cluster-management.io/cluster-proxy/pkg/apis/proxy/v1alpha1"
	"open-cluster-management.io/cluster-proxy/pkg/constant"
	"open-cluster-management.io/cluster-proxy/pkg/controllers"
	"open-cluster-management.io/cluster-proxy/pkg/proxyserver/operator/authentication/selfsigned"
)

var _ = Describe("Service proxy certificate controller", func() {
	It("follows the signer in another namespace and restores a deleted serving Secret", func() {
		namespace, err := kubeClient.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "service-proxy-"},
		}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(kubeClient.CoreV1().Namespaces().Delete, ctx, namespace.Name, metav1.DeleteOptions{})
		config := &proxyv1alpha1.ManagedProxyConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "cluster-proxy"}}
		config.Spec.ProxyServer.Namespace = namespace.Name
		config.Spec.ProxyServer.Image = "cluster-proxy"
		config.Spec.ProxyServer.Entrypoint = &proxyv1alpha1.ManagedProxyConfigurationProxyServerEntrypoint{Type: proxyv1alpha1.EntryPointTypePortForward}
		config.Spec.ProxyAgent.Image = "cluster-proxy-agent"
		config.Spec.Authentication.Signer.Type = proxyv1alpha1.SelfSigned
		Expect(ctrlClient.Create(ctx, config)).To(Succeed())
		DeferCleanup(func() { Expect(ctrlClient.Delete(ctx, config)).To(Succeed()) })

		signers := kubeClient.CoreV1().Secrets("default")
		newSigner := func(name string) selfsigned.SelfSigner {
			signer, err := selfsigned.NewSelfSignerFromSecretOrGenerate(kubeClient, "default", name, nil)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(signers.Delete, ctx, name, metav1.DeleteOptions{})
			return signer
		}
		signerName, replacementName := namespace.Name+"-ca", namespace.Name+"-replacement-ca"
		first := newSigner(signerName)
		second := newSigner(replacementName)
		kubeconfig := filepath.Join(GinkgoT().TempDir(), "kubeconfig")
		Expect(os.WriteFile(kubeconfig, testEnv.KubeConfig, 0600)).To(Succeed())
		GinkgoT().Setenv("KUBECONFIG", kubeconfig)
		cmd := controllers.NewControllersCommand()
		cmd.SetArgs([]string{
			"--metrics-addr=0", "--health-probe-addr=0",
			"--certificates-namespace=" + namespace.Name,
			"--signer-secret-namespace=default", "--signer-secret-name=" + signerName,
		})
		runCtx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- cmd.ExecuteContext(runCtx) }()
		DeferCleanup(func() {
			stop()
			Eventually(done, 10*time.Second).Should(Receive(BeNil()))
		})

		serving := kubeClient.CoreV1().Secrets(namespace.Name)
		expectSignedBy := func(signer selfsigned.SelfSigner) {
			Eventually(func(g Gomega) {
				secret, err := serving.Get(ctx, constant.ServerCertSecretName, metav1.GetOptions{})
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(secret.OwnerReferences).To(ContainElement(HaveField("UID", config.UID)))
				chain, err := cert.ParseCertsPEM(secret.Data[corev1.TLSCertKey])
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(chain[0].CheckSignatureFrom(signer.CA().Config.Certs[0])).To(Succeed())
			}, 30*time.Second, 100*time.Millisecond).Should(Succeed())
		}
		expectSignedBy(first)
		current, err := signers.Get(ctx, signerName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		replacement, err := signers.Get(ctx, replacementName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		current.Data = replacement.Data
		_, err = signers.Update(ctx, current, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		expectSignedBy(second)

		By("restoring the serving Secret with the new configuration UID")
		Expect(ctrlClient.Delete(ctx, config)).To(Succeed())
		config = &proxyv1alpha1.ManagedProxyConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: config.Name}, Spec: config.Spec,
		}
		Expect(ctrlClient.Create(ctx, config)).To(Succeed())
		Expect(serving.Delete(ctx, constant.ServerCertSecretName, metav1.DeleteOptions{})).To(Succeed())
		expectSignedBy(second)
	})
})
