package ai

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"mogenius-operator/src/store"
	"mogenius-operator/src/valkeyclient"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/valkey-io/valkey-go"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// Function variables to avoid cyclic imports - set these from cmd package
var (
	K8sUpdateUnstructuredResource       func(apiVersion, plural string, namespaced bool, yamlData string) (*unstructured.Unstructured, error)
	K8sDeleteUnstructuredResource       func(apiVersion, plural, namespace, resourceName string) error
	K8sCreateUnstructuredResource       func(apiVersion, plural string, namespaced bool, yamlData string) (*unstructured.Unstructured, error)
	K8sGetUnstructuredResourceFromStore func(apiVersion, kind, namespace, resourceName string) (*unstructured.Unstructured, error)
	K8sGetPodLogs                       func(namespace, podName, container string, tailLines int64, previous bool) (string, error)
)

var kubernetesToolDefinitions = map[string]func(map[string]any, *ToolContext, valkeyclient.ValkeyClient, *slog.Logger) string{
	"get_kubernetes_resources":   getKubernetesResourcesTool,
	"list_kubernetes_resources":  listKubernetesResourcesTool,
	"check_kubernetes_resource":  checkKubernetesResourceTool,
	"update_kubernetes_resource": updateKubernetesResourceTool,
	"delete_kubernetes_resource": deleteKubernetesResourceTool,
	"create_kubernetes_resource": createKubernetesResourceTool,
	"get_pod_logs":               getPodLogsTool,
	"get_pod_events":             getPodEventsTool,
}

// Summaries are ~30 tokens each; a bigger page is far cheaper than the extra
// turns a truncated cluster-wide list forces (every turn re-reads the whole
// conversation).
const maxListResults = 150

// ResourceSummary is a compact representation of a resource for listing
type ResourceSummary struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
	Kind      string `json:"kind"`
	Status    string `json:"status,omitempty"`
	Age       string `json:"age,omitempty"`
}

