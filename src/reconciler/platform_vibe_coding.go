package reconciler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mogenius-operator/src/crds/v1alpha1"
	"mogenius-operator/src/gitops"
	"mogenius-operator/src/utils"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8s "k8s.io/client-go/kubernetes"
	"sigs.k8s.io/yaml"
)

// vibeCoding points Flux directly at the signed vibe-coding-gitops-infra OCI
// artifact instead of mogenius's own per-component delivery. See
// docs/SETUP.md step 6 in that repository: the pull secret and the Flux
// Operator itself (spec.gitOps.fluxcd, required by the CRD's XValidation
// rules) are prerequisites this component does not manage.
const (
	vibeCodingOCIRepositoryURL         = "oci://ghcr.io/mogenius/vibe-coding-gitops-infra"
	vibeCodingPullSecretName           = "vibe-coding-oci"
	vibeCodingRuntimeInfoConfigMapName = "flux-runtime-info"
	// vibeCodingKustomizationName is not componentVibeCoding: "vibe-coding" is
	// the name of a layer Kustomization inside cluster/default, in the same
	// namespace. A root of that name would be overwritten by its own layer.
	vibeCodingKustomizationName = "vibe-coding-root"
)

// reconcileVibeCoding goes through reconcileComponent like every other
// component. It declares no chart (see hasChart/buildComponentArtifact):
// vibe-coding-gitops-infra is a plain Kustomize tree, not a Helm chart, so
// there is no HelmRelease to template it into. Its OCIRepository,
// Kustomization and the flux-runtime-info ConfigMap all ship as extra
// objects instead, through installer.ApplyExtras — the same path the GitOps
// engine's own chart uses for what sits beside it.
//
// spec.vibeCoding.patches ship apart from those, see reconcileVibeCodingValues.
func (d *reconcilerModule) reconcileVibeCoding(ctx context.Context, spec v1alpha1.PlatformConfigSpec, installer gitops.GitOpsInstaller, op operation) *ReconcileResult {
	return d.reconcileVibeCodingWith(ctx, spec, installer, op, vibeCodingValuesDeps{
		fetchPatch: func(ctx context.Context, name string) (*v1alpha1.PlatformPatch, error) {
			return d.fetchPlatformPatch(ctx, v1alpha1.PlatformConfigPatchReference{Name: name})
		},
		// Resolved only when there is a namespace to create.
		client: func() k8s.Interface { return d.clientProvider.K8sClientSet() },
	})
}

// vibeCodingValuesDeps is what the values release reads from and writes to
// the cluster outside the installer, separate so tests can hand in fakes.
type vibeCodingValuesDeps struct {
	fetchPatch func(ctx context.Context, name string) (*v1alpha1.PlatformPatch, error)
	client     func() k8s.Interface
}

func (d *reconcilerModule) reconcileVibeCodingWith(ctx context.Context, spec v1alpha1.PlatformConfigSpec, installer gitops.GitOpsInstaller, op operation, deps vibeCodingValuesDeps) *ReconcileResult {
	c := spec.VibeCoding
	// Not declared: leave whatever is installed alone (see reconcileComponent).
	if c == nil {
		return nil
	}

	namespace := fluxcdDefaultNamespace
	if spec.GitOps != nil && spec.GitOps.FluxCD != nil {
		namespace = helmNamespace(spec.GitOps.FluxCD.Chart, fluxcdDefaultNamespace)
	}

	result := d.reconcileComponent(ctx, spec, installer, op,
		componentSpec{
			enabled:          c.Enabled,
			name:             componentVibeCoding,
			defaultNamespace: namespace,
		},
		func(ctx context.Context) ([]any, error) {
			version := c.Version
			if version == "" {
				defaults, err := getDefaultConfig(spec.PlatformSource, spec.PlatformVersion, componentVibeCoding)
				if err != nil {
					return nil, fmt.Errorf("fetch default config for %s: %w", componentVibeCoding, err)
				}
				version = defaults.Version
			}

			return []any{
				d.vibeCodingOCIRepositoryObject(namespace, version),
				d.vibeCodingKustomizationObject(namespace),
				vibeCodingRuntimeInfoConfigMap(namespace, c.Settings),
			}, nil
		},
		nil,
	)

	// The values release is reconciled even when the sync failed: it neither
	// depends on the sync's release nor the other way round.
	valuesResult := reconcileVibeCodingValues(ctx, c, namespace, installer, op, deps)
	return joinReconcileResults(result, valuesResult)
}

