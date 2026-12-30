package controller

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/time/rate"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	contourv1 "github.com/projectcontour/contour/apis/projectcontour/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	controllerv1 "k8s.tochka.com/sharded-ingress-controller/api/v1"
)

type pendingApplySlot struct {
	uid       types.UID
	shards    []Shards
	regular   bool
	notBefore time.Time
}

type ShardedHTTPProxyReconciler struct {
	ShardedReconciler
	*controllerv1.ShardedHTTPProxy

	ChildObject       contourv1.HTTPProxy
	pendingApplySlots map[client.ObjectKey]pendingApplySlot

	// cachedVhostReservations keeps approved virtual host claims across reconciles
	// until the informer cache observes the corresponding HTTPProxies.
	cachedVhostReservations map[client.ObjectKey]vhostReservation
}

func (r *ShardedHTTPProxyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	r.ShardedReconciler = ShardedReconciler{
		Client:                                   r.Client,
		Scheme:                                   r.Scheme,
		MaxShards:                                r.MaxShards,
		TerminationPeriod:                        r.TerminationPeriod,
		ShardUpdateCooldown:                      r.ShardUpdateCooldown,
		MaxApplyBacklog:                          r.MaxApplyBacklog,
		AllShardsBaseHosts:                       r.AllShardsBaseHosts,
		DomainSubstring:                          r.DomainSubstring,
		MutatingWebhookAnnotation:                r.MutatingWebhookAnnotation,
		UnregisterAnnotation:                     r.UnregisterAnnotation,
		AdditionalServiceDiscoveryClassLabel:     r.AdditionalServiceDiscoveryClassLabel,
		RootHTTPProxyLabel:                       r.RootHTTPProxyLabel,
		VirtualHostsHTTPProxyAnnotation:          r.VirtualHostsHTTPProxyAnnotation,
		AdditionalServiceDiscoveryTagsAnnotation: r.AdditionalServiceDiscoveryTagsAnnotation,
		AppNameLabel:                             r.AppNameLabel,
		AllShardsPlacementAnnotation:             r.AllShardsPlacementAnnotation,
		FinalizerKey:                             r.FinalizerKey,
		FinalizerTerminationPeriod:               r.FinalizerTerminationPeriod,
		FinalizerDeletionTerminationPeriod:       r.FinalizerDeletionTerminationPeriod,
		WaitingList:                              r.WaitingList,
		ReadyList:                                r.ReadyList,
		ManagedList:                              r.ManagedList,
		ErrorList:                                r.ErrorList,
		NextApplyTime:                            r.NextApplyTime,
		ShardedCache:                             r.ShardedCache,
		ChildCache:                               r.ChildCache,
		Initialized:                              r.Initialized,
		req:                                      &req,
		ctx:                                      ctx,
		ShardedObject:                            r.ShardedHTTPProxy,
		ChildObject:                              &r.ChildObject,
		objKey:                                   req.NamespacedName.String(),
		ctrlName:                                 "shardedhttpproxy",
	}

	if !r.Initialized {
		r.initializeCache()
		if err := r.CheckClusterShards(); err != nil {
			return ctrl.Result{}, err
		}
		r.Initialized = true
	}

	// Fetch the ShardedHTTPProxy instance
	err := r.Get(ctx, req.NamespacedName, r.ShardedHTTPProxy)
	if err != nil {
		if errors.IsNotFound(err) {
			delete(r.pendingApplySlots, req.NamespacedName)
			delete(r.cachedVhostReservations, req.NamespacedName)
			r.handleNotFound(r.objKey, logger)
			return ctrl.Result{}, nil
		}
		logger.Error(err, "unable to fetch ShardedHTTPProxy")
		return ctrl.Result{}, err
	}

	// If object doesn't have finalizer — set finalizer
	if r.ShardedHTTPProxy.GetObjectMeta().GetDeletionTimestamp().IsZero() && !controllerutil.ContainsFinalizer(r.ShardedHTTPProxy, *r.FinalizerKey) {
		controllerutil.AddFinalizer(r.ShardedHTTPProxy, *r.FinalizerKey)
		if err := r.Update(ctx, r.ShardedHTTPProxy); err != nil {
			logger.Error(err, "unable to set controller finalizer on ShardedHTTPProxy")
			return ctrl.Result{}, fmt.Errorf("cannot set controller finalizer: %w", err)
		}
	}

	if !r.ShardedHTTPProxy.GetObjectMeta().GetDeletionTimestamp().IsZero() {
		delete(r.pendingApplySlots, req.NamespacedName)
		delete(r.WaitingList, r.objKey)
		delete(r.cachedVhostReservations, req.NamespacedName)

		return r.handleFinalizer(*r.FinalizerKey)
	}

	if val, ok := r.ShardedHTTPProxy.Annotations[*r.AllShardsPlacementAnnotation]; ok && val == "true" {
		r.UseAllShards = true
	}

	if err := r.setShardInfo(logger); err != nil {
		return ctrl.Result{}, nil
	}

	wait, err := r.waitForApplySlot(req.NamespacedName, logger)
	if err != nil || !wait.IsZero() {
		return wait, err
	}

	proxies, err := r.listHTTPProxies()
	if err != nil {
		return ctrl.Result{}, err
	}
	httpProxies := r.newHTTPProxiesFromShardedHTTPProxy(proxies[r.req.Namespace])
	conflict, err := r.checkVirtualHostConflicts(httpProxies, proxies)
	if err != nil {
		return ctrl.Result{}, err
	}
	if conflict != "" {
		if err := r.updateHTTPProxyPhase("Error", duplicateVhostReason, conflict); err != nil {
			return ctrl.Result{}, err
		}
		delay := *r.TerminationPeriod
		return ctrl.Result{Requeue: delay <= 0, RequeueAfter: delay}, nil
	}

	r.updateMetrics()

	result, completed, err := r.applyChildObjects(httpProxies)

	if !r.keyWaited(r.objKey) {
		delete(r.pendingApplySlots, req.NamespacedName)
	}

	if err != nil {
		return ctrl.Result{}, err
	}
	if !completed {
		return result, r.updateHTTPProxyPhase("NotReconciled", "", "")
	}
	for _, child := range httpProxies {
		created := r.GetCreatedObjects()
		if !findInStatus(child.ShardName, "HTTPProxy", child.Obj.GetName(), created) {
			if err := r.addToStatus("HTTPProxy", child.Obj.GetName(), child.ShardName, created); err != nil {
				return ctrl.Result{}, err
			}
		}
	}
	return result, r.updateHTTPProxyPhase("Valid", "", "")
}