// ageString renders a creation timestamp as a compact kubectl-style age
// ("45d", "3h", "12m") — a fraction of the tokens of a full timestamp.
func ageString(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := time.Since(t)
	switch {
	case d >= 24*time.Hour:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	case d >= time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
}

func listKubernetesResourcesTool(args map[string]any, tc *ToolContext, valkeyClient valkeyclient.ValkeyClient, logger *slog.Logger) string {

	kind, ok := args["kind"].(string)
	if !ok || kind == "" {
		return "Error: 'kind' is required and must be a string"
	}
	apiVersion, ok := args["apiVersion"].(string)
	if !ok || apiVersion == "" {
		return "Error: 'apiVersion' is required and must be a string"
	}
	namespace, _ := args["namespace"].(string)

	if namespace != "" && !tc.IsNamespaceAllowed(namespace) && !tc.hasOwnershipRestrictions() {
		return fmt.Sprintf("Error: access to namespace %q is not allowed", namespace)
	}

	logger.Info("Listing Kubernetes resources", "apiVersion", apiVersion, "kind", kind, "namespace", namespace)
	resources := store.GetResourceByKindAndNamespace(valkeyClient, apiVersion, kind, namespace, logger)

	if tc.hasRestrictions() {
		filtered := resources[:0]
		for _, res := range resources {
			meta := mergeAnnotationsAndLabels(res.GetAnnotations(), res.GetLabels())
			if tc.IsResourceAllowed(res.GetNamespace(), meta) {
				filtered = append(filtered, res)
			}
		}
		resources = filtered
	}

	// Hide resources that already have an open proposal — a whole-scope run
	// must not re-inspect or re-report what the user has not decided on yet.
	excludedCount := 0
	if tc != nil && len(tc.ExcludeResources) > 0 {
		filtered := resources[:0]
		for _, res := range resources {
			if tc.IsResourceExcluded(res.GetAPIVersion(), res.GetKind(), res.GetNamespace(), res.GetName()) {
				excludedCount++
				continue
			}
			filtered = append(filtered, res)
		}
		resources = filtered
	}

	totalCount := len(resources)
	if totalCount == 0 {
		if excludedCount > 0 {
			return fmt.Sprintf("No %s resources without an open proposal (%d already have one under review)", kind, excludedCount)
		}
		return fmt.Sprintf("No %s resources found", kind)
	}

	// Limit results to prevent token overflow
	truncated := false
	if len(resources) > maxListResults {
		resources = resources[:maxListResults]
		truncated = true
	}

	// Create compact summaries
	summaries := make([]ResourceSummary, len(resources))
	for i, res := range resources {
		summary := ResourceSummary{
			Name:      res.GetName(),
			Namespace: res.GetNamespace(),
			Kind:      res.GetKind(),
			Age:       ageString(res.GetCreationTimestamp().Time),
			Status:    "Unknown",
		}

		if status, found, _ := unstructured.NestedString(res.Object, "status", "phase"); found {
			summary.Status = status
		} else if conditions, found, _ := unstructured.NestedSlice(res.Object, "status", "conditions"); found && len(conditions) > 0 {
			if cond, ok := conditions[0].(map[string]any); ok {
				if condType, ok := cond["type"].(string); ok {
					if condStatus, ok := cond["status"].(string); ok {
						summary.Status = fmt.Sprintf("%s=%s", condType, condStatus)
					}
				}
			}
		}
		summaries[i] = summary
	}

	result := map[string]any{
		"kind":      kind,
		"count":     totalCount,
		"resources": summaries,
	}

	if excludedCount > 0 {
		result["hiddenWithOpenProposal"] = excludedCount
	}

	if truncated {
		result["truncated"] = true
		result["message"] = fmt.Sprintf("Showing %d of %d resources. Use get_kubernetes_resources with a specific name for full details.", maxListResults, totalCount)
	}

	resourceBytes, err := json.Marshal(result)
	if err != nil {
		return fmt.Sprintf("Error marshaling resources: %v", err)
	}
	logger.Info("Tool result", "resultCount", len(summaries), "totalCount", totalCount, "truncated", truncated, "hiddenWithOpenProposal", excludedCount)
	return string(resourceBytes)
}

func checkKubernetesResourceTool(args map[string]any, tc *ToolContext, valkeyClient valkeyclient.ValkeyClient, logger *slog.Logger) string {

	kind, ok := args["kind"].(string)
	if !ok || kind == "" {
		return "Error: 'kind' is required and must be a string"
	}
	apiVersion, ok := args["apiVersion"].(string)
	if !ok || apiVersion == "" {
		return "Error: 'apiVersion' is required and must be a string"
	}
	name, _ := args["name"].(string)
	namespace, _ := args["namespace"].(string)

	if !tc.IsNamespaceAllowed(namespace) && !tc.hasOwnershipRestrictions() {
		return fmt.Sprintf("Error: access to namespace %q is not allowed", namespace)
	}

	logger.Info("Checking Kubernetes resource", "apiVersion", apiVersion, "kind", kind, "namespace", namespace, "name", name)
	res, err := store.GetResource(valkeyClient, apiVersion, kind, namespace, name, logger)

	if err != nil {
		// A missing key surfaces as a valkey nil error — tell the model the
		// resource does not exist instead of returning a retryable-looking error.
		if valkey.IsValkeyNil(err) {
			return fmt.Sprintf("Resource %s/%s %q not found in namespace %q — it does not exist, do not retry", apiVersion, kind, name, namespace)
		}
		logger.Error("Error checking resource", "error", err)
		return fmt.Sprintf("Error checking resource: %v", err)
	}
	if res == nil {
		return fmt.Sprintf("Resource %s/%s %q not found in namespace %q", apiVersion, kind, name, namespace)
	}

	meta := mergeAnnotationsAndLabels(res.GetAnnotations(), res.GetLabels())
	if !tc.IsResourceAllowed(res.GetNamespace(), meta) {
		return fmt.Sprintf("Error: access to resource %q in namespace %q is not allowed", res.GetName(), namespace)
	}

	status := "Unknown"
	if s, found, _ := unstructured.NestedString(res.Object, "status", "phase"); found {
		status = s
	} else if conditions, found, _ := unstructured.NestedSlice(res.Object, "status", "conditions"); found && len(conditions) > 0 {
		if cond, ok := conditions[0].(map[string]any); ok {
			if condType, ok := cond["type"].(string); ok {
				if condStatus, ok := cond["status"].(string); ok {
					status = condType + "=" + condStatus
				}
			}
		}
	}

	result := fmt.Sprintf("%s/%s ns=%s status=%s created=%s", res.GetKind(), res.GetName(), res.GetNamespace(), status, res.GetCreationTimestamp().Format("2006-01-02T15:04:05Z"))
	logger.Info("Tool result", "resultLength", len(result))
	return result
}

// summaryResourceText renders the token-sparing detail level of a resource:
// identity, ownership, condensed status and the few spec fields that matter
// for triage — roughly a third of the tokens of the full manifest.
func summaryResourceText(res *unstructured.Unstructured) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s/%s ns=%s age=%s", res.GetKind(), res.GetName(), res.GetNamespace(), ageString(res.GetCreationTimestamp().Time))
	if labels := res.GetLabels(); len(labels) > 0 {
		fmt.Fprintf(&sb, "\nlabels: %s", flatKV(labels))
	}
	if owners := res.GetOwnerReferences(); len(owners) > 0 {
		parts := make([]string, len(owners))
		for i, owner := range owners {
			parts[i] = owner.Kind + "/" + owner.Name
		}
		fmt.Fprintf(&sb, "\nownedBy: %s", strings.Join(parts, ", "))
	}
	if replicas, found, _ := unstructured.NestedInt64(res.Object, "spec", "replicas"); found {
		fmt.Fprintf(&sb, "\nspec.replicas: %d", replicas)
	}
	if schedule, found, _ := unstructured.NestedString(res.Object, "spec", "schedule"); found {
		fmt.Fprintf(&sb, "\nspec.schedule: %s", schedule)
	}
	if suspend, found, _ := unstructured.NestedBool(res.Object, "spec", "suspend"); found && suspend {
		sb.WriteString("\nspec.suspend: true")
	}
	if nodeName, found, _ := unstructured.NestedString(res.Object, "spec", "nodeName"); found && nodeName != "" {
		fmt.Fprintf(&sb, "\nspec.nodeName: %s", nodeName)
	}
	if images := containerImages(res); len(images) > 0 {
		fmt.Fprintf(&sb, "\nimages: %s", strings.Join(images, ", "))
	}
	if phase, found, _ := unstructured.NestedString(res.Object, "status", "phase"); found {
		fmt.Fprintf(&sb, "\nstatus.phase: %s", phase)
	}
	for _, key := range []string{"readyReplicas", "availableReplicas", "succeeded", "failed", "active"} {
		if v, found, _ := unstructured.NestedInt64(res.Object, "status", key); found {
			fmt.Fprintf(&sb, "\nstatus.%s: %d", key, v)
		}
	}
	if conditions, found, _ := unstructured.NestedSlice(res.Object, "status", "conditions"); found {
		parts := make([]string, 0, len(conditions))
		for _, c := range conditions {
			if cm, ok := c.(map[string]any); ok {
				condType, _ := cm["type"].(string)
				condStatus, _ := cm["status"].(string)
				if condType != "" {
					parts = append(parts, condType+"="+condStatus)
				}
			}
		}
		if len(parts) > 0 {
			fmt.Fprintf(&sb, "\nconditions: %s", strings.Join(parts, ", "))
		}
	}
	return sb.String()
}