// vibeCodingValuesRetryInterval is how soon the values release retries a
// failed install or upgrade, e.g. over a namespace that could not be created.
const vibeCodingValuesRetryInterval = "30s"

// reconcileVibeCodingValues ships spec.vibeCoding.patches as a release of
// their own, vibe-coding-values-resources.
//
// Not inside vibe-coding-resources: the custom-values ConfigMaps go to the
// namespaces of their HelmReleases (traefik, monitoring, ...), which
// vibe-coding-gitops-infra creates itself, and its Kustomizations only start
// once vibe-coding-root -- shipped in vibe-coding-resources -- exists. A
// ConfigMap in a namespace that does not exist yet fails the whole Helm
// release, so in one release neither could ever come up.
//
// The target namespaces are created here when they do not exist yet, so the
// values are in place before vibe-coding-gitops-infra first installs the
// target: its valuesFrom is optional, and values that only count at install
// time (a Service's load balancer annotations, a PVC's storage class or size)
// would otherwise be missed for good. Create only: an existing namespace is
// never touched, and nothing is ever deleted. No owner reference, no Helm
// ownership and no managed-by label, so neither this operator nor Helm count
// it as theirs: vibe-coding-gitops-infra's own Kustomization applies the
// namespace later, server-side, and stays the only one that prunes it.
//
// Should a namespace still be missing, the release fails and helm-controller
// retries it (see gitops.FluxCDSettings.ExtrasRetryInterval).
func reconcileVibeCodingValues(ctx context.Context, c *v1alpha1.VibeCodingConfig, namespace string, installer gitops.GitOpsInstaller, op operation, deps vibeCodingValuesDeps) *ReconcileResult {
	if op == deleteOperation {
		return nil
	}

	var objects []any
	var namespaceErr error
	if c.Enabled {
		var targetNamespaces []string
		var err error
		objects, targetNamespaces, err = vibeCodingPatchObjects(ctx, deps.fetchPatch, c.Patches)
		if err != nil {
			return &ReconcileResult{Err: fmt.Errorf("build %s: %w", componentVibeCodingValues, err)}
		}
		if len(targetNamespaces) > 0 {
			// Not fatal for the release: it retries until the namespace exists.
			namespaceErr = ensureNamespaces(ctx, deps.client(), targetNamespaces)
		}
	}
	return joinReconcileResults(applyVibeCodingValues(installer, namespace, objects), errResult(namespaceErr))
}

// applyVibeCodingValues ships the patch objects, or removes the release when
// there are none: ApplyExtras does nothing for an empty list, and the release
// a previous sweep wrote would otherwise keep applying patches that were
// removed from the spec or vibeCoding being disabled.
func applyVibeCodingValues(installer gitops.GitOpsInstaller, namespace string, objects []any) *ReconcileResult {
	if len(objects) == 0 {
		if err := installer.UnInstall(componentVibeCodingValues); err != nil {
			return &ReconcileResult{Err: fmt.Errorf("failed to uninstall %s: %w", componentVibeCodingValues, err)}
		}
		return nil
	}

	artifact := gitops.GitOpsArtifact{
		Namespace:    namespace,
		ExtraObjects: objects,
		FluxCD:       &gitops.FluxCDSettings{ExtrasRetryInterval: vibeCodingValuesRetryInterval},
	}
	if err := installer.ApplyExtras(componentVibeCodingValues, artifact); err != nil {
		return &ReconcileResult{Err: fmt.Errorf("failed to apply %s: %w", componentVibeCodingValues, err)}
	}
	return nil
}

// vibeCodingNamespaceAnnotation marks a namespace this operator created ahead
// of vibe-coding-gitops-infra. Informational only: nothing reads it.
const vibeCodingNamespaceAnnotation = "mogenius.com/created-for"

