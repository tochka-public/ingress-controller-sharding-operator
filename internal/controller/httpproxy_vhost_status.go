package controller

import (
	"fmt"
	"reflect"
	"sort"

	contourv1 "github.com/projectcontour/contour/apis/projectcontour/v1"
	controllerv1 "k8s.tochka.com/sharded-ingress-controller/api/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// These values originate in the parent's host annotation and placement plan.
type httpProxyVhost struct{ FQDN, Class string }

func entryVhosts(entry map[string]string) []httpProxyVhost {
	if entry["kind"] != "HTTPProxy" {
		return nil
	}
	var result []httpProxyVhost
	if entry["fqdn"] != "" {
		result = append(result, httpProxyVhost{entry["fqdn"], entry["ingressClassName"]})
	}
	if entry["pendingFqdn"] != "" {
		result = append(result, httpProxyVhost{entry["pendingFqdn"], entry["pendingIngressClassName"]})
	}
	return result
}

func findVhostEntry(status map[string][]map[string]string, name string) map[string]string {
	var fallback map[string]string
	for _, entries := range status {
		for _, entry := range entries {
			if entry["kind"] == "HTTPProxy" && entry["name"] == name {
				if entry["fqdn"] != "" {
					return entry
				}
				fallback = entry
			}
		}
	}
	return fallback
}

// Move the whole record when shard bookkeeping changes, preserving both claims.
func upsertVhostEntry(status map[string][]map[string]string, shard, name string) map[string]string {
	entry := findVhostEntry(status, name)
	if entry == nil {
		entry = map[string]string{"kind": "HTTPProxy", "name": name}
	}
	for key, entries := range status {
		kept := entries[:0]
		for _, item := range entries {
			if item["kind"] != "HTTPProxy" || item["name"] != name {
				kept = append(kept, item)
			}
		}
		if len(kept) == 0 {
			delete(status, key)
		} else {
			status[key] = kept
		}
	}
	status[shard] = append(status[shard], entry)
	sort.Slice(status[shard], func(i, j int) bool { return status[shard][i]["name"] < status[shard][j]["name"] })
	return entry
}

func (r *ShardedReconciler) mutateVhostStatus(mutate func(map[string][]map[string]string) error) error {
	parent, ok := r.ShardedObject.(*controllerv1.ShardedHTTPProxy)
	if !ok {
		return nil
	}
	generation := parent.Generation
	hosts := parent.Annotations[*r.VirtualHostsHTTPProxyAnnotation]
	return r.updateStatusWithRetry(func() error {
		if parent.Generation != generation || parent.Annotations[*r.VirtualHostsHTTPProxyAnnotation] != hosts {
			return fmt.Errorf("ShardedHTTPProxy changed during virtual host publication; retry reconciliation")
		}
		next := parent.Status.DeepCopy()
		if next.CreatedObjects == nil {
			next.CreatedObjects = map[string][]map[string]string{}
		}
		if err := mutate(next.CreatedObjects); err != nil {
			return err
		}
		if reflect.DeepEqual(parent.Status.CreatedObjects, next.CreatedObjects) {
			return nil
		}
		previous := parent.Status
		parent.Status = *next
		if err := r.updateStatus(); err != nil {
			parent.Status = previous
			return err
		}
		return nil
	})
}

// Backfill current roots from parent-derived plans, and remove historical
// reservations only on a successful live metadata read proving absence.
func (r *ShardedHTTPProxyReconciler) syncVhostStatus(plans []NewChildObj) error {
	desired := map[string]NewChildObj{}
	for _, plan := range plans {
		if plan.Vhost != nil {
			desired[plan.Obj.GetName()] = plan
		}
	}
	exists := map[string]bool{}
	for name := range desired {
		live, err := r.vhostRootExists(r.ShardedHTTPProxy, name)
		if err != nil {
			return err
		}
		exists[name] = live
	}
	for _, entries := range r.Status.CreatedObjects {
		for _, entry := range entries {
			if entry["kind"] != "HTTPProxy" || entry["fqdn"] == "" {
				continue
			}
			if _, known := exists[entry["name"]]; !known {
				live, err := r.vhostRootExists(r.ShardedHTTPProxy, entry["name"])
				if err != nil {
					return err
				}
				exists[entry["name"]] = live
			}
		}
	}
	return r.mutateVhostStatus(func(status map[string][]map[string]string) error {
		for shard, entries := range status {
			kept := entries[:0]
			for _, entry := range entries {
				_, wanted := desired[entry["name"]]
				if entry["kind"] == "HTTPProxy" && entry["fqdn"] != "" && !wanted && !exists[entry["name"]] {
					continue
				}
				kept = append(kept, entry)
			}
			if len(kept) == 0 {
				delete(status, shard)
			} else {
				status[shard] = kept
			}
		}
		for name, plan := range desired {
			current := findVhostEntry(status, name)
			if !exists[name] {
				if current != nil && current["fqdn"] != "" {
					current["fqdn"], current["ingressClassName"] = plan.Vhost.FQDN, plan.Vhost.Class
					delete(current, "pendingFqdn")
					delete(current, "pendingIngressClassName")
				}
				continue
			}
			if current != nil && current["fqdn"] != "" {
				continue
			}
			entry := upsertVhostEntry(status, plan.ShardName, name)
			entry["fqdn"], entry["ingressClassName"] = plan.Vhost.FQDN, plan.Vhost.Class
		}
		return nil
	})
}

// Save a reservation before CREATE/UPDATE. Updating a live root retains its
// previous pair until the API confirms the new configuration was applied.
func (r *ShardedReconciler) reserveVhost(plan NewChildObj) error {
	if plan.Vhost == nil {
		return nil
	}
	return r.mutateVhostStatus(func(status map[string][]map[string]string) error {
		entry := upsertVhostEntry(status, plan.ShardName, plan.Obj.GetName())
		target := *plan.Vhost
		if pending := entry["pendingFqdn"]; pending != "" && (pending != target.FQDN || entry["pendingIngressClassName"] != target.Class) {
			return fmt.Errorf("unsettled HTTPProxy publication for %s", plan.Obj.GetName())
		}
		if entry["fqdn"] == "" {
			entry["fqdn"], entry["ingressClassName"] = target.FQDN, target.Class
		} else if entry["fqdn"] != target.FQDN || entry["ingressClassName"] != target.Class {
			entry["pendingFqdn"], entry["pendingIngressClassName"] = target.FQDN, target.Class
		}
		return nil
	})
}

func (r *ShardedReconciler) completeVhost(plan NewChildObj) error {
	if plan.Vhost == nil {
		if _, ok := plan.Obj.(*contourv1.HTTPProxy); !ok {
			return nil
		}
		// A layout change can reuse a former root's name for a backend.
		// Successful application has removed the virtualhost in that case.
		return r.mutateVhostStatus(func(status map[string][]map[string]string) error {
			entry := findVhostEntry(status, plan.Obj.GetName())
			if entry == nil || len(entryVhosts(entry)) == 0 {
				return nil
			}
			entry = upsertVhostEntry(status, plan.ShardName, plan.Obj.GetName())
			for _, key := range []string{"fqdn", "ingressClassName", "pendingFqdn", "pendingIngressClassName"} {
				delete(entry, key)
			}
			return nil
		})
	}
	return r.mutateVhostStatus(func(status map[string][]map[string]string) error {
		entry := upsertVhostEntry(status, plan.ShardName, plan.Obj.GetName())
		entry["fqdn"], entry["ingressClassName"] = plan.Vhost.FQDN, plan.Vhost.Class
		delete(entry, "pendingFqdn")
		delete(entry, "pendingIngressClassName")
		return nil
	})
}

// A second spec edit may arrive after an interrupted A -> B update. Finish B
// first (it is already reserved) before reserving C, so no possible live domain
// is forgotten. This runs only after the parent-wide preflight succeeds.
func (r *ShardedReconciler) settlePendingVhost(plan NewChildObj, existing client.Object) error {
	if plan.Vhost == nil {
		return nil
	}
	entry := findVhostEntry(*r.GetCreatedObjects(), plan.Obj.GetName())
	if entry == nil || entry["pendingFqdn"] == "" {
		return nil
	}
	pending := httpProxyVhost{entry["pendingFqdn"], entry["pendingIngressClassName"]}
	if pending == *plan.Vhost {
		return nil
	}
	intermediate := existing.DeepCopyObject().(*contourv1.HTTPProxy)
	if intermediate.Spec.VirtualHost == nil {
		intermediate.Spec.VirtualHost = &contourv1.VirtualHost{}
	}
	intermediate.Spec.VirtualHost.Fqdn = pending.FQDN
	intermediate.Spec.IngressClassName = pending.Class
	intermediate.Annotations = copyLabels(intermediate.Annotations)
	delete(intermediate.Annotations, "projectcontour.io/ingress.class")
	delete(intermediate.Annotations, "kubernetes.io/ingress.class")
	if _, err := r.updateObject(existing, intermediate, plan.ShardName); err != nil {
		return err
	}
	applied := plan
	applied.Vhost = &pending
	return r.completeVhost(applied)
}