// containerImages collects container images from the usual spec locations
// (Pod, workload templates, CronJob job templates).
func containerImages(res *unstructured.Unstructured) []string {
	paths := [][]string{
		{"spec", "containers"},
		{"spec", "template", "spec", "containers"},
		{"spec", "jobTemplate", "spec", "template", "spec", "containers"},
	}
	images := []string{}
	for _, path := range paths {
		containers, found, _ := unstructured.NestedSlice(res.Object, path...)
		if !found {
			continue
		}
		for _, c := range containers {
			if cm, ok := c.(map[string]any); ok {
				if image, ok := cm["image"].(string); ok && image != "" {
					images = append(images, image)
				}
			}
		}
	}
	return images
}

func getKubernetesResourcesTool(args map[string]any, tc *ToolContext, valkeyClient valkeyclient.ValkeyClient, logger *slog.Logger) string {

	kind, ok := args["kind"].(string)
	if !ok || kind == "" {
		return "Error: 'kind' is required and must be a string"
	}
	apiVersion, ok := args["apiVersion"].(string)
	if !ok || apiVersion == "" {
		return "Error: 'apiVersion' is required and must be a string"
	}
	name, _ := args["name"].(string)
	namespace, _ := args["namespace"].(string)

	// Early reject if namespace is definitely not allowed (no GitOps ownership fallback needed)
	if !tc.IsNamespaceAllowed(namespace) && !tc.hasOwnershipRestrictions() {
		return fmt.Sprintf("Error: access to namespace %q is not allowed", namespace)
	}

	if tc.IsResourceExcluded(apiVersion, kind, namespace, name) {
		return fmt.Sprintf("%s/%s in namespace %q already has an open proposal awaiting a user decision — do not analyze or report it again.", kind, name, namespace)
	}

	logger.Info("Retrieving Kubernetes resources", "apiVersion", apiVersion, "kind", kind, "namespace", namespace, "name", name)
	resources, err := store.GetResource(valkeyClient, apiVersion, kind, namespace, name, logger)

	if err != nil {
		if valkey.IsValkeyNil(err) {
			return fmt.Sprintf("Resource %s/%s %q not found in namespace %q — it does not exist, do not retry", apiVersion, kind, name, namespace)
		}
		logger.Error("Error retrieving resources", "error", err)
		return fmt.Sprintf("Error retrieving resources: %v", err)
	}
	if resources == nil {
		logger.Warn("No resources found", "apiVersion", apiVersion, "kind", kind, "namespace", namespace, "name", name)
		return "No resources found matching the criteria"
	}

	// Check resource-level ownership (namespace + helm release + ArgoCD app)
	meta := mergeAnnotationsAndLabels(resources.GetAnnotations(), resources.GetLabels())
	if !tc.IsResourceAllowed(resources.GetNamespace(), meta) {
		return fmt.Sprintf("Error: access to resource %q in namespace %q is not allowed", resources.GetName(), namespace)
	}

	if detail, _ := args["detail"].(string); detail == "summary" {
		result := summaryResourceText(resources)
		logger.Info("Tool result", "detail", "summary", "resultLength", len(result))
		return result
	}

	fullJSON, _ := json.Marshal(resources.Object)
	result := compactResourceText(resources)
	auditAiToolRead(tc, logger, "get_kubernetes_resources", store.ReadPatternSecret, store.SecretReadTargets(resources))
	savedPercent := "n/a"
	if len(fullJSON) > 0 {
		savedPercent = fmt.Sprintf("%.0f%%", (1-float64(len(result))/float64(len(fullJSON)))*100)
	}
	logger.Info("Tool result", "compactLength", len(result), "fullJSONLength", len(fullJSON), "savedPercent", savedPercent)
	return result
}

