package reconciler

import (
	"context"
	"testing"

	"mogenius-operator/src/crds/v1alpha1"
	"mogenius-operator/src/gitops"
	"mogenius-operator/src/utils"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8s "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
)

// artifactInstaller keeps the artifacts ApplyExtras was handed, the last one
// in artifact.
type artifactInstaller struct {
	recordingInstaller
	artifact  gitops.GitOpsArtifact
	artifacts map[string]gitops.GitOpsArtifact
}

func (a *artifactInstaller) ApplyExtras(component string, artifact gitops.GitOpsArtifact) error {
	a.artifact = artifact
	if a.artifacts == nil {
		a.artifacts = map[string]gitops.GitOpsArtifact{}
	}
	a.artifacts[component] = artifact
	return a.recordingInstaller.ApplyExtras(component, artifact)
}

// vibeCodingTestModule reports Flux's CRDs as installed, so the OCIRepository
// and Kustomization are built.
func vibeCodingTestModule() *reconcilerModule {
	d := testModule()
	d.crdChecker = &crdChecker{present: map[string]struct{}{
		utils.OCIRepositoryResource.ApiVersion + "/" + utils.OCIRepositoryResource.Kind: {},
		utils.KustomizationResource.ApiVersion + "/" + utils.KustomizationResource.Kind: {},
	}}
	return d
}

// Version is set so the test does not fetch platform-defaults.
func vibeCodingSpec(enabled bool) v1alpha1.PlatformConfigSpec {
	return v1alpha1.PlatformConfigSpec{
		GitOps: &v1alpha1.GitOpsConfig{FluxCD: &v1alpha1.FluxCDInstallConfig{Enabled: true}},
		VibeCoding: &v1alpha1.VibeCodingConfig{
			Enabled:  enabled,
			Version:  ">=1.0.0 <2.0.0",
			Settings: map[string]string{"CLUSTER_NAME": "test"},
		},
	}
}

func vibeCodingObject(t *testing.T, artifact gitops.GitOpsArtifact, kind string) map[string]any {
	t.Helper()
	for _, raw := range artifact.ExtraObjects {
		object, ok := raw.(map[string]any)
		require.True(t, ok)
		if object["kind"] == kind {
			return object
		}
	}
	t.Fatalf("no %s among the extra objects", kind)
	return nil
}

func TestVibeCodingEnabledAppliesTheSync(t *testing.T) {
	installer := &artifactInstaller{}

	result := (*reconcilerModule).reconcileVibeCoding(vibeCodingTestModule(), context.Background(), vibeCodingSpec(true), installer, updateOperation)

	assert.Nil(t, result)
	assert.Equal(t, []string{componentVibeCoding}, installer.extras)
	// No patches: a values release from an earlier sweep is removed.
	assert.Equal(t, []string{componentVibeCodingValues}, installer.uninstalled)
	assert.Len(t, installer.artifact.ExtraObjects, 3)

	source := vibeCodingObject(t, installer.artifact, "OCIRepository")
	assert.Equal(t, componentVibeCoding, source["metadata"].(map[string]any)["name"])
	assert.Equal(t, ">=1.0.0 <2.0.0", source["spec"].(map[string]any)["ref"].(map[string]any)["semver"])

	root := vibeCodingObject(t, installer.artifact, "Kustomization")
	metadata := root["metadata"].(map[string]any)
	spec := root["spec"].(map[string]any)
	// "vibe-coding" is a layer of cluster/default in the same namespace.
	assert.Equal(t, "vibe-coding-root", metadata["name"])
	assert.Equal(t, "Orphan", spec["deletionPolicy"])
	assert.Equal(t, componentVibeCoding, spec["sourceRef"].(map[string]any)["name"])
}

// enabled:false uninstalls like every other component. The root's
// deletionPolicy Orphan keeps the installation itself from being pruned.
func TestVibeCodingDisabledIsUninstalled(t *testing.T) {
	installer := &artifactInstaller{}

	result := (*reconcilerModule).reconcileVibeCoding(vibeCodingTestModule(), context.Background(), vibeCodingSpec(false), installer, updateOperation)

	assert.Nil(t, result)
	assert.Equal(t, []string{componentVibeCoding, componentVibeCodingValues}, installer.uninstalled)
	assert.Empty(t, installer.extras)
}

func TestVibeCodingDeleteOperationTouchesNothing(t *testing.T) {
	installer := &artifactInstaller{}

	result := (*reconcilerModule).reconcileVibeCoding(vibeCodingTestModule(), context.Background(), vibeCodingSpec(true), installer, deleteOperation)

	assert.Nil(t, result)
	assert.Empty(t, installer.uninstalled)
	assert.Empty(t, installer.extras)
}

func vibeCodingPatch(values string, extraObjects ...string) v1alpha1.PlatformPatch {
	patch := v1alpha1.PlatformPatch{}
	if values != "" {
		patch.Spec.ValuesObject = &apiextensionsv1.JSON{Raw: []byte(values)}
	}
	for _, object := range extraObjects {
		patch.Spec.ExtraObjects = append(patch.Spec.ExtraObjects, runtime.RawExtension{Raw: []byte(object)})
	}
	return patch
}