func (r *ShardedHTTPProxyReconciler) waitForApplySlot(key client.ObjectKey, logger logr.Logger) (ctrl.Result, error) {
	slot, pending := r.pendingApplySlots[key]
	if pending && r.keyWaited(r.objKey) && slot.uid == r.UID &&
		slot.regular == r.Regular && slices.Equal(slot.shards, r.Shards) {
		return ctrl.Result{RequeueAfter: max(0, time.Until(slot.notBefore))}, nil
	}

	delete(r.pendingApplySlots, key)
	delete(r.WaitingList, r.objKey)

	result, err := r.applyRateLimit(r.objKey, logger)
	if err != nil {
		return result, err
	}

	if r.pendingApplySlots == nil {
		r.pendingApplySlots = make(map[client.ObjectKey]pendingApplySlot)
	}

	r.pendingApplySlots[key] = pendingApplySlot{
		uid:       r.UID,
		shards:    slices.Clone(r.Shards),
		regular:   r.Regular,
		notBefore: time.Now().Add(result.RequeueAfter),
	}

	return result, nil
}

// splitIndexedName splits "app-0-12" into ("app-0", 12). Only the canonical
// decimal form the controller itself generates is accepted, so "app-0-tmp" and
// "app-007" are ignored.
func splitIndexedName(name string) (prefix string, idx int, ok bool) {
	i := strings.LastIndex(name, "-")
	if i <= 0 || i == len(name)-1 {
		return "", 0, false
	}
	suffix := name[i+1:]
	idx, err := strconv.Atoi(suffix)
	if err != nil || idx < 0 || strconv.Itoa(idx) != suffix {
		return "", 0, false
	}
	return name[:i], idx, true
}

// vhostIndexAllocator hands out the numeric suffix of the per-virtual-host
// children "<prefix>-<n>".
//
// The suffix used to be the position of the host in the virtual-hosts
// annotation, so dropping a host from the middle of the list shifted every
// later host one index down: the controller rewrote the fqdn of every
// following child and left the last one — still carrying the fqdn the child
// before it had just been given — for the auto-delete-after grace period.
// Until it was collected Contour saw two HTTPProxies with the same fqdn on the
// same ingress class, rejected both with DuplicateVhost, and the host was down.
//
// Keeping a host pinned to the index it already has means removing or adding
// one host touches exactly the one child that serves it.
type vhostIndexAllocator struct {
	used   map[int]struct{}
	byFqdn map[string]int
	next   int
}