func updateKubernetesResourceTool(args map[string]any, tc *ToolContext, valkeyClient valkeyclient.ValkeyClient, logger *slog.Logger) string {
	if !tc.IsEditor() && !tc.IsAdmin() {
		return "Error: only users with editor or admin roles can update resources"
	}

	yamlData, ok := args["yamlData"].(string)
	if !ok {
		return "Error: yamlData is required"
	}
	apiVersion, _ := args["apiVersion"].(string)
	plural, _ := args["plural"].(string)
	namespaced, _ := args["namespaced"].(bool)

	// Parse YAML to get resource metadata
	var updatedObj *unstructured.Unstructured
	err := yaml.Unmarshal([]byte(yamlData), &updatedObj)
	if err != nil {
		logger.Error("Failed to unmarshal YAML data", "error", err)
		return fmt.Sprintf("Error: failed to unmarshal YAML data: %v", err)
	}

	meta := mergeAnnotationsAndLabels(updatedObj.GetAnnotations(), updatedObj.GetLabels())
	if !tc.IsResourceAllowed(updatedObj.GetNamespace(), meta) {
		return fmt.Sprintf("Error: access to resource %q in namespace %q is not allowed", updatedObj.GetName(), updatedObj.GetNamespace())
	}

	// Get old object for comparison
	oldObj, _ := K8sGetUnstructuredResourceFromStore(apiVersion, updatedObj.GetKind(), updatedObj.GetNamespace(), updatedObj.GetName())

	logger.Info("Updating Kubernetes resource", "apiVersion", apiVersion, "kind", updatedObj.GetKind(), "namespace", updatedObj.GetNamespace(), "name", updatedObj.GetName())

	// Perform the update
	updatedRes, err := K8sUpdateUnstructuredResource(apiVersion, plural, namespaced, yamlData)
	newObj := updatedRes
	if newObj == nil {
		// Failed update: audit the intended target state from the request.
		newObj = updatedObj
	}
	auditAiToolMutation(tc, logger, "update_kubernetes_resource", args, nil, err, oldObj, newObj)
	if err != nil {
		logger.Error("Failed to update resource", "error", err)
		return fmt.Sprintf("Error updating resource: %v", err)
	}

	// Log the change
	if oldObj != nil {
		logger.Info("Resource updated", "old", oldObj.GetResourceVersion(), "new", updatedRes.GetResourceVersion())
	}

	result := fmt.Sprintf("Updated %s/%s in ns=%s", updatedRes.GetKind(), updatedRes.GetName(), updatedRes.GetNamespace())
	if rv := updatedRes.GetResourceVersion(); rv != "" {
		result += fmt.Sprintf(" (rv=%s)", rv)
	}
	return result
}

