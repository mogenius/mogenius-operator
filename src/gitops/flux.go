package gitops

import (
	"context"
	"fmt"
	"log/slog"
	"mogenius-operator/src/k8sclient"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	fluxHelmRepositoryGVR = schema.GroupVersionResource{
		Group:    "source.toolkit.fluxcd.io",
		Version:  "v1",
		Resource: "helmrepositories",
	}
	fluxOCIRepositoryGVR = schema.GroupVersionResource{
		Group:    "source.toolkit.fluxcd.io",
		Version:  "v1",
		Resource: "ocirepositories",
	}
	fluxHelmReleaseGVR = schema.GroupVersionResource{
		Group:    "helm.toolkit.fluxcd.io",
		Version:  "v2",
		Resource: "helmreleases",
	}
)

func isOCIRepository(url string) bool {
	return strings.HasPrefix(url, "oci://")
}

type fluxInstaller struct {
	clientProvider k8sclient.K8sClientProvider
	namespace      string
	ownerRefs      []metav1.OwnerReference
	logger         *slog.Logger
}

func (f *fluxInstaller) Install(component string, artifact GitOpsArtifact) error {
	if isOCIRepository(artifact.HelmChart.Repository) {
		ociRepo := buildFluxOCIRepository(component, artifact.HelmChart.Repository, artifact.HelmChart.Version, f.namespace)
		ociRepo.SetOwnerReferences(f.ownerRefs)
		if err := Apply(f.clientProvider, fluxOCIRepositoryGVR, f.namespace, ociRepo); err != nil {
			return fmt.Errorf("apply flux ocirepository %s: %w", component, err)
		}

		release := buildFluxOCIHelmRelease(component, artifact, f.namespace)
		release.SetOwnerReferences(f.ownerRefs)
		if err := Apply(f.clientProvider, fluxHelmReleaseGVR, f.namespace, release); err != nil {
			return fmt.Errorf("apply flux helmrelease %s: %w", component, err)
		}
	} else {
		repo := buildFluxHelmRepository(component, artifact.HelmChart.Repository, f.namespace)
		repo.SetOwnerReferences(f.ownerRefs)
		if err := Apply(f.clientProvider, fluxHelmRepositoryGVR, f.namespace, repo); err != nil {
			return fmt.Errorf("apply flux helmrepository %s: %w", component, err)
		}

		release := buildFluxHelmRelease(component, artifact, artifact.Values, f.namespace)
		release.SetOwnerReferences(f.ownerRefs)
		if err := Apply(f.clientProvider, fluxHelmReleaseGVR, f.namespace, release); err != nil {
			return fmt.Errorf("apply flux helmrelease %s: %w", component, err)
		}
	}

	return f.applyExtras(component, artifact, true)
}

// ApplyExtras ships only the artifact's extra objects, without the component's
// own chart. The engine itself needs this: mogenius installs it with the Helm
// SDK rather than as a HelmRelease — a HelmRelease for flux-operator would have
// helm-controller manage the release its own controllers come from — but the
// objects that belong to it still travel the normal way.
//
// Without a dependsOn on the component, and that is the point: there is no
// HelmRelease named after the engine to depend on, and a dependency on an
// object that will never exist parks the extras release in "Fulfilling
// prerequisites" forever — with the repository sync objects inside it, so the
// engine runs and syncs nothing.
func (f *fluxInstaller) ApplyExtras(component string, artifact GitOpsArtifact) error {
	return f.applyExtras(component, artifact, false)
}

func (f *fluxInstaller) applyExtras(component string, artifact GitOpsArtifact, dependsOnComponent bool) error {
	if len(artifact.ExtraObjects) == 0 {
		return nil
	}

	moacRepo := buildFluxHelmRepository(component+"-resources", moacRepository, f.namespace)
	moacRepo.SetOwnerReferences(f.ownerRefs)
	if err := Apply(f.clientProvider, fluxHelmRepositoryGVR, f.namespace, moacRepo); err != nil {
		return fmt.Errorf("apply flux moac helmrepository %s-resources: %w", component, err)
	}

	moacRelease := buildFluxMoacHelmRelease(component, artifact, f.namespace, dependsOnComponent)
	moacRelease.SetOwnerReferences(f.ownerRefs)
	if err := Apply(f.clientProvider, fluxHelmReleaseGVR, f.namespace, moacRelease); err != nil {
		return fmt.Errorf("apply flux moac helmrelease %s-resources: %w", component, err)
	}

	return nil
}

