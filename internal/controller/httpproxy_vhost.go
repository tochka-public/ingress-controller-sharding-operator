package controller

import (
	"context"
	"fmt"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sort"
	"strings"

	contourv1 "github.com/projectcontour/contour/apis/projectcontour/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	controllerv1 "k8s.tochka.com/sharded-ingress-controller/api/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const desiredVhostIndex = "shardedhttpproxy.desired-host"

func vhostKey(class, host string) string {
	if class == "" {
		class = "contour"
	}
	return class + "\n" + strings.ToLower(host)
}

// Match Contour's annotation precedence, including an explicitly empty annotation.
func effectiveHTTPProxyClass(annotations map[string]string, specClass string) string {
	class, present := annotations["projectcontour.io/ingress.class"]
	if !present {
		class = annotations["kubernetes.io/ingress.class"]
	}
	if class != "" {
		return class
	}
	return specClass
}

func (r *ShardedReconciler) childReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func ownedHTTPProxy(proxy *contourv1.HTTPProxy, parent client.Object) bool {
	owner := metav1.GetControllerOf(proxy)
	return owner != nil && owner.UID == parent.GetUID() && owner.Name == parent.GetName() &&
		owner.Kind == "ShardedHTTPProxy" && owner.APIVersion == controllerv1.GroupVersion.String() && proxy.Namespace == parent.GetNamespace()
}

func validateHTTPProxyOwner(proxy *contourv1.HTTPProxy, parent client.Object) error {
	if !ownedHTTPProxy(proxy, parent) {
		return fmt.Errorf("HTTPProxy %s already belongs to another controller", client.ObjectKeyFromObject(proxy))
	}
	if !proxy.DeletionTimestamp.IsZero() {
		return fmt.Errorf("HTTPProxy %s is still being deleted", client.ObjectKeyFromObject(proxy))
	}
	return nil
}

func olderVhostOwner(a, b client.Object) bool {
	at, bt := a.GetCreationTimestamp(), b.GetCreationTimestamp()
	if !at.Equal(&bt) {
		return at.Before(&bt)
	}
	if a.GetUID() != b.GetUID() {
		return a.GetUID() < b.GetUID()
	}
	return client.ObjectKeyFromObject(a).String() < client.ObjectKeyFromObject(b).String()
}

// desiredParentVhosts reads domains only from the parent annotation. During
// migration, status shard keys conservatively include the old placement too.
func (r *ShardedHTTPProxyReconciler) desiredParentVhosts(parent *controllerv1.ShardedHTTPProxy) map[string]httpProxyVhost {
	result := map[string]httpProxyVhost{}
	all := r.AllShardsPlacementAnnotation != nil && parent.Annotations[*r.AllShardsPlacementAnnotation] == "true"
	shards, _, err := getShardInfo(parent.Namespace, parent.GetIngressClassName(), r.MaxShards, all)
	if err != nil {
		return result
	}
	classes := map[string]bool{}
	for _, shard := range shards {
		classes[shard.ShardName] = true
	}
	for class, entries := range parent.Status.CreatedObjects {
		classes[class] = true
		for _, entry := range entries {
			for _, claim := range entryVhosts(entry) {
				classes[claim.Class] = true
			}
		}
	}
	for _, host := range annotationHosts(parent, *r.VirtualHostsHTTPProxyAnnotation) {
		for class := range classes {
			effective := effectiveHTTPProxyClass(parent.Spec.Template.Annotations, class)
			result[vhostKey(effective, host)] = httpProxyVhost{host, effective}
		}
	}
	return result
}

// A status entry reserves its domain even when publication was interrupted.
// Only live metadata determines whether that reservation is already serving.
func (r *ShardedHTTPProxyReconciler) parentVhostClaims(parent *controllerv1.ShardedHTTPProxy, interested map[string]httpProxyVhost) (map[string]bool, error) {
	result := map[string]bool{}
	for _, entries := range parent.Status.CreatedObjects {
		for _, entry := range entries {
			if entry["kind"] != "HTTPProxy" || entry["fqdn"] == "" {
				continue
			}
			relevant := false
			for _, claim := range entryVhosts(entry) {
				if _, ok := interested[vhostKey(claim.Class, claim.FQDN)]; ok {
					relevant = true
					break
				}
			}
			if !relevant {
				continue
			}
			exists, err := r.vhostRootExists(parent, entry["name"])
			if err != nil {
				return nil, err
			}
			for _, claim := range entryVhosts(entry) {
				key := vhostKey(claim.Class, claim.FQDN)
				result[key] = result[key] || exists
			}
		}
	}
	return result, nil
}

func (r *ShardedHTTPProxyReconciler) duplicateVhost(plans []NewChildObj) (string, error) {
	desired := r.desiredParentVhosts(r.ShardedHTTPProxy)
	// Migration can temporarily publish on a class preserved by the tmp
	// backend. Take only the placement from the plan; domains still come
	// exclusively from the parent's annotation.
	for _, plan := range plans {
		if plan.Vhost == nil {
			continue
		}
		for _, host := range annotationHosts(r.ShardedHTTPProxy, *r.VirtualHostsHTTPProxyAnnotation) {
			desired[vhostKey(plan.Vhost.Class, host)] = httpProxyVhost{host, plan.Vhost.Class}
		}
	}
	if len(desired) == 0 {
		return "", nil
	}
	var parents controllerv1.ShardedHTTPProxyList
	if err := r.childReader().List(r.ctx, &parents); err != nil {
		return "", fmt.Errorf("check virtual host parents: %w", err)
	}
	sort.Slice(parents.Items, func(i, j int) bool { return olderVhostOwner(&parents.Items[i], &parents.Items[j]) })
	own, err := r.parentVhostClaims(r.ShardedHTTPProxy, desired)
	if err != nil {
		return "", err
	}
	keys := make([]string, 0, len(desired))
	for key := range desired {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for i := range parents.Items {
		parent := &parents.Items[i]
		if client.ObjectKeyFromObject(parent) == client.ObjectKeyFromObject(r.ShardedHTTPProxy) {
			continue
		}
		claims, err := r.parentVhostClaims(parent, desired)
		if err != nil {
			return "", err
		}
		requests := r.desiredParentVhosts(parent)
		for _, key := range keys {
			_, held := claims[key]
			_, requested := requests[key]
			// Deleting parents retain their full reservation until they disappear.
			blocked := claims[key] || (!parent.DeletionTimestamp.IsZero() && (held || requested)) ||
				(!own[key] && olderVhostOwner(parent, r.ShardedHTTPProxy) && (held || requested))
			if blocked {
				claim := desired[key]
				return fmt.Sprintf("Domain %s on ingress class %s is occupied or reserved by ShardedHTTPProxy %s", claim.FQDN, strings.SplitN(key, "\n", 2)[0], client.ObjectKeyFromObject(parent)), nil
			}
		}
	}
	return "", nil
}

func (r *ShardedReconciler) vhostRootExists(parent client.Object, name string) (bool, error) {
	obj := &metav1.PartialObjectMetadata{}
	obj.SetGroupVersionKind(contourv1.GroupVersion.WithKind("HTTPProxy"))
	err := r.childReader().Get(r.ctx, client.ObjectKey{Namespace: parent.GetNamespace(), Name: name}, obj)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check HTTPProxy metadata: %w", err)
	}
	owner := metav1.GetControllerOf(obj)
	return owner != nil && owner.UID == parent.GetUID() && owner.Name == parent.GetName() && owner.Kind == "ShardedHTTPProxy" && owner.APIVersion == controllerv1.GroupVersion.String(), nil
}

func (r *ShardedHTTPProxyReconciler) setDuplicateVhostStatus(message string) error {
	status, reason := "", ""
	if message != "" {
		status, reason = "Error", "DuplicateVhost"
	}
	if r.Status.CurrentStatus == status && r.Status.Reason == reason && r.Status.Message == message {
		return nil
	}
	return r.updateStatusWithRetry(func() error {
		r.Status.CurrentStatus, r.Status.Reason, r.Status.Message = status, reason, message
		return r.Client.Status().Update(r.ctx, r.ShardedHTTPProxy)
	})
}

func annotationHosts(obj client.Object, annotation string) []string {
	hosts := obj.GetAnnotations()[annotation]
	if hosts == "" {
		return nil
	}
	values := []string{}
	seen := map[string]bool{}
	for _, host := range strings.Split(hosts, ",") {
		host = strings.ToLower(host)
		if !seen[host] {
			values = append(values, host)
			seen[host] = true
		}
	}
	return values
}

// Include historical and pending domains so status-only changes wake waiters.
func desiredHostIndexValues(obj client.Object, annotation string) []string {
	hosts := annotationHosts(obj, annotation)
	if parent, ok := obj.(*controllerv1.ShardedHTTPProxy); ok {
		for _, entries := range parent.Status.CreatedObjects {
			for _, entry := range entries {
				for _, claim := range entryVhosts(entry) {
					hosts = append(hosts, strings.ToLower(claim.FQDN))
				}
			}
		}
	}
	sort.Strings(hosts)
	result := []string{}
	for _, host := range hosts {
		if len(result) == 0 || result[len(result)-1] != host {
			result = append(result, host)
		}
	}
	return result
}

// Index parents rather than children: blocked parents have no children to watch.
// Capture the reader and annotation in setup; event handlers must not access the
// mutable per-request state held by the reconciler.
func enqueueVhostParents(ctx context.Context, reader client.Reader, obj client.Object, annotation string) []ctrl.Request {
	var hosts []string
	switch proxy := obj.(type) {
	case *contourv1.HTTPProxy:
		owner := metav1.GetControllerOf(proxy)
		if owner == nil || owner.Kind != "ShardedHTTPProxy" || owner.APIVersion != controllerv1.GroupVersion.String() {
			return nil
		}
		var parent controllerv1.ShardedHTTPProxy
		if err := reader.Get(ctx, client.ObjectKey{Namespace: proxy.Namespace, Name: owner.Name}, &parent); err != nil {
			if !apierrors.IsNotFound(err) {
				log.FromContext(ctx).Error(err, "unable to find virtual host parent")
			}
			return nil
		}
		if parent.UID != owner.UID {
			return nil
		}
		hosts = desiredHostIndexValues(&parent, annotation)
	case *controllerv1.ShardedHTTPProxy:
		hosts = desiredHostIndexValues(proxy, annotation)
	}
	seen := map[client.ObjectKey]bool{}
	requests := []ctrl.Request{}
	for _, host := range hosts {
		var parents controllerv1.ShardedHTTPProxyList
		if err := reader.List(ctx, &parents, client.MatchingFields{desiredVhostIndex: host}); err != nil {
			log.FromContext(ctx).Error(err, "unable to enqueue virtual host waiters")
			continue
		}
		for i := range parents.Items {
			key := client.ObjectKeyFromObject(&parents.Items[i])
			if !seen[key] {
				requests = append(requests, ctrl.Request{NamespacedName: key})
				seen[key] = true
			}
		}
	}
	return requests
}

// Hold an included backend until every referencing child has disappeared.
// The snapshot is deliberately conservative after DELETE: even with another
// finalizer on a root, its backend survives until the next LIST proves it gone.
func httpProxyIsReferenced(target *unstructured.Unstructured, children []unstructured.Unstructured) bool {
	if target.GetKind() != "HTTPProxy" {
		return false
	}
	for _, child := range children {
		includes, _, _ := unstructured.NestedSlice(child.Object, "spec", "includes")
		for _, item := range includes {
			include, ok := item.(map[string]interface{})
			if !ok {
				continue
			}
			namespace, _ := include["namespace"].(string)
			if namespace == "" {
				namespace = child.GetNamespace()
			}
			if include["name"] == target.GetName() && namespace == target.GetNamespace() {
				return true
			}
		}
	}
	return false
}
