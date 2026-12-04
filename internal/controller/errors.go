package controller

import (
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// specError marks an error caused by the cluster's spec (an invalid
// podTemplate, an API-server-rejected computed object) rather than an
// unexpected/infrastructure failure. Reconcile surfaces it as a status
// condition + Warning Event.
type specError struct {
	reason string
	err    error
}

func (e *specError) Error() string { return e.err.Error() }
func (e *specError) Unwrap() error { return e.err }

var (
	errConflict     = errors.New("already controlled by another object")
	errNotAdoptable = errors.New("has no controller and can't be adopted")
)

// The owner's UID tells an earlier cluster of the same name apart.
func controlledByOther(reason, kind, name string, owner *metav1.OwnerReference) *specError {
	return specErrorf(reason, "%s %s is %w: %s %s (uid %s)", kind, name, errConflict, owner.Kind, owner.Name, owner.UID)
}

// retryable errors clear without a spec change or any event that would
// trigger a reconcile, so they're retried every retryInterval.
func retryable(err error) bool {
	return errors.Is(err, errConflict) || errors.Is(err, errNotAdoptable)
}

// specErrorf builds a spec error raised directly by the operator's own
// validation (e.g. a podTemplate missing required containers).
func specErrorf(reason, format string, a ...any) *specError {
	return &specError{reason: reason, err: fmt.Errorf(format, a...)}
}

// classifyAPIError wraps an Invalid or Forbidden rejection as a spec error,
// so it shows up in the cluster's status.
func classifyAPIError(reason string, err error) error {
	if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) {
		return &specError{reason: reason, err: err}
	}
	return err
}

func reducePodErrors(errs []error) (setAsideSpecErrs []error, err error) {
	var transient, spec []error
	for _, e := range errs {
		if e == nil {
			continue
		}
		var se *specError
		if errors.As(e, &se) {
			spec = append(spec, e)
			continue
		}
		transient = append(transient, e)
	}

	switch {
	case len(transient) > 0:
		return spec, errors.Join(transient...)
	case len(spec) > 0:
		var first *specError
		_ = errors.As(spec[0], &first)
		return nil, &specError{reason: first.reason, err: errors.Join(spec...)}
	default:
		return nil, nil
	}
}