func (f *fluxInstaller) UnInstall(component string) error {
	ctx := context.Background()
	repoClient := f.clientProvider.DynamicClient().Resource(fluxHelmRepositoryGVR).Namespace(f.namespace)
	ociRepoClient := f.clientProvider.DynamicClient().Resource(fluxOCIRepositoryGVR).Namespace(f.namespace)
	releaseClient := f.clientProvider.DynamicClient().Resource(fluxHelmReleaseGVR).Namespace(f.namespace)

	for _, name := range []string{component, component + "-resources"} {
		if err := deleteIfManaged(ctx, f.logger, releaseClient, "flux helmrelease", name); err != nil {
			return err
		}
		if err := deleteIfManaged(ctx, f.logger, repoClient, "flux helmrepository", name); err != nil {
			return err
		}
		if err := deleteIfManaged(ctx, f.logger, ociRepoClient, "flux ocirepository", name); err != nil {
			return err
		}
	}
	return nil
}

func buildFluxHelmRepository(name string, url string, namespace string) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "source.toolkit.fluxcd.io/v1",
			"kind":       "HelmRepository",
			"metadata": map[string]any{
				"name":      name,
				"namespace": namespace,
				"labels":    defaultLabels(name),
			},
			"spec": map[string]any{
				"url": url,
			},
		},
	}
}

func buildFluxHelmRelease(component string, artifact GitOpsArtifact, values map[string]any, namespace string) *unstructured.Unstructured {
	spec := map[string]any{
		"interval":        "10m",
		"releaseName":     artifact.HelmChart.Name,
		"targetNamespace": artifact.Namespace,
		"chart": map[string]any{
			"spec": map[string]any{
				"chart":   artifact.HelmChart.Chart,
				"version": artifact.HelmChart.Version,
				"sourceRef": map[string]any{
					"kind":      "HelmRepository",
					"name":      component,
					"namespace": namespace,
				},
			},
		},
		"install": map[string]any{
			"createNamespace": true,
			"strategy": map[string]any{
				"name": "RetryOnFailure",
			},
		},
		"upgrade": map[string]any{
			"strategy": map[string]any{
				"name": "RetryOnFailure",
			},
		},
	}
	if len(values) > 0 {
		spec["values"] = values
	}

	forceServerSideApply(spec)
	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "helm.toolkit.fluxcd.io/v2",
			"kind":       "HelmRelease",
			"metadata": map[string]any{
				"name":      component,
				"namespace": namespace,
				"labels":    defaultLabels(component),
			},
			"spec": spec,
		},
	}
}

func buildFluxOCIRepository(name, url, version, namespace string) *unstructured.Unstructured {
	semver := version
	if semver == "" {
		semver = "*"
	}
	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "source.toolkit.fluxcd.io/v1",
			"kind":       "OCIRepository",
			"metadata": map[string]any{
				"name":      name,
				"namespace": namespace,
				"labels":    defaultLabels(name),
			},
			"spec": map[string]any{
				"interval": "10m",
				"url":      url,
				"ref": map[string]any{
					"semver": semver,
				},
			},
		},
	}
}

func buildFluxOCIHelmRelease(component string, artifact GitOpsArtifact, namespace string) *unstructured.Unstructured {
	spec := map[string]any{
		"interval":        "10m",
		"releaseName":     artifact.HelmChart.Name,
		"targetNamespace": artifact.Namespace,
		"chartRef": map[string]any{
			"kind": "OCIRepository",
			"name": component,
		},
		"install": map[string]any{
			"createNamespace": true,
			"strategy": map[string]any{
				"name":          "RetryOnFailure",
				"retryInterval": "3m",
			},
		},
		"upgrade": map[string]any{
			"force": true,
			"strategy": map[string]any{
				"name":          "RetryOnFailure",
				"retryInterval": "3m",
			},
		},
	}
	if len(artifact.Values) > 0 {
		spec["values"] = artifact.Values
	}
	forceServerSideApply(spec)
	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "helm.toolkit.fluxcd.io/v2",
			"kind":       "HelmRelease",
			"metadata": map[string]any{
				"name":      component,
				"namespace": namespace,
				"labels":    defaultLabels(component),
			},
			"spec": spec,
		},
	}
}

