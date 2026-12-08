package store

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"time"

	moMetrics "mogenius-operator/src/metrics"
	"mogenius-operator/src/structs"

	vgo "github.com/valkey-io/valkey-go"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Read access patterns. They name the kind of access, not the request that
// caused it (that is kept in the payload as "via"), so the UI can give all
// reads of one kind the same icon and filter.
const (
	ReadPatternSecret  = "read/secret"
	ReadPatternPodLogs = "read/pod-logs"
	ReadPatternFile    = "read/file"
)

const (
	// auditLogReadPrefix keeps read entries in their own buckets
	// (audit-log-read:<namespace>:<name>:<n>) with their own counter, so
	// reads can never push mutations of the same resource out of the
	// per-resource limit. The namespace stays the second key segment and
	// the prefix still matches the "audit-log*" scans, so both list paths
	// pick the entries up without special handling.
	auditLogReadPrefix = "audit-log-read"

	// auditReadDedupePrefix holds the dedupe markers. It must not start
	// with "audit-log": the scan-based list path would try to decode the
	// markers as entries.
	auditReadDedupePrefix = "audit-read-dedupe"
)

// Audit log categories for listing: changes (everything written by
// AddToAuditLog and AddAiChatAuditLog) or read accesses.
const (
	AuditLogCategoryChanges = "changes"
	AuditLogCategoryReads   = "reads"
)

// IsValidAuditLogCategory accepts the categories and "" (both).
func IsValidAuditLogCategory(category string) bool {
	return category == "" || category == AuditLogCategoryChanges || category == AuditLogCategoryReads
}

// IsReadAuditPattern tells read access entries from changes.
func IsReadAuditPattern(pattern string) bool {
	return strings.HasPrefix(pattern, "read/")
}

// auditKeyInCategory decides by key alone, so filtering needs no entry
// loads: read entries are exactly those under auditLogReadPrefix.
func auditKeyInCategory(key string, category string) bool {
	if category == "" {
		return true
	}
	isRead := strings.HasPrefix(key, auditLogReadPrefix+":")
	return isRead == (category == AuditLogCategoryReads)
}

// AuditLogReadLimit caps read entries per resource, separately from
// AuditLogLimit. Override via MO_AUDIT_LOG_READ_LIMIT.
var AuditLogReadLimit = int64(1000)

// AuditLogReadDedupeWindow is the time in which repeated reads of the same
// target by the same user from the same source produce a single entry.
// Zero disables dedupe. Override via MO_AUDIT_LOG_READ_DEDUPE_WINDOW.
var AuditLogReadDedupeWindow = 15 * time.Minute

// ReadAccess describes who read something and through which request.
type ReadAccess struct {
	// Pattern is one of the ReadPattern* constants.
	Pattern string
	// Via is the request that delivered the content, e.g. "get/workload"
	// or "ai/tool/get_pod_logs".
	Via       string
	RequestId string
	User      structs.User
	Workspace string
}

// ReadTarget identifies what was read. It deliberately has no field that
// could carry content: entries are built from these fields only, so no
// secret value, log line or file content can end up in the audit log.
type ReadTarget struct {
	Kind       string
	ApiVersion string
	Namespace  string
	Name       string
	Container  string
	Path       string
}

// ReadAccessFromDatagram fills a ReadAccess from the request that caused
// the read.
func ReadAccessFromDatagram(pattern string, datagram structs.Datagram) ReadAccess {
	return ReadAccess{
		Pattern:   pattern,
		Via:       datagram.Pattern,
		RequestId: datagram.Id,
		User:      datagram.User,
		Workspace: datagram.Workspace,
	}
}

// SetupReadAudit applies the read audit configuration. Empty or
// non-positive values keep the defaults; a dedupe window of "0s" turns
// dedupe off.
func SetupReadAudit(readLimit int64, dedupeWindowStr string) error {
	if readLimit > 0 {
		AuditLogReadLimit = readLimit
	}
	if dedupeWindowStr != "" {
		window, err := time.ParseDuration(dedupeWindowStr)
		if err != nil {
			return fmt.Errorf("invalid audit log read dedupe window %q: %w", dedupeWindowStr, err)
		}
		if window < 0 {
			return fmt.Errorf("audit log read dedupe window must not be negative: %s", dedupeWindowStr)
		}
		AuditLogReadDedupeWindow = window
	}
	return nil
}

// SecretReadTargets returns a target for every Secret among items that is
// delivered with values (data or stringData present and not empty).
// Secrets whose values were stripped before delivery are no read access.
func SecretReadTargets(items ...*unstructured.Unstructured) []ReadTarget {
	targets := []ReadTarget{}
	for _, item := range items {
		if item == nil || item.GetKind() != "Secret" || !secretHasValues(item) {
			continue
		}
		targets = append(targets, ReadTarget{
			Kind:       item.GetKind(),
			ApiVersion: item.GetAPIVersion(),
			Namespace:  item.GetNamespace(),
			Name:       item.GetName(),
		})
	}
	return targets
}

// SecretReadTargetsFromList is SecretReadTargets for a slice of values.
func SecretReadTargetsFromList(items []unstructured.Unstructured) []ReadTarget {
	pointers := make([]*unstructured.Unstructured, len(items))
	for i := range items {
		pointers[i] = &items[i]
	}
	return SecretReadTargets(pointers...)
}

