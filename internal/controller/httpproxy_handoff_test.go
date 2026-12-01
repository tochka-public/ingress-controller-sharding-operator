package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	contourv1 "github.com/projectcontour/contour/apis/projectcontour/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	controllerv1 "k8s.tochka.com/sharded-ingress-controller/api/v1"
)

func handoffParent(name, hosts string) *controllerv1.ShardedHTTPProxy {
	parent := newRegularModeShardedHTTPProxy(hosts, nil)
	parent.Name = name
	parent.UID = types.UID(name)
	parent.CreationTimestamp = metav1.NewTime(time.Unix(100, 0))
	return parent
}

func handoffChild(parent *controllerv1.ShardedHTTPProxy, name, host string) *contourv1.HTTPProxy {
	proxy := vhostChild(name, host, testNewShardClass)
	proxy.Namespace = parent.Namespace
	proxy.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(parent, controllerv1.GroupVersion.WithKind("ShardedHTTPProxy"))}
	return proxy
}

func applyHandoff(t *testing.T, r *ShardedHTTPProxyReconciler) {
	t.Helper()
	objects, err := r.NewHTTPProxiesFromShardedHTTPProxy()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.applyObjectsToCluster(objects); err != nil {
		t.Fatal(err)
	}
}

func readHandoffChild(t *testing.T, r *ShardedHTTPProxyReconciler, name string) *contourv1.HTTPProxy {
	t.Helper()
	proxy := &contourv1.HTTPProxy{}
	if err := r.Client.Get(context.Background(), client.ObjectKey{Namespace: r.ShardedHTTPProxy.Namespace, Name: name}, proxy); err != nil {
		t.Fatal(err)
	}
	return proxy
}

func TestHTTPProxyHandoffStagesAndActivatesInPlace(t *testing.T) {
	g := NewWithT(t)
	stable := handoffParent("stable", "example.com")
	stable.Namespace = "another-namespace"
	oldRoot := handoffChild(stable, "stable-0", "EXAMPLE.COM")
	oldRoot.Finalizers = []string{"test/hold"}
	canary := handoffParent("canary", "example.com,independent.com")
	canary.Spec.Template.Spec.VirtualHost.TLS = &contourv1.TLS{SecretName: "certificate"}
	r := newTestShardedHTTPProxyReconciler(t, canary, stable, oldRoot)

	// Each create consumes a pass. Pending host identity must stay pinned
	// through subsequent passes and must not affect independent domains.
	for i := 0; i < 5; i++ {
		applyHandoff(t, r)
	}
	staged := readHandoffChild(t, r, "canary-0")
	g.Expect(staged.Spec.VirtualHost).To(BeNil())
	g.Expect(staged.Spec.Includes).To(HaveLen(1))
	g.Expect(staged.Spec.Includes[0].Name).To(Equal("canary"))
	g.Expect(staged.Annotations[PendingVhostAnnotation]).To(Equal("example.com"))
	g.Expect(staged.Annotations[testUnregisterAnnotation]).To(Equal("true"))
	g.Expect(staged.Labels).NotTo(HaveKey(testClassLabel))
	g.Expect(readHandoffChild(t, r, "canary-1").Spec.VirtualHost.Fqdn).To(Equal("independent.com"))
	g.Expect(readHandoffChild(t, r, "canary").Annotations).NotTo(HaveKey(PendingVhostAnnotation))
	g.Expect(canary.Spec.Template.Annotations).NotTo(HaveKey(PendingVhostAnnotation))

	// DELETE accepted is insufficient: an external finalizer still owns
	// the live old root, so no second vhost may be published.
	g.Expect(r.Delete(r.ctx, oldRoot)).To(Succeed())
	applyHandoff(t, r)
	g.Expect(readHandoffChild(t, r, "canary-0").Spec.VirtualHost).To(BeNil())
	g.Expect(r.Get(r.ctx, client.ObjectKeyFromObject(oldRoot), oldRoot)).To(Succeed())
	oldRoot.Finalizers = nil
	g.Expect(r.Update(r.ctx, oldRoot)).To(Succeed())

	// Rebuild the reconciler to simulate restart. No in-memory wait list
	// is needed, and the final-name root is updated, not recreated.
	restarted := newTestShardedHTTPProxyReconciler(t, canary)
	restarted.Client = r.Client
	applyHandoff(t, restarted)
	active := readHandoffChild(t, restarted, "canary-0")
	g.Expect(active.ResourceVersion).NotTo(Equal(staged.ResourceVersion))
	g.Expect(active.UID).To(Equal(staged.UID))
	g.Expect(active.Spec.VirtualHost.Fqdn).To(Equal("example.com"))
	g.Expect(active.Spec.VirtualHost.TLS.SecretName).To(Equal("certificate"))
	g.Expect(active.Annotations).NotTo(HaveKey(PendingVhostAnnotation))
	g.Expect(active.Annotations).NotTo(HaveKey(testUnregisterAnnotation))
	g.Expect(active.Labels[testClassLabel]).To(Equal(testNewShardClass))
}

