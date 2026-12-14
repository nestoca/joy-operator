package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"

	"k8s.io/apimachinery/pkg/util/yaml"

	"github.com/yokecd/yoke/pkg/k8s"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/nestoca/joy/api/v1alpha1"
	"github.com/nestoca/joy/pkg/helm"

	internalhelm "github.com/nestoca/joy-operator/cmd/operator/helm"

	"github.com/nestoca/joy-operator/cmd/operator/argocd"
)

// ChartArgs represent the inputs the joy-operator chart.
// If we were using yoke this would be baked in, instead of a copy we needed to keep in sync with the chart values.
// But we can only dream.
type (
	ChartArgs struct {
		Image                    string                                   `json:"image"`
		Version                  string                                   `json:"version"`
		Controller               ControllerArgs                           `json:"controller"`
		ExtraVolumes             []corev1.Volume                          `json:"extraVolumes,omitempty"`
		ExtraVolumeMounts        []corev1.VolumeMount                     `json:"extraVolumeMounts,omitempty"`
		EnvironmentDestinations  map[string]argocd.ApplicationDestination `json:"environmentDestinations,omitempty"`
		EnvironmentSourcePattern string                                   `json:"environmentSourcePattern,omitempty"`
		OverlayLabels            map[string]string                        `json:"overlayLabels"`
	}
	ControllerArgs struct {
		PullMode             bool     `json:"pullMode"`
		Streams              []string `json:"streams"`
		RevisionHistoryLimit int      `json:"revisionHistoryLimit,omitempty"`
	}
)

func GetChartArgs() ChartArgs {
	return ChartArgs{
		Image:   joyOperator,
		Version: "test",
		Controller: ControllerArgs{
			PullMode:             true,
			Streams:              []string{"platform", "other"},
			RevisionHistoryLimit: 3,
		},
		EnvironmentDestinations: map[string]argocd.ApplicationDestination{
			"staging": {
				Server:    "https://kubernetes.default.svc",
				Namespace: "default",
			},
		},
		OverlayLabels: map[string]string{
			"region": "foobar",
		},
	}
}