func secretHasValues(obj *unstructured.Unstructured) bool {
	for _, field := range []string{"data", "stringData"} {
		if values, found, _ := unstructured.NestedMap(obj.Object, field); found && len(values) > 0 {
			return true
		}
	}
	return false
}

// AddReadsToAuditLog writes one entry per target, skipping targets the
// same user already read from the same source within
// AuditLogReadDedupeWindow. Entries carry the target's coordinates only,
// never the content that was read. Only read/secret entries are pushed as
// real-time events. Best effort: failures are logged and counted, the read
// itself is never blocked.
func AddReadsToAuditLog(logger *slog.Logger, access ReadAccess, targets []ReadTarget) {
	if len(targets) == 0 || valkeyClient == nil {
		return
	}
	if logger == nil {
		logger = storeLogger()
	}

	fresh := dedupeReadTargets(logger, access, targets)
	for _, target := range fresh {
		entry := readAuditLogEntry(access, target)

		bucketNamespace := entry.Namespace
		bucketName := entry.Name
		if bucketNamespace == "" {
			// cluster-scoped targets get their own namespace segment so
			// they cannot collide with a namespace of the same name
			bucketNamespace = auditLogFallbackBucket
		}
		if bucketName == "" {
			bucketName = access.Pattern
		}

		entryKey, err := valkeyClient.SetObjectWithAutoincrementLimit(entry, AuditLogReadLimit, AuditLogTTL, auditLogReadPrefix, bucketNamespace, bucketName)
		if err != nil {
			moMetrics.IncAuditLogWriteFailure()
			logger.Error("failed to add read access to audit log", "pattern", access.Pattern, "error", err)
			continue
		}
		moMetrics.IncAuditLogWritten("read")
		addToAuditLogIndex(entryKey, entry.CreatedAt)
		if access.Pattern == ReadPatternSecret {
			dispatchAuditEvent(entry)
		}
	}
}

// AddReadToAuditLog is AddReadsToAuditLog for a single target.
func AddReadToAuditLog(logger *slog.Logger, access ReadAccess, target ReadTarget) {
	AddReadsToAuditLog(logger, access, []ReadTarget{target})
}

func readAuditLogEntry(access ReadAccess, target ReadTarget) AuditLogEntry {
	payload := map[string]any{"via": access.Via}
	for key, value := range map[string]string{
		"kind":       target.Kind,
		"apiVersion": target.ApiVersion,
		"namespace":  target.Namespace,
		"name":       target.Name,
		"container":  target.Container,
		"path":       target.Path,
	} {
		if value != "" {
			payload[key] = value
		}
	}
	entry := AuditLogEntry{
		RequestId:  access.RequestId,
		Pattern:    access.Pattern,
		Kind:       target.Kind,
		ApiVersion: target.ApiVersion,
		Namespace:  target.Namespace,
		Name:       target.Name,
		Success:    true,
		Payload:    payload,
		CreatedAt:  time.Now(),
		User:       access.User,
		Workspace:  access.Workspace,
	}
	// The payload holds coordinates only, but a path may still contain a
	// configured operator secret by accident; mask like every other entry.
	sanitizeAuditLogEntry(&entry)
	return entry
}

// dedupeReadTargets returns the targets that were not read by the same
// user from the same source within the dedupe window, and marks them as
// read. One round trip for all targets (lists can hold hundreds of
// Secrets). Fails open: when Valkey cannot answer, every target is
// written, a duplicate entry is better than a missing one.
func dedupeReadTargets(logger *slog.Logger, access ReadAccess, targets []ReadTarget) []ReadTarget {
	window := AuditLogReadDedupeWindow
	if window <= 0 {
		return targets
	}

	// a list can name the same target twice; one entry is enough
	unique := make([]ReadTarget, 0, len(targets))
	seen := make(map[string]struct{}, len(targets))
	keys := make([]string, 0, len(targets))
	for _, target := range targets {
		key := readDedupeKey(access, target)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		unique = append(unique, target)
		keys = append(keys, key)
	}

	client := valkeyClient.GetValkeyClient()
	if client == nil {
		return unique
	}
	ctx := valkeyClient.GetContext()
	cmds := make([]vgo.Completed, len(keys))
	for i, key := range keys {
		cmds[i] = client.B().Set().Key(key).Value("1").Nx().Px(window).Build()
	}

	fresh := make([]ReadTarget, 0, len(unique))
	deduped := 0
	for i, resp := range client.DoMulti(ctx, cmds...) {
		err := resp.Error()
		switch {
		case err == nil:
			fresh = append(fresh, unique[i])
		case vgo.IsValkeyNil(err):
			// marker exists: already audited within the window
			deduped++
		default:
			logger.Warn("audit read dedupe check failed, writing entry anyway", "pattern", access.Pattern, "error", err)
			fresh = append(fresh, unique[i])
		}
	}
	if deduped > 0 {
		moMetrics.AddAuditLogReadsDeduped(deduped)
	}
	return fresh
}

// readDedupeKey identifies "this user read this target from this source".
// The parts are hashed: names, paths and emails may contain ':' or be long.
func readDedupeKey(access ReadAccess, target ReadTarget) string {
	identity := access.User.Email
	if identity == "" && access.User.ApiKey.Id != "" {
		identity = "apikey:" + access.User.ApiKey.Id
	}
	parts := []string{
		identity,
		access.User.Source,
		access.Pattern,
		target.Kind,
		target.Namespace,
		target.Name,
		target.Container,
		target.Path,
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return auditReadDedupePrefix + ":" + hex.EncodeToString(sum[:16])
}