// vibe-coding-gitops-infra's HelmReleases read <release>-custom-values through
// valuesFrom, which only resolves in the HelmRelease's own namespace; the
// watch label has helm-controller upgrade the release when it changes. In the
// Flux namespace without the label, as before, it was never read.
func TestVibeCodingCustomValuesGoToTheTargetNamespace(t *testing.T) {
	objects, err := vibeCodingPatchTargetObjects(
		v1alpha1.VibeCodingPatchReference{Target: "kube-prometheus-stack", Name: "kps", Namespace: "monitoring"},
		vibeCodingPatch(`{"grafana":{"enabled":false}}`),
	)

	require.NoError(t, err)
	require.Len(t, objects, 1)
	configMap := objects[0].(map[string]any)
	metadata := configMap["metadata"].(map[string]any)
	assert.Equal(t, "ConfigMap", configMap["kind"])
	assert.Equal(t, "kube-prometheus-stack-custom-values", metadata["name"])
	assert.Equal(t, "monitoring", metadata["namespace"])
	assert.Equal(t, map[string]any{"reconcile.fluxcd.io/watch": "Enabled"}, metadata["labels"])
	assert.Equal(t, map[string]any{"values.yaml": "grafana:\n  enabled: false\n"}, configMap["data"])
}

// Most releases live in a namespace of their own name.
func TestVibeCodingCustomValuesNamespaceDefaultsToTheTarget(t *testing.T) {
	objects, err := vibeCodingPatchTargetObjects(
		v1alpha1.VibeCodingPatchReference{Target: "traefik", Name: "traefik-public"},
		vibeCodingPatch(`{"service":{"type":"LoadBalancer"}}`),
	)

	require.NoError(t, err)
	require.Len(t, objects, 1)
	assert.Equal(t, "traefik", objects[0].(map[string]any)["metadata"].(map[string]any)["namespace"])
}

// A patch without values ships no ConfigMap, only its extra objects as-is.
func TestVibeCodingPatchShipsItsExtraObjects(t *testing.T) {
	objects, err := vibeCodingPatchTargetObjects(
		v1alpha1.VibeCodingPatchReference{Target: "traefik", Name: "traefik-extra"},
		vibeCodingPatch("", `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"extra","namespace":"traefik"}}`),
	)

	require.NoError(t, err)
	require.Len(t, objects, 1)
	assert.Equal(t, "Secret", objects[0].(map[string]any)["kind"])
}

// The patch objects ship in a release of their own: their namespaces are
// created by vibe-coding-gitops-infra only after vibe-coding-resources has
// delivered vibe-coding-root, so in that release they would block it for good.
func TestVibeCodingValuesShipInTheirOwnRelease(t *testing.T) {
	installer := &artifactInstaller{}
	objects := []any{map[string]any{"kind": "ConfigMap"}}

	result := applyVibeCodingValues(installer, "flux-system", objects)

	assert.Nil(t, result)
	assert.Equal(t, []string{componentVibeCodingValues}, installer.extras)
	assert.Empty(t, installer.uninstalled)
	artifact := installer.artifacts[componentVibeCodingValues]
	assert.Equal(t, "flux-system", artifact.Namespace)
	assert.Equal(t, objects, artifact.ExtraObjects)
	// No chart: ApplyExtras ships only the moac release.
	assert.Empty(t, artifact.HelmChart.Chart)
}

// Removing the last patch removes the release, which ApplyExtras alone would
// leave in place for an empty list.
func TestVibeCodingValuesWithoutPatchesAreUninstalled(t *testing.T) {
	installer := &artifactInstaller{}

	result := applyVibeCodingValues(installer, "flux-system", nil)

	assert.Nil(t, result)
	assert.Equal(t, []string{componentVibeCodingValues}, installer.uninstalled)
	assert.Empty(t, installer.extras)
}

// fakeVibeCodingDeps serves PlatformPatches from a map and namespaces from a
// fake clientset.
func fakeVibeCodingDeps(client *fake.Clientset, patches map[string]v1alpha1.PlatformPatch) vibeCodingValuesDeps {
	return vibeCodingValuesDeps{
		fetchPatch: func(_ context.Context, name string) (*v1alpha1.PlatformPatch, error) {
			patch, ok := patches[name]
			if !ok {
				return nil, apierrors.NewNotFound(schema.GroupResource{Group: "mogenius.com", Resource: "platformpatches"}, name)
			}
			return &patch, nil
		},
		client: func() k8s.Interface { return client },
	}
}

func vibeCodingSpecWithPatches() v1alpha1.PlatformConfigSpec {
	spec := vibeCodingSpec(true)
	spec.VibeCoding.Patches = []v1alpha1.VibeCodingPatchReference{
		{Target: "traefik", Name: "traefik-internal"},
		{Target: "kube-prometheus-stack", Name: "kps", Namespace: "monitoring"},
		{Target: "external-dns", Name: "missing"},
	}
	return spec
}