// buildFluxMoacHelmRelease wraps an artifact's extra objects in a HelmRelease.
//
// dependsOnComponent orders it after the component's own HelmRelease — right
// for a component the installer ships as one, wrong for the engine, whose
// chart goes in through the Helm SDK and therefore has no HelmRelease to wait
// for. Apply replaces the whole spec, so switching this off also removes a
// dependency a previous version wrote.
func buildFluxMoacHelmRelease(component string, artifact GitOpsArtifact, namespace string, dependsOnComponent bool) *unstructured.Unstructured {
	name := component + "-resources"
	// A component without a chart (vibeCoding) has no release name to derive
	// from; "-resources" alone is not a valid Helm release name.
	releaseName := name
	if artifact.HelmChart.Name != "" {
		releaseName = artifact.HelmChart.Name + "-resources"
	}
	spec := map[string]any{
		"interval":        "10m",
		"releaseName":     releaseName,
		"targetNamespace": artifact.Namespace,
		"chart": map[string]any{
			"spec": map[string]any{
				"chart":   moacChart,
				"version": moacVersion,
				"sourceRef": map[string]any{
					"kind":      "HelmRepository",
					"name":      name,
					"namespace": namespace,
				},
			},
		},
		"install": map[string]any{
			"createNamespace": true,
			"strategy": map[string]any{
				"name": "RetryOnFailure",
			},
		},
		"upgrade": map[string]any{
			"strategy": map[string]any{
				"name": "RetryOnFailure",
			},
		},
		"values": map[string]any{
			"rawResources": artifact.ExtraObjects,
		},
	}
	if artifact.FluxCD != nil && artifact.FluxCD.ExtrasRetryInterval != "" {
		retryUntilInstalled(spec, artifact.FluxCD.ExtrasRetryInterval)
	}
	if dependsOnComponent {
		spec["dependsOn"] = []any{
			map[string]any{
				"name":      component,
				"namespace": namespace,
			},
		}
	}

	forceServerSideApply(spec)
	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "helm.toolkit.fluxcd.io/v2",
			"kind":       "HelmRelease",
			"metadata": map[string]any{
				"name":      name,
				"namespace": namespace,
				"labels":    defaultLabels(component),
			},
			"spec": spec,
		},
	}
}

// retryUntilInstalled retries a failed install or upgrade at interval,
// without limit.
//
// The strategy is RetryOnFailure, which helm-controller only knows since
// Flux v2.7; an older CRD prunes the field, the release falls back to
// RemediateOnFailure and, with its default of no retries, stalls after the
// first failure. The unlimited remediation retries cover that case. Flux
// ignores them under RetryOnFailure, so newer versions behave as before.
//
// Not applied to every extras release: a remediation retry uninstalls (or
// rolls back) between attempts, which is fine for a release of a few
// ConfigMaps but not something to change silently for the others.
func retryUntilInstalled(spec map[string]any, interval string) {
	for _, action := range []string{"install", "upgrade"} {
		_ = unstructured.SetNestedField(spec, "RetryOnFailure", action, "strategy", "name")
		_ = unstructured.SetNestedField(spec, interval, action, "strategy", "retryInterval")
		_ = unstructured.SetNestedField(spec, int64(-1), action, "remediation", "retries")
	}
}

// forceServerSideApply pins install, upgrade and rollback of a HelmRelease to
// server-side apply. Upgrade and rollback default to "auto", which inherits
// what the release used before, so a release first installed client-side would
// stay client-side for good -- the same reason the Helm SDK path in helm.go
// sets "true" instead of "auto".
func forceServerSideApply(spec map[string]any) {
	_ = unstructured.SetNestedField(spec, true, "install", "serverSideApply")
	_ = unstructured.SetNestedField(spec, "enabled", "upgrade", "serverSideApply")
	_ = unstructured.SetNestedField(spec, "enabled", "rollback", "serverSideApply")
}