func TestMain(m *testing.M) {
	if skip, _ := strconv.ParseBool(os.Getenv("SKIP_SETUP")); skip {
		os.Exit(m.Run())
	}

	must(withStdio(exec.Command("kind", "delete", "cluster", "--name=joy-operator")).Run())
	must(withStdio(exec.Command("kind", "create", "cluster", "--name=joy-operator")).Run())

	must(withStdio(exec.Command("docker", "build", "--tag=joy-operator:test", "../..")).Run())
	must(withStdio(exec.Command("kind", "load", "docker-image", "joy-operator:test", "--name=joy-operator")).Run())

	client := must2(getKubeClient())

	must2(
		client.Clientset.CoreV1().Namespaces().Create(
			context.Background(),
			&corev1.Namespace{
				TypeMeta:   metav1.TypeMeta{Kind: "Secret", APIVersion: "v1"},
				ObjectMeta: metav1.ObjectMeta{Name: "argocd"},
			},
			metav1.CreateOptions{},
		),
	)

	crdIntf := client.TypedInterface[apiextensionsv1.CustomResourceDefinition](schema.GroupVersionResource{
		Group:    "apiextensions.k8s.io",
		Version:  "v1",
		Resource: "customresourcedefinitions",
	})

	must2(crdIntf.Apply(context.Background(), argocd.ApplicationCRD, metav1.ApplyOptions{FieldManager: "operator-tests"}))

	must(client.WaitForReady(context.Background(), argocd.ApplicationCRD, k8s.WaitOptions{
		Timeout:  5 * time.Second,
		Interval: 250 * time.Millisecond,
	}))

	values := GetChartArgs()

	must(
		WithStandardInput(
			withStdio(exec.Command("helm", "install", "joy-operator-tests", "../../chart", "-f", "-")),
			must2(json.Marshal(values)),
		).Run(),
	)

	must(
		client.WaitForReady(
			context.Background(),
			&appsv1.Deployment{
				TypeMeta:   metav1.TypeMeta{Kind: "Deployment", APIVersion: "apps/v1"},
				ObjectMeta: metav1.ObjectMeta{Name: "joy-operator-tests", Namespace: "default"},
			},
			k8s.WaitOptions{
				Interval: 500 * time.Millisecond,
				Timeout:  30 * time.Second,
			},
		),
	)

	registrySecret := &corev1.Secret{
		APIVersion: "v1",
		Kind:       "Secret",
		ObjectMeta: metav1.ObjectMeta{Name: "htpasswd", Namespace: "default"},
		Data: map[string][]byte{"users.txt": func() []byte {
			password, _ := bcrypt.GenerateFromPassword([]byte("password"), 10)
			return append([]byte("username:"), password...)
		}()},
	}

	registryDeployment := &appsv1.Deployment{
		APIVersion: "apps/v1",
		Kind:       "Deployment",
		ObjectMeta: metav1.ObjectMeta{Name: "registry", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "registry"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": "registry"},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "main",
							Image: "registry:3",
							Ports: []corev1.ContainerPort{
								{
									Name:          "http",
									Protocol:      corev1.ProtocolTCP,
									ContainerPort: 5000,
								},
							},
							Env: []corev1.EnvVar{
								{Name: "REGISTRY_AUTH", Value: "htpasswd"},
								{Name: "REGISTRY_AUTH_HTPASSWD_REALM", Value: "Docker Registry"},
								{Name: "REGISTRY_AUTH_HTPASSWD_PATH", Value: "/auth/htpasswd"},
							},
							VolumeMounts: []corev1.VolumeMount{
								{
									Name:      "htpasswd",
									MountPath: "/auth/htpasswd",
									SubPath:   "users.txt",
								},
							},
						},
					},
					Volumes: []corev1.Volume{
						{
							Name: "htpasswd",
							VolumeSource: corev1.VolumeSource{
								Secret: &corev1.SecretVolumeSource{
									SecretName: "htpasswd",
									Optional:   new(false),
								},
							},
						},
					},
				},
			},
		},
	}

	registryService := &corev1.Service{
		APIVersion: "v1",
		Kind:       "Service",
		ObjectMeta: metav1.ObjectMeta{Name: "registry", Namespace: "default"},
		Spec: corev1.ServiceSpec{
			Selector: registryDeployment.Spec.Selector.MatchLabels,
			Ports: []corev1.ServicePort{
				{
					Name:       "http",
					Port:       80,
					TargetPort: intstr.FromInt(5000),
				},
			},
		},
	}

	must(
		WithStandardInputReader(
			withStdio(exec.Command("kubectl", "apply", "-f", "-")),
			func() io.Reader {
				var buffer bytes.Buffer
				enc := json.NewEncoder(&buffer)
				enc.Encode(registrySecret)
				enc.Encode(registryDeployment)
				enc.Encode(registryService)
				return &buffer
			}(),
		).Run(),
	)

	must(client.WaitForReady(context.Background(), registryDeployment, k8s.WaitOptions{Interval: time.Second, Timeout: 10 * time.Second}))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	portForward := withStdio(exec.CommandContext(ctx, "kubectl", "port-forward", "svc/registry", "3000:80"))
	must(portForward.Start())

	// in CI it takes a lot more time for the service to be ready to accept connections.
	maxAttempts := 50
	for i := range maxAttempts {
		fmt.Println("pinging registry at http://localhost:3000")
		if _, err := http.Get("http://localhost:3000"); err != nil {
			if i < maxAttempts-1 {
				time.Sleep(100 * time.Millisecond)
				continue
			}
			panic(fmt.Errorf("failed to connect to port-forward: %v", err))
		}
		break
	}

	must(withStdio(exec.Command("helm", "registry", "login", "--plain-http", "--username=username", "--password=password", "localhost:3000")).Run())

	for _, pkg := range []string{"./alpha", "./beta"} {
		pkgCmd := withStdio(exec.Command("helm", "package", pkg))
		pkgCmd.Dir = "./test_data/chart"
		must(pkgCmd.Run())

		pushCmd := withStdio(exec.Command("helm", "push", "--plain-http", pkg+"-0.1.0.tgz", "oci://localhost:3000/charts"))
		pushCmd.Dir = "./test_data/chart"
		must(pushCmd.Run())
	}

	cancel()
	_ = portForward.Wait()

	registryAuth := &corev1.Secret{
		APIVersion: "v1",
		Kind:       "Secret",
		ObjectMeta: metav1.ObjectMeta{
			Name:      "joy-auth",
			Namespace: "default",
			Labels:    map[string]string{"joy.nesto.ca/dockerconfigjson": "helm"},
		},
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{
			corev1.DockerConfigJsonKey: must2(
				json.Marshal(
					internalhelm.DockerConfig{
						Auths: map[string]internalhelm.DockerAuth{
							"registry:80": {
								Username: "username",
								Password: "password",
							},
						},
					},
				),
			),
		},
	}

	must2(client.Clientset.CoreV1().Secrets("default").Create(context.Background(), registryAuth, metav1.CreateOptions{}))

	if ok, _ := strconv.ParseBool(os.Getenv("SETUP_ONLY")); ok {
		os.Exit(0)
	}

	os.Exit(m.Run())
}