func vibeCodingPatches() map[string]v1alpha1.PlatformPatch {
	return map[string]v1alpha1.PlatformPatch{
		"traefik-internal": vibeCodingPatch(`{"service":{"annotations":{"service.beta.kubernetes.io/azure-load-balancer-internal":"true"}}}`),
		"kps": vibeCodingPatch(`{"grafana":{"enabled":false}}`,
			`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"alertmanager-extra","namespace":"monitoring"}}`),
	}
}

func customValuesConfigMaps(objects []any) []string {
	var names []string
	for _, raw := range objects {
		object := raw.(map[string]any)
		if object["kind"] != "ConfigMap" {
			continue
		}
		metadata := object["metadata"].(map[string]any)
		names = append(names, metadata["namespace"].(string)+"/"+metadata["name"].(string))
	}
	return names
}

// The patch objects ship in vibe-coding-values-resources and nowhere else:
// inside vibe-coding-resources, a ConfigMap in a namespace that does not exist
// yet would fail the release that brings vibe-coding-root, the very thing
// that creates the namespace.
func TestVibeCodingPatchesShipApartFromTheSync(t *testing.T) {
	installer := &artifactInstaller{}
	client := fake.NewClientset()

	result := vibeCodingTestModule().reconcileVibeCodingWith(context.Background(), vibeCodingSpecWithPatches(), installer, updateOperation,
		fakeVibeCodingDeps(client, vibeCodingPatches()))

	assert.Nil(t, result)
	assert.Equal(t, []string{componentVibeCoding, componentVibeCodingValues}, installer.extras)
	assert.Empty(t, installer.uninstalled)

	sync := installer.artifacts[componentVibeCoding]
	assert.Len(t, sync.ExtraObjects, 3, "only OCIRepository, Kustomization and flux-runtime-info")
	assert.Equal(t, []string{"flux-system/flux-runtime-info"}, customValuesConfigMaps(sync.ExtraObjects))

	values := installer.artifacts[componentVibeCodingValues]
	assert.Equal(t, "flux-system", values.Namespace)
	assert.Equal(t, []string{"traefik/traefik-custom-values", "monitoring/kube-prometheus-stack-custom-values"},
		customValuesConfigMaps(values.ExtraObjects))
	assert.Len(t, values.ExtraObjects, 3, "two ConfigMaps and the patch's Secret; the missing patch is skipped")
	require.NotNil(t, values.FluxCD)
	assert.Equal(t, vibeCodingValuesRetryInterval, values.FluxCD.ExtrasRetryInterval)
}

// The target namespaces are created ahead of vibe-coding-gitops-infra, so the
// values are there when it first installs the target: a missing optional
// valuesFrom installs without them, and install-time values (a Service's load
// balancer type) would be lost.
func TestVibeCodingPatchesCreateMissingTargetNamespaces(t *testing.T) {
	client := fake.NewClientset()

	result := vibeCodingTestModule().reconcileVibeCodingWith(context.Background(), vibeCodingSpecWithPatches(), &artifactInstaller{}, updateOperation,
		fakeVibeCodingDeps(client, vibeCodingPatches()))

	assert.Nil(t, result)
	namespaces, err := client.CoreV1().Namespaces().List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	var names []string
	for _, ns := range namespaces.Items {
		names = append(names, ns.Name)
		// Not marked as the operator's: vibe-coding-gitops-infra adopts it.
		assert.Empty(t, ns.Labels)
		assert.Empty(t, ns.OwnerReferences)
		assert.Equal(t, componentVibeCodingValues, ns.Annotations[vibeCodingNamespaceAnnotation])
	}
	// external-dns's patch does not exist, so nothing goes there.
	assert.ElementsMatch(t, []string{"traefik", "monitoring"}, names)
}

// An existing namespace is never written to.
func TestEnsureNamespacesLeavesExistingOnesAlone(t *testing.T) {
	existing := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   "traefik",
		Labels: map[string]string{"kustomize.toolkit.fluxcd.io/name": "infra"},
	}}
	client := fake.NewClientset(existing)

	require.NoError(t, ensureNamespaces(context.Background(), client, []string{"traefik"}))

	for _, action := range client.Actions() {
		assert.Equal(t, "get", action.GetVerb(), "only read the existing namespace")
	}
	ns, err := client.CoreV1().Namespaces().Get(context.Background(), "traefik", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, existing.Labels, ns.Labels)
	assert.Empty(t, ns.Annotations)
}

// Disabled: no patches are read and no namespace is created, and both
// releases go.
func TestVibeCodingDisabledCreatesNoNamespaces(t *testing.T) {
	installer := &artifactInstaller{}
	client := fake.NewClientset()
	spec := vibeCodingSpecWithPatches()
	spec.VibeCoding.Enabled = false

	result := vibeCodingTestModule().reconcileVibeCodingWith(context.Background(), spec, installer, updateOperation,
		fakeVibeCodingDeps(client, vibeCodingPatches()))

	assert.Nil(t, result)
	assert.Equal(t, []string{componentVibeCoding, componentVibeCodingValues}, installer.uninstalled)
	assert.Empty(t, client.Actions())
}
