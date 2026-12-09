//go:build e2e

package integration_test

import (
	"context"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

var platformConfigGVR = schema.GroupVersionResource{Group: "mogenius.com", Version: "v1alpha1", Resource: "platformconfigs"}

// TestPlatformConfigRepositoryProviderValidation runs the CRD's CEL rules on
// a real API server: provider authenticates without a Secret, so it excludes
// externalSecret and githubApp; any other value than azure is rejected.
func TestPlatformConfigRepositoryProviderValidation(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join(filepath.Dir(file), "..", "..", "src", "crds", "yaml")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = env.Stop() })

	client, err := dynamic.NewForConfig(cfg)
	require.NoError(t, err)

	cases := []struct {
		name string
		repo map[string]any
		// rejection is part of the expected error, empty for a valid object.
		rejection string
	}{
		{"azure alone", map[string]any{"provider": "azure"}, ""},
		{"azure with externalSecret", map[string]any{"provider": "azure", "externalSecret": map[string]any{"path": "git"}},
			"provider cannot be combined with externalSecret or githubApp"},
		{"azure with githubApp", map[string]any{"provider": "azure", "githubApp": map[string]any{
			"appId": 1, "installationId": 2, "privateKey": map[string]any{"secret": map[string]any{"name": "key"}},
		}}, "provider cannot be combined with externalSecret or githubApp"},
		{"unknown provider", map[string]any{"provider": "gitlab"}, "Unsupported value"},
	}

	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo := map[string]any{"name": "platform", "url": "https://dev.azure.com/acme/platform/_git/platform"}
			for k, v := range c.repo {
				repo[k] = v
			}
			object := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "mogenius.com/v1alpha1",
				"kind":       "PlatformConfig",
				"metadata":   map[string]any{"name": "validation-" + string(rune('a'+i))},
				"spec": map[string]any{
					"gitOps": map[string]any{
						"fluxcd":       map[string]any{"enabled": true},
						"repositories": []any{repo},
					},
					"vibeCoding": map[string]any{
						"enabled": true,
						"patches": []any{map[string]any{"target": "kube-prometheus-stack", "name": "kps", "namespace": "monitoring"}},
					},
				},
			}}

			_, err := client.Resource(platformConfigGVR).Create(context.Background(), object, metav1.CreateOptions{})
			if c.rejection == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, c.rejection)
			}
		})
	}
}
