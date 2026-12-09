package reconciler

import (
	"context"
	"encoding/json"
	"fmt"
	"mogenius-operator/src/crds/v1alpha1"
	"mogenius-operator/src/gitops"
	"mogenius-operator/src/utils"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

func (d *reconcilerModule) reconcileFluxCD(ctx context.Context, spec v1alpha1.PlatformConfigSpec, installer gitops.GitOpsInstaller, detection gitOpsDetection) *ReconcileResult {
	// Not declared: leave whatever is installed alone (see reconcileComponent).
	// Unreachable through reconcilePlatformConfig, which only dispatches here
	// for an engine the spec enables — but a nil spec.GitOps would panic.
	if spec.GitOps == nil || spec.GitOps.FluxCD == nil {
		return nil
	}
	cfg := spec.GitOps.FluxCD
	return d.reconcileGitOpsEngine(ctx, spec, installer, detection, engineSpec{
		engine: gitOpsEngineFlux,
		component: componentSpec{
			enabled:          cfg.Enabled,
			chart:            cfg.Chart,
			patches:          cfg.Patches,
			name:             componentFluxCD,
			defaultChart:     "flux-operator",
			defaultRepo:      "oci://ghcr.io/controlplaneio-fluxcd/charts/flux-operator",
			defaultName:      "flux-operator",
			defaultNamespace: fluxcdDefaultNamespace,
		},
		// The FluxInstance is what actually deploys the Flux controllers; the
		// flux-operator chart alone installs none. It therefore cannot ship as
		// an extra object, because those travel through a HelmRelease that
		// needs the very helm-controller this resource brings up.
		bootstrapObjects: func(namespace string) []engineBootstrapObject {
			return []engineBootstrapObject{
				{resource: utils.FluxInstanceResource, object: fluxInstanceObject(namespace, spec)},
			}
		},
		extraObjects: func(ctx context.Context) ([]any, error) {
			namespace := helmNamespace(cfg.Chart, fluxcdDefaultNamespace)
			extraObjects := []any{}

			for _, repo := range spec.GitOps.Repositories {
				// Application repositories are declared for the mogenius
				// platform, not for this operator: no sync objects.
				if !repo.IsPlatformRepository() {
					continue
				}
				name := repo.Name
				if name == "" {
					name = repositorySecretName(repo.URL)
				}

				if repo.ExternalSecret != nil {
					if repo.ExternalSecret.Vault == "" {
						if spec.ExternalSecretsOperator != nil && len(spec.ExternalSecretsOperator.Vaults) > 0 {
							repo.ExternalSecret.Vault = spec.ExternalSecretsOperator.Vaults[0].Name
						} else {
							return nil, fmt.Errorf("repository %q: provide externalSecret.vault or define a vault in spec.externalSecretsOperator", repo.URL)
						}
					}
					repoSecretKey := "token"
					if repo.ExternalSecret.Key != "" {
						repoSecretKey = repo.ExternalSecret.Key
					}
					if d.crdChecker.IsAvailable(utils.ExternalSecretResource) {
						extraObjects = append(extraObjects, externalSecretResource(name, namespace, *repo.ExternalSecret, nil,
							map[string]string{
								"username": fluxReadUsername(repo),
								"password": fmt.Sprintf("{{ .%s }}", repoSecretKey),
							},
						))
					}
				}

				// The same credential decision the user-managed path makes: a
				// private repository is unreadable without it, and the Secret
				// sits right next to the source. This path shipped without it
				// once -- the engine ran, cloned nothing, and the only symptom
				// was "authentication required" on the GitRepository.
				extraObjects = append(extraObjects,
					fluxGitRepositoryObject(name, repo, namespace, d.fluxRepositorySecretName(ctx, name, repo, namespace)),
					fluxKustomizationObject(name, repo, namespace),
				)

				// Absent enabled means enabled, as for the platform's own reading.
				if repo.Write != nil &&
					(repo.Write.Enabled == nil || *repo.Write.Enabled) &&
					repo.Write.SecretRef != nil &&
					repo.Write.SecretRef.ExternalSecret != nil {

					operatorNamespace := d.config.Get("MO_OWN_NAMESPACE")
					extraObjects = append(extraObjects, externalSecretResource(gitOpsWriteExternalSecretName(name), operatorNamespace, *repo.Write.SecretRef.ExternalSecret, nil, nil))
				}
			}

			return extraObjects, nil
		},
		extraValues: func(ctx context.Context) (map[string]any, error) {
			if d.crdChecker.IsAvailable(utils.ServiceMonitorResource) {
				return map[string]any{
					"serviceMonitor": map[string]any{
						"create": true,
					},
				}, nil
			}
			return nil, nil
		},
	})
}

func fluxInstanceObject(namespace string, platformSpec v1alpha1.PlatformConfigSpec) map[string]any {
	spec := map[string]any{
		"distribution": map[string]any{
			"version":  "2.x",
			"registry": "ghcr.io/fluxcd",
		},
		"components": []any{
			"source-controller",
			"kustomize-controller",
			"helm-controller",
			"notification-controller",
		},
	}

	var instance *v1alpha1.FluxInstanceConfig
	if platformSpec.GitOps != nil && platformSpec.GitOps.FluxCD != nil {
		instance = platformSpec.GitOps.FluxCD.Instance
	}
	if instance != nil {
		if cluster := jsonObject(instance.Cluster); cluster != nil {
			spec["cluster"] = cluster
		}
		if kustomize := jsonObject(instance.Kustomize); kustomize != nil {
			spec["kustomize"] = kustomize
		}
	}

	if platformSpec.VibeCoding != nil && platformSpec.VibeCoding.Enabled {
		kustomize, _ := spec["kustomize"].(map[string]any)
		if kustomize == nil {
			kustomize = map[string]any{}
			spec["kustomize"] = kustomize
		}
		patches, _ := kustomize["patches"].([]any)
		kustomize["patches"] = append(patches,
			// An undefined ${VAR} fails the build instead of becoming "" (also
			// in the app Kustomizations vibeCoding's own repository owns).
			map[string]any{
				"patch": `- op: add
  path: /spec/template/spec/containers/0/args/-
  value: --feature-gates=StrictPostBuildSubstitutions=true`,
				"target": map[string]any{
					"kind": "Deployment",
					"name": "kustomize-controller",
				},
			},
		)
	}

	return map[string]any{
		"apiVersion": "fluxcd.controlplane.io/v1",
		"kind":       "FluxInstance",
		"metadata": map[string]any{
			"name":      "flux",
			"namespace": namespace,
		},
		"spec": spec,
	}
}

// jsonObject decodes a free-form CRD field. The CRD schema only admits
// objects, so nil means the field is unset.
func jsonObject(raw *apiextensionsv1.JSON) map[string]any {
	if raw == nil {
		return nil
	}
	var object map[string]any
	if err := json.Unmarshal(raw.Raw, &object); err != nil {
		return nil
	}
	return object
}

func fluxKustomizationObject(name string, repo v1alpha1.GitOpsRepositoryConfig, namespace string) map[string]any {
	path := repo.Path
	if path == "" {
		path = "./"
	}
	return map[string]any{
		"apiVersion": "kustomize.toolkit.fluxcd.io/v1",
		"kind":       "Kustomization",
		"metadata": map[string]any{
			"name":      name,
			"namespace": namespace,
		},
		"spec": map[string]any{
			"interval": "1m",
			"sourceRef": map[string]any{
				"kind": "GitRepository",
				"name": name,
			},
			"path":  path,
			"prune": true,
		},
	}
}

// fluxGitRepositoryObject builds the source. secretName is the credential the
// source binds with, empty for none -- the caller decides, because deciding
// takes a cluster lookup (fluxRepositorySecretName) and this stays a pure
// builder.
func fluxGitRepositoryObject(name string, repo v1alpha1.GitOpsRepositoryConfig, namespace string, secretName string) map[string]any {
	revision := repo.Revision
	if revision == "" {
		revision = "main"
	}
	spec := map[string]any{
		"interval": "1m",
		"url":      repo.URL,
		"ref": map[string]any{
			"branch": revision,
		},
	}
	if secretName != "" {
		spec["secretRef"] = map[string]any{"name": secretName}
	}
	if provider := fluxGitProvider(repo); provider != "" {
		spec["provider"] = provider
	}
	return map[string]any{
		"apiVersion": "source.toolkit.fluxcd.io/v1",
		"kind":       "GitRepository",
		"metadata": map[string]any{
			"name":      name,
			"namespace": namespace,
		},
		"spec": spec,
	}
}

// fluxGitProvider is the GitRepository's spec.provider, empty for Flux's
// default (generic, authenticated by secretRef): github for a GitHub App,
// otherwise whatever the entry declares, e.g. azure for Azure DevOps with
// workload identity. The CRD makes the two mutually exclusive.
func fluxGitProvider(repo v1alpha1.GitOpsRepositoryConfig) string {
	if repo.GitHubApp != nil {
		return "github"
	}
	return repo.Provider
}

// fluxReadUsername is the username of a repository's Flux read credential: git
// by Flux's convention, except on Bitbucket, which takes an access token only
// under x-token-auth.
func fluxReadUsername(repo v1alpha1.GitOpsRepositoryConfig) string {
	provider := ""
	if repo.Write != nil {
		provider = repo.Write.Provider
	}
	if gitops.IsBitbucket(provider, repo.URL) {
		return gitops.BitbucketReadUsername
	}
	return "git"
}
