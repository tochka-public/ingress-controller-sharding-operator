package controller

import (
	"context"
	"fmt"
	"strings"

	contourv1 "github.com/projectcontour/contour/apis/projectcontour/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	controllerv1 "k8s.tochka.com/sharded-ingress-controller/api/v1"
)

// PendingVhostAnnotation preserves host identity while the final-name proxy is
// staged without a virtualhost. In particular, the index allocator must not
// give a waiting host a different child name on every reconcile.
const PendingVhostAnnotation = "pending-vhost"

const pendingVhostIndex = "httpproxy.pending-vhost"

func vhostKey(class, host string) string {
	if class == "" {
		class = "contour"
	}
	return class + "\n" + strings.ToLower(host)
}

// Match Contour's annotation precedence, including the default class.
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

func pendingVhostIndexValues(obj client.Object) []string {
	proxy := obj.(*contourv1.HTTPProxy)
	if host := proxy.Annotations[PendingVhostAnnotation]; host != "" {
		return []string{vhostKey(httpProxyClass(proxy), host)}
	}
	return nil
}

func (r *ShardedReconciler) childReader() client.Reader {
	if r.GetChildKind() == "HTTPProxy" && r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *ShardedHTTPProxyReconciler) hasPendingHTTPProxies() (bool, error) {
	children, err := r.listOwnedHTTPProxies()
	if err != nil {
		return false, err
	}
	for _, child := range children {
		if child.Annotations[PendingVhostAnnotation] != "" {
			return true, nil
		}
	}
	return false, nil
}

// httpProxyPublication shares one live LIST within an apply pass. Successful
// publication decisions reserve their host in the snapshot before the next
// child is considered; any failed write aborts the pass and discards it.
type httpProxyPublication struct {
	r       *ShardedReconciler
	proxies *contourv1.HTTPProxyList
}

// prepare runs immediately before each write. Only one HTTPProxy
// reconcile runs at a time, under manager leader election, and these reads
// bypass the cache: a preceding publication cannot be missed by the next one.
func (p *httpProxyPublication) prepare(desired, existing *contourv1.HTTPProxy) error {
	r := p.r
	if existing != nil {
		if owner := metav1.GetControllerOf(existing); owner == nil ||
			owner.UID != r.ShardedObject.GetUID() || owner.Name != r.ShardedObject.GetName() || owner.Kind != "ShardedHTTPProxy" || owner.APIVersion != controllerv1.GroupVersion.String() {
			return fmt.Errorf("HTTPProxy %s already belongs to another controller", client.ObjectKeyFromObject(existing))
		}
		if !existing.DeletionTimestamp.IsZero() {
			return fmt.Errorf("HTTPProxy %s is still being deleted", client.ObjectKeyFromObject(existing))
		}
	}
	if desired.Spec.VirtualHost == nil {
		return nil
	}
	host := desired.Spec.VirtualHost.Fqdn
	key := vhostKey(httpProxyClass(desired), host)
	// An incumbent must keep serving while a replacement waits. This also
	// leaves the existing same-owner legacy duplicate cleanup in charge.
	if existing != nil && existing.Spec.VirtualHost != nil &&
		vhostKey(httpProxyClass(existing), existing.Spec.VirtualHost.Fqdn) == key {
		return nil
	}

	if p.proxies == nil {
		var proxies contourv1.HTTPProxyList
		if err := r.childReader().List(r.ctx, &proxies); err != nil {
			return fmt.Errorf("check virtual host ownership: %w", err)
		}
		p.proxies = &proxies
	}
	blocked := false
	for _, proxy := range p.proxies.Items {
		if client.ObjectKeyFromObject(&proxy) == client.ObjectKeyFromObject(desired) {
			continue
		}
		if proxy.Spec.VirtualHost != nil && vhostKey(httpProxyClass(&proxy), proxy.Spec.VirtualHost.Fqdn) == key {
			blocked = true
			break
		}
	}
	if !blocked {
		// Resolve simultaneous waiters by their parent's creation time, not
		// event delivery order. The current candidate need not exist yet.
		for _, proxy := range p.proxies.Items {
			if proxy.Annotations[PendingVhostAnnotation] == "" ||
				vhostKey(httpProxyClass(&proxy), proxy.Annotations[PendingVhostAnnotation]) != key {
				continue
			}
			owner := metav1.GetControllerOf(&proxy)
			if owner == nil || owner.Kind != "ShardedHTTPProxy" || owner.APIVersion != controllerv1.GroupVersion.String() {
				continue
			}
			var parent controllerv1.ShardedHTTPProxy
			if err := r.childReader().Get(r.ctx, client.ObjectKey{Namespace: proxy.Namespace, Name: owner.Name}, &parent); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return fmt.Errorf("check waiting virtual host owner: %w", err)
			}
			if parent.UID != owner.UID || !parent.DeletionTimestamp.IsZero() {
				continue
			}
			if olderVhostOwner(&parent, r.ShardedObject) {
				blocked = true
				break
			}
		}
	}
	if blocked {
		desired.Spec.VirtualHost = nil
		if desired.Annotations == nil {
			desired.Annotations = map[string]string{}
		}
		desired.Annotations[PendingVhostAnnotation] = host
		desired.Annotations[*r.UnregisterAnnotation] = "true"
		delete(desired.Labels, *r.AdditionalServiceDiscoveryClassLabel)
	} else {
		for i := range p.proxies.Items {
			if client.ObjectKeyFromObject(&p.proxies.Items[i]) == client.ObjectKeyFromObject(desired) {
				p.proxies.Items[i] = *desired.DeepCopy()
				return nil
			}
		}
		p.proxies.Items = append(p.proxies.Items, *desired.DeepCopy())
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

// An owned-child watch only wakes that child's parent. A departing root must
// also wake replacements belonging to other parents, including other namespaces.
func enqueuePendingHTTPProxies(ctx context.Context, reader client.Reader, obj client.Object) []ctrl.Request {
	proxy := obj.(*contourv1.HTTPProxy)
	host := proxy.Annotations[PendingVhostAnnotation]
	if proxy.Spec.VirtualHost != nil {
		host = proxy.Spec.VirtualHost.Fqdn
	}
	if host == "" {
		return nil
	}
	var pending contourv1.HTTPProxyList
	if err := reader.List(ctx, &pending, client.MatchingFields{pendingVhostIndex: vhostKey(httpProxyClass(proxy), host)}); err != nil {
		log.FromContext(ctx).Error(err, "unable to enqueue waiting HTTPProxies")
		return nil
	}
	seen := map[client.ObjectKey]bool{}
	var requests []ctrl.Request
	for _, waiting := range pending.Items {
		owner := metav1.GetControllerOf(&waiting)
		if owner == nil || owner.Kind != "ShardedHTTPProxy" || owner.APIVersion != controllerv1.GroupVersion.String() {
			continue
		}
		key := client.ObjectKey{Namespace: waiting.Namespace, Name: owner.Name}
		if !seen[key] {
			requests = append(requests, ctrl.Request{NamespacedName: key})
			seen[key] = true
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
