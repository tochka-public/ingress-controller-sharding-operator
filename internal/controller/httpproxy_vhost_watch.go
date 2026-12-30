package controller

import (
	"context"
	"strings"

	contourv1 "github.com/projectcontour/contour/apis/projectcontour/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"

	controllerv1 "k8s.tochka.com/sharded-ingress-controller/api/v1"
)

const virtualHostIndex = "shardedhttpproxy.virtualhosts"

func indexVirtualHosts(annotation string) client.IndexerFunc {
	return func(obj client.Object) []string {
		hosts := sets.New[string]()

		for _, host := range strings.Split(obj.GetAnnotations()[annotation], ",") {
			if host != "" {
				hosts.Insert(strings.ToLower(host))
			}
		}

		return hosts.UnsortedList()
	}
}

func vhostReleaseHandler(reader client.Reader) handler.EventHandler {
	return handler.Funcs{
		DeleteFunc: func(
			ctx context.Context, evt event.DeleteEvent, queue workqueue.TypedRateLimitingInterface[ctrl.Request],
		) {
			enqueueVhostClaimants(ctx, reader, evt.Object, nil, queue)
		},
		UpdateFunc: func(
			ctx context.Context, evt event.UpdateEvent, queue workqueue.TypedRateLimitingInterface[ctrl.Request],
		) {
			enqueueVhostClaimants(ctx, reader, evt.ObjectOld, evt.ObjectNew, queue)
		},
	}
}

func proxyVhostKey(obj client.Object) vhostKey {
	proxy, ok := obj.(*contourv1.HTTPProxy)
	if !ok || proxy.Spec.VirtualHost == nil {
		return vhostKey{}
	}

	return newVhostKey(proxy.Spec.IngressClassName, proxy.Annotations, proxy.Spec.VirtualHost.Fqdn)
}

func enqueueVhostClaimants(
	ctx context.Context,
	reader client.Reader,
	previous, current client.Object,
	queue workqueue.TypedRateLimitingInterface[ctrl.Request],
) {
	host := proxyVhostKey(previous)
	if host.fqdn == "" || host == proxyVhostKey(current) {
		return
	}

	var parents controllerv1.ShardedHTTPProxyList
	if err := reader.List(ctx, &parents, client.MatchingFields{virtualHostIndex: host.fqdn}); err != nil {
		log.FromContext(ctx).Error(err, "cannot find vhost claimants", "proxy", client.ObjectKeyFromObject(previous))

		return
	}

	for index := range parents.Items {
		parent := &parents.Items[index]
		if !parent.DeletionTimestamp.IsZero() || metav1.IsControlledBy(previous, parent) {
			continue
		}

		queue.Add(ctrl.Request{NamespacedName: client.ObjectKeyFromObject(parent)})
	}
}