func deleteKubernetesResourceTool(args map[string]any, tc *ToolContext, valkeyClient valkeyclient.ValkeyClient, logger *slog.Logger) string {
	if !tc.IsEditor() && !tc.IsAdmin() {
		return "Error: only users with editor or admin roles can delete resources"
	}

	apiVersion, _ := args["apiVersion"].(string)
	plural, _ := args["plural"].(string)
	namespace, _ := args["namespace"].(string)
	name, _ := args["name"].(string)

	if name == "" {
		return "Error: name is required for delete operation"
	}

	if !tc.IsNamespaceAllowed(namespace) && !tc.hasOwnershipRestrictions() {
		return fmt.Sprintf("Error: access to namespace %q is not allowed", namespace)
	}

	logger.Info("Deleting Kubernetes resource", "apiVersion", apiVersion, "plural", plural, "namespace", namespace, "name", name)

	err := K8sDeleteUnstructuredResource(apiVersion, plural, namespace, name)
	auditAiToolMutation(tc, logger, "delete_kubernetes_resource", args, nil, err, nil, nil)
	if err != nil {
		logger.Error("Failed to delete resource", "error", err)
		return fmt.Sprintf("Error deleting resource: %v", err)
	}

	return fmt.Sprintf("Resource '%s' deleted successfully", name)
}

func createKubernetesResourceTool(args map[string]any, tc *ToolContext, valkeyClient valkeyclient.ValkeyClient, logger *slog.Logger) string {
	if !tc.IsEditor() && !tc.IsAdmin() {
		return "Error: only users with editor or admin roles can create resources"
	}

	yamlData, ok := args["yamlData"].(string)
	if !ok {
		return "Error: yamlData is required"
	}
	apiVersion, _ := args["apiVersion"].(string)
	plural, _ := args["plural"].(string)
	namespaced, _ := args["namespaced"].(bool)

	// Parse YAML to get resource metadata for logging
	var obj *unstructured.Unstructured
	err := yaml.Unmarshal([]byte(yamlData), &obj)
	if err != nil {
		logger.Error("Failed to unmarshal YAML data", "error", err)
		return fmt.Sprintf("Error: failed to unmarshal YAML data: %v", err)
	}

	if !tc.IsNamespaceAllowed(obj.GetNamespace()) && !tc.hasOwnershipRestrictions() {
		return fmt.Sprintf("Error: access to namespace %q is not allowed", obj.GetNamespace())
	}

	logger.Info("Creating Kubernetes resource", "apiVersion", apiVersion, "kind", obj.GetKind(), "namespace", obj.GetNamespace(), "name", obj.GetName())

	// Perform the create
	createdRes, err := K8sCreateUnstructuredResource(apiVersion, plural, namespaced, yamlData)
	newObj := createdRes
	if newObj == nil {
		// Failed create: audit the requested manifest.
		newObj = obj
	}
	auditAiToolMutation(tc, logger, "create_kubernetes_resource", args, nil, err, nil, newObj)
	if err != nil {
		logger.Error("Failed to create resource", "error", err)
		return fmt.Sprintf("Error creating resource: %v", err)
	}

	result := fmt.Sprintf("Created %s/%s in ns=%s", createdRes.GetKind(), createdRes.GetName(), createdRes.GetNamespace())
	if rv := createdRes.GetResourceVersion(); rv != "" {
		result += fmt.Sprintf(" (rv=%s)", rv)
	}
	return result
}

const defaultMaxChars = 5000
const hardMaxChars = 30000

func getMaxChars(args map[string]any) int {
	if mc, ok := args["maxChars"].(float64); ok && mc > 0 {
		limit := int(mc)
		if limit > hardMaxChars {
			return hardMaxChars
		}
		return limit
	}
	return defaultMaxChars
}

