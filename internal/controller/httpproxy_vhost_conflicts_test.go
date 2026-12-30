package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	contourv1 "github.com/projectcontour/contour/apis/projectcontour/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	controllerv1 "k8s.tochka.com/sharded-ingress-controller/api/v1"
)

const testHTTPProxyFinalizer = "test.example.com/finalizer"

func vhostParent(name, hosts string) *controllerv1.ShardedHTTPProxy {
	parent := newRegularModeShardedHTTPProxy(hosts, nil)
	parent.Name = name
	parent.UID = types.UID(name)
	parent.Finalizers = []string{testHTTPProxyFinalizer}
	return parent
}

func newVhostReconciler(t *testing.T, parent *controllerv1.ShardedHTTPProxy, others ...client.Object) *ShardedHTTPProxyReconciler {
	t.Helper()
	r := newTestShardedHTTPProxyReconciler(t, parent, others...)
	r.ShardedHTTPProxy = &controllerv1.ShardedHTTPProxy{}
	r.Initialized = true
	r.MaxShards = map[string]int{testNewShardClass: 0, testOldShardClass: 0}
	finalizer := testHTTPProxyFinalizer
	allShards := "test.example.com/all-shards"
	r.FinalizerKey = &finalizer
	r.AllShardsPlacementAnnotation = &allShards
	return r
}

func reconcileVhost(t *testing.T, r *ShardedHTTPProxyReconciler, parent *controllerv1.ShardedHTTPProxy) ctrl.Result {
	t.Helper()

	assert := NewWithT(t)
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)}
	result, err := r.Reconcile(context.Background(), request)
	assert.Expect(err).NotTo(HaveOccurred())

	if result.Requeue && result.RequeueAfter == 0 {
		result, err = r.Reconcile(context.Background(), request)
		assert.Expect(err).NotTo(HaveOccurred())
	}

	return result
}

func expectVhostConflict(t *testing.T, r *ShardedHTTPProxyReconciler, parent *controllerv1.ShardedHTTPProxy, blocker string) {
	t.Helper()
	g := NewWithT(t)
	g.Expect(reconcileVhost(t, r, parent).RequeueAfter).To(Equal(*r.TerminationPeriod))
	g.Expect(r.Get(r.ctx, client.ObjectKeyFromObject(parent), parent)).To(Succeed())
	g.Expect(parent.Status.Phase).To(Equal("Error"))
	g.Expect(parent.Status.Reason).To(Equal("DuplicateVhost"))
	g.Expect(parent.Status.Message).To(ContainSubstring(blocker))

	var proxies contourv1.HTTPProxyList
	g.Expect(r.List(r.ctx, &proxies, client.InNamespace(parent.Namespace))).To(Succeed())
	for i := range proxies.Items {
		g.Expect(httpProxyBelongsTo(&proxies.Items[i], parent)).To(BeFalse(), "unexpected child %s", proxies.Items[i].Name)
	}
}

func TestDuplicateVhostParentPriority(t *testing.T) {
	for _, winnerFirst := range []bool{false, true} {
		name := "loser first"
		if winnerFirst {
			name = "winner first"
		}
		t.Run(name, func(t *testing.T) {
			g := NewWithT(t)
			winner := vhostParent("winner", "shared.example.com")
			winner.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
			loser := vhostParent("loser", "free.example.com,SHARED.example.com")
			loser.CreationTimestamp = metav1.NewTime(time.Unix(2, 0))
			r := newVhostReconciler(t, winner, loser)
			if winnerFirst {
				reconcileVhost(t, r, winner)
			}
			expectVhostConflict(t, r, loser, "ShardedHTTPProxy default/winner")
			version := loser.ResourceVersion
			expectVhostConflict(t, r, loser, "ShardedHTTPProxy default/winner")
			g.Expect(loser.ResourceVersion).To(Equal(version))
			if !winnerFirst {
				reconcileVhost(t, r, winner)
			}
			reconcileVhost(t, r, winner)
			g.Expect(liveFqdns(t, r.Client)).To(Equal(map[string][]string{"shared.example.com": {"winner-0"}}))
		})
	}
}

