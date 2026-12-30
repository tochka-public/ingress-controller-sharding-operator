package controller

import (
	"context"
	"testing"
	"time"

	"github.com/onsi/gomega"
	contourv1 "github.com/projectcontour/contour/apis/projectcontour/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func vhostQueue(t *testing.T) workqueue.TypedRateLimitingInterface[ctrl.Request] {
	t.Helper()

	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[ctrl.Request]())
	t.Cleanup(queue.ShutDown)

	return queue
}

func TestVhostReleaseFindsClaimantsAcrossNamespaces(t *testing.T) {
	assert := gomega.NewWithT(t)
	ctx := context.Background()
	owner := vhostParent("app", "shared.example.com")
	first := vhostParent("first", "other.example.com,SHARED.example.com,,shared.example.com")
	second := vhostParent("app", "shared.example.com")
	second.Namespace, second.UID = "another", "another-app"
	deleting := vhostParent("deleting", "shared.example.com")
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	unrelated := vhostParent("unrelated", "other.example.com")
	reconciler := newVhostReconciler(t, owner, first, second, deleting, unrelated)
	proxy := vhostChild("app-0", "Shared.example.com", testNewShardClass)
	proxy.OwnerReferences[0].UID = owner.UID
	queue := vhostQueue(t)
	watch := vhostReleaseHandler(reconciler.Client)
	watch.Delete(ctx, event.DeleteEvent{Object: proxy}, queue)
	watch.Delete(ctx, event.DeleteEvent{Object: proxy}, queue)

	var keys []client.ObjectKey

	for queue.Len() > 0 {
		request, _ := queue.Get()
		keys = append(keys, request.NamespacedName)
		queue.Done(request)
	}

	assert.Expect(keys).To(gomega.ConsistOf(client.ObjectKeyFromObject(first), client.ObjectKeyFromObject(second)))
}

func TestVhostReleaseOnlyQueuesOldDomain(t *testing.T) {
	assert := gomega.NewWithT(t)
	ctx := context.Background()
	parent := vhostParent("waiting", "old.example.com")
	other := vhostParent("other", "new.example.com")
	reconciler := newVhostReconciler(t, parent, other)
	watch := vhostReleaseHandler(reconciler.Client)
	queue := vhostQueue(t)
	proxy := vhostChild("unmanaged", "old.example.com", testOldShardClass)
	proxy.OwnerReferences = nil
	proxy.Annotations = map[string]string{"projectcontour.io/ingress.class": testNewShardClass}

	root := vhostChild("root", "", testNewShardClass)

	watch.Create(ctx, event.CreateEvent{Object: proxy}, queue)
	watch.Delete(ctx, event.DeleteEvent{Object: root}, queue)

	updated := proxy.DeepCopy()
	updated.Status.CurrentStatus = "valid"
	updated.Labels["version"] = "next"
	updated.Annotations[AutoDeleteAfterAnnotation] = "2026-01-01T00:00:00Z"
	updated.Annotations["kubernetes.io/ingress.class"] = testOldShardClass
	updated.Spec.VirtualHost.Fqdn = "OLD.example.com"
	now := metav1.Now()
	updated.DeletionTimestamp = &now
	watch.Update(ctx, event.UpdateEvent{ObjectOld: proxy, ObjectNew: updated}, queue)
	assert.Expect(queue.Len()).To(gomega.BeZero())

	for _, change := range []string{"fqdn", "class", "remove virtual host"} {
		t.Run(change, func(t *testing.T) {
			check := gomega.NewWithT(t)
			requests := vhostQueue(t)
			changed := proxy.DeepCopy()

			switch change {
			case "fqdn":
				changed.Spec.VirtualHost.Fqdn = "new.example.com"
			case "class":
				delete(changed.Annotations, "projectcontour.io/ingress.class")
			case "remove virtual host":
				changed.Spec.VirtualHost = nil
			}

			watch.Update(ctx, event.UpdateEvent{ObjectOld: proxy, ObjectNew: changed}, requests)
			check.Expect(requests.Len()).To(gomega.Equal(1))

			request, _ := requests.Get()
			requests.Done(request)
			check.Expect(request.NamespacedName).To(gomega.Equal(client.ObjectKeyFromObject(parent)))
		})
	}
}

