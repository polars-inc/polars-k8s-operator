package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	metav1ac "k8s.io/client-go/applyconfigurations/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/source"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	gwac "sigs.k8s.io/gateway-api/applyconfiguration/apis/v1"

	nanookv1 "github.com/polars-inc/polars-nanook-k8s-operator/api/v1"
)

const (
	conditionRoutesReady = "RoutesReady"
	reasonNotAccepted    = "NotAccepted"
)

func GatewayAPIInstalled(mapper meta.RESTMapper) (bool, error) {
	for _, kind := range []string{"GRPCRoute", "HTTPRoute"} {
		_, err := mapper.RESTMapping(schema.GroupKind{Group: gatewayv1.GroupName, Kind: kind}, gatewayv1.GroupVersion.Version)
		if meta.IsNoMatchError(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	return true, nil
}

// gatewayAPIAvailable reports whether routes can be managed, and when to check
// again if not. The CRDs can be installed while the operator runs, so it checks
// for them until they're there and then starts watching routes.
func (r *PolarsNanookClusterReconciler) gatewayAPIAvailable() (bool, time.Duration, error) {
	r.routesMu.Lock()
	defer r.routesMu.Unlock()
	if r.routesSynced == nil {
		installed, err := GatewayAPIInstalled(r.RESTMapper())
		if err != nil || !installed {
			return false, retryInterval, err
		}
		synced, err := r.watchRoutes()
		if err != nil {
			return false, retryInterval, err
		}
		r.routesSynced = synced
	}
	return r.routesSynced(), routesSyncInterval, nil
}

func (r *PolarsNanookClusterReconciler) routesReadable() bool {
	r.routesMu.Lock()
	defer r.routesMu.Unlock()
	return r.routesSynced != nil && r.routesSynced()
}

func watchRoutes(mgr ctrl.Manager, c controller.Controller) (func() bool, error) {
	routes := []client.Object{&gatewayv1.GRPCRoute{}, &gatewayv1.HTTPRoute{}}
	for _, route := range routes {
		owner := handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(), &nanookv1.PolarsNanookCluster{}, handler.OnlyControllerOwner())
		if err := c.Watch(source.Kind(mgr.GetCache(), route, owner)); err != nil {
			return nil, err
		}
	}
	// Kept, because with WATCH_NAMESPACE every GetInformer call starts a
	// goroutine that lives until the routes are synced.
	var informers []cache.Informer
	return func() bool {
		for _, route := range routes[len(informers):] {
			informer, err := mgr.GetCache().GetInformer(context.Background(), route, cache.BlockUntilSynced(false))
			if err != nil {
				return false
			}
			informers = append(informers, informer)
		}
		return !slices.ContainsFunc(informers, func(informer cache.Informer) bool { return !informer.HasSynced() })
	}, nil
}

type routeTarget struct {
	route  client.Object
	kind   string
	status *gatewayv1.RouteStatus
	build  func(routeParts) runtime.ApplyConfiguration
	port   gatewayv1.PortNumber
	spec   *nanookv1.RouteSpec
}

type routeParts struct {
	meta      *metav1ac.ObjectMetaApplyConfiguration
	common    gwac.CommonRouteSpecApplyConfiguration
	hostnames []gatewayv1.Hostname
	backend   gwac.BackendRefApplyConfiguration
}

func routeTargets(cluster *nanookv1.PolarsNanookCluster) []routeTarget {
	services := schedulerServices(cluster)

	grpc := &gatewayv1.GRPCRoute{ObjectMeta: v1.ObjectMeta{Name: schedulerServiceName(cluster), Namespace: cluster.Namespace}}
	http := &gatewayv1.HTTPRoute{ObjectMeta: v1.ObjectMeta{Name: observatoryServiceName(cluster), Namespace: cluster.Namespace}}

	return []routeTarget{
		{
			route:  grpc,
			kind:   "GRPCRoute",
			status: &grpc.Status.RouteStatus,
			build: func(p routeParts) runtime.ApplyConfiguration {
				route := gwac.GRPCRoute(grpc.Name, grpc.Namespace).WithSpec(&gwac.GRPCRouteSpecApplyConfiguration{
					CommonRouteSpecApplyConfiguration: p.common,
					Hostnames:                         p.hostnames,
					Rules: []gwac.GRPCRouteRuleApplyConfiguration{{
						BackendRefs: []gwac.GRPCBackendRefApplyConfiguration{{BackendRefApplyConfiguration: p.backend}},
					}},
				})
				route.ObjectMetaApplyConfiguration = p.meta
				return route
			},
			port: schedulerPort,
			spec: routeSpec(services.Scheduler),
		},
		{
			route:  http,
			kind:   "HTTPRoute",
			status: &http.Status.RouteStatus,
			build: func(p routeParts) runtime.ApplyConfiguration {
				route := gwac.HTTPRoute(http.Name, http.Namespace).WithSpec(&gwac.HTTPRouteSpecApplyConfiguration{
					CommonRouteSpecApplyConfiguration: p.common,
					Hostnames:                         p.hostnames,
					Rules: []gwac.HTTPRouteRuleApplyConfiguration{{
						BackendRefs: []gwac.HTTPBackendRefApplyConfiguration{{BackendRefApplyConfiguration: p.backend}},
					}},
				})
				route.ObjectMetaApplyConfiguration = p.meta
				return route
			},
			port: observatoryRESTPort,
			spec: routeSpec(services.Observatory),
		},
	}
}

func routeSpec(config *nanookv1.ExposedServiceConfig) *nanookv1.RouteSpec {
	if config == nil {
		return nil
	}
	return config.Route
}

type routesStatus struct {
	requested bool
	ready     bool
	reason    string
	message   string
	// Tracked apart from reason, which keeps only the first failure. Zero
	// means there's nothing to retry.
	retryAfter time.Duration
}

func (s *routesStatus) notReady(reason, message string) {
	if s.ready || (s.reason == reasonNotAccepted && reason != reasonNotAccepted) {
		s.ready = false
		s.reason = reason
		s.message = message
	}
}

func (r *PolarsNanookClusterReconciler) reconcileRoutes(ctx context.Context, cluster *nanookv1.PolarsNanookCluster) (routesStatus, error) {
	unavailable := routesStatus{
		requested:  true,
		reason:     "GatewayAPIUnavailable",
		message:    "the Gateway API v1 GRPCRoute and HTTPRoute CRDs are not installed, or the operator hasn't been able to list the routes yet",
		retryAfter: retryInterval,
	}

	status := routesStatus{ready: true}
	for _, target := range routeTargets(cluster) {
		if target.spec == nil {
			if r.routesReadable() {
				if err := r.deleteOwned(ctx, cluster, target.route); err != nil {
					return routesStatus{}, err
				}
			}
			continue
		}

		available, retryAfter, err := r.gatewayAPIAvailable()
		if err != nil {
			return routesStatus{}, err
		}
		if !available {
			unavailable.retryAfter = retryAfter
			return unavailable, nil
		}
		status.requested = true

		if err := r.applyRoute(ctx, cluster, target); err != nil {
			// The CRDs were removed after the watch started.
			if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
				return unavailable, nil
			}
			var se *specError
			if !errors.As(err, &se) {
				return routesStatus{}, err
			}
			status.notReady(se.reason, se.Error())
			if errors.Is(se, errConflict) || isDenied(se) {
				status.retryAfter = retryInterval
			}
			continue
		}
		if !routeAccepted(target) {
			status.notReady(reasonNotAccepted, fmt.Sprintf("%s %s: no parent has accepted it yet", target.kind, target.route.GetName()))
		}
	}
	return status, nil
}