func TestDuplicateVhostReservationWithDelayedParentList(t *testing.T) {
	g := NewWithT(t)
	older := vhostParent("older", "shared.example.com")
	older.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
	newer := vhostParent("newer", "shared.example.com")
	newer.CreationTimestamp = metav1.NewTime(time.Unix(2, 0))
	r := newVhostReconciler(t, newer, older)
	hideOlder, hideVhost := true, false
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			if parents, ok := list.(*controllerv1.ShardedHTTPProxyList); ok && hideOlder {
				for i := range parents.Items {
					if parents.Items[i].UID == newer.UID {
						parents.Items = parents.Items[i : i+1]
						break
					}
				}
			}
			if proxies, ok := list.(*contourv1.HTTPProxyList); ok && hideVhost {
				for i := range proxies.Items {
					if proxies.Items[i].Name == "newer-0" {
						proxies.Items = append(proxies.Items[:i], proxies.Items[i+1:]...)
						break
					}
				}
			}
			return nil
		},
	})
	reconcileVhost(t, r, newer)
	g.Expect(liveFqdns(t, r.Client)).To(BeEmpty(), "only the root proxy exists")
	hideOlder = false
	expectVhostConflict(t, r, older, "ShardedHTTPProxy default/newer")
	reconcileVhost(t, r, newer)
	g.Expect(liveFqdns(t, r.Client)).To(Equal(map[string][]string{"shared.example.com": {"newer-0"}}))
	hideVhost = true
	expectVhostConflict(t, r, older, "ShardedHTTPProxy default/newer")
	hideVhost = false
	expectVhostConflict(t, r, older, "HTTPProxy default/newer-0")
}

func TestDuplicateVhostParentPriorityUsesMigrationClass(t *testing.T) {
	older := vhostParent("a", "shared.example.com")
	older.Status.CreatedObjects = map[string][]map[string]string{
		testOldShardClass: {{"name": older.Name, "kind": "HTTPProxy"}},
	}
	contender := vhostParent("b", "shared.example.com")
	contender.Spec.Template.Spec.IngressClassName = testOldShardClass
	r := newVhostReconciler(t, contender, older)
	// Equal creation timestamps give a priority by name.
	expectVhostConflict(t, r, contender, "ShardedHTTPProxy default/a")
}

func TestDuplicateVhostWaitsForActualRelease(t *testing.T) {
	g := NewWithT(t)
	owner := vhostParent("owner", "")
	waiting := vhostParent("waiting", "free.example.com,shared.example.com")
	child := vhostChild("owner-0-tmp-0", "SHARED.example.com", testOldShardClass)
	child.OwnerReferences[0].Name = owner.Name
	child.OwnerReferences[0].UID = owner.UID
	child.Annotations = map[string]string{
		"projectcontour.io/ingress.class": testNewShardClass,
		"kubernetes.io/ingress.class":     testOldShardClass,
		AutoDeleteAfterAnnotation:         time.Now().Add(time.Minute).Format(time.RFC3339),
	}
	r := newVhostReconciler(t, waiting, owner, child)
	expectVhostConflict(t, r, waiting, "HTTPProxy default/owner-0-tmp-0")

	g.Expect(r.Get(r.ctx, client.ObjectKeyFromObject(child), child)).To(Succeed())
	child.Spec.VirtualHost.Fqdn = "released.example.com"
	g.Expect(r.Update(r.ctx, child)).To(Succeed())
	g.Expect(reconcileVhost(t, r, waiting).RequeueAfter).To(BeZero())
	g.Expect(r.Get(r.ctx, client.ObjectKeyFromObject(waiting), waiting)).To(Succeed())
	g.Expect(waiting.Status.Phase).To(Equal("NotReconciled"))
	g.Expect(waiting.Status.Reason).To(BeEmpty())
	g.Expect(waiting.Status.Message).To(BeEmpty())
	g.Expect(waiting.Status.CreatedObjects[testNewShardClass]).To(ContainElement(map[string]string{"name": "waiting", "kind": "HTTPProxy"}))
	for i := 0; i < 2; i++ {
		reconcileVhost(t, r, waiting)
		g.Expect(r.Get(r.ctx, client.ObjectKeyFromObject(waiting), waiting)).To(Succeed())
		g.Expect(waiting.Status.Phase).To(Equal("NotReconciled"))
	}
	reconcileVhost(t, r, waiting)
	g.Expect(r.Get(r.ctx, client.ObjectKeyFromObject(waiting), waiting)).To(Succeed())
	g.Expect(waiting.Status.Phase).To(Equal("Valid"))
	g.Expect(waiting.Status.CreatedObjects[testNewShardClass]).To(HaveLen(3))
	version := waiting.ResourceVersion
	reconcileVhost(t, r, waiting)
	g.Expect(r.Get(r.ctx, client.ObjectKeyFromObject(waiting), waiting)).To(Succeed())
	g.Expect(waiting.ResourceVersion).To(Equal(version))
}

