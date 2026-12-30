package controller

import (
	"context"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	contourv1 "github.com/projectcontour/contour/apis/projectcontour/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	controllerv1 "k8s.tochka.com/sharded-ingress-controller/api/v1"
)

func startVhostController(ctx context.Context) {
	manager, err := ctrl.NewManager(cfg, ctrl.Options{Metrics: metricsserver.Options{BindAddress: "0"}})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())

	classLabel, rootLabel, hosts := testClassLabel, testRootLabel, testVHAnnotation
	finalizer, unregister, allShards := testHTTPProxyFinalizer, testUnregisterAnnotation, "test.example.com/all-shards"
	cooldown, shardCooldown := 10*time.Minute, time.Second
	reconciler := &ShardedHTTPProxyReconciler{
		ShardedHTTPProxy: &controllerv1.ShardedHTTPProxy{},
		ShardedReconciler: ShardedReconciler{
			Client:                               manager.GetClient(),
			Scheme:                               manager.GetScheme(),
			MaxShards:                            map[string]int{testNewShardClass: 0},
			TerminationPeriod:                    &cooldown,
			ShardUpdateCooldown:                  &shardCooldown,
			AdditionalServiceDiscoveryClassLabel: &classLabel,
			RootHTTPProxyLabel:                   &rootLabel,
			VirtualHostsHTTPProxyAnnotation:      &hosts,
			AllShardsPlacementAnnotation:         &allShards,
			FinalizerKey:                         &finalizer,
			UnregisterAnnotation:                 &unregister,
		},
	}
	gomega.Expect(reconciler.SetupWithManager(manager, 1, 50, 100)).To(gomega.Succeed())

	managerCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)

	go func() { done <- manager.Start(managerCtx) }()

	ginkgo.DeferCleanup(func() {
		stop()
		gomega.Eventually(done, 10*time.Second).Should(gomega.Receive(gomega.BeNil()))
	})
}

var _ = ginkgo.It("reconciles a waiting parent on blocking HTTPProxy deletion", func(ctx ginkgo.SpecContext) {
	startVhostController(ctx)

	const host = "handoff.example.com"

	owner := newRegularModeShardedHTTPProxy(host, nil)
	owner.Name = "old-owner"
	waiting := newRegularModeShardedHTTPProxy(host, nil)
	waiting.Name = "new-owner"
	phase := func(parent *controllerv1.ShardedHTTPProxy) string {
		stored := &controllerv1.ShardedHTTPProxy{}
		gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(parent), stored)).To(gomega.Succeed())

		return stored.Status.Phase
	}

	gomega.Expect(k8sClient.Create(ctx, owner)).To(gomega.Succeed())
	gomega.Eventually(func() string { return phase(owner) }, 10*time.Second).Should(gomega.Equal("Valid"))
	gomega.Expect(k8sClient.Create(ctx, waiting)).To(gomega.Succeed())
	gomega.Eventually(func() string { return phase(waiting) }, 10*time.Second).Should(gomega.Equal("Error"))
	gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(waiting), waiting)).To(gomega.Succeed())
	gomega.Expect(waiting.Status.Reason).To(gomega.Equal(duplicateVhostReason))

	gomega.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(owner), owner)).To(gomega.Succeed())
	delete(owner.Annotations, testVHAnnotation)
	gomega.Expect(k8sClient.Update(ctx, owner)).To(gomega.Succeed())

	oldProxy := &contourv1.HTTPProxy{}
	oldKey := client.ObjectKey{Namespace: owner.Namespace, Name: owner.Name + "-0"}

	gomega.Eventually(func() string {
		gomega.Expect(k8sClient.Get(ctx, oldKey, oldProxy)).To(gomega.Succeed())

		return oldProxy.Annotations[AutoDeleteAfterAnnotation]
	}, 10*time.Second).ShouldNot(gomega.BeEmpty())
	gomega.Expect(phase(waiting)).To(gomega.Equal("Error"))
	gomega.Expect(k8sClient.Delete(ctx, oldProxy)).To(gomega.Succeed())
	gomega.Eventually(func() string { return phase(waiting) }, 10*time.Second).Should(gomega.Equal("Valid"))

	newProxy := &contourv1.HTTPProxy{}
	newKey := client.ObjectKey{Namespace: waiting.Namespace, Name: waiting.Name + "-0"}
	gomega.Expect(k8sClient.Get(ctx, newKey, newProxy)).To(gomega.Succeed())
	gomega.Expect(newProxy.Spec.VirtualHost).NotTo(gomega.BeNil())
	gomega.Expect(newProxy.Spec.VirtualHost.Fqdn).To(gomega.Equal(host))
	gomega.Expect(httpProxyBelongsTo(newProxy, waiting)).To(gomega.BeTrue())
}, ginkgo.SpecTimeout(50*time.Second))