func (r *PolarsNanookClusterReconciler) applyRoute(ctx context.Context, cluster *nanookv1.PolarsNanookCluster, target routeTarget) error {
	// Converted generically, so fields gateway-api adds to ParentReference
	// carry over.
	parentRefs, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&gatewayv1.CommonRouteSpec{ParentRefs: target.spec.ParentRefs})
	if err != nil {
		return err
	}
	var common gwac.CommonRouteSpecApplyConfiguration
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(parentRefs, &common); err != nil {
		return err
	}

	route := target.route
	return r.applyOwned(ctx, cluster, route, target.build(routeParts{
		meta: metav1ac.ObjectMeta().
			WithName(route.GetName()).
			WithNamespace(route.GetNamespace()).
			WithLabels(target.spec.Labels).
			WithLabels(schedulerObjectLabels(cluster)).
			WithAnnotations(target.spec.Annotations).
			WithOwnerReferences(controllerRef(cluster)),
		common:    common,
		hostnames: target.spec.Hostnames,
		backend: *gwac.BackendRef().
			WithName(gatewayv1.ObjectName(route.GetName())).
			WithPort(target.port),
	}), "Route")
}

// deleteOwned deletes obj if it exists and cluster controls it.
func (r *PolarsNanookClusterReconciler) deleteOwned(ctx context.Context, cluster *nanookv1.PolarsNanookCluster, obj client.Object) error {
	if err := r.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !v1.IsControlledBy(obj, cluster) {
		return nil
	}
	return client.IgnoreNotFound(r.Delete(ctx, obj))
}

func routeAccepted(target routeTarget) bool {
	return slices.ContainsFunc(target.status.Parents, func(parent gatewayv1.RouteParentStatus) bool {
		return meta.IsStatusConditionTrue(parent.Conditions, string(gatewayv1.RouteConditionAccepted)) &&
			meta.IsStatusConditionTrue(parent.Conditions, string(gatewayv1.RouteConditionResolvedRefs))
	})
}