func TestDuplicateVhostUnmanagedProxyDeletion(t *testing.T) {
	g := NewWithT(t)
	parent := vhostParent("app", "shared.example.com")
	proxy := vhostChild("unmanaged", "shared.example.com", testNewShardClass)
	proxy.OwnerReferences = nil
	proxy.Namespace = "other"
	r := newVhostReconciler(t, parent, proxy)
	expectVhostConflict(t, r, parent, "HTTPProxy other/unmanaged")
	g.Expect(r.Delete(r.ctx, proxy)).To(Succeed())
	reconcileVhost(t, r, parent)
	reconcileVhost(t, r, parent)
	g.Expect(liveFqdns(t, r.Client)["shared.example.com"]).To(ConsistOf("app-0"))
}

func TestDuplicateVhostScopesToEffectiveClass(t *testing.T) {
	g := NewWithT(t)
	parent := vhostParent("app", "shared.example.com")
	otherClass := vhostChild("unmanaged", "shared.example.com", testOldShardClass)
	otherClass.OwnerReferences = nil
	r := newVhostReconciler(t, parent, otherClass)
	reconcileVhost(t, r, parent)
	reconcileVhost(t, r, parent)
	g.Expect(liveFqdns(t, r.Client)["shared.example.com"]).To(ConsistOf("unmanaged", "app-0"))
	g.Expect(reconcileVhost(t, r, parent).RequeueAfter).To(BeZero())
}

func TestDuplicateVhostSameNameAcrossNamespaces(t *testing.T) {
	g := NewWithT(t)
	winner := vhostParent("app", "shared.example.com")
	loser := vhostParent("app", "shared.example.com")
	loser.Namespace = "other"
	loser.UID = "other-app"
	r := newVhostReconciler(t, winner, loser)
	expectVhostConflict(t, r, loser, "ShardedHTTPProxy default/app")
	reconcileVhost(t, r, winner)
	reconcileVhost(t, r, winner)
	sameName := vhostChild("app-0", "different.example.com", testNewShardClass)
	sameName.Namespace = "third"
	sameName.OwnerReferences = nil
	g.Expect(r.Create(r.ctx, sameName)).To(Succeed())
	expectVhostConflict(t, r, loser, "HTTPProxy default/app-0")
}

func TestDuplicateVhostCacheReadErrorBlocksWrites(t *testing.T) {
	g := NewWithT(t)
	parent := vhostParent("app", "shared.example.com")
	r := newVhostReconciler(t, parent)
	cacheErr := errors.New("list failed")
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*controllerv1.ShardedHTTPProxyList); ok {
				return cacheErr
			}
			return c.List(ctx, list, opts...)
		},
	})
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)}
	initial, err := r.Reconcile(context.Background(), request)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(initial.Requeue).To(BeTrue())

	_, err = r.Reconcile(context.Background(), request)
	g.Expect(err).To(MatchError(cacheErr))

	var proxies contourv1.HTTPProxyList
	g.Expect(r.List(r.ctx, &proxies)).To(Succeed())
	g.Expect(proxies.Items).To(BeEmpty())
}
