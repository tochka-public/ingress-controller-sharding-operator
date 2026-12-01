package controller

import (
	"context"
	"fmt"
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
func httpProxyClass(proxy *contourv1.HTTPProxy) string {
	class, present := proxy.Annotations["projectcontour.io/ingress.class"]
	if !present {
		class = proxy.Annotations["kubernetes.io/ingress.class"]
	}
	if class != "" {
		return class
	}
	return proxy.Spec.IngressClassName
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

// Check the entire child set before the first write, including the backend.
// A single worker and leader election serialize operator publications; live
// reads make the previous worker's writes visible before another parent acts.
func (r *ShardedHTTPProxyReconciler) duplicateVhost(children []NewChildObj) (string, error) {
	desired := map[string]*contourv1.HTTPProxy{}
	for _, child := range children {
		proxy := child.Obj.(*contourv1.HTTPProxy)
		if proxy.Spec.VirtualHost != nil {
			desired[vhostKey(httpProxyClass(proxy), proxy.Spec.VirtualHost.Fqdn)] = proxy
		}
	}
	if len(desired) == 0 {
		return "", nil
	}
	var proxies contourv1.HTTPProxyList
	if err := r.childReader().List(r.ctx, &proxies); err != nil {
		return "", fmt.Errorf("check virtual host ownership: %w", err)
	}
	sort.Slice(proxies.Items, func(i, j int) bool {
		return client.ObjectKeyFromObject(&proxies.Items[i]).String() < client.ObjectKeyFromObject(&proxies.Items[j]).String()
	})
	active := map[string]bool{}
	for i := range proxies.Items {
		proxy := &proxies.Items[i]
		if proxy.Spec.VirtualHost == nil {
			continue
		}
		key := vhostKey(httpProxyClass(proxy), proxy.Spec.VirtualHost.Fqdn)
		wanted := desired[key]
		if wanted == nil {
			continue
		}
		if ownedHTTPProxy(proxy, r.ShardedHTTPProxy) {
			active[key] = true
			continue
		}
		return fmt.Sprintf("Domain %s on ingress class %s is occupied by HTTPProxy %s", wanted.Spec.VirtualHost.Fqdn, strings.SplitN(key, "\n", 2)[0], client.ObjectKeyFromObject(proxy)), nil
	}
	// Parents reserve their requested domains before even their backend exists.
	// An active root always takes precedence over a waiting parent's reservation.
	var parents controllerv1.ShardedHTTPProxyList
	if err := r.childReader().List(r.ctx, &parents); err != nil {
		return "", fmt.Errorf("check waiting virtual host owners: %w", err)
	}
	sort.Slice(parents.Items, func(i, j int) bool { return olderVhostOwner(&parents.Items[i], &parents.Items[j]) })
	for i := range parents.Items {
		parent := &parents.Items[i]
		if client.ObjectKeyFromObject(parent) == client.ObjectKeyFromObject(r.ShardedHTTPProxy) || !parent.DeletionTimestamp.IsZero() || !olderVhostOwner(parent, r.ShardedHTTPProxy) {
			continue
		}
		all := r.AllShardsPlacementAnnotation != nil && parent.Annotations[*r.AllShardsPlacementAnnotation] == "true"
		shards, _, err := getShardInfo(parent.Namespace, parent.GetIngressClassName(), r.MaxShards, all)
		if err != nil {
			// Unconfigured parents cannot publish children.
			continue
		}
		classes := map[string]bool{}
		for _, shard := range shards {
			classes[shard.ShardName] = true
		}
		// During a class migration, children may still serve an old status class.
		for class := range parent.Status.CreatedObjects {
			classes[class] = true
		}
		for _, host := range desiredHostIndexValues(parent, *r.VirtualHostsHTTPProxyAnnotation) {
			for class := range classes {
				proxy := &contourv1.HTTPProxy{ObjectMeta: metav1.ObjectMeta{Annotations: parent.Spec.Template.Annotations}, Spec: contourv1.HTTPProxySpec{IngressClassName: class}}
				key := vhostKey(httpProxyClass(proxy), host)
				if wanted := desired[key]; wanted != nil && !active[key] {
					return fmt.Sprintf("Domain %s on ingress class %s is reserved by ShardedHTTPProxy %s", wanted.Spec.VirtualHost.Fqdn, strings.SplitN(key, "\n", 2)[0], client.ObjectKeyFromObject(parent)), nil
				}
			}
		}
	}
	return "", nil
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

func desiredHostIndexValues(obj client.Object, annotation string) []string {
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

// Index parents rather than children: blocked parents have no children to watch.
// Capture the reader and annotation in setup; event handlers must not access the
// mutable per-request state held by the reconciler.
func enqueueVhostParents(ctx context.Context, reader client.Reader, obj client.Object, annotation string) []ctrl.Request {
	var hosts []string
	switch proxy := obj.(type) {
	case *contourv1.HTTPProxy:
		if proxy.Spec.VirtualHost != nil {
			hosts = []string{strings.ToLower(proxy.Spec.VirtualHost.Fqdn)}
		}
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
