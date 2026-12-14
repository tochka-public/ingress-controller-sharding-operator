package controller

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

const (
	parentIngressClassField = "spec.template.spec.ingressClassName"
	ingressClassRetry       = time.Minute
)

// availableShards returns the contiguous shard count for each configured class
// using one snapshot of the manager's IngressClass cache.
func (r *ShardedReconciler) availableShards(ctx context.Context) (map[string]int, error) {
	var classes networkingv1.IngressClassList
	if err := r.List(ctx, &classes); err != nil {
		return nil, fmt.Errorf("list IngressClasses: %w", err)
	}

	names := make(map[string]struct{}, len(classes.Items))
	for i := range classes.Items {
		names[classes.Items[i].Name] = struct{}{}
	}
	available := make(map[string]int, len(r.MaxShards))
	for class, limit := range r.MaxShards {
		for i := 0; i < limit; i++ {
			if _, exists := names[class+"-"+strconv.Itoa(i)]; !exists {
				break
			}
			available[class] = i + 1
		}
	}
	return available, nil
}

func indexParentIngressClass(obj client.Object) []string {
	class := obj.(ShardedObject).GetIngressClassName()
	if class == "" {
		return nil
	}
	return []string{class}
}

var ingressClassEvents = builder.WithPredicates(predicate.Funcs{
	UpdateFunc:  func(event.UpdateEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
})

func ingressClassEventHandler(reader client.Reader, limits map[string]int, newList func() client.ObjectList) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []ctrl.Request {
		class, index, ok := splitIndexedName(obj.GetName())
		if !ok || index >= limits[class] {
			return nil
		}

		parents := newList()
		if err := reader.List(ctx, parents, client.MatchingFields{parentIngressClassField: class}); err != nil {
			log.FromContext(ctx).Error(err, "Unable to list parents for IngressClass", "ingressClass", obj.GetName())
			return nil
		}

		var requests []ctrl.Request
		err := meta.EachListItem(parents, func(item runtime.Object) error {
			parent := item.(client.Object)
			requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
			return nil
		})
		if err != nil {
			log.FromContext(ctx).Error(err, "Unable to read parents for IngressClass", "ingressClass", obj.GetName())
		}
		return requests
	})
}

// splitIndexedName accepts canonical non-negative decimal suffixes, such as
// "app-0-12". It rejects temporary names and suffixes with leading zeroes.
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