func TestHappyReconciliations(t *testing.T) {
	client, err := getKubeClient()
	require.NoError(t, err)

	projectIntf := client.TypedInterface[v1alpha1.Project](schema.GroupVersionResource{
		Group:    v1alpha1.ProjectGVK.Group,
		Version:  "v1alpha1",
		Resource: "projects",
	})

	project, err := projectIntf.Apply(
		t.Context(),
		&v1alpha1.Project{
			ApiVersion: v1alpha1.GroupVersion.Identifier(),
			Kind:       v1alpha1.ProjectGK.Kind,
			ProjectMetadata: v1alpha1.ProjectMetadata{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
			},
			Spec: v1alpha1.ProjectSpec{
				Repository: "org/repo",
				Owners:     []string{"platform", "cool-kids"},
			},
		},
		metav1.ApplyOptions{FieldManager: "e2e-tests"},
	)
	require.NoError(t, err)

	catalogIntf := client.TypedInterface[v1alpha1.Catalog](schema.GroupVersionResource{
		Group:    v1alpha1.CatalogGK.Group,
		Version:  "v1alpha1",
		Resource: "catalogs",
	})

	catalog, err := catalogIntf.Apply(
		t.Context(),
		&v1alpha1.Catalog{
			TypeMeta: metav1.TypeMeta{
				APIVersion: v1alpha1.GroupVersion.Identifier(),
				Kind:       v1alpha1.CatalogGK.Kind,
			},
			ObjectMeta: metav1.ObjectMeta{
				Name: "catalog",
			},
			Spec: v1alpha1.CatalogSpec{
				RepoURL:  "https://github.com/testing/catalog",
				Revision: "main",
				Charts: v1alpha1.CatalogCharts{
					Default: "default",
					Refs: map[string]helm.Chart{
						"default": {
							Name:     "alpha",
							RepoURL:  "oci://registry:80/charts",
							Version:  "0.1.0",
							Mappings: map[string]any{},
						},
					},
				},
			},
		},
		metav1.ApplyOptions{FieldManager: "e2e-tests"},
	)
	require.NoError(t, err)

	envIntf := client.TypedInterface[v1alpha1.Environment](schema.GroupVersionResource{
		Group:    v1alpha1.EnvironmentGK.Group,
		Version:  "v1alpha1",
		Resource: "environments",
	})

	env, err := envIntf.Apply(
		t.Context(),
		&v1alpha1.Environment{
			ApiVersion:          v1alpha1.GroupVersion.Identifier(),
			Kind:                v1alpha1.EnvironmentGK.Kind,
			EnvironmentMetadata: v1alpha1.EnvironmentMetadata{ObjectMeta: metav1.ObjectMeta{Name: "staging"}},
			Spec: v1alpha1.EnvironmentSpec{
				Values: map[string]any{
					"env": "alpha",
				},
			},
		},
		metav1.ApplyOptions{FieldManager: "e2e-tests"},
	)
	require.NoError(t, err)

	EventuallyNoErrorf(
		t,
		func() error {
			_, err := client.Clientset.CoreV1().Namespaces().Get(t.Context(), "staging", metav1.GetOptions{})
			return err
		},
		50*time.Millisecond,
		2*time.Second,
		"failed to get corresponding namespace for env",
	)

	releaseIntf := client.TypedInterface[v1alpha1.Release](schema.GroupVersionResource{
		Group:    v1alpha1.ReleaseGK.Group,
		Version:  "v1alpha1",
		Resource: "releases",
	})

	releaseIntf = releaseIntf.Namespace(env.Namespace)

	release, err := releaseIntf.Apply(
		t.Context(),
		&v1alpha1.Release{
			Kind:       v1alpha1.ReleaseGK.Kind,
			ApiVersion: v1alpha1.GroupVersion.Identifier(),
			ReleaseMetadata: v1alpha1.ReleaseMetadata{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: env.Name,
					Labels: map[string]string{
						"some":         "label",
						"nesto.ca/env": "potato",
					},
				},
			},
			Spec: v1alpha1.ReleaseSpec{
				Project:   project.Name,
				Version:   "1.2.3",
				Namespace: "custom",
				Values: map[string]any{
					"freehand": "hello",
					"env":      "{{ .Environment.Spec.Values.env }}",
				},
			},
		},
		metav1.ApplyOptions{FieldManager: "e2e-tests"},
	)
	require.NoError(t, err)

	appsIntf := client.TypedInterface[argocd.Application](argocd.ApplicationGVR).Namespace("argocd")

	EventuallyNoErrorf(
		t,
		func() error {
			_, err := appsIntf.Get(t.Context(), "staging-test", metav1.GetOptions{})
			return err
		},
		50*time.Millisecond,
		2*time.Second,
		"failed to get staging-test application",
	)

	apps, err := appsIntf.List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, apps, 3)

	byName := make(map[string]*argocd.Application, len(apps))
	for _, app := range apps {
		byName[app.Name] = app
	}

	assertions := map[string]func(t *testing.T, app *argocd.Application){
		"joy-operator-tests-catalog": func(t *testing.T, app *argocd.Application) {
			require.Equal(t, "argocd", app.Namespace)
			require.Equal(t, "default", app.Spec.Project)
			require.Equal(
				t,
				argocd.ApplicationSource{
					RepoURL:        "https://github.com/testing/catalog",
					TargetRevision: "main",
					Directory: argocd.SourceDirectory{
						Include: "environments/*/env.yaml",
						Recurse: true,
					},
					Path: "./",
				},
				app.Spec.Source,
			)
			require.Equal(t, argocd.ApplicationDestination{Server: "https://kubernetes.default.svc"}, app.Spec.Destination)
			require.Equal(t, new(argocd.SyncPolicyAutomated), app.Spec.SyncPolicy.Automated)
		},
		"staging": func(t *testing.T, app *argocd.Application) {
			require.Equal(t, "argocd", app.Namespace)
			require.Equal(t, "default", app.Spec.Project)
			require.Equal(
				t,
				argocd.ApplicationSource{
					RepoURL:        "https://github.com/testing/catalog",
					TargetRevision: "main",
					Directory: argocd.SourceDirectory{
						Recurse: true,
						Include: "environments/staging/releases/**/*.yaml",
					},
					Path: "./",
				},
				app.Spec.Source,
			)
			require.Equal(
				t,
				argocd.ApplicationDestination{
					Server:    "https://kubernetes.default.svc",
					Namespace: "staging",
				},
				app.Spec.Destination,
			)
			require.Equal(t, &argocd.SyncPolicyAutomated{Prune: new(true)}, app.Spec.SyncPolicy.Automated)
		},
		"staging-test": func(t *testing.T, app *argocd.Application) {
			require.Equal(t, "argocd", app.Namespace)
			require.Equal(t, "default", app.Spec.Project)
			require.Equal(t, 3, app.Spec.RevisionHistoryLimit)
			require.Equal(
				t,
				map[string]string{
					"some":                   "label",
					"region":                 "foobar",
					"nesto.ca/env":           "staging",
					"nesto.ca/project":       "test",
					"nesto.ca/release":       "true",
					"nesto.ca/repository":    "repo",
					"nesto.ca/stream":        "platform",
					"nesto.ca/version":       "1.2.3",
					"nesto.ca/chart-repo":    "oci-registry-80-charts",
					"nesto.ca/chart-name":    "alpha",
					"nesto.ca/chart-version": "0.1.0",
				},
				app.Labels,
			)
			require.Equal(
				t,
				map[string]string{
					"nesto.ca/release-version": "1.2.3",
					"notifications.argoproj.io/subscribe.on-production-release.slack": "notif-releases",
					"notifications.argoproj.io/subscribe.on-release.slack":            "",
				},
				app.Annotations,
			)
			require.Equal(
				t,
				argocd.ApplicationSource{
					RepoURL:        "oci://registry:80/charts",
					TargetRevision: "0.1.0",
					Chart:          "alpha",
					Helm: argocd.SourceHelm{
						ReleaseName: "test",
						Values:      "chartname: alpha\nenv: alpha\nfreehand: hello\n",
					},
				},
				app.Spec.Source,
			)
			require.Equal(
				t,
				argocd.ApplicationDestination{
					Server:    "https://kubernetes.default.svc",
					Namespace: "custom",
				},
				app.Spec.Destination,
			)
			require.Equal(
				t,
				argocd.SyncPolicy{
					Automated: &argocd.SyncPolicyAutomated{
						Prune:    new(true),
						SelfHeal: nil,
					},
					SyncOptions: []string{"CreateNamespace=true"},
				},
				app.Spec.SyncPolicy,
			)
		},
	}

	for name, assert := range assertions {
		app, ok := byName[name]
		require.Truef(t, ok, "expected application %q to exist", name)
		assert(t, app)
	}

	project.Spec.Owners = []string{"nobody"}

	_, err = projectIntf.Apply(t.Context(), project, metav1.ApplyOptions{FieldManager: "e2e-tests"})
	require.NoError(t, err)

	EventuallyNoErrorf(
		t,
		func() error {
			app, err := appsIntf.Get(t.Context(), "staging-test", metav1.GetOptions{})
			if err != nil {
				return err
			}
			if stream := app.Labels["nesto.ca/stream"]; stream != "lost" {
				return fmt.Errorf("expected stream to become lost after updating project owners but got: %s", stream)
			}
			return nil
		},
		50*time.Millisecond,
		2*time.Second,
		"failed to change application stream after project update",
	)

	_, err = projectIntf.Apply(t.Context(), project, metav1.ApplyOptions{FieldManager: "e2e-tests"})
	require.NoError(t, err)

	maps.Copy(release.Spec.Values, map[string]any{"freehand": "updated"})

	_, err = releaseIntf.Update(t.Context(), release, metav1.UpdateOptions{})
	require.NoError(t, err)

	EventuallyNoErrorf(
		t,
		func() error {
			app, err := appsIntf.Get(t.Context(), "staging-test", metav1.GetOptions{})
			if err != nil {
				return err
			}
			var values map[string]any
			if err := yaml.Unmarshal([]byte(app.Spec.Source.Helm.Values), &values); err != nil {
				return FatalError{err}
			}
			if values["freehand"] != "updated" {
				return fmt.Errorf("freehand property not updated")
			}
			return nil
		},
		50*time.Millisecond,
		2*time.Second,
		"failed to see freehand property updated",
	)

	env.Spec.Values["env"] = "updated"
	_, err = envIntf.Update(t.Context(), env, metav1.UpdateOptions{})
	require.NoError(t, err)

	EventuallyNoErrorf(
		t,
		func() error {
			app, err := appsIntf.Get(t.Context(), "staging-test", metav1.GetOptions{})
			if err != nil {
				return err
			}
			var values map[string]any
			if err := yaml.Unmarshal([]byte(app.Spec.Source.Helm.Values), &values); err != nil {
				return FatalError{err}
			}
			if values["env"] != "updated" {
				return fmt.Errorf("env property not updated")
			}
			return nil
		},
		50*time.Millisecond,
		2*time.Second,
		"failed to see env property updated",
	)

	defaultChartRef := catalog.Spec.Charts.Refs["default"]
	defaultChartRef.Name = "beta"

	catalog.Spec.Charts.Refs["default"] = defaultChartRef
	catalog.Spec.Revision = "HEAD"

	_, err = catalogIntf.Update(t.Context(), catalog, metav1.UpdateOptions{})
	require.NoError(t, err)

	EventuallyNoErrorf(
		t,
		func() error {
			app, err := appsIntf.Get(t.Context(), "staging-test", metav1.GetOptions{})
			if err != nil {
				return err
			}
			var values map[string]any
			if err := yaml.Unmarshal([]byte(app.Spec.Source.Helm.Values), &values); err != nil {
				return FatalError{err}
			}
			if values["chartname"] != "beta" {
				return fmt.Errorf("chartname property not updated")
			}
			return nil
		},
		50*time.Millisecond,
		2*time.Second,
		"failed to see chartname property updated",
	)

	overlayIntf := client.TypedInterface[v1alpha1.Overlay](v1alpha1.OverlayGVR)

	_, err = overlayIntf.Create(
		t.Context(),
		&v1alpha1.Overlay{
			APIVersion: v1alpha1.GroupVersion.Identifier(),
			Kind:       v1alpha1.OverlayKind,
			ObjectMeta: metav1.ObjectMeta{Name: "foobar"},
			Spec: v1alpha1.OverlaySpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"region": "foobar"}},
				Priority: 1,
				Patch: v1alpha1.OverlayPatch{
					Merge: map[string]any{"freehand": "inbound from overlay"},
				},
			},
		},
		metav1.CreateOptions{FieldManager: "e2e-tests"},
	)
	require.NoError(t, err)

	EventuallyNoErrorf(
		t,
		func() error {
			app, err := appsIntf.Get(t.Context(), "staging-test", metav1.GetOptions{})
			if err != nil {
				return err
			}
			var values map[string]any
			if err := yaml.Unmarshal([]byte(app.Spec.Source.Helm.Values), &values); err != nil {
				return FatalError{err}
			}
			if values["freehand"] != "inbound from overlay" {
				return fmt.Errorf("freehand property not updated by overlay")
			}
			return nil
		},
		100*time.Millisecond,
		15*time.Second,
		"failed to see overlay applied",
	)

	// safe to make these assertions without an eventually wrapper since we are running them after the release application got updated.
	for _, name := range []string{"staging", "joy-operator-tests-catalog"} {
		app, err := appsIntf.Get(t.Context(), name, metav1.GetOptions{})
		require.NoError(t, err, "failed to get app:", name)
		require.Equal(t, "HEAD", app.Spec.Source.TargetRevision, "unexpected target revision for app:", name)
	}

	// And finally, the operator is non-destructive.
	require.NoError(t, catalogIntf.Delete(t.Context(), "catalog", metav1.DeleteOptions{}))
	require.NoError(t, envIntf.Delete(t.Context(), "staging", metav1.DeleteOptions{}))
	require.NoError(t, releaseIntf.Namespace("staging").Delete(t.Context(), "test", metav1.DeleteOptions{}))

	EventuallyNoErrorf(
		t,
		func() error {
			if _, err := catalogIntf.Get(t.Context(), "catalog", metav1.GetOptions{}); !kerrors.IsNotFound(err) {
				return fmt.Errorf("catalog not removed from cluster: expected not found but got: %v", err)
			}
			if _, err := envIntf.Get(t.Context(), "staging", metav1.GetOptions{}); !kerrors.IsNotFound(err) {
				return fmt.Errorf("environment not removed from cluster: expected not found but got: %v", err)
			}
			if _, err := releaseIntf.Get(t.Context(), "test", metav1.GetOptions{}); !kerrors.IsNotFound(err) {
				return fmt.Errorf("release not removed from cluster: expected not found but got: %v", err)
			}
			return nil
		},
		100*time.Millisecond,
		15*time.Second,
		"failed to delete resources from cluster",
	)

	apps, err = appsIntf.List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, apps, 3)
}

