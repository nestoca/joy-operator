package main

import (
	"context"

	"github.com/yokecd/yoke/pkg/k8s/ctrl"

	"github.com/nestoca/joy/api/v1alpha1"
)

type OverlayReconcilerParams struct {
	CatalogName string
}

// OverlayReconciler returns requeues the top-level catalog on every change.
// This triggers the reconciliation of all environments and in turn all releases.
// With such an implementation, all overlay changes reconcile all argocd applications.
func OverlayReconciler(params OverlayReconcilerParams) ctrl.HandleFunc {
	return func(ctx context.Context, e ctrl.Event) (ctrl.Result, error) {
		ctrl.Inst(ctx).SendEvent(ctrl.Event{
			Name:      params.CatalogName,
			GroupKind: v1alpha1.CatalogGK,
		})
		return ctrl.Result{}, nil
	}
}
