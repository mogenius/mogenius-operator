//go:build e2e

package integration_test

import (
	"context"
	"fmt"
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

// TestPlatformConfigEnabledMayBeAbsent runs the CRD's vibeCoding rules on a
// real API server. Every enabled field is a bool with omitempty, so a Go
// client that sets it to false does not send it at all: the rules have to
// read an absent enabled as false instead of failing with "no such key".
func TestPlatformConfigEnabledMayBeAbsent(t *testing.T) {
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
	gvr := schema.GroupVersionResource{Group: "mogenius.com", Version: "v1alpha1", Resource: "platformconfigs"}

	flux := map[string]any{"fluxcd": map[string]any{"enabled": true}}
	cases := []struct {
		name string
		spec map[string]any
		// rejection is part of the expected error, empty for a valid object.
		rejection string
	}{
		{"vibeCoding without enabled", map[string]any{
			"vibeCoding": map[string]any{"patches": []any{map[string]any{"target": "traefik", "name": "traefik"}}},
			"traefik":    map[string]any{"enabled": true},
		}, ""},
		{"vibeCoding with a component block without enabled", map[string]any{
			"gitOps":     flux,
			"vibeCoding": map[string]any{"enabled": true},
			"traefik":    map[string]any{},
		}, ""},
		{"vibeCoding with a fluxcd block without enabled", map[string]any{
			"gitOps":     map[string]any{"fluxcd": map[string]any{}},
			"vibeCoding": map[string]any{"enabled": true},
		}, "vibeCoding requires gitOps.fluxcd.enabled"},
		{"vibeCoding with Flux", map[string]any{
			"gitOps":     flux,
			"vibeCoding": map[string]any{"enabled": true},
		}, ""},
		{"vibeCoding with an enabled component", map[string]any{
			"gitOps":     flux,
			"vibeCoding": map[string]any{"enabled": true},
			"traefik":    map[string]any{"enabled": true},
		}, "vibeCoding.enabled excludes every other platform component"},
		{"vibeCoding disabled with an enabled component", map[string]any{
			"vibeCoding": map[string]any{"enabled": false},
			"traefik":    map[string]any{"enabled": true},
		}, ""},
	}

	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			object := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "mogenius.com/v1alpha1",
				"kind":       "PlatformConfig",
				"metadata":   map[string]any{"name": fmt.Sprintf("enabled-absent-%d", i)},
				"spec":       c.spec,
			}}

			_, err := client.Resource(gvr).Create(context.Background(), object, metav1.CreateOptions{})
			if c.rejection == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, c.rejection)
			}
		})
	}
}