func TestEnvironmentSourcePattern(t *testing.T) {
	client, err := getKubeClient()
	require.NoError(t, err)

	catalogIntf := client.TypedInterface[v1alpha1.Catalog](schema.GroupVersionResource{
		Group:    v1alpha1.CatalogGK.Group,
		Version:  "v1alpha1",
		Resource: "catalogs",
	})

	_, err = catalogIntf.Apply(
		t.Context(),
		&v1alpha1.Catalog{
			TypeMeta: metav1.TypeMeta{
				APIVersion: v1alpha1.GroupVersion.Identifier(),
				Kind:       v1alpha1.CatalogGK.Kind,
			},
			ObjectMeta: metav1.ObjectMeta{Name: "catalog"},
			Spec: v1alpha1.CatalogSpec{
				RepoURL:  "https://github.com/testing/catalog",
				Revision: "main",
			},
		},
		metav1.ApplyOptions{FieldManager: "e2e-tests"},
	)
	require.NoError(t, err)

	appsIntf := client.TypedInterface[argocd.Application](argocd.ApplicationGVR).Namespace("argocd")

	EventuallyNoErrorf(
		t,
		func() error {
			_, err := appsIntf.Get(t.Context(), "joy-operator-tests-catalog", metav1.GetOptions{})
			return err
		},
		50*time.Second,
		2*time.Second,
		"failed to get catalog app of apps",
	)

	app, err := appsIntf.Get(t.Context(), "joy-operator-tests-catalog", metav1.GetOptions{})
	require.NoError(t, err)

	require.Equal(t, "environments/*/env.yaml", app.Spec.Source.Directory.Include)

	values := GetChartArgs()

	values.EnvironmentSourcePattern = "environments/staging/env.yaml"

	require.NoError(
		t,
		WithStandardInput(
			withStdio(exec.Command("helm", "upgrade", "joy-operator-tests", "../../chart", "-f", "-")),
			must2(json.Marshal(values)),
		).Run(),
	)

	EventuallyNoErrorf(
		t,
		func() error {
			app, err := appsIntf.Get(t.Context(), "joy-operator-tests-catalog", metav1.GetOptions{})
			if err != nil {
				return fmt.Errorf("failed to get app: %w", err)
			}
			if app.Spec.Source.Directory.Include != values.EnvironmentSourcePattern {
				return fmt.Errorf(
					"expected catalog app of apps to include %q but got %q",
					values.EnvironmentSourcePattern,
					app.Spec.Source.Directory.Include,
				)
			}
			return nil
		},
		250*time.Millisecond,
		10*time.Second,
		"failed assert environment source pattern",
	)
}