func TestVhostReleaseRespectsFutureApplySlot(t *testing.T) {
	assert := gomega.NewWithT(t)
	ctx := context.Background()
	parent := vhostParent("waiting", "shared.example.com")
	parent.Status.CreatedObjects = map[string][]map[string]string{
		testOldShardClass: {{"kind": "HTTPProxy", "name": parent.Name}},
	}
	proxy := vhostChild("blocking", "shared.example.com", testOldShardClass)
	proxy.OwnerReferences = nil
	reconciler := newVhostReconciler(t, parent, proxy)
	key := client.ObjectKeyFromObject(parent)
	initial, scheduleErr := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	assert.Expect(scheduleErr).NotTo(gomega.HaveOccurred())
	assert.Expect(initial.RequeueAfter).To(gomega.BeNumerically(">", 0))

	slot := reconciler.NextApplyTime[testNewShardClass].lastCreating
	assert.Expect(reconciler.Delete(ctx, proxy)).To(gomega.Succeed())

	queue := vhostQueue(t)
	vhostReleaseHandler(reconciler.Client).Delete(ctx, event.DeleteEvent{Object: proxy}, queue)
	assert.Expect(queue.Len()).To(gomega.Equal(1))

	request, _ := queue.Get()
	defer queue.Done(request)

	for range 2 {
		result, err := reconciler.Reconcile(ctx, request)
		assert.Expect(err).NotTo(gomega.HaveOccurred())
		assert.Expect(result.RequeueAfter).To(gomega.BeNumerically(">=", time.Until(slot)))
		assert.Expect(result.RequeueAfter).To(gomega.BeNumerically("<=", initial.RequeueAfter))
		assert.Expect(reconciler.NextApplyTime[testNewShardClass].lastCreating).To(gomega.Equal(slot))

		var children contourv1.HTTPProxyList
		assert.Expect(reconciler.List(ctx, &children)).To(gomega.Succeed())
		assert.Expect(children.Items).To(gomega.BeEmpty())
	}

	expireApplySlot(reconciler, key)

	result, err := reconciler.Reconcile(ctx, request)
	assert.Expect(err).NotTo(gomega.HaveOccurred())
	assert.Expect(result.RequeueAfter).To(gomega.BeZero())

	var children contourv1.HTTPProxyList
	assert.Expect(reconciler.List(ctx, &children)).To(gomega.Succeed())
	assert.Expect(children.Items).To(gomega.HaveLen(1))
	assert.Expect(httpProxyBelongsTo(&children.Items[0], parent)).To(gomega.BeTrue())
}

func expireApplySlot(reconciler *ShardedHTTPProxyReconciler, key client.ObjectKey) {
	slot := reconciler.pendingApplySlots[key]
	slot.notBefore = time.Now().Add(-time.Second)
	reconciler.pendingApplySlots[key] = slot
}

func TestVhostApplySlotReplansForBusyTarget(t *testing.T) {
	const busyClass = "busy-class-0"

	for _, scenario := range []struct {
		name          string
		initialClass  string
		awaitConflict bool
	}{
		{"before migration slot", testNewShardClass, false},
		{"conflict after migration slot", testNewShardClass, true},
		{"conflict without initial delay", testOldShardClass, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			assert := gomega.NewWithT(t)
			ctx := context.Background()
			parent := vhostParent("waiting", "shared.example.com")
			parent.Spec.Template.Spec.IngressClassName = scenario.initialClass
			parent.Status.CreatedObjects = map[string][]map[string]string{
				testOldShardClass: {{"kind": "HTTPProxy", "name": parent.Name}},
			}
			blocker := vhostChild("blocking", "shared.example.com", testOldShardClass)
			blocker.OwnerReferences = nil
			reconciler := newVhostReconciler(t, parent, blocker)
			reconciler.MaxShards[busyClass] = 0
			busyUntil := time.Now().Add(3 * time.Minute)
			reconciler.NextApplyTime[busyClass] = &applyPlan{lastCreating: busyUntil}
			key := client.ObjectKeyFromObject(parent)
			reconcile := func() ctrl.Result {
				result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
				assert.Expect(err).NotTo(gomega.HaveOccurred())

				return result
			}

			initial := reconcile()
			if scenario.initialClass == testNewShardClass {
				assert.Expect(initial.RequeueAfter).To(gomega.BeNumerically(">", 0))
			} else {
				assert.Expect(initial.Requeue).To(gomega.BeTrue())
			}

			if scenario.awaitConflict {
				if initial.RequeueAfter > 0 {
					expireApplySlot(reconciler, key)
				}

				assert.Expect(reconcile().RequeueAfter).To(gomega.Equal(*reconciler.TerminationPeriod))
				assert.Expect(reconciler.Get(ctx, key, parent)).To(gomega.Succeed())
				assert.Expect(parent.Status.Reason).To(gomega.Equal(duplicateVhostReason))
			}

			assert.Expect(reconciler.Delete(ctx, blocker)).To(gomega.Succeed())

			parent.Spec.Template.Spec.IngressClassName = busyClass
			assert.Expect(reconciler.Update(ctx, parent)).To(gomega.Succeed())

			newSlot := busyUntil.Add(*reconciler.ShardUpdateCooldown)
			for range 2 {
				assert.Expect(reconcile().RequeueAfter).To(gomega.BeNumerically(">=", time.Until(newSlot)))
				assert.Expect(reconciler.NextApplyTime[busyClass].lastCreating).To(gomega.Equal(newSlot))

				var children contourv1.HTTPProxyList
				assert.Expect(reconciler.List(ctx, &children)).To(gomega.Succeed())
				assert.Expect(children.Items).To(gomega.BeEmpty())
			}
		})
	}
}

