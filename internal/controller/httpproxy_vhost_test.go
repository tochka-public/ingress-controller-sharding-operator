package controller

import (
	"context"
	"fmt"
	. "github.com/onsi/gomega"
	contourv1 "github.com/projectcontour/contour/apis/projectcontour/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	controllerv1 "k8s.tochka.com/sharded-ingress-controller/api/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"testing"
	"time"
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

func recordPublished(parent *controllerv1.ShardedHTTPProxy, name, host, class string) {
	parent.Status.CreatedObjects = map[string][]map[string]string{class: {{"kind": "HTTPProxy", "name": name, "fqdn": host, "ingressClassName": class}}}
}

func readHandoffChild(t *testing.T, r *ShardedHTTPProxyReconciler, name string) *contourv1.HTTPProxy {
	t.Helper()
	proxy := &contourv1.HTTPProxy{}
	if err := r.Client.Get(context.Background(), client.ObjectKey{Namespace: r.ShardedHTTPProxy.Namespace, Name: name}, proxy); err != nil {
		t.Fatal(err)
	}
	return proxy
}

func readyVhostReconciler(t *testing.T, parent *controllerv1.ShardedHTTPProxy, objects ...client.Object) *ShardedHTTPProxyReconciler {
	t.Helper()
	r := newTestShardedHTTPProxyReconciler(t, parent, objects...)
	finalizer, all := "test/finalizer", "test/all-shards"
	r.Initialized = true
	r.FinalizerKey, r.AllShardsPlacementAnnotation = &finalizer, &all
	r.MaxShards = map[string]int{testNewShardClass: 0, testOldShardClass: 0}
	return r
}

func reconcileVhost(t *testing.T, r *ShardedHTTPProxyReconciler) ctrl.Result {
	t.Helper()
	result, err := r.Reconcile(context.Background(), *r.req)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func ownedVhostChildren(t *testing.T, r *ShardedHTTPProxyReconciler) []contourv1.HTTPProxy {
	t.Helper()
	children, err := r.listOwnedHTTPProxies()
	if err != nil {
		t.Fatal(err)
	}
	return children
}

func TestDuplicateVhostBlocksWholeParentAndRecoversAfterActualDeletion(t *testing.T) {
	for _, hosts := range []string{"example.com", "example.com,independent.com"} {
		t.Run(hosts, func(t *testing.T) {
			g := NewWithT(t)
			stable := handoffParent("stable", "example.com")
			stable.Namespace = "other"
			stable.Finalizers = []string{"test/hold-parent"}
			recordPublished(stable, "stable-0", "example.com", testNewShardClass)
			root := handoffChild(stable, "stable-0", "EXAMPLE.COM")
			root.Finalizers = []string{"test/hold"}
			parent := handoffParent("canary", hosts)
			r := readyVhostReconciler(t, parent, stable, root)
			g.Expect(reconcileVhost(t, r).RequeueAfter).To(Equal(time.Second))
			g.Expect(ownedVhostChildren(t, r)).To(BeEmpty())
			g.Expect(parent.Status.CurrentStatus).To(Equal("Error"))
			g.Expect(parent.Status.Reason).To(Equal("DuplicateVhost"))
			g.Expect(parent.Status.Message).To(ContainSubstring("ShardedHTTPProxy other/stable"))
			// The deleting parent retains its reservation through finalization.
			g.Expect(r.Delete(r.ctx, stable)).To(Succeed())
			g.Expect(r.Delete(r.ctx, root)).To(Succeed())
			reconcileVhost(t, r)
			g.Expect(ownedVhostChildren(t, r)).To(BeEmpty())
			g.Expect(r.Get(r.ctx, client.ObjectKeyFromObject(root), root)).To(Succeed())
			root.Finalizers = nil
			g.Expect(r.Update(r.ctx, root)).To(Succeed())
			g.Expect(r.Get(r.ctx, client.ObjectKeyFromObject(stable), stable)).To(Succeed())
			stable.Finalizers = nil
			g.Expect(r.Update(r.ctx, stable)).To(Succeed())
			restarted := readyVhostReconciler(t, parent)
			restarted.Client = r.Client
			restarted.initApplyPlan(testNewShardClass)
			restarted.NextApplyTime[testNewShardClass].SetLastCreating(time.Now().Add(time.Hour))
			reconcileVhost(t, restarted)
			g.Expect(ownedVhostChildren(t, restarted)).To(HaveLen(1), "recovery creates backend immediately despite cooldown")
			for i := 0; i < 8; i++ {
				reconcileVhost(t, restarted)
			}
			g.Expect(parent.Status.CurrentStatus).To(BeEmpty())
			g.Expect(parent.Status.Reason).To(BeEmpty())
			g.Expect(parent.Status.Message).To(BeEmpty())
			g.Expect(readHandoffChild(t, restarted, "canary-0").Spec.VirtualHost.Fqdn).To(Equal("example.com"))
		})
	}
}

func TestDuplicateVhostRetainsServingChildrenAndCreatedObjectsOnSpecConflict(t *testing.T) {
	g := NewWithT(t)
	parent := handoffParent("canary", "original.com")
	r := readyVhostReconciler(t, parent)
	for i := 0; i < 7; i++ {
		reconcileVhost(t, r)
	}
	before := parent.DeepCopy().Status.CreatedObjects
	original := readHandoffChild(t, r, "canary-0")
	foreign := handoffParent("a-foreign", "occupied.com")
	g.Expect(r.Create(r.ctx, foreign)).To(Succeed())
	parent.Annotations[testVHAnnotation] = "original.com,occupied.com"
	g.Expect(r.Update(r.ctx, parent)).To(Succeed())
	reconcileVhost(t, r)
	g.Expect(parent.Status.Reason).To(Equal("DuplicateVhost"))
	g.Expect(parent.Status.CreatedObjects).To(Equal(before))
	g.Expect(readHandoffChild(t, r, "canary-0").Spec).To(Equal(original.Spec))
	g.Expect(ownedVhostChildren(t, r)).To(HaveLen(2))
	// A corrected spec also clears the error without deleting the incumbent.
	parent.Annotations[testVHAnnotation] = "original.com"
	g.Expect(r.Update(r.ctx, parent)).To(Succeed())
	reconcileVhost(t, r)
	g.Expect(parent.Status.Reason).To(BeEmpty())
}

func TestDuplicateVhostReservesBeforeAnyChildrenExist(t *testing.T) {
	for _, sameTime := range []bool{false, true} {
		t.Run(fmt.Sprint(sameTime), func(t *testing.T) {
			g := NewWithT(t)
			older, newer := handoffParent("a", "example.com"), handoffParent("b", "example.com")
			if !sameTime {
				newer.CreationTimestamp = metav1.NewTime(older.CreationTimestamp.Add(time.Second))
			}
			r := readyVhostReconciler(t, newer, older)
			reconcileVhost(t, r)
			g.Expect(ownedVhostChildren(t, r)).To(BeEmpty())
			g.Expect(newer.Status.Message).To(ContainSubstring("reserved by ShardedHTTPProxy default/a"))
			first := readyVhostReconciler(t, older)
			first.Client = r.Client
			for i := 0; i < 6; i++ {
				reconcileVhost(t, first)
			}
			g.Expect(readHandoffChild(t, first, "a-0").Spec.VirtualHost.Fqdn).To(Equal("example.com"))
			reconcileVhost(t, r)
			g.Expect(ownedVhostChildren(t, r)).To(BeEmpty())
		})
	}
}

func TestDuplicateVhostHonorsEffectiveClass(t *testing.T) {
	cases := []struct {
		name, spec  string
		annotations map[string]string
		blocked     bool
	}{
		{"different class", testOldShardClass, nil, false},
		{"contour annotation", testOldShardClass, map[string]string{"projectcontour.io/ingress.class": testNewShardClass}, true},
		{"legacy annotation", testOldShardClass, map[string]string{"kubernetes.io/ingress.class": testNewShardClass}, true},
		{"empty contour annotation overrides legacy", testOldShardClass, map[string]string{"projectcontour.io/ingress.class": "", "kubernetes.io/ingress.class": testNewShardClass}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			parent := handoffParent("canary", "example.com")
			foreign := handoffParent("a-foreign", "EXAMPLE.COM")
			foreign.Spec.Template.Spec.IngressClassName = tc.spec
			foreign.Spec.Template.Annotations = tc.annotations
			r := readyVhostReconciler(t, parent, foreign)
			for i := 0; i < 5; i++ {
				reconcileVhost(t, r)
			}
			if tc.blocked {
				g.Expect(ownedVhostChildren(t, r)).To(BeEmpty())
				g.Expect(parent.Status.Reason).To(Equal("DuplicateVhost"))
			} else {
				g.Expect(readHandoffChild(t, r, "canary-0").Spec.VirtualHost).NotTo(BeNil())
			}
		})
	}
	NewWithT(t).Expect(vhostKey("", "EXAMPLE.COM")).To(Equal(vhostKey("contour", "example.com")))
}

type failingVhostReader struct{ client.Reader }

func (f failingVhostReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return fmt.Errorf("API unavailable")
}

func TestDuplicateVhostUsesLiveAPIAndPropagatesFailures(t *testing.T) {
	g := NewWithT(t)
	parent := handoffParent("canary", "example.com")
	r := readyVhostReconciler(t, parent)
	r.APIReader = fake.NewClientBuilder().WithScheme(r.Scheme).WithObjects(handoffParent("a-foreign", "example.com")).Build()
	reconcileVhost(t, r)
	g.Expect(ownedVhostChildren(t, r)).To(BeEmpty())
	g.Expect(parent.Status.Reason).To(Equal("DuplicateVhost"))
	r.APIReader = failingVhostReader{r.Client}
	_, err := r.Reconcile(r.ctx, *r.req)
	g.Expect(err).To(MatchError(ContainSubstring("API unavailable")))
	g.Expect(ownedVhostChildren(t, r)).To(BeEmpty())
}

func TestDuplicateVhostEnqueuesParentsWithoutChildren(t *testing.T) {
	g := NewWithT(t)
	parent := handoffParent("canary", "example.com")
	r := readyVhostReconciler(t, parent)
	departing := handoffChild(parent, "canary-0", "unrelated-child-spec.com")
	expected := []ctrl.Request{{NamespacedName: client.ObjectKeyFromObject(parent)}}
	g.Expect(enqueueVhostParents(r.ctx, r.Client, departing, testVHAnnotation)).To(Equal(expected))
	g.Expect(enqueueVhostParents(r.ctx, r.Client, parent, testVHAnnotation)).To(Equal(expected))
}

func TestHTTPProxyVhostFinalizerKeepsBackendUntilRootDisappears(t *testing.T) {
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

func TestHTTPProxyVhostDoesNotAdoptRecreatedParentChildren(t *testing.T) {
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

func TestHTTPProxyVhostCleanupDoesNotBlockRootBehindBackend(t *testing.T) {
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

func TestDuplicateVhostIncumbentWinsOverOlderWaitingParent(t *testing.T) {
	g := NewWithT(t)
	older := handoffParent("a", "example.com")
	active := handoffParent("b", "example.com")
	root := handoffChild(active, "b-0", "example.com")
	r := readyVhostReconciler(t, active, older, root)
	for i := 0; i < 5; i++ {
		reconcileVhost(t, r)
	}
	g.Expect(active.Status.Reason).To(BeEmpty())
	g.Expect(readHandoffChild(t, r, "b-0").Spec.VirtualHost.Fqdn).To(Equal("example.com"))
}

func TestDuplicateVhostPeerReservationsUseShardPlacementAndAnnotationClass(t *testing.T) {
	for _, classOverride := range []bool{false, true} {
		t.Run(fmt.Sprint(classOverride), func(t *testing.T) {
			g := NewWithT(t)
			older := handoffParent("a", "EXAMPLE.COM")
			older.Spec.Template.Spec.IngressClassName = "sharded"
			older.Annotations["test/all-shards"] = "true"
			if classOverride {
				older.Spec.Template.Annotations = map[string]string{"projectcontour.io/ingress.class": testNewShardClass}
			}
			newer := handoffParent("b", "example.com")
			if !classOverride {
				newer.Spec.Template.Spec.IngressClassName = "sharded-1"
			}
			r := readyVhostReconciler(t, newer, older)
			r.MaxShards["sharded"], r.MaxShards["sharded-1"] = 2, 0
			reconcileVhost(t, r)
			g.Expect(newer.Status.Reason).To(Equal("DuplicateVhost"))
			g.Expect(ownedVhostChildren(t, r)).To(BeEmpty())
		})
	}
}

func TestDuplicateVhostAPIFailureDoesNotCreateChildrenOrConflictStatus(t *testing.T) {
	g := NewWithT(t)
	parent := handoffParent("canary", "example.com")
	r := readyVhostReconciler(t, parent)
	r.APIReader = failingVhostReader{r.Client}
	_, err := r.Reconcile(r.ctx, *r.req)
	g.Expect(err).To(MatchError(ContainSubstring("API unavailable")))
	g.Expect(parent.Status.Reason).To(BeEmpty())
	g.Expect(ownedVhostChildren(t, r)).To(BeEmpty())
}

func TestDuplicateVhostDeletingParentWithoutRootsStillReserves(t *testing.T) {
	g := NewWithT(t)
	older := handoffParent("a", "example.com")
	older.Finalizers = []string{"test/hold"}
	older.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	newer := handoffParent("b", "example.com")
	r := readyVhostReconciler(t, newer, older)
	for i := 0; i < 5; i++ {
		reconcileVhost(t, r)
	}
	g.Expect(newer.Status.Reason).To(Equal("DuplicateVhost"))
	g.Expect(ownedVhostChildren(t, r)).To(BeEmpty())
}

func TestDuplicateVhostStatusRetryPreservesConcurrentCreatedObjects(t *testing.T) {
	g := NewWithT(t)
	parent := handoffParent("canary", "example.com")
	r := readyVhostReconciler(t, parent)
	latest := parent.DeepCopy()
	latest.Status.CreatedObjects = map[string][]map[string]string{testNewShardClass: {{"kind": "HTTPProxy", "name": "canary"}}}
	g.Expect(r.Client.Status().Update(r.ctx, latest)).To(Succeed())
	// The reconciler still has the old resourceVersion. Its first write must
	// conflict and reload the concurrent bookkeeping before retrying.
	g.Expect(r.setDuplicateVhostStatus("occupied")).To(Succeed())
	current := &controllerv1.ShardedHTTPProxy{}
	g.Expect(r.Get(r.ctx, client.ObjectKeyFromObject(parent), current)).To(Succeed())
	g.Expect(current.Status.CreatedObjects).To(Equal(latest.Status.CreatedObjects))
	g.Expect(current.Status.Reason).To(Equal("DuplicateVhost"))
	attempts := 0
	err := r.updateStatusWithRetry(func() error {
		attempts++
		return apierrors.NewConflict(schema.GroupResource{Resource: "shardedhttpproxies"}, parent.Name, fmt.Errorf("concurrent write"))
	})
	g.Expect(apierrors.IsConflict(err)).To(BeTrue())
	g.Expect(attempts).To(Equal(5))
}