func TestReleasePruning(t *testing.T) {
	client, err := getKubeClient()
	require.NoError(t, err)

	projectIntf := client.TypedInterface[v1alpha1.Project](schema.GroupVersionResource{
		Group:    v1alpha1.ProjectGVK.Group,
		Version:  "v1alpha1",
		Resource: "projects",
	})

	project, err := projectIntf.Apply(
		t.Context(),
		&v1alpha1.Project{
			ApiVersion: v1alpha1.GroupVersion.Identifier(),
			Kind:       v1alpha1.ProjectGK.Kind,
			ProjectMetadata: v1alpha1.ProjectMetadata{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
			},
			Spec: v1alpha1.ProjectSpec{
				Repository: "org/repo",
			},
		},
		metav1.ApplyOptions{FieldManager: "e2e-tests", Force: true},
	)
	require.NoError(t, err)

	catalogIntf := client.TypedInterface[v1alpha1.Catalog](schema.GroupVersionResource{
		Group:    v1alpha1.CatalogGK.Group,
		Version:  "v1alpha1",
		Resource: "catalogs",
	})

	_, err = catalogIntf.Apply(
		t.Context(),
		&v1alpha1.Catalog{
			TypeMeta: metav1.TypeMeta{
				APIVersion: v1alpha1.GroupVersion.Identifier(),
				Kind:       v1alpha1.CatalogGK.Kind,
			},
			ObjectMeta: metav1.ObjectMeta{
				Name: "catalog",
			},
			Spec: v1alpha1.CatalogSpec{
				RepoURL:  "https://github.com/testing/catalog",
				Revision: "main",
				Charts: v1alpha1.CatalogCharts{
					Default: "default",
					Refs: map[string]helm.Chart{
						"default": {
							Name:     "alpha",
							RepoURL:  "oci://registry:80/charts",
							Version:  "0.1.0",
							Mappings: map[string]any{},
						},
					},
				},
			},
		},
		metav1.ApplyOptions{FieldManager: "e2e-tests", Force: true},
	)
	require.NoError(t, err)

	envIntf := client.TypedInterface[v1alpha1.Environment](schema.GroupVersionResource{
		Group:    v1alpha1.EnvironmentGK.Group,
		Version:  "v1alpha1",
		Resource: "environments",
	})

	env, err := envIntf.Apply(
		t.Context(),
		&v1alpha1.Environment{
			ApiVersion:          v1alpha1.GroupVersion.Identifier(),
			Kind:                v1alpha1.EnvironmentGK.Kind,
			EnvironmentMetadata: v1alpha1.EnvironmentMetadata{ObjectMeta: metav1.ObjectMeta{Name: "staging"}},
			Spec: v1alpha1.EnvironmentSpec{
				Values: map[string]any{
					"env": "alpha",
				},
			},
		},
		metav1.ApplyOptions{FieldManager: "e2e-tests", Force: true},
	)
	require.NoError(t, err)

	EventuallyNoErrorf(
		t,
		func() error {
			_, err := client.Clientset.CoreV1().Namespaces().Get(t.Context(), "staging", metav1.GetOptions{})
			return err
		},
		50*time.Millisecond,
		2*time.Second,
		"failed to get corresponding namespace for env",
	)

	releaseIntf := client.TypedInterface[v1alpha1.Release](schema.GroupVersionResource{
		Group:    v1alpha1.ReleaseGK.Group,
		Version:  "v1alpha1",
		Resource: "releases",
	})

	releaseIntf = releaseIntf.Namespace(env.Name)

	release, err := releaseIntf.Apply(
		t.Context(),
		&v1alpha1.Release{
			Kind:       v1alpha1.ReleaseGK.Kind,
			ApiVersion: v1alpha1.GroupVersion.Identifier(),
			ReleaseMetadata: v1alpha1.ReleaseMetadata{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: env.Name,
					Annotations: map[string]string{
						v1alpha1.PruneArgoAnnotation: "true",
					},
				},
			},
			Spec: v1alpha1.ReleaseSpec{
				Project:   project.Name,
				Version:   "1.2.3",
				Namespace: "custom",
				Values: map[string]any{
					"freehand": "hello",
					"env":      "{{ .Environment.Spec.Values.env }}",
				},
			},
		},
		metav1.ApplyOptions{FieldManager: "e2e-tests", Force: true},
	)
	require.NoError(t, err)

	EventuallyNoErrorf(
		t,
		func() error {
			release, err := releaseIntf.Get(t.Context(), release.Name, metav1.GetOptions{})
			if err != nil {
				return fmt.Errorf("failed to get release: %w", err)
			}
			if !slices.Contains(release.Finalizers, finalizerPruneRelease) {
				return fmt.Errorf("release does not contain prune-release finalizer")
			}
			return nil
		},
		time.Second,
		5*time.Second,
		"release never reached expected state",
	)

	appsIntf := client.TypedInterface[argocd.Application](argocd.ApplicationGVR).Namespace("argocd")

	EventuallyNoErrorf(
		t,
		func() error {
			_, err := appsIntf.Get(t.Context(), "staging-test", metav1.GetOptions{})
			return err
		},
		50*time.Millisecond,
		2*time.Second,
		"failed to get staging-test application",
	)

	release, err = releaseIntf.Get(t.Context(), release.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{finalizerPruneRelease}, release.Finalizers)

	require.NoError(t, releaseIntf.Delete(t.Context(), release.Name, metav1.DeleteOptions{}))

	EventuallyNoErrorf(
		t,
		func() error {
			app, err := appsIntf.Get(t.Context(), "staging-test", metav1.GetOptions{})
			if err != nil && !kerrors.IsNotFound(err) {
				return fmt.Errorf("expected app to be deleted or not found but got error: %v", err)
			}
			if app != nil && !app.DeletionTimestamp.IsZero() {
				app.Finalizers = []string{}
				if _, err := appsIntf.Update(t.Context(), app, metav1.UpdateOptions{}); err != nil {
					return fmt.Errorf("failed to remove app finalizer for GC: %w", err)
				}
				return fmt.Errorf("expected app to have been fully deleted.")
			}
			if !kerrors.IsNotFound(err) {
				return fmt.Errorf("expected app to be fully removed from cluster but was not")
			}
			if _, err := releaseIntf.Get(t.Context(), release.Name, metav1.GetOptions{}); err == nil || !kerrors.IsNotFound(err) {
				return fmt.Errorf("expected release to be not found but got error: %v", err)
			}
			return nil
		},
		500*time.Millisecond,
		10*time.Second,
		"failed to see release and application application pruned",
	)

	release, err = releaseIntf.Apply(
		t.Context(),
		&v1alpha1.Release{
			Kind:       v1alpha1.ReleaseGK.Kind,
			ApiVersion: v1alpha1.GroupVersion.Identifier(),
			ReleaseMetadata: v1alpha1.ReleaseMetadata{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test",
					Namespace: env.Name,
					Labels:    map[string]string{v1alpha1.PreviewLabel: "true"},
				},
			},
			Spec: v1alpha1.ReleaseSpec{
				Project:   project.Name,
				Version:   "1.2.3",
				Namespace: "custom",
				Values: map[string]any{
					"freehand": "hello",
					"env":      "{{ .Environment.Spec.Values.env }}",
				},
			},
		},
		metav1.ApplyOptions{FieldManager: "e2e-tests", Force: true},
	)
	require.NoError(t, err)

	EventuallyNoErrorf(
		t,
		func() error {
			release, err := releaseIntf.Get(t.Context(), release.Name, metav1.GetOptions{})
			if err != nil {
				return fmt.Errorf("failed to get release: %w", err)
			}
			if !slices.Contains(release.Finalizers, finalizerPruneRelease) {
				return fmt.Errorf("prune release finalizer not found")
			}
			return nil
		},
		500*time.Millisecond,
		10*time.Second,
		"did not get expected release state",
	)
	require.NoError(t, err)
}

