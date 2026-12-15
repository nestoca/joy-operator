package main

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/yokecd/yoke/pkg/k8s/ctrl"

	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/nestoca/joy/api/v1alpha1"
	joy "github.com/nestoca/joy/pkg"
	"github.com/nestoca/joy/pkg/helm"

	"github.com/nestoca/joy-operator/cmd/operator/argocd"
)

type ChartSource struct {
	Root   string
	Puller helm.Puller
}

type ReleaseReconcilerParams struct {
	CatalogName          string
	ChartSource          ChartSource
	EnvDestinations      map[string]argocd.ApplicationDestination
	Streams              []string
	RevisionHistoryLimit int
	GlobalLabels         map[string]string
}

const finalizerPruneRelease = "joy.nesto.ca/prune-release"

func ReleaseReconciler(params ReleaseReconcilerParams) ctrl.HandleFunc {
	return func(ctx context.Context, event ctrl.Event) (ctrl.Result, error) {
		destination, ok := params.EnvDestinations[event.Namespace]
		if !ok {
			return ctrl.Result{}, ctrl.Terminalf("release with unmanaged environment: %v", event.Namespace)
		}

		releaseCache := ctrl.CacheFromEvent[v1alpha1.Release](ctx, event)
		releaseIntf := ctrl.Client(ctx).TypedInterface[v1alpha1.Release](v1alpha1.ReleaseGVR).Namespace(event.Namespace)

		release, err := releaseCache.Get(event.Name)
		if kerrors.IsNotFound(err) {
			// If the release is no longer in the cache, a deletion event happened. However, that doesn't mean that the release doesn't yet
			// still exist in etcd with a deletion timestamp and finalizer. In order to handle cleanup, we need to check its live state.
			release, err = releaseIntf.Get(ctx, event.Name, metav1.GetOptions{})
		}
		if err != nil {
			if kerrors.IsNotFound(err) {
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, fmt.Errorf("failed to get release: %w", err)
		}

		var (
			isDeleted                = !release.DeletionTimestamp.IsZero()
			hasPruneReleaseFinalizer = slices.Contains(release.Finalizers, finalizerPruneRelease)
			shouldPrune              = release.Annotations[v1alpha1.PruneArgoAnnotation] == "true" || release.Labels[v1alpha1.PreviewLabel] == "true"
		)

		switch {
		case shouldPrune && !hasPruneReleaseFinalizer:
			release.Finalizers = append(release.Finalizers, finalizerPruneRelease)
			if _, err := releaseIntf.Update(ctx, release, metav1.UpdateOptions{FieldManager: joyOperator}); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to add prune-release finalizer: %w", err)
			}
			return ctrl.Result{}, nil
		case !shouldPrune && hasPruneReleaseFinalizer:
			release.Finalizers = slices.DeleteFunc(release.Finalizers, func(finalizer string) bool { return finalizer == finalizerPruneRelease })
			if _, err := releaseIntf.Update(ctx, release, metav1.UpdateOptions{FieldManager: joyOperator}); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to remove prune-release finalizer: %w", err)
			}
			return ctrl.Result{}, nil
		}

		appIntf := ctrl.Client(ctx).TypedInterface[argocd.Application](argocd.ApplicationGVR).Namespace("argocd")

		if isDeleted {
			if shouldPrune {
				if err := appIntf.Delete(ctx, appName(release), metav1.DeleteOptions{}); err != nil && !kerrors.IsNotFound(err) {
					return ctrl.Result{}, fmt.Errorf("failed to delete application: %w", err)
				}
			}
			if hasPruneReleaseFinalizer {
				release.Finalizers = slices.DeleteFunc(release.Finalizers, func(finalizer string) bool { return finalizer == finalizerPruneRelease })
				if _, err := releaseIntf.Update(ctx, release, metav1.UpdateOptions{FieldManager: joyOperator}); err != nil {
					return ctrl.Result{}, fmt.Errorf("failed to remove prune-release finalizer post app deletion: %w", err)
				}
			}
			return ctrl.Result{}, nil
		}

		projectCache := ctrl.Cache[v1alpha1.Project](ctx, v1alpha1.ProjectGK, "")

		release.Project, err = projectCache.Get(release.Spec.Project)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to get project: %w", err)
		}

		envCache := ctrl.Cache[v1alpha1.Environment](ctx, v1alpha1.EnvironmentGK, "")
		release.Environment, err = envCache.Get(release.Namespace)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to get environment: %w", err)
		}

		catalogCache := ctrl.Cache[v1alpha1.Catalog](ctx, v1alpha1.CatalogGK, "")

		catalog, err := catalogCache.Get(params.CatalogName)
		if err != nil {
			return ctrl.Result{}, ctrl.Terminalf("failed to get catalog: %w", err)
		}

		chartCache := helm.ChartCache{
			Refs:            catalog.Spec.Charts.Refs,
			DefaultChartRef: catalog.Spec.Charts.Default,
			Root:            params.ChartSource.Root,
			Puller:          params.ChartSource.Puller,
		}

		chartFS, err := chartCache.GetReleaseChartFS(ctx, release)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to get release chart filesystem: %w", err)
		}

		appLabels := mergeMaps(
			release.Environment.Labels,
			release.Project.Labels,
			release.Labels,
			map[string]string{
				"nesto.ca/release": "true",
				"nesto.ca/env":     release.Environment.Name,
				"nesto.ca/project": release.Project.Name,
				"nesto.ca/version": release.Spec.Version,
				"nesto.ca/repository": func() string {
					before, repo, ok := strings.Cut(release.Project.Spec.Repository, "/")
					if ok {
						return repo
					}
					return cmp.Or(before, release.Name)
				}(),
				"nesto.ca/stream": func() string {
					for _, owner := range release.Project.Spec.Owners {
						if slices.Contains(params.Streams, owner) {
							return owner
						}
					}
					return "lost"
				}(),
				"nesto.ca/chart-repo":    sanitizeLabelValue(chartFS.RepoURL),
				"nesto.ca/chart-name":    sanitizeLabelValue(chartFS.Name),
				"nesto.ca/chart-version": sanitizeLabelValue(chartFS.Version),
			},
			params.GlobalLabels,
		)

		overlays, err := ctrl.Cache[v1alpha1.Overlay](ctx, v1alpha1.OverlayGK, metav1.NamespaceAll).List(labels.Everything())
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to list overlays: %w", err)
		}

		overlays, err = v1alpha1.Overlays(overlays).Match(appLabels)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to match overlays: %w", err)
		}

		values, err := joy.ComputeReleaseValues(release, overlays, chartFS)
		if err != nil {
			return ctrl.Result{}, ctrl.Terminalf("failed to compute release values: %w", err)
		}

		valuesBytes, err := yaml.Marshal(values)
		if err != nil {
			return ctrl.Result{}, ctrl.Terminalf("failed to marshal release values: %w", err)
		}

		app := renderReleaseApplication(RenderApplicationParams{
			Release:              release,
			Destination:          destination,
			Values:               valuesBytes,
			Labels:               appLabels,
			Chart:                chartFS.Chart,
			Streams:              params.Streams,
			RevisionHistoryLimit: params.RevisionHistoryLimit,
		})

		if _, err := appIntf.Apply(ctx, &app, metav1.ApplyOptions{FieldManager: joyOperator, Force: true}); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to apply application: %w", err)
		}

		return ctrl.Result{}, nil
	}
}

