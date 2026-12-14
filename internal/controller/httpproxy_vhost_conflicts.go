package controller

import (
	"fmt"
	"sort"
	"strings"

	contourv1 "github.com/projectcontour/contour/apis/projectcontour/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	controllerv1 "k8s.tochka.com/sharded-ingress-controller/api/v1"
)

const duplicateVhostReason = "DuplicateVhost"

type vhostKey struct {
	class string
	fqdn  string
}

type vhostReservation struct {
	uid  types.UID
	keys map[vhostKey]struct{}
}

type vhostCandidate struct {
	parent *controllerv1.ShardedHTTPProxy
	keys   map[vhostKey]struct{}
}

func httpProxyBelongsTo(proxy *contourv1.HTTPProxy, parent *controllerv1.ShardedHTTPProxy) bool {
	if proxy.Namespace != parent.Namespace {
		return false
	}
	for _, owner := range proxy.OwnerReferences {
		if owner.Kind == "ShardedHTTPProxy" && owner.Name == parent.Name && owner.UID == parent.UID {
			return true
		}
	}
	return false
}

func newVhostKey(class string, annotations map[string]string, fqdn string) vhostKey {
	annotation, exists := annotations["projectcontour.io/ingress.class"]
	if !exists {
		annotation = annotations["kubernetes.io/ingress.class"]
	}
	if annotation != "" {
		class = annotation
	}
	// A default Contour instance accepts both of these classes.
	if class == "" {
		class = "contour"
	}
	return vhostKey{class: class, fqdn: strings.ToLower(fqdn)}
}

func (r *ShardedHTTPProxyReconciler) requestedVhosts(parent *controllerv1.ShardedHTTPProxy, proxies map[string]*contourv1.HTTPProxy, available map[string]int) map[vhostKey]struct{} {
	aliases := parent.Annotations[*r.VirtualHostsHTTPProxyAnnotation]
	if aliases == "" {
		return nil
	}
	useAllShards := parent.Annotations[*r.AllShardsPlacementAnnotation] == "true"
	shards, _, err := r.getShardInfo(parent.Namespace, parent.GetIngressClassName(), available, useAllShards)
	if err != nil {
		// The same configuration check prevents this parent from creating children.
		return nil
	}
	keys := make(map[vhostKey]struct{})
	hosts := strings.Split(aliases, ",")
	for _, shard := range shards {
		_, _, class, _ := r.httpProxyPlacement(parent, shard, proxies)
		for _, host := range hosts {
			keys[newVhostKey(class, parent.Spec.Template.Annotations, host)] = struct{}{}
		}
	}
	return keys
}