func getPodLogsTool(args map[string]any, tc *ToolContext, valkeyClient valkeyclient.ValkeyClient, logger *slog.Logger) string {
	namespace, _ := args["namespace"].(string)
	podName, _ := args["podName"].(string)

	if namespace == "" || podName == "" {
		return "Error: namespace and podName are required"
	}

	if !tc.IsNamespaceAllowed(namespace) && !tc.hasOwnershipRestrictions() {
		return fmt.Sprintf("Error: access to namespace %q is not allowed", namespace)
	}

	container, _ := args["container"].(string)
	maxChars := getMaxChars(args)

	tailLines := int64(100)
	if tl, ok := args["tailLines"].(float64); ok && tl > 0 {
		tailLines = int64(tl)
	}

	previous := false
	if p, ok := args["previous"].(bool); ok {
		previous = p
	}

	logger.Info("Getting pod logs", "namespace", namespace, "podName", podName, "container", container, "tailLines", tailLines, "previous", previous, "maxChars", maxChars)

	// Adaptive fetch: reduce tailLines until output fits within char limit
	var logs string
	var err error
	for attempt := range 3 {
		logs, err = K8sGetPodLogs(namespace, podName, container, tailLines, previous)
		if err != nil {
			logger.Error("Error getting pod logs", "error", err)
			return fmt.Sprintf("Error getting pod logs: %v", err)
		}
		if len(logs) <= maxChars {
			break
		}
		logger.Info("Log output too large, reducing tailLines", "chars", len(logs), "tailLines", tailLines, "attempt", attempt+1)
		tailLines = max(tailLines/2, 10)
	}

	if len(logs) == 0 {
		return "No logs found for the specified pod/container."
	}
	auditAiToolRead(tc, logger, "get_pod_logs", store.ReadPatternPodLogs, []store.ReadTarget{{
		Kind:       "Pod",
		ApiVersion: "v1",
		Namespace:  namespace,
		Name:       podName,
		Container:  container,
	}})

	// Final safety truncation if still too large after retries
	if len(logs) > maxChars {
		logs = logs[len(logs)-maxChars:]
		logs = fmt.Sprintf("[...truncated to last %d characters, use a smaller tailLines or maxChars value for full lines...]\n", maxChars) + logs
	}

	return logs
}

func getPodEventsTool(args map[string]any, tc *ToolContext, valkeyClient valkeyclient.ValkeyClient, logger *slog.Logger) string {
	namespace, _ := args["namespace"].(string)
	podName, _ := args["podName"].(string)

	if namespace == "" || podName == "" {
		return "Error: namespace and podName are required"
	}

	if !tc.IsNamespaceAllowed(namespace) && !tc.hasOwnershipRestrictions() {
		return fmt.Sprintf("Error: access to namespace %q is not allowed", namespace)
	}

	maxChars := getMaxChars(args)

	logger.Info("Getting pod events", "namespace", namespace, "podName", podName, "maxChars", maxChars)

	data, err := store.GetNewestResourcesByNamePrefix("v1", "Event", namespace, podName, 50)
	if err != nil {
		logger.Error("Error getting pod events", "error", err)
		return fmt.Sprintf("Error getting pod events: %v", err)
	}

	if len(data) == 0 {
		return "No events found for the specified pod."
	}

	var events []v1.Event
	for _, item := range data {
		event := v1.Event{}
		if err := json.Unmarshal([]byte(item), &event); err != nil {
			logger.Error("Unable to unmarshal event", "error", err)
			continue
		}
		events = append(events, event)
	}

	// Sort ascending by timestamp (newest last)
	sort.Slice(events, func(i, j int) bool {
		return events[i].CreationTimestamp.Time.Before(events[j].CreationTimestamp.Time)
	})

	// Adaptive: build result from newest events backwards until char limit is reached
	lines := make([]string, len(events))
	for i, event := range events {
		ts := event.CreationTimestamp.Format("2006-01-02 15:04:05")
		lines[i] = fmt.Sprintf("[%s] [%s] %s", ts, event.Reason, event.Message)
	}

	// Take events from the end (newest) until we exceed the limit
	var result string
	totalEvents := len(lines)
	includedCount := 0
	for _, line := range slices.Backward(lines) {
		candidate := line + "\n" + result
		if len(candidate) > maxChars && includedCount > 0 {
			break
		}
		result = candidate
		includedCount++
	}

	if includedCount < totalEvents {
		result = fmt.Sprintf("[...showing %d of %d events, oldest events omitted to fit maxChars=%d...]\n", includedCount, totalEvents, maxChars) + result
	}

	logger.Info("Pod events result", "eventCount", includedCount, "totalEvents", totalEvents)
	return result
}
