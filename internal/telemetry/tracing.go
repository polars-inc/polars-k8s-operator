package telemetry

import (
	"context"
	"net/http"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	semconv "go.opentelemetry.io/otel/semconv/v1.41.0"
	"go.opentelemetry.io/otel/trace"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TraceReconciler(name string, r reconcile.Reconciler) reconcile.Reconciler {
	return reconcile.Func(func(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
		ctx, span := otel.Tracer(scopeName).Start(ctx, name+".Reconcile", trace.WithAttributes(
			attribute.String("k8s.object.namespace", req.Namespace),
			attribute.String("k8s.object.name", req.Name),
		))
		if span.SpanContext().IsValid() {
			// otelzap takes a context.Context field as the record's context.
			ctx = log.IntoContext(ctx, log.FromContext(ctx).WithValues("context", ctx))
		}
		result, err := r.Reconcile(ctx, req)
		if err != nil {
			span.SetAttributes(semconv.ErrorType(err))
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
		return result, err
	})
}

// TraceKubernetesRequests only traces requests made inside a span: lease
// renewals, watches and Event writes would each start a trace of their own.
func TraceKubernetesRequests(rt http.RoundTripper) http.RoundTripper {
	return otelhttp.NewTransport(rt, otelhttp.WithFilter(func(req *http.Request) bool {
		return trace.SpanContextFromContext(req.Context()).IsValid()
	}))
}