// ensureNamespaces creates each namespace that does not exist yet and leaves
// every existing one exactly as it is.
func ensureNamespaces(ctx context.Context, client k8s.Interface, names []string) error {
	var errs []error
	for _, name := range names {
		_, err := client.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
		if err == nil {
			continue
		}
		if !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("check namespace %q: %w", name, err))
			continue
		}
		_, err = client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Annotations: map[string]string{vibeCodingNamespaceAnnotation: componentVibeCodingValues},
			},
		}, metav1.CreateOptions{})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			errs = append(errs, fmt.Errorf("create namespace %q: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

func errResult(err error) *ReconcileResult {
	if err == nil {
		return nil
	}
	return &ReconcileResult{Err: err}
}

// joinReconcileResults keeps both failures of a component that reconciles in
// two independent steps.
func joinReconcileResults(results ...*ReconcileResult) *ReconcileResult {
	var errs []error
	for _, result := range results {
		if result != nil && result.Err != nil {
			errs = append(errs, result.Err)
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return &ReconcileResult{Err: errors.Join(errs...)}
}

// vibeCodingPatchObjects fetches the PlatformPatch of each
// VibeCodingPatchReference and turns it into the objects that customize its
// target (see vibeCodingPatchTargetObjects), along with the target namespaces
// that need to exist for them, in order and without duplicates. A patch that
// does not exist is skipped, as for every other component's Patches.
func vibeCodingPatchObjects(
	ctx context.Context,
	fetchPatch func(ctx context.Context, name string) (*v1alpha1.PlatformPatch, error),
	refs []v1alpha1.VibeCodingPatchReference,
) ([]any, []string, error) {
	var objects []any
	var namespaces []string
	seen := map[string]bool{}
	for _, ref := range refs {
		patch, err := fetchPatch(ctx, ref.Name)
		if err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, nil, fmt.Errorf("fetch platform patch %q for vibeCoding target %q: %w", ref.Name, ref.Target, err)
		}

		targetObjects, err := vibeCodingPatchTargetObjects(ref, *patch)
		if err != nil {
			return nil, nil, err
		}
		objects = append(objects, targetObjects...)

		// Only where a custom-values ConfigMap goes: extra objects name their
		// own namespaces, and creating whatever they name would turn a typo
		// into a namespace.
		if patch.Spec.ValuesObject != nil {
			if ns := vibeCodingPatchNamespace(ref); ns != "" && !seen[ns] {
				seen[ns] = true
				namespaces = append(namespaces, ns)
			}
		}
	}
	return objects, namespaces, nil
}

// vibeCodingPatchTargetObjects is what one patch ships: a ConfigMap carrying
// its ValuesObject as "<target>-custom-values" for the target HelmRelease to
// read, plus the patch's own ExtraObjects verbatim -- there is no chart here
// for either to merge into, unlike every other component's Patches (see
// mergeHelmValues).
func vibeCodingPatchTargetObjects(ref v1alpha1.VibeCodingPatchReference, patch v1alpha1.PlatformPatch) ([]any, error) {
	var objects []any
	if patch.Spec.ValuesObject != nil {
		configMap, err := vibeCodingCustomValuesConfigMap(ref.Target, vibeCodingPatchNamespace(ref), patch.Spec.ValuesObject.Raw)
		if err != nil {
			return nil, fmt.Errorf("build custom values configmap for vibeCoding target %q: %w", ref.Target, err)
		}
		objects = append(objects, configMap)
	}

	extraObjects, err := extractPatchExtraObjects([]v1alpha1.PlatformPatch{patch})
	if err != nil {
		return nil, fmt.Errorf("extract extra objects for vibeCoding target %q: %w", ref.Target, err)
	}
	return append(objects, extraObjects...), nil
}

// vibeCodingPatchNamespace is the namespace of the target HelmRelease:
// vibe-coding-gitops-infra mostly installs a release into a namespace of its
// own name (traefik, cert-manager, ...), so the target is the default.
func vibeCodingPatchNamespace(ref v1alpha1.VibeCodingPatchReference) string {
	if ref.Namespace != "" {
		return ref.Namespace
	}
	return ref.Target
}

// vibeCodingCustomValuesConfigMap carries a patch's ValuesObject into
// vibe-coding-gitops-infra as YAML, the same shape a Helm values.yaml takes,
// since its manifests have no chart to merge a values map into directly.
//
// Its HelmReleases read "<release>-custom-values" through an optional
// valuesFrom, which only resolves in the HelmRelease's own namespace. The
// watch label makes helm-controller upgrade the release when the ConfigMap
// changes, instead of at its next interval.
func vibeCodingCustomValuesConfigMap(target, namespace string, rawValues []byte) (map[string]any, error) {
	values := map[string]any{}
	if len(rawValues) > 0 {
		if err := json.Unmarshal(rawValues, &values); err != nil {
			return nil, fmt.Errorf("parse values: %w", err)
		}
	}

	valuesYAML, err := yaml.Marshal(values)
	if err != nil {
		return nil, fmt.Errorf("marshal values: %w", err)
	}

	return map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      target + "-custom-values",
			"namespace": namespace,
			"labels": map[string]any{
				"reconcile.fluxcd.io/watch": "Enabled",
			},
		},
		"data": map[string]any{
			"values.yaml": string(valuesYAML),
		},
	}, nil
}

// vibeCodingOCIRepositoryObject sources vibe-coding-gitops-infra directly.
// Only release artifacts signed by that repository's release workflow are
// accepted; the pull secret is a prerequisite this operator does not manage
// (see docs/SETUP.md step 6 in that repository).
func (d *reconcilerModule) vibeCodingOCIRepositoryObject(namespace, version string) map[string]any {
	if !d.crdChecker.IsAvailable(utils.OCIRepositoryResource) {
		return nil
	}

	semver := version
	if semver == "" {
		semver = "*"
	}

	return map[string]any{
		"apiVersion": utils.OCIRepositoryResource.ApiVersion,
		"kind":       utils.OCIRepositoryResource.Kind,
		"metadata": map[string]any{
			"name":      componentVibeCoding,
			"namespace": namespace,
		},
		"spec": map[string]any{
			"interval": "10m",
			"url":      vibeCodingOCIRepositoryURL,
			"ref": map[string]any{
				"semver": semver,
			},
			"secretRef": map[string]any{
				"name": vibeCodingPullSecretName,
			},
			"verify": map[string]any{
				"provider": "cosign",
				"matchOIDCIdentity": []any{
					map[string]any{
						"issuer":  `^https://token\.actions\.githubusercontent\.com$`,
						"subject": `^https://github\.com/mogenius/vibe-coding-gitops-infra/\.github/workflows/release\.yaml@refs/tags/\d+\.\d+\.\d+$`,
					},
				},
			},
		},
	}
}

// vibeCodingKustomizationObject syncs cluster/default of the OCIRepository
// above, with the flux-runtime-info ConfigMap substituted into its manifests.
// It owns every app, database and generated secret of the installation:
// deletionPolicy Orphan leaves them running when it is deleted, e.g. by
// enabled:false, instead of pruning them.
func (d *reconcilerModule) vibeCodingKustomizationObject(namespace string) map[string]any {
	if !d.crdChecker.IsAvailable(utils.KustomizationResource) {
		return nil
	}

	return map[string]any{
		"apiVersion": utils.KustomizationResource.ApiVersion,
		"kind":       utils.KustomizationResource.Kind,
		"metadata": map[string]any{
			"name":      vibeCodingKustomizationName,
			"namespace": namespace,
		},
		"spec": map[string]any{
			"interval": "1m",
			"sourceRef": map[string]any{
				"kind": "OCIRepository",
				"name": componentVibeCoding,
			},
			"path":           "./cluster/default",
			"prune":          true,
			"deletionPolicy": "Orphan",
			"postBuild": map[string]any{
				"substituteFrom": []any{
					map[string]any{
						"kind": "ConfigMap",
						"name": vibeCodingRuntimeInfoConfigMapName,
					},
				},
			},
		},
	}
}

// vibeCodingRuntimeInfoConfigMap carries spec.vibeCoding.settings into the
// Kustomization's postBuild substitution above.
func vibeCodingRuntimeInfoConfigMap(namespace string, settings map[string]string) map[string]any {
	return map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      vibeCodingRuntimeInfoConfigMapName,
			"namespace": namespace,
			"labels": map[string]any{
				"toolkit.fluxcd.io/runtime": "true",
				"reconcile.fluxcd.io/watch": "Enabled",
			},
		},
		"data": settings,
	}
}