func newVhostIndexAllocator() *vhostIndexAllocator {
	return &vhostIndexAllocator{used: map[int]struct{}{}, byFqdn: map[string]int{}}
}

// reserve records that idx is taken. An empty fqdn still holds the index but
// claims no host: main objects left over from another shard layout carry no
// virtualHost, and handing their index to a live host would rewrite an object
// that is on its way out.
func (a *vhostIndexAllocator) reserve(idx int, fqdn string) {
	a.used[idx] = struct{}{}
	if fqdn == "" {
		return
	}
	// Lowest index wins, so a namespace that already carries a duplicate
	// converges on one child instead of flapping between the two.
	if cur, ok := a.byFqdn[fqdn]; !ok || idx < cur {
		a.byFqdn[fqdn] = idx
	}
}

// indexFor returns the index of the child already serving fqdn, or the lowest
// index that is neither in use nor handed out earlier in this pass.
//
// A child that is draining keeps its fqdn registered here on purpose: if the
// host comes back before the child is collected, reusing the index revives that
// object in place instead of creating a second one for an fqdn its dying twin
// still holds.
func (a *vhostIndexAllocator) indexFor(fqdn string) int {
	if idx, ok := a.byFqdn[fqdn]; ok {
		return idx
	}
	for {
		if _, taken := a.used[a.next]; !taken {
			break
		}
		a.next++
	}
	a.reserve(a.next, fqdn)
	return a.next
}

// vhostAllocators buckets the children by name prefix in a single pass, so
// every prefix in play gets its allocator at once. "app-2-tmp-7" buckets under
// "app-2-tmp" and never under "app-2", and the tmp root "app-2-tmp" has a
// non-numeric suffix and is skipped entirely.
func vhostAllocators(children []contourv1.HTTPProxy) map[string]*vhostIndexAllocator {
	allocators := map[string]*vhostIndexAllocator{}
	for i := range children {
		prefix, idx, ok := splitIndexedName(children[i].GetName())
		if !ok {
			continue
		}
		var fqdn string
		if vh := children[i].Spec.VirtualHost; vh != nil {
			fqdn = vh.Fqdn
		}
		allocatorFor(allocators, prefix).reserve(idx, fqdn)
	}
	return allocators
}

func allocatorFor(allocators map[string]*vhostIndexAllocator, prefix string) *vhostIndexAllocator {
	if a, ok := allocators[prefix]; ok {
		return a
	}
	a := newVhostIndexAllocator()
	allocators[prefix] = a
	return a
}

func (r *ShardedHTTPProxyReconciler) listHTTPProxies() (map[string]map[string]*contourv1.HTTPProxy, error) {
	var list contourv1.HTTPProxyList
	if err := r.List(r.ctx, &list); err != nil {
		return nil, fmt.Errorf("cannot list HTTPProxies: %w", err)
	}
	proxies := make(map[string]map[string]*contourv1.HTTPProxy)
	for i := range list.Items {
		proxy := &list.Items[i]
		if proxies[proxy.Namespace] == nil {
			proxies[proxy.Namespace] = make(map[string]*contourv1.HTTPProxy)
		}
		proxies[proxy.Namespace][proxy.Name] = proxy
	}
	return proxies, nil
}

func (r *ShardedHTTPProxyReconciler) NewHTTPProxiesFromShardedHTTPProxy() ([]NewChildObj, error) {
	proxies, err := r.listHTTPProxies()
	if err != nil {
		return nil, err
	}
	return r.newHTTPProxiesFromShardedHTTPProxy(proxies[r.req.Namespace]), nil
}

