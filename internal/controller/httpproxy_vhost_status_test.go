package controller

import (
	"context"
	"fmt"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"testing"

	. "github.com/onsi/gomega"
	contourv1 "github.com/projectcontour/contour/apis/projectcontour/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	controllerv1 "k8s.tochka.com/sharded-ingress-controller/api/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type publicationFaultClient struct {
	client.Client
	create func(client.Object) error
	update func(client.Object) error
	status func(client.Object) error
}

func (c *publicationFaultClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if c.create != nil {
		if err := c.create(obj); err != nil {
			return err
		}
	}
	return c.Client.Create(ctx, obj, opts...)
}
func (c *publicationFaultClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if c.update != nil {
		if err := c.update(obj); err != nil {
			return err
		}
	}
	return c.Client.Update(ctx, obj, opts...)
}
func (c *publicationFaultClient) Status() client.SubResourceWriter {
	return publicationStatusWriter{c.Client.Status(), c}
}

type publicationStatusWriter struct {
	client.SubResourceWriter
	parent *publicationFaultClient
}

func (w publicationStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if w.parent.status != nil {
		if err := w.parent.status(obj); err != nil {
			return err
		}
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

func storedVhostParent(t *testing.T, r *ShardedHTTPProxyReconciler) *controllerv1.ShardedHTTPProxy {
	t.Helper()
	p := &controllerv1.ShardedHTTPProxy{}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(r.ShardedHTTPProxy), p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestVhostReservationIsPersistedBeforeCreateAndSurvivesRestart(t *testing.T) {
	g := NewWithT(t)
	parent := handoffParent("canary", "example.com")
	r := readyVhostReconciler(t, parent)
	attempted := false
	fault := &publicationFaultClient{Client: r.Client}
	fault.create = func(obj client.Object) error {
		if obj.GetName() != "canary-0" {
			return nil
		}
		attempted = true
		record := findVhostEntry(storedVhostParent(t, r).Status.CreatedObjects, "canary-0")
		g.Expect(record["fqdn"]).To(Equal("example.com"))
		g.Expect(record["ingressClassName"]).To(Equal(testNewShardClass))
		return fmt.Errorf("interrupted CREATE")
	}
	r.Client = fault
	for i := 0; i < 8; i++ {
		_, err := r.Reconcile(context.Background(), *r.req)
		if err != nil {
			g.Expect(err).To(MatchError(ContainSubstring("interrupted CREATE")))
			break
		}
	}
	g.Expect(attempted).To(BeTrue())
	g.Expect(apierrors.IsNotFound(r.Get(context.Background(), client.ObjectKey{Namespace: parent.Namespace, Name: "canary-0"}, &contourv1.HTTPProxy{}))).To(BeTrue())
	fault.create = nil
	restarted := readyVhostReconciler(t, storedVhostParent(t, r))
	restarted.Client = fault
	for i := 0; i < 5; i++ {
		reconcileVhost(t, restarted)
	}
	g.Expect(readHandoffChild(t, restarted, "canary-0").Spec.VirtualHost.Fqdn).To(Equal("example.com"))
	entry := findVhostEntry(storedVhostParent(t, restarted).Status.CreatedObjects, "canary-0")
	g.Expect(entry["pendingFqdn"]).To(BeEmpty())
	g.Expect(findVhostEntry(storedVhostParent(t, restarted).Status.CreatedObjects, "canary")).NotTo(HaveKey("fqdn"))
}

func TestVhostStatusFailurePreventsRootWrite(t *testing.T) {
	g := NewWithT(t)
	parent := handoffParent("canary", "example.com")
	r := readyVhostReconciler(t, parent)
	attempted := false
	fault := &publicationFaultClient{Client: r.Client}
	fault.status = func(obj client.Object) error {
		p := obj.(*controllerv1.ShardedHTTPProxy)
		if findVhostEntry(p.Status.CreatedObjects, "canary-0")["fqdn"] != "" {
			return fmt.Errorf("status unavailable")
		}
		return nil
	}
	fault.create = func(obj client.Object) error {
		if obj.GetName() == "canary-0" {
			attempted = true
		}
		return nil
	}
	r.Client = fault
	failed := false
	for i := 0; i < 8; i++ {
		_, err := r.Reconcile(context.Background(), *r.req)
		if err != nil {
			g.Expect(err).To(MatchError(ContainSubstring("status unavailable")))
			failed = true
			break
		}
	}
	g.Expect(failed).To(BeTrue())
	g.Expect(attempted).To(BeFalse())
	g.Expect(findVhostEntry(storedVhostParent(t, r).Status.CreatedObjects, "canary-0")).To(BeNil())
}

func TestPendingVhostRetainsBothPairsAcrossWriteAndStatusFailures(t *testing.T) {
	for _, failure := range []string{"root-update", "status-after-update"} {
		t.Run(failure, func(t *testing.T) {
			g := NewWithT(t)
			parent := handoffParent("canary", "old.com")
			recordPublished(parent, "canary-0", "old.com", testOldShardClass)
			root := handoffChild(parent, "canary-0", "old.com")
			root.Spec.IngressClassName = testOldShardClass
			r := readyVhostReconciler(t, parent, root)
			fault := &publicationFaultClient{Client: r.Client}
			fault.update = func(obj client.Object) error {
				if failure == "root-update" && obj.GetName() == root.Name {
					return fmt.Errorf("root update interrupted")
				}
				return nil
			}
			fault.status = func(obj client.Object) error {
				entry := findVhostEntry(obj.(*controllerv1.ShardedHTTPProxy).Status.CreatedObjects, root.Name)
				if failure == "status-after-update" && entry["fqdn"] == "new.com" && entry["pendingFqdn"] == "" {
					return fmt.Errorf("completion interrupted")
				}
				return nil
			}
			r.Client = fault
			desired := handoffChild(parent, root.Name, "new.com")
			plan := NewChildObj{ShardName: testNewShardClass, Obj: desired, Vhost: &httpProxyVhost{"new.com", testNewShardClass}}
			_, err := r.applyObjectsToCluster([]NewChildObj{plan})
			g.Expect(err).To(HaveOccurred())
			entry := findVhostEntry(storedVhostParent(t, r).Status.CreatedObjects, root.Name)
			g.Expect(entry["fqdn"]).To(Equal("old.com"))
			g.Expect(entry["ingressClassName"]).To(Equal(testOldShardClass))
			g.Expect(entry["pendingFqdn"]).To(Equal("new.com"))
			g.Expect(entry["pendingIngressClassName"]).To(Equal(testNewShardClass))
			fault.update = nil
			fault.status = nil
			// A third edit arrives before recovery. Both old and pending claims must
			// survive until the reserved intermediate configuration is confirmed.
			third := handoffChild(parent, root.Name, "third.com")
			plan.Obj = third
			plan.Vhost = &httpProxyVhost{"third.com", testNewShardClass}
			restarted := readyVhostReconciler(t, storedVhostParent(t, r))
			restarted.Client = fault
			_, err = restarted.applyObjectsToCluster([]NewChildObj{plan})
			g.Expect(err).NotTo(HaveOccurred())
			entry = findVhostEntry(storedVhostParent(t, restarted).Status.CreatedObjects, root.Name)
			g.Expect(entry["fqdn"]).To(Equal("third.com"))
			g.Expect(entry).NotTo(HaveKey("pendingFqdn"))
			g.Expect(readHandoffChild(t, restarted, root.Name).Spec.VirtualHost.Fqdn).To(Equal("third.com"))
		})
	}
}

func TestRemovedAnnotationDomainRemainsHeldUntilRootActuallyDisappears(t *testing.T) {
	g := NewWithT(t)
	stable := handoffParent("stable", "independent.com")
	recordPublished(stable, "stable-0", "example.com", testNewShardClass)
	root := handoffChild(stable, "stable-0", "intentionally-different-child-spec.com")
	root.Finalizers = []string{"test/hold"}
	canary := handoffParent("canary", "example.com")
	waiting := readyVhostReconciler(t, canary, stable, root)
	reconcileVhost(t, waiting)
	g.Expect(canary.Status.Reason).To(Equal("DuplicateVhost"))
	g.Expect(waiting.Delete(context.Background(), root)).To(Succeed())
	reconcileVhost(t, waiting)
	g.Expect(canary.Status.Reason).To(Equal("DuplicateVhost"))
	g.Expect(waiting.Get(context.Background(), client.ObjectKeyFromObject(root), root)).To(Succeed())
	root.Finalizers = nil
	g.Expect(waiting.Update(context.Background(), root)).To(Succeed())
	owner := readyVhostReconciler(t, stable)
	owner.Client = waiting.Client
	plans, err := owner.NewHTTPProxiesFromShardedHTTPProxy()
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(owner.syncVhostStatus(plans)).To(Succeed())
	// The vacated index may be reused, but the retired domain must be gone.
	for _, entries := range storedVhostParent(t, owner).Status.CreatedObjects {
		for _, entry := range entries {
			g.Expect(entry["fqdn"]).NotTo(Equal("example.com"))
		}
	}
	for i := 0; i < 5; i++ {
		reconcileVhost(t, waiting)
	}
	g.Expect(canary.Status.Reason).To(BeEmpty())
}

func TestVhostConflictSourcesAreParentsAndStatusOnly(t *testing.T) {
	g := NewWithT(t)
	// A standalone HTTPProxy with the same spec is outside parent coordination.
	parent := handoffParent("canary", "example.com")
	standalone := vhostChild("standalone", "example.com", testNewShardClass)
	r := readyVhostReconciler(t, parent, standalone)
	for i := 0; i < 5; i++ {
		reconcileVhost(t, r)
	}
	g.Expect(parent.Status.Reason).To(BeEmpty())
	// Child spec differs, while the parent status still owns the original domain.
	root := readHandoffChild(t, r, "canary-0")
	root.Spec.VirtualHost.Fqdn = "changed-externally.com"
	g.Expect(r.Update(context.Background(), root)).To(Succeed())
	other := handoffParent("a-other", "example.com")
	g.Expect(r.Create(context.Background(), other)).To(Succeed())
	waiting := readyVhostReconciler(t, other)
	waiting.Client = r.Client
	reconcileVhost(t, waiting)
	g.Expect(other.Status.Reason).To(Equal("DuplicateVhost"))
}

type metadataFailureReader struct{ client.Reader }

func (f metadataFailureReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return fmt.Errorf("metadata unavailable")
}
func TestMetadataFailureDoesNotReleaseHistoricalClaims(t *testing.T) {
	g := NewWithT(t)
	parent := handoffParent("stable", "")
	recordPublished(parent, "stable-0", "example.com", testNewShardClass)
	r := readyVhostReconciler(t, parent)
	r.APIReader = metadataFailureReader{r.Client}
	_, err := r.Reconcile(context.Background(), *r.req)
	g.Expect(err).To(MatchError(ContainSubstring("metadata unavailable")))
	g.Expect(findVhostEntry(storedVhostParent(t, r).Status.CreatedObjects, "stable-0")["fqdn"]).To(Equal("example.com"))
}

func TestPendingAndPublishedStatusUseTheirOwnEffectiveClasses(t *testing.T) {
	for _, tc := range []struct {
		host, class string
		blocked     bool
	}{
		{"old.com", testOldShardClass, true},
		{"pending.com", testNewShardClass, true},
		{"old.com", testNewShardClass, false},
	} {
		t.Run(tc.host+tc.class, func(t *testing.T) {
			g := NewWithT(t)
			stable := handoffParent("stable", "unrelated.com")
			stable.Namespace = "other"
			recordPublished(stable, "stable-0", "old.com", testOldShardClass)
			entry := stable.Status.CreatedObjects[testOldShardClass][0]
			entry["pendingFqdn"], entry["pendingIngressClassName"] = "pending.com", testNewShardClass
			// Bookkeeping shard intentionally differs from the old domain's class.
			stable.Status.CreatedObjects = map[string][]map[string]string{testNewShardClass: {entry}}
			root := handoffChild(stable, "stable-0", "spec-must-not-be-used.com")
			parent := handoffParent("canary", tc.host)
			parent.Spec.Template.Spec.IngressClassName = tc.class
			r := readyVhostReconciler(t, parent, stable, root)
			reconcileVhost(t, r)
			if tc.blocked {
				g.Expect(parent.Status.Reason).To(Equal("DuplicateVhost"))
				g.Expect(ownedVhostChildren(t, r)).To(BeEmpty())
			} else {
				g.Expect(parent.Status.Reason).To(BeEmpty())
			}
		})
	}
}

func TestStatusDomainsWakeOtherOwnersWithoutReadingChildSpec(t *testing.T) {
	g := NewWithT(t)
	stable := handoffParent("stable", "unrelated.com")
	recordPublished(stable, "stable-0", "retired.com", testNewShardClass)
	stable.Status.CreatedObjects[testNewShardClass][0]["pendingFqdn"] = "pending.com"
	stable.Status.CreatedObjects[testNewShardClass][0]["pendingIngressClassName"] = testNewShardClass
	canary := handoffParent("canary", "retired.com,pending.com")
	r := readyVhostReconciler(t, canary, stable)
	child := handoffChild(stable, "stable-0", "irrelevant-spec.com")
	requests := enqueueVhostParents(context.Background(), r.Client, child, testVHAnnotation)
	g.Expect(requests).To(ContainElement(ctrl.Request{NamespacedName: client.ObjectKeyFromObject(canary)}))
	g.Expect(desiredHostIndexValues(stable, testVHAnnotation)).To(Equal([]string{"pending.com", "retired.com", "unrelated.com"}))
}

type metadataOnlyVhostReader struct {
	client.Reader
	gets int
}

func (r *metadataOnlyVhostReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*metav1.PartialObjectMetadata); !ok {
		return fmt.Errorf("full child read forbidden")
	}
	r.gets++
	return r.Reader.Get(ctx, key, obj, opts...)
}
func (r *metadataOnlyVhostReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*controllerv1.ShardedHTTPProxyList); !ok {
		return fmt.Errorf("child LIST forbidden")
	}
	return r.Reader.List(ctx, list, opts...)
}
func TestConflictAndBackfillReadOnlyChildMetadata(t *testing.T) {
	g := NewWithT(t)
	parent := handoffParent("canary", "example.com")
	root := handoffChild(parent, "canary-0", "example.com")
	parent.Status.CreatedObjects = map[string][]map[string]string{testNewShardClass: {{"kind": "HTTPProxy", "name": "canary-0", "extra": "preserved"}}}
	r := readyVhostReconciler(t, parent, root)
	reader := &metadataOnlyVhostReader{Reader: r.Client}
	r.APIReader = reader
	plans, err := r.NewHTTPProxiesFromShardedHTTPProxy()
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(r.syncVhostStatus(plans)).To(Succeed())
	root.Spec.VirtualHost.Fqdn = "different-spec.com"
	g.Expect(r.Update(context.Background(), root)).To(Succeed())
	message, err := r.duplicateVhost(plans)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(message).To(BeEmpty())
	entry := findVhostEntry(storedVhostParent(t, r).Status.CreatedObjects, "canary-0")
	g.Expect(entry["fqdn"]).To(Equal("example.com"))
	g.Expect(entry["extra"]).To(Equal("preserved"))
	g.Expect(reader.gets).To(BeNumerically(">", 0))
}

func TestSpecChangeDuringReservationAbortsOldPlan(t *testing.T) {
	g := NewWithT(t)
	parent := handoffParent("canary", "old.com")
	r := readyVhostReconciler(t, parent)
	latest := parent.DeepCopy()
	latest.Annotations[testVHAnnotation] = "new.com"
	g.Expect(r.Update(context.Background(), latest)).To(Succeed())
	root := handoffChild(parent, "canary-0", "old.com")
	err := r.reserveVhost(NewChildObj{ShardName: testNewShardClass, Obj: root, Vhost: &httpProxyVhost{"old.com", testNewShardClass}})
	g.Expect(err).To(MatchError(ContainSubstring("changed during virtual host publication")))
	g.Expect(findVhostEntry(storedVhostParent(t, r).Status.CreatedObjects, root.Name)).To(BeNil())
}

func TestPreflightIncludesTemporaryMigrationPlacement(t *testing.T) {
	g := NewWithT(t)
	parent := handoffParent("canary", "example.com")
	stable := handoffParent("stable", "unrelated.com")
	recordPublished(stable, "stable-0", "example.com", testOldShardClass)
	root := handoffChild(stable, "stable-0", "not-the-source.com")
	r := readyVhostReconciler(t, parent, stable, root)
	// The parent requests the new class, but a tmp backend may hold publication
	// on the old class during migration, even before any domain roots exist.
	plans := []NewChildObj{{Vhost: &httpProxyVhost{"must-not-be-used.com", testOldShardClass}}}
	message, err := r.duplicateVhost(plans)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(message).To(ContainSubstring("Domain example.com on ingress class " + testOldShardClass))
}

func TestRootReusedAsBackendReleasesClaimOnlyAfterSuccessfulWrite(t *testing.T) {
	g := NewWithT(t)
	parent := handoffParent("canary", "")
	recordPublished(parent, "canary-0", "old.com", testOldShardClass)
	parent.Status.CreatedObjects[testOldShardClass][0]["extra"] = "preserved"
	root := handoffChild(parent, "canary-0", "old.com")
	r := readyVhostReconciler(t, parent, root)
	fault := &publicationFaultClient{Client: r.Client, update: func(client.Object) error { return fmt.Errorf("backend update failed") }}
	r.Client = fault
	backend := handoffChild(parent, root.Name, "")
	plan := NewChildObj{ShardName: testNewShardClass, Obj: backend}
	_, err := r.applyObjectsToCluster([]NewChildObj{plan})
	g.Expect(err).To(MatchError(ContainSubstring("backend update failed")))
	g.Expect(findVhostEntry(storedVhostParent(t, r).Status.CreatedObjects, root.Name)["fqdn"]).To(Equal("old.com"))
	fault.update = nil
	_, err = r.applyObjectsToCluster([]NewChildObj{plan})
	g.Expect(err).NotTo(HaveOccurred())
	entry := findVhostEntry(storedVhostParent(t, r).Status.CreatedObjects, root.Name)
	g.Expect(entry).NotTo(HaveKey("fqdn"))
	g.Expect(entry["extra"]).To(Equal("preserved"))
	g.Expect(readHandoffChild(t, r, root.Name).Spec.VirtualHost).To(BeNil())
}
