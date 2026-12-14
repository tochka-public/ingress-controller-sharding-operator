package controller

import (
	"context"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	contourv1 "github.com/projectcontour/contour/apis/projectcontour/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	controllerv1 "k8s.tochka.com/sharded-ingress-controller/api/v1"
)

func TestAvailableShardsUsesContiguousClassesAndConfiguredLimit(t *testing.T) {
	g := NewWithT(t)
	parent := newMigratingShardedHTTPProxy()
	r := newTestShardedHTTPProxyReconciler(t, parent,
		testIngressClass("new-class-0"), testIngressClass("new-class-2"),
		testIngressClass("new-class-01"), testIngressClass("bare-0"),
	)
	r.MaxShards = map[string]int{"new-class": 2, "bare": 0}
	r.UseAllShards = true

	available, err := r.availableShards(r.ctx)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.setShardInfo(ctrl.Log, available)).To(Succeed())
	g.Expect(r.Shards).To(Equal([]Shards{{ShardName: "new-class-0"}}))
	g.Expect(r.MaxShards).To(HaveKeyWithValue("new-class", 2))
	shards, regular, err := r.getShardInfo(parent.Namespace, "bare", available, false)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(regular).To(BeTrue())
	g.Expect(shards).To(Equal([]Shards{{ShardName: "bare"}}))

	g.Expect(r.Create(r.ctx, testIngressClass("new-class-1"))).To(Succeed())
	available, err = r.availableShards(r.ctx)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(available).To(HaveKeyWithValue("new-class", 2))
}

var _ = It("reconciles waiting and legacy HTTPProxies when the first IngressClass appears", func(ctx SpecContext) {
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  scheme.Scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	Expect(err).NotTo(HaveOccurred())

	const base = "late-contour"
	const namespace = "default"
	termination := 100 * time.Millisecond
	cooldown := 10 * time.Millisecond
	finalizer := testHTTPProxyFinalizer
	classLabel, rootLabel, aliases := testClassLabel, testRootLabel, testVHAnnotation
	unregister := testUnregisterAnnotation
	allShards := "test.example.com/all-shards"
	r := &ShardedHTTPProxyReconciler{
		ShardedHTTPProxy: &controllerv1.ShardedHTTPProxy{},
		ShardedReconciler: ShardedReconciler{
			Client: mgr.GetClient(), Scheme: mgr.GetScheme(),
			MaxShards: map[string]int{base: 1}, TerminationPeriod: &termination,
			ShardUpdateCooldown: &cooldown, FinalizerKey: &finalizer,
			AdditionalServiceDiscoveryClassLabel: &classLabel,
			RootHTTPProxyLabel:                   &rootLabel,
			VirtualHostsHTTPProxyAnnotation:      &aliases,
			AllShardsPlacementAnnotation:         &allShards,
			UnregisterAnnotation:                 &unregister,
		},
	}
	Expect(r.SetupWithManager(mgr, 1, 100, 100)).To(Succeed())

	waiting := &controllerv1.ShardedHTTPProxy{ObjectMeta: metav1.ObjectMeta{Name: "waiting-contour", Namespace: namespace}}
	waiting.Spec.Template.Spec.IngressClassName = base
	Expect(k8sClient.Create(ctx, waiting)).To(Succeed())
	legacy := waiting.DeepCopy()
	legacy.ObjectMeta = metav1.ObjectMeta{Name: "legacy-contour", Namespace: namespace}
	Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
	old := &contourv1.HTTPProxy{
		ObjectMeta: metav1.ObjectMeta{Name: legacy.Name, Namespace: namespace},
		Spec:       contourv1.HTTPProxySpec{IngressClassName: base},
	}
	Expect(ctrl.SetControllerReference(legacy, old, mgr.GetScheme())).To(Succeed())
	Expect(k8sClient.Create(ctx, old)).To(Succeed())
	legacy.Status.CreatedObjects = map[string][]map[string]string{
		base: {{"kind": "HTTPProxy", "name": old.Name}},
	}
	Expect(k8sClient.Status().Update(ctx, legacy)).To(Succeed())

	managerCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- mgr.Start(managerCtx) }()
	DeferCleanup(func() {
		cancel()
		Eventually(done, 5*time.Second).Should(Receive(Succeed()))
	})

	Eventually(func(g Gomega) {
		current := &controllerv1.ShardedHTTPProxy{}
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(waiting), current)).To(Succeed())
		g.Expect(current.Finalizers).To(ContainElement(finalizer))
	}, 5*time.Second).Should(Succeed())
	Consistently(func(g Gomega) {
		var children contourv1.HTTPProxyList
		g.Expect(k8sClient.List(ctx, &children, client.InNamespace(namespace))).To(Succeed())
		g.Expect(children.Items).To(HaveLen(1))
		g.Expect(children.Items[0].Name).To(Equal(old.Name))
		g.Expect(children.Items[0].Annotations).NotTo(HaveKey(AutoDeleteAfterAnnotation))
	}, 300*time.Millisecond).Should(Succeed())

	Expect(k8sClient.Create(ctx, testIngressClass(base+"-0"))).To(Succeed())
	Eventually(func(g Gomega) {
		var children contourv1.HTTPProxyList
		g.Expect(k8sClient.List(ctx, &children, client.InNamespace(namespace))).To(Succeed())
		g.Expect(children.Items).To(HaveLen(2))
		for i := range children.Items {
			g.Expect(children.Items[i].Spec.IngressClassName).To(Equal(base + "-0"))
		}
	}, 10*time.Second).Should(Succeed())
})

func testIngressClass(name string) *networkingv1.IngressClass {
	return &networkingv1.IngressClass{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       networkingv1.IngressClassSpec{Controller: "projectcontour.io/ingress-controller"},
	}
}

// The integration test exercises the operator's use of the Contour API.
// The API server only needs to store and serve HTTPProxy objects.
func testHTTPProxyCRD() *apiextensionsv1.CustomResourceDefinition {
	preserve := true
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "httpproxies.projectcontour.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "projectcontour.io",
			Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: "HTTPProxy", Plural: "httpproxies"},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: &preserve,
				}},
			}},
		},
	}
}