func (r *ShardedHTTPProxyReconciler) newHTTPProxiesFromShardedHTTPProxy(proxies map[string]*contourv1.HTTPProxy) []NewChildObj {
	var httpProxies []NewChildObj
	var children []contourv1.HTTPProxy

	parent := r.ShardedObject.(*controllerv1.ShardedHTTPProxy)
	for _, proxy := range proxies {
		if httpProxyBelongsTo(proxy, parent) {
			children = append(children, *proxy)
		}
	}
	allocators := vhostAllocators(children)

	for _, shard := range r.Shards {
		shardedHTTPProxy := parent.DeepCopy()
		if shardedHTTPProxy.Spec.Template.Labels == nil {
			shardedHTTPProxy.Spec.Template.Labels = make(map[string]string)
		}
		if shardedHTTPProxy.Spec.Template.Annotations == nil {
			shardedHTTPProxy.Spec.Template.Annotations = make(map[string]string)
		}

		mainHTTPProxyName, tempName, ingressClass, createTemporary := r.httpProxyPlacement(parent, shard, proxies)
		if createTemporary {
			// Create a deep copy for the tmp object to modify
			tempShardedHTTPProxy := shardedHTTPProxy.DeepCopy()
			tempShardedHTTPProxy.SetName(tempName)
			tempShardedHTTPProxy.Spec.Template.Labels[*r.AdditionalServiceDiscoveryClassLabel] = ingressClass
			tempHTTPProxy := r.createHTTPProxy(tempShardedHTTPProxy, tempName, ingressClass, nil)
			tempHTTPProxy.ObjectMeta.Labels[*r.RootHTTPProxyLabel] = "true"
			httpProxies = append(httpProxies, NewChildObj{
				Shard:     shard.ShardNumber,
				ShardName: shard.ShardName,
				Obj:       tempHTTPProxy,
			})

			// Handle virtual hosts for the tmp object
			if serverAlias, exists := tempShardedHTTPProxy.Annotations[*r.VirtualHostsHTTPProxyAnnotation]; exists && serverAlias != "" {
				hosts := strings.Split(serverAlias, ",")
				alloc := allocatorFor(allocators, tempName)

				for _, host := range hosts {
					virtualHost := newVirtualHostFromTemplate(tempShardedHTTPProxy.Spec.Template.Spec.VirtualHost, host)

					httpProxy := r.createHTTPProxy(tempShardedHTTPProxy, fmt.Sprintf("%s-%d", tempName, alloc.indexFor(host)), ingressClass, virtualHost)

					httpProxies = append(httpProxies, NewChildObj{
						Shard:     shard.ShardNumber,
						ShardName: shard.ShardName,
						Obj:       httpProxy,
					})
				}
			}
			tempShardedHTTPProxy.Spec.Template.Annotations["old-shard"] = ingressClass
		}

		shardedHTTPProxy.Spec.Template.Labels[*r.AdditionalServiceDiscoveryClassLabel] = ingressClass
		shardedHTTPProxy.SetName(mainHTTPProxyName)

		// Create the base HTTPProxy.
		// ShardName is the new shard even while the spec still carries the old
		// ingress class: it is status bookkeeping, and deleteUnlistedObjects
		// only keeps children listed under the current shards. Booking live
		// children under the old shard makes it schedule them for deletion,
		// and the next reconcile wipes the annotation it just set — an endless
		// auto-delete-after churn that never finishes the migration.
		baseHTTPProxy := r.createHTTPProxy(shardedHTTPProxy, mainHTTPProxyName, ingressClass, nil)
		baseHTTPProxy.ObjectMeta.Labels[*r.RootHTTPProxyLabel] = "true"
		httpProxies = append(httpProxies, NewChildObj{
			Shard:     shard.ShardNumber,
			ShardName: shard.ShardName,
			Obj:       baseHTTPProxy,
		})

		// Handle virtual hosts
		if serverAlias, exists := shardedHTTPProxy.Annotations[*r.VirtualHostsHTTPProxyAnnotation]; exists && serverAlias != "" {
			hosts := strings.Split(serverAlias, ",")
			alloc := allocatorFor(allocators, mainHTTPProxyName)

			for _, host := range hosts {
				virtualHost := newVirtualHostFromTemplate(shardedHTTPProxy.Spec.Template.Spec.VirtualHost, host)

				httpProxy := r.createHTTPProxy(shardedHTTPProxy, fmt.Sprintf("%s-%d", mainHTTPProxyName, alloc.indexFor(host)), ingressClass, virtualHost)

				httpProxies = append(httpProxies, NewChildObj{
					Shard:     shard.ShardNumber,
					ShardName: shard.ShardName,
					Obj:       httpProxy,
				})
			}
		}
	}
	return httpProxies
}

