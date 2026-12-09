package gitops

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func moacArtifact() GitOpsArtifact {
	return GitOpsArtifact{
		Namespace: "flux-system",
		HelmChart: HelmChartReference{Name: "flux-operator"},
		ExtraObjects: []any{
			map[string]any{"kind": "GitRepository"},
			map[string]any{"kind": "Kustomization"},
		},
	}
}

func dependsOn(release *unstructured.Unstructured) []any {
	value, found, err := unstructured.NestedSlice(release.Object, "spec", "dependsOn")
	if err != nil || !found {
		return nil
	}
	return value
}

// The incident this pins down: the engine's extras release carried a dependsOn
// on a HelmRelease named after the engine — which never exists, because the
// engine's chart goes in through the Helm SDK. The release then sat in
// "Fulfilling prerequisites" forever, with the repository sync objects inside
// it, so Flux ran and synced nothing.
func TestEngineExtrasCarryNoDependency(t *testing.T) {
	release := buildFluxMoacHelmRelease("flux-operator", moacArtifact(), "flux-system", false)

	assert.Nil(t, dependsOn(release), "there is no flux-operator HelmRelease to depend on")
}

// A component's extras still wait for the component itself: those really are
// delivered as a HelmRelease, and the extras belong after it.
func TestComponentExtrasDependOnTheComponent(t *testing.T) {
	release := buildFluxMoacHelmRelease("traefik", moacArtifact(), "flux-system", true)

	deps := dependsOn(release)
	assert.Len(t, deps, 1)
	assert.Equal(t, "traefik", deps[0].(map[string]any)["name"])
}

// A component without a chart (vibeCoding) has no release name to derive the
// extras release from; "-resources" alone is rejected by Helm.
func TestChartlessExtrasAreNamedAfterTheComponent(t *testing.T) {
	artifact := moacArtifact()
	artifact.HelmChart = HelmChartReference{}

	release := buildFluxMoacHelmRelease("vibe-coding", artifact, "flux-system", false)

	releaseName, _, _ := unstructured.NestedString(release.Object, "spec", "releaseName")
	assert.Equal(t, "vibe-coding-resources", releaseName)
}

func TestExtrasReleaseIsNamedAfterTheChart(t *testing.T) {
	release := buildFluxMoacHelmRelease("flux-operator", moacArtifact(), "flux-system", false)

	releaseName, _, _ := unstructured.NestedString(release.Object, "spec", "releaseName")
	assert.Equal(t, "flux-operator-resources", releaseName)
}

// Extras that wait for something outside the release (vibeCoding's values for
// namespaces it does not own) retry quickly and without limit, also on a
// helm-controller older than RetryOnFailure, which prunes the strategy and
// would otherwise stall after the first failure.
func TestExtrasRetryUntilInstalled(t *testing.T) {
	artifact := moacArtifact()
	artifact.FluxCD = &FluxCDSettings{ExtrasRetryInterval: "30s"}

	release := buildFluxMoacHelmRelease("vibe-coding-values", artifact, "flux-system", false)

	for _, action := range []string{"install", "upgrade"} {
		strategy, _, _ := unstructured.NestedMap(release.Object, "spec", action, "strategy")
		assert.Equal(t, map[string]any{"name": "RetryOnFailure", "retryInterval": "30s"}, strategy, action)
		retries, _, _ := unstructured.NestedInt64(release.Object, "spec", action, "remediation", "retries")
		assert.Equal(t, int64(-1), retries, action)
	}
}

// Every other extras release keeps the default retry interval and no
// remediation.
func TestExtrasKeepTheDefaultRetries(t *testing.T) {
	release := buildFluxMoacHelmRelease("traefik", moacArtifact(), "flux-system", true)

	_, found, _ := unstructured.NestedFieldNoCopy(release.Object, "spec", "install", "strategy", "retryInterval")
	assert.False(t, found)
	_, found, _ = unstructured.NestedFieldNoCopy(release.Object, "spec", "install", "remediation")
	assert.False(t, found)
}