func (r *ShardedHTTPProxyReconciler) checkVirtualHostConflicts(children []NewChildObj, proxies map[string]map[string]*contourv1.HTTPProxy, available map[string]int) (string, error) {
	parent := r.ShardedHTTPProxy
	parentKey := client.ObjectKeyFromObject(parent)
	desired := make(map[vhostKey]struct{})
	for _, child := range children {
		proxy := child.Obj.(*contourv1.HTTPProxy)
		if host := proxy.Spec.VirtualHost; host != nil {
			desired[newVhostKey(proxy.Spec.IngressClassName, proxy.Annotations, host.Fqdn)] = struct{}{}
		}
	}
	if len(desired) == 0 {
		delete(r.cachedVhostReservations, parentKey)
		return "", nil
	}

	occupied := make(map[vhostKey][]*contourv1.HTTPProxy)
	for _, namespaceProxies := range proxies {
		for _, proxy := range namespaceProxies {
			if host := proxy.Spec.VirtualHost; host != nil {
				key := newVhostKey(proxy.Spec.IngressClassName, proxy.Annotations, host.Fqdn)
				occupied[key] = append(occupied[key], proxy)
			}
		}
	}
	var parents controllerv1.ShardedHTTPProxyList
	if err := r.List(r.ctx, &parents); err != nil {
		return "", fmt.Errorf("cannot list ShardedHTTPProxies: %w", err)
	}
	candidates := []vhostCandidate{{parent: parent, keys: desired}}
	for i := range parents.Items {
		other := &parents.Items[i]
		if client.ObjectKeyFromObject(other) == parentKey || !other.DeletionTimestamp.IsZero() {
			continue
		}
		if keys := r.requestedVhosts(other, proxies[other.Namespace], available); len(keys) != 0 {
			candidates = append(candidates, vhostCandidate{parent: other, keys: keys})
		}
	}

	claims := make(map[vhostKey]*controllerv1.ShardedHTTPProxy)
	for _, candidate := range candidates {
		key := client.ObjectKeyFromObject(candidate.parent)
		reserved, ok := r.cachedVhostReservations[key]
		if !ok || reserved.uid != candidate.parent.UID {
			continue
		}
		for host := range reserved.keys {
			_, wanted := candidate.keys[host]
			proxies := occupied[host]
			if !wanted || (len(proxies) == 1 && httpProxyBelongsTo(proxies[0], candidate.parent)) {
				delete(reserved.keys, host)
				continue
			}
			claims[host] = candidate.parent
		}
		if len(reserved.keys) == 0 {
			delete(r.cachedVhostReservations, key)
		}
	}

	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i].parent, candidates[j].parent
		if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
			return a.CreationTimestamp.Before(&b.CreationTimestamp)
		}
		return client.ObjectKeyFromObject(a).String() < client.ObjectKeyFromObject(b).String()
	})
	for _, candidate := range candidates {
		conflict := candidate.conflict(occupied, claims)
		if candidate.parent == parent {
			if conflict == "" {
				r.reserveVhosts(parentKey, candidate, occupied)
			}
			return conflict, nil
		}
		if conflict == "" {
			for host := range candidate.keys {
				claims[host] = candidate.parent
			}
		}
	}
	return "", nil
}

func (c vhostCandidate) conflict(occupied map[vhostKey][]*contourv1.HTTPProxy, claims map[vhostKey]*controllerv1.ShardedHTTPProxy) string {
	var conflict string
	for host := range c.keys {
		var blocker string
		for _, proxy := range occupied[host] {
			name := client.ObjectKeyFromObject(proxy).String()
			if !httpProxyBelongsTo(proxy, c.parent) && (blocker == "" || name < blocker) {
				blocker = name
			}
		}
		if blocker != "" {
			blocker = "HTTPProxy " + blocker
		} else if owner := claims[host]; owner != nil && owner != c.parent {
			blocker = "ShardedHTTPProxy " + client.ObjectKeyFromObject(owner).String()
		} else {
			continue
		}
		message := fmt.Sprintf("virtual host %q on ingress class %q is claimed by %s", host.fqdn, host.class, blocker)
		if conflict == "" || message < conflict {
			conflict = message
		}
	}
	return conflict
}

// A reconcile creates at most one child. Keep the approved hosts reserved
// across passes until their HTTPProxies become visible in the informer.
func (r *ShardedHTTPProxyReconciler) reserveVhosts(key client.ObjectKey, candidate vhostCandidate, occupied map[vhostKey][]*contourv1.HTTPProxy) {
	pending := make(map[vhostKey]struct{})
	for host := range candidate.keys {
		if len(occupied[host]) == 0 {
			pending[host] = struct{}{}
		}
	}
	if len(pending) == 0 {
		delete(r.cachedVhostReservations, key)
		return
	}
	if r.cachedVhostReservations == nil {
		r.cachedVhostReservations = make(map[client.ObjectKey]vhostReservation)
	}
	r.cachedVhostReservations[key] = vhostReservation{uid: candidate.parent.UID, keys: pending}
}

func (r *ShardedHTTPProxyReconciler) updateHTTPProxyPhase(phase, reason, message string) error {
	status := &r.ShardedHTTPProxy.Status
	if status.Phase == phase && status.Reason == reason && status.Message == message {
		return nil
	}
	status.Phase, status.Reason, status.Message = phase, reason, message
	return r.updateStatus()
}