func TestVhostApplySlotReplansWhenAllShardsEnabled(t *testing.T) {
	assert := gomega.NewWithT(t)
	ctx := context.Background()
	parent := vhostParent("waiting", "shared.example.com")
	parent.Spec.Template.Spec.IngressClassName = "new-class"
	parent.Status.CreatedObjects = map[string][]map[string]string{
		testOldShardClass: {{"kind": "HTTPProxy", "name": parent.Name}},
	}
	reconciler := newVhostReconciler(t, parent)
	reconciler.MaxShards["new-class"] = 2
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)}
	initial, err := reconciler.Reconcile(ctx, request)
	assert.Expect(err).NotTo(gomega.HaveOccurred())
	assert.Expect(initial.RequeueAfter).To(gomega.BeNumerically(">", 0))

	busyUntil := time.Now().Add(3 * time.Minute)
	reconciler.NextApplyTime[testNewShardClass] = &applyPlan{lastCreating: busyUntil}
	parent.Annotations[*reconciler.AllShardsPlacementAnnotation] = "true"
	assert.Expect(reconciler.Update(ctx, parent)).To(gomega.Succeed())

	result, err := reconciler.Reconcile(ctx, request)
	assert.Expect(err).NotTo(gomega.HaveOccurred())
	assert.Expect(result.RequeueAfter).To(gomega.BeNumerically(">", time.Until(busyUntil)))
}

func TestVhostReleaseRechecksRemainingConflicts(t *testing.T) {
	assert := gomega.NewWithT(t)
	ctx := context.Background()
	parent := vhostParent("waiting", "first.example.com,second.example.com")
	first := vhostChild("first", "first.example.com", testNewShardClass)
	first.OwnerReferences = nil
	second := vhostChild("second", "second.example.com", testNewShardClass)
	reconciler := newVhostReconciler(t, parent, first, second)
	expectVhostConflict(t, reconciler, parent, "HTTPProxy default/first")
	assert.Expect(reconciler.Delete(ctx, first)).To(gomega.Succeed())

	queue := vhostQueue(t)
	vhostReleaseHandler(reconciler.Client).Delete(ctx, event.DeleteEvent{Object: first}, queue)
	assert.Expect(queue.Len()).To(gomega.Equal(1))

	request, _ := queue.Get()
	defer queue.Done(request)

	result, err := reconciler.Reconcile(ctx, request)
	assert.Expect(err).NotTo(gomega.HaveOccurred())
	assert.Expect(result.RequeueAfter).To(gomega.Equal(*reconciler.TerminationPeriod))
	assert.Expect(reconciler.Get(ctx, request.NamespacedName, parent)).To(gomega.Succeed())
	assert.Expect(parent.Status.Message).To(gomega.ContainSubstring("HTTPProxy default/second"))
	assert.Expect(parent.Status.CreatedObjects).To(gomega.BeEmpty())
}