func EventuallyNoErrorf(t *testing.T, fn func() error, tick time.Duration, timeout time.Duration, msg string, args ...any) {
	var (
		ticker   = time.NewTimer(0)
		deadline = time.Now().Add(timeout)
	)

	for range ticker.C {
		err := fn()
		if err == nil {
			return
		}
		if errors.Is(err, FatalError{}) || time.Now().After(deadline) {
			require.NoErrorf(t, err, msg, args...)
			return
		}
		ticker.Reset(tick)
	}
}

type FatalError struct {
	error
}

func Fatal(err error) FatalError {
	return FatalError{err}
}

func (FatalError) Is(err error) bool {
	_, ok := err.(FatalError)
	return ok
}

func withStdio(cmd *exec.Cmd) *exec.Cmd {
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	return cmd
}

func WithStandardInput(cmd *exec.Cmd, input []byte) *exec.Cmd {
	return WithStandardInputReader(cmd, bytes.NewReader(input))
}

func WithStandardInputReader(cmd *exec.Cmd, input io.Reader) *exec.Cmd {
	cmd.Stdin = input
	return cmd
}

func getKubeClient() (*k8s.Client, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("failed to get home directory: %w", err)
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", filepath.Join(home, ".kube/config"))
	if err != nil {
		return nil, fmt.Errorf("failed to construct kuberentes rest config: %w", err)
	}
	return k8s.NewClient(cfg)
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func must2[T any](value T, err error) T {
	must(err)
	return value
}