func TestHTTPProxyHandoffAnotherClassDoesNotBlock(t *testing.T) {
	g := NewWithT(t)
	parent := handoffParent("canary", "example.com")
	other := vhostChild("other", "example.com", testOldShardClass)
	r := newTestShardedHTTPProxyReconciler(t, parent, other)
	applyHandoff(t, r)
	applyHandoff(t, r)
	g.Expect(readHandoffChild(t, r, "canary-0").Spec.VirtualHost.Fqdn).To(Equal("example.com"))
}

func TestHTTPProxyHandoffHonorsContourClassAnnotations(t *testing.T) {
	for _, annotation := range []string{"projectcontour.io/ingress.class", "kubernetes.io/ingress.class"} {
		t.Run(annotation, func(t *testing.T) {
			g := NewWithT(t)
			parent := handoffParent("canary", "example.com")
			other := vhostChild("other", "example.com", testOldShardClass)
			other.Annotations = map[string]string{annotation: testNewShardClass}
			r := newTestShardedHTTPProxyReconciler(t, parent, other)
			applyHandoff(t, r)
			applyHandoff(t, r)
			g.Expect(readHandoffChild(t, r, "canary-0").Spec.VirtualHost).To(BeNil())
		})
	}
	NewWithT(t).Expect(vhostKey("", "EXAMPLE.COM")).To(Equal(vhostKey("contour", "example.com")))
}

func TestHTTPProxyHandoffSelectsOldestWaitingParent(t *testing.T) {
	for _, sameTime := range []bool{false, true} {
		t.Run(fmt.Sprintf("same-creation-time=%v", sameTime), func(t *testing.T) {
			g := NewWithT(t)
			older := handoffParent("a", "example.com")
			newer := handoffParent("b", "example.com")
			if !sameTime {
				newer.CreationTimestamp = metav1.NewTime(older.CreationTimestamp.Add(time.Second))
			}
			waiting := handoffChild(older, "a-0", "")
			waiting.Annotations = map[string]string{PendingVhostAnnotation: "EXAMPLE.COM"}
			r := newTestShardedHTTPProxyReconciler(t, newer, older, waiting)
			applyHandoff(t, r)
			applyHandoff(t, r)
			g.Expect(readHandoffChild(t, r, "b-0").Spec.VirtualHost).To(BeNil())
			olderReconciler := newTestShardedHTTPProxyReconciler(t, older)
			olderReconciler.Client = r.Client
			applyHandoff(t, olderReconciler)
			applyHandoff(t, olderReconciler)
			g.Expect(readHandoffChild(t, olderReconciler, "a-0").Spec.VirtualHost.Fqdn).To(Equal("example.com"))
			applyHandoff(t, r)
			g.Expect(readHandoffChild(t, r, "b-0").Spec.VirtualHost).To(BeNil())
		})
	}
}

type failingHandoffReader struct {
	client.Reader
}

type countingHandoffReader struct {
	client.Reader
	lists int
}

func (c *countingHandoffReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	c.lists++
	return c.Reader.List(ctx, list, opts...)
}

func TestHTTPProxyHandoffReservesWithinOnePublicationPass(t *testing.T) {
	g := NewWithT(t)
	parent := handoffParent("canary", "example.com")
	r := newTestShardedHTTPProxyReconciler(t, parent)
	reader := &countingHandoffReader{Reader: r.Client}
	r.APIReader = reader
	publication := httpProxyPublication{r: &r.ShardedReconciler}
	first := handoffChild(parent, "canary-0", "example.com")
	second := handoffChild(parent, "canary-tmp-0", "EXAMPLE.COM")
	independent := handoffChild(parent, "canary-1", "independent.com")
	g.Expect(publication.prepare(first, nil)).To(Succeed())
	g.Expect(publication.prepare(second, nil)).To(Succeed())
	g.Expect(publication.prepare(independent, nil)).To(Succeed())
	g.Expect(first.Spec.VirtualHost).NotTo(BeNil())
	g.Expect(second.Spec.VirtualHost).To(BeNil())
	g.Expect(independent.Spec.VirtualHost).NotTo(BeNil())
	g.Expect(reader.lists).To(Equal(1), "one live cluster LIST per apply pass, not per host")
}