func (r *ShardedHTTPProxyReconciler) httpProxyPlacement(parent *controllerv1.ShardedHTTPProxy, shard Shards, proxies map[string]*contourv1.HTTPProxy) (mainName, tempName, class string, createTemporary bool) {
	// Resharding looks up the main child under the same name recorded in status.
	mainName = parent.Name
	if parent.GetIngressClassName() != shard.ShardName {
		mainName = fmt.Sprintf("%s-%d", parent.Name, shard.ShardNumber)
	}
	tempName = fmt.Sprintf("%s-%d-tmp", parent.Name, shard.ShardNumber)
	if temp := proxies[tempName]; temp != nil {
		if oldClass, ok := r.checkTmpObjAnnotations(temp.Annotations); ok {
			return mainName, tempName, oldClass, false
		}
	} else if oldClass := checkReshardingConflict(parent.Status.CreatedObjects, shard.ShardName, mainName); oldClass != "" {
		return mainName, tempName, oldClass, true
	}
	return mainName, tempName, shard.ShardName, false
}

// newVirtualHostFromTemplate copies the template's VirtualHost (all fields, current and future)
// and replaces Fqdn with the given host.
func newVirtualHostFromTemplate(template *contourv1.VirtualHost, host string) *contourv1.VirtualHost {
	if template == nil {
		return &contourv1.VirtualHost{Fqdn: host}
	}
	virtualHost := template.DeepCopy()
	virtualHost.Fqdn = host
	return virtualHost
}

func (r *ShardedHTTPProxyReconciler) createHTTPProxy(shardedHTTPProxy *controllerv1.ShardedHTTPProxy, name, ingressClass string, virtualHost *contourv1.VirtualHost) *contourv1.HTTPProxy {
	httpProxy := &contourv1.HTTPProxy{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   shardedHTTPProxy.Namespace,
			Annotations: shardedHTTPProxy.Spec.Template.Annotations,
			Labels:      copyLabels(shardedHTTPProxy.Spec.Template.Labels),
		},
		Spec: contourv1.HTTPProxySpec{
			VirtualHost:      virtualHost,
			Routes:           shardedHTTPProxy.Spec.Template.Spec.Routes,
			TCPProxy:         shardedHTTPProxy.Spec.Template.Spec.TCPProxy,
			IngressClassName: ingressClass,
		},
	}

	if virtualHost != nil {
		httpProxy.Spec.Includes = []contourv1.Include{
			{
				Name:      shardedHTTPProxy.Name,
				Namespace: shardedHTTPProxy.Namespace,
			},
		}
	}

	return httpProxy
}

func updateHTTPProxyObj(old, new *contourv1.HTTPProxy) *contourv1.HTTPProxy {
	old.Spec = new.Spec
	old.Annotations = new.Annotations
	old.Labels = new.Labels
	old.OwnerReferences = new.OwnerReferences

	return old
}

func (r *ShardedHTTPProxyReconciler) SetupWithManager(mgr ctrl.Manager, parallel int, qps int, burst int) error {
	if err := mgr.GetFieldIndexer().IndexField(
		context.Background(), &controllerv1.ShardedHTTPProxy{}, virtualHostIndex,
		indexVirtualHosts(*r.VirtualHostsHTTPProxyAnnotation),
	); err != nil {
		return fmt.Errorf("index ShardedHTTPProxy virtual hosts: %w", err)
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&controllerv1.ShardedHTTPProxy{}).Owns(&contourv1.HTTPProxy{}).
		Watches(&contourv1.HTTPProxy{}, vhostReleaseHandler(mgr.GetCache())).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: parallel,
			RateLimiter: workqueue.NewTypedMaxOfRateLimiter(
				workqueue.NewTypedItemExponentialFailureRateLimiter[ctrl.Request](ExponentialBackoffBaseDelay, ExponentialBackoffMaxDelay),
				&workqueue.TypedBucketRateLimiter[ctrl.Request]{Limiter: rate.NewLimiter(rate.Limit(qps), burst)},
			)}).
		Complete(r)
}

func (r *ShardedHTTPProxyReconciler) GetCreatedObjects() *map[string][]map[string]string {
	return &r.Status.CreatedObjects
}

func (r *ShardedHTTPProxyReconciler) SetCreatedObjects(s map[string][]map[string]string) {
	r.Status.CreatedObjects = s
}

func copyLabels(source map[string]string) map[string]string {
	res := make(map[string]string, len(source))
	for k, v := range source {
		res[k] = v
	}
	return res
}
