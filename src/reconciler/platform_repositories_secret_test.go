package reconciler

import (
	"context"
	"testing"

	"mogenius-operator/src/crds/v1alpha1"

	"github.com/stretchr/testify/assert"
)

// The incident this pins down: the engine-extras path built the GitRepository
// without any secretRef, so a private repository failed with "authentication
// required" while its credential Secret sat unused in the same namespace. Both
// delivery paths now pass the secret name through this one builder.
func TestFluxGitRepositoryObjectBindsTheNamedSecret(t *testing.T) {
	repo := v1alpha1.GitOpsRepositoryConfig{URL: "https://github.com/acme/platform.git", Revision: "main"}

	object := fluxGitRepositoryObject("platform", repo, "flux-system", "platform-repository")

	spec := object["spec"].(map[string]any)
	assert.Equal(t, map[string]any{"name": "platform-repository"}, spec["secretRef"])
}

// A public repository needs no credential, and a secretRef naming a Secret
// that is not there fails the source outright — so no name means no reference.
func TestFluxGitRepositoryObjectWithoutASecretCarriesNoReference(t *testing.T) {
	repo := v1alpha1.GitOpsRepositoryConfig{URL: "https://github.com/acme/platform.git"}

	object := fluxGitRepositoryObject("platform", repo, "flux-system", "")

	spec := object["spec"].(map[string]any)
	_, present := spec["secretRef"]
	assert.False(t, present)
	// The default branch when the spec names none.
	assert.Equal(t, map[string]any{"branch": "main"}, spec["ref"])
}

func azureRepo() v1alpha1.GitOpsRepositoryConfig {
	return v1alpha1.GitOpsRepositoryConfig{
		Name:     "platform",
		URL:      "https://dev.azure.com/acme/platform/_git/platform",
		Provider: "azure",
	}
}

// provider: azure authenticates with source-controller's workload identity:
// the GitRepository names the provider and binds no Secret.
func TestFluxGitRepositoryObjectSelectsTheAzureProvider(t *testing.T) {
	object := fluxGitRepositoryObject("platform", azureRepo(), "flux-system", "")

	spec := object["spec"].(map[string]any)
	assert.Equal(t, "azure", spec["provider"])
	_, present := spec["secretRef"]
	assert.False(t, present)
}

// Both delivery paths take the credential from fluxRepositorySecretName, so
// both build the same source. For provider azure it decides without a cluster
// lookup (the test module has no client): a <name>-repository Secret left over
// from a bootstrap is not the credential and must not be bound.
func TestFluxRepositorySecretNameForAzureIsNone(t *testing.T) {
	d := testModule()

	assert.Empty(t, d.fluxRepositorySecretName(context.Background(), "platform", azureRepo(), "flux-system"))
}

// Without a provider the GitRepository keeps Flux's default (generic).
func TestFluxGitProvider(t *testing.T) {
	assert.Empty(t, fluxGitProvider(v1alpha1.GitOpsRepositoryConfig{URL: "https://github.com/acme/platform.git"}))
	assert.Equal(t, "azure", fluxGitProvider(azureRepo()))
	assert.Equal(t, "github", fluxGitProvider(githubAppRepo()))
}