type RenderApplicationParams struct {
	Release              *v1alpha1.Release
	Destination          argocd.ApplicationDestination
	Labels               map[string]string
	Values               []byte
	Chart                helm.Chart
	Streams              []string
	RevisionHistoryLimit int
}

func renderReleaseApplication(params RenderApplicationParams) argocd.Application {
	return argocd.Application{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Application",
			APIVersion: "argoproj.io/v1alpha1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:       appName(params.Release),
			Namespace:  "argocd",
			Finalizers: []string{"resources-finalizer.argocd.argoproj.io"},
			Labels:     params.Labels,
			//  In the future we may want to make the joy-operator less nesto-specific.
			//  The current implementation is a direct mapping of an internal nesto argocd AppSet that the operator would deprecate.
			//  Ideally labels and annotations should be controlled at the release level or configurable by the operator.
			//  Allowing nesto to create the labels/annotations it needs, but also make it viable as a standalone project.
			//  Also we may wish to make the labels and annotations joy specific.
			//  IE:
			// 	Annotations: copyMaps(
			// 		knownAnnotationMappings(params.Release.Annotations), // TODO: maybe axe this concept?
			// 		params.DefaultAnnotations,
			// 		params.Release.Annotations,
			// 		map[string]string{"joy.nesto.ca/version": params.Release.Spec.Version},
			// 	),
			// },
			Annotations: map[string]string{
				"nesto.ca/release-version": params.Release.Spec.Version,
				"notifications.argoproj.io/subscribe.on-production-release.slack": "notif-releases",
				"notifications.argoproj.io/subscribe.on-release.slack":            params.Release.Annotations["nesto.ca/notifications-channel"],
			},
		},
		Spec: argocd.ApplicationSpec{
			SyncPolicy: argocd.SyncPolicy{
				SyncOptions: []string{"CreateNamespace=true"},
				Automated: func() *argocd.SyncPolicyAutomated {
					if enabled, ok := params.Release.Annotations["argocd.nesto.ca/sync.enabled"]; ok && enabled != "true" {
						return nil
					}
					return &argocd.SyncPolicyAutomated{
						Prune:    ValueEqualsOr(params.Release.Annotations, "argocd.nesto.ca/sync.prune", "true", new(true)),
						SelfHeal: ValueEqualsOr(params.Release.Annotations, "argocd.nesto.ca/sync.heal", "true", nil),
					}
				}(),
			},
			RevisionHistoryLimit: params.RevisionHistoryLimit,
			Project:              cmp.Or(params.Release.Environment.Annotations["joy.nesto.ca/argocd.project"], "default"),
			Source: argocd.ApplicationSource{
				Chart:          params.Chart.Name,
				RepoURL:        params.Chart.RepoURL,
				TargetRevision: params.Chart.Version,
				Helm: argocd.SourceHelm{
					ReleaseName: params.Release.Name,
					Values:      string(params.Values),
				},
			},
			Destination: argocd.ApplicationDestination{
				Server:    params.Destination.Server,
				Namespace: cmp.Or(params.Release.Spec.Namespace, params.Destination.Namespace),
			},
		},
	}
}

func ValueEqualsOr(m map[string]string, key, expected string, fallback *bool) *bool {
	actual, ok := m[key]
	if !ok {
		return fallback
	}
	return new(actual == expected)
}

func appName(release *v1alpha1.Release) string {
	return fmt.Sprintf("%s-%s", release.Namespace, release.Name)
}

func mergeMaps[K comparable, T any](items ...map[K]T) (result map[K]T) {
	for _, item := range items {
		if result == nil && item != nil {
			result = map[K]T{}
		}
		maps.Copy(result, item)
	}
	return
}

var sanitizeLabelValue = func() func(string) string {
	const maxLabelLength = 63
	expr := regexp.MustCompile(`[^\w-.]+`)
	return func(src string) string {
		result := expr.ReplaceAllString(src, "-")
		if len(result) > maxLabelLength {
			result = result[:maxLabelLength]
		}
		return result
	}
}()