func (f failingHandoffReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return fmt.Errorf("API unavailable")
}

func TestHTTPProxyHandoffUsesLiveReaderAndFailsClosed(t *testing.T) {
	g := NewWithT(t)
	parent := handoffParent("canary", "example.com")
	r := newTestShardedHTTPProxyReconciler(t, parent)
	old := vhostChild("stable-0", "example.com", testNewShardClass)
	// The cached client does not know about the incumbent, but the live API
	// does. Publication must use the live result.
	r.APIReader = fake.NewClientBuilder().WithScheme(r.Scheme).WithObjects(old).Build()
	desired := handoffChild(parent, "canary-0", "example.com")
	publication := httpProxyPublication{r: &r.ShardedReconciler}
	g.Expect(publication.prepare(desired, nil)).To(Succeed())
	g.Expect(desired.Spec.VirtualHost).To(BeNil())

	r.APIReader = failingHandoffReader{Reader: r.Client}
	// Exercise the write path as well: guard errors must reach the queue,
	// not be swallowed as a successful reconcile.
	objects, err := r.NewHTTPProxiesFromShardedHTTPProxy()
	g.Expect(err).NotTo(HaveOccurred())
	_, err = r.applyObjectsToCluster(objects) // backend is allowed
	g.Expect(err).NotTo(HaveOccurred())
	objects, err = r.NewHTTPProxiesFromShardedHTTPProxy()
	g.Expect(err).NotTo(HaveOccurred())
	_, err = r.applyObjectsToCluster(objects)
	g.Expect(err).To(MatchError(ContainSubstring("API unavailable")))
	err = r.Get(r.ctx, client.ObjectKey{Namespace: parent.Namespace, Name: "canary-0"}, &contourv1.HTTPProxy{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
}

func TestHTTPProxyHandoffEnqueuesOtherOwners(t *testing.T) {
	g := NewWithT(t)
	parent := handoffParent("canary", "example.com")
	waiting := handoffChild(parent, "canary-0", "")
	waiting.Annotations = map[string]string{PendingVhostAnnotation: "example.com"}
	r := newTestShardedHTTPProxyReconciler(t, parent, waiting)
	departing := vhostChild("stable-0", "EXAMPLE.COM", testNewShardClass)
	departing.Namespace = "another-namespace"
	g.Expect(enqueuePendingHTTPProxies(r.ctx, r.Client, departing)).To(Equal([]ctrl.Request{{NamespacedName: client.ObjectKeyFromObject(parent)}}))
	departing.Spec.IngressClassName = testOldShardClass
	g.Expect(enqueuePendingHTTPProxies(r.ctx, r.Client, departing)).To(BeEmpty())
}

func TestHTTPProxyHandoffReconcileBypassesShardCooldown(t *testing.T) {
	g := NewWithT(t)
	parent := handoffParent("canary", "example.com")
	finalizer, allShards := "test/finalizer", "test/all-shards"
	parent.Finalizers = []string{finalizer}
	backend := handoffChild(parent, "canary", "")
	waiting := handoffChild(parent, "canary-0", "")
	waiting.Annotations = map[string]string{PendingVhostAnnotation: "example.com"}
	waiting.Spec.Includes = []contourv1.Include{{Name: "canary", Namespace: parent.Namespace}}
	r := newTestShardedHTTPProxyReconciler(t, parent, backend, waiting)
	r.Initialized = true
	r.MaxShards = map[string]int{testNewShardClass: 0}
	r.FinalizerKey = &finalizer
	r.AllShardsPlacementAnnotation = &allShards
	r.initApplyPlan(testNewShardClass)
	r.NextApplyTime[testNewShardClass].SetLastCreating(time.Now().Add(time.Hour))
	_, err := r.Reconcile(r.ctx, *r.req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(readHandoffChild(t, r, "canary-0").Spec.VirtualHost.Fqdn).To(Equal("example.com"))
}

func TestHTTPProxyHandoffFinalizerKeepsBackendUntilRootDisappears(t *testing.T) {
	g := NewWithT(t)
	parent := handoffParent("stable", "example.com")
	finalizer := "test/finalizer"
	parent.Finalizers = []string{finalizer}
	backend := handoffChild(parent, "stable", "")
	root := handoffChild(parent, "stable-0", "example.com")
	root.Spec.Includes = []contourv1.Include{{Name: backend.Name}}
	root.Finalizers = []string{"test/hold"}
	for _, obj := range []*contourv1.HTTPProxy{backend, root} {
		obj.Annotations = map[string]string{
			AutoDeleteAfterAnnotation: time.Now().Add(-time.Minute).Format(time.RFC3339),
			testUnregisterAnnotation:  "true",
		}
	}
	r := newTestShardedHTTPProxyReconciler(t, parent, backend, root)
	r.FinalizerDeletionTerminationPeriod = r.TerminationPeriod
	for i := 0; i < 2; i++ {
		res, err := r.handleFinalizer(finalizer)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.RequeueAfter).To(Equal(time.Second))
		g.Expect(r.Get(r.ctx, client.ObjectKeyFromObject(backend), &contourv1.HTTPProxy{})).To(Succeed())
		g.Expect(controllerutil.ContainsFinalizer(parent, finalizer)).To(BeTrue())
	}
	g.Expect(r.Get(r.ctx, client.ObjectKeyFromObject(root), root)).To(Succeed())
	root.Finalizers = nil
	g.Expect(r.Update(r.ctx, root)).To(Succeed())
	_, err := r.handleFinalizer(finalizer)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(apierrors.IsNotFound(r.Get(r.ctx, client.ObjectKeyFromObject(backend), &contourv1.HTTPProxy{}))).To(BeTrue())
	_, err = r.handleFinalizer(finalizer)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(controllerutil.ContainsFinalizer(parent, finalizer)).To(BeFalse())
}

func TestHTTPProxyHandoffDoesNotAdoptRecreatedParentChildren(t *testing.T) {
	g := NewWithT(t)
	parent := handoffParent("canary", "example.com")
	previous := parent.DeepCopy()
	previous.UID = "previous-incarnation"
	child := handoffChild(previous, "canary", "")
	r := newTestShardedHTTPProxyReconciler(t, parent, child)
	children, err := r.listOwnedHTTPProxies()
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(children).To(BeEmpty())
	rawChildren, err := r.getObjectChildren()
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(rawChildren.Items).To(BeEmpty())
	objects, err := r.NewHTTPProxiesFromShardedHTTPProxy()
	g.Expect(err).NotTo(HaveOccurred())
	_, err = r.applyObjectsToCluster(objects)
	g.Expect(err).To(MatchError(ContainSubstring("another controller")))
}

func TestHTTPProxyHandoffCleanupDoesNotBlockRootBehindBackend(t *testing.T) {
	g := NewWithT(t)
	parent := handoffParent("stable", "")
	backend := handoffChild(parent, "stable", "")
	root := handoffChild(parent, "stable-0", "example.com")
	root.Spec.Includes = []contourv1.Include{{Name: backend.Name, Namespace: parent.Namespace}}
	for _, obj := range []*contourv1.HTTPProxy{backend, root} {
		obj.Annotations = map[string]string{
			AutoDeleteAfterAnnotation: time.Now().Add(-time.Minute).Format(time.RFC3339),
			testUnregisterAnnotation:  "true",
		}
	}
	r := newTestShardedHTTPProxyReconciler(t, parent, backend, root)
	_, err := r.deleteUnlistedObjects(map[string][]map[string]string{})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.Get(r.ctx, client.ObjectKeyFromObject(backend), &contourv1.HTTPProxy{})).To(Succeed())
	g.Expect(apierrors.IsNotFound(r.Get(r.ctx, client.ObjectKeyFromObject(root), &contourv1.HTTPProxy{}))).To(BeTrue())
	_, err = r.deleteUnlistedObjects(map[string][]map[string]string{})
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(apierrors.IsNotFound(r.Get(r.ctx, client.ObjectKeyFromObject(backend), &contourv1.HTTPProxy{}))).To(BeTrue())
}
