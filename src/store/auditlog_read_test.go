package store

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"mogenius-operator/src/structs"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// newReadAuditTestStore runs the read audit against an in-memory server
// with known limits and dedupe window, restoring the globals afterwards.
func newReadAuditTestStore(t *testing.T, dedupeWindow time.Duration) *miniredis.Miniredis {
	t.Helper()
	mr := newIndexTestStore(t)
	auditLogIndexEnsured.Store(false)

	prevLimit, prevReadLimit, prevWindow, prevLogger := AuditLogLimit, AuditLogReadLimit, AuditLogReadDedupeWindow, auditLogger
	AuditLogReadDedupeWindow = dedupeWindow
	auditLogger = slog.New(slog.NewTextHandler(io.Discard, nil))
	t.Cleanup(func() {
		AuditLogLimit, AuditLogReadLimit, AuditLogReadDedupeWindow, auditLogger = prevLimit, prevReadLimit, prevWindow, prevLogger
		auditLogIndexEnsured.Store(false)
	})
	return mr
}

// captureAuditEvents swaps in a queue so a test can see which entries are
// handed to the real-time dispatcher.
func captureAuditEvents(t *testing.T) chan AuditLogEntry {
	t.Helper()
	queue := make(chan AuditLogEntry, 64)
	prev := auditEventQueue
	auditEventQueue = queue
	t.Cleanup(func() { auditEventQueue = prev })
	return queue
}

func drainAuditEvents(queue chan AuditLogEntry) []AuditLogEntry {
	events := []AuditLogEntry{}
	for {
		select {
		case entry := <-queue:
			events = append(events, entry)
		default:
			return events
		}
	}
}

func testSecret(namespace, name string, data map[string]any) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]any{"namespace": namespace, "name": name},
	}}
	if data != nil {
		obj.Object["data"] = data
	}
	return obj
}

func testReadAccess(pattern, email, source string) ReadAccess {
	return ReadAccess{
		Pattern:   pattern,
		Via:       "get/workload",
		RequestId: "req-1",
		User:      structs.User{Email: email, Source: source},
		Workspace: "ws-prod",
	}
}

func listAllAuditEntries(t *testing.T) []AuditLogEntry {
	t.Helper()
	entries, _, err := ListAuditLog(10000, 0, nil, true, "", "")
	require.NoError(t, err)
	return entries
}

func entriesWithPattern(entries []AuditLogEntry, pattern string) []AuditLogEntry {
	matching := []AuditLogEntry{}
	for _, entry := range entries {
		if entry.Pattern == pattern {
			matching = append(matching, entry)
		}
	}
	return matching
}

func TestSecretReadTargetsOnlyForSecretsWithValues(t *testing.T) {
	withData := testSecret("prod", "db", map[string]any{"fixture-key": "Zml4dHVyZQ=="})
	withStringData := testSecret("prod", "api", nil)
	withStringData.Object["stringData"] = map[string]any{"token": "plain"}
	stripped := testSecret("prod", "stripped", nil)
	emptyData := testSecret("prod", "empty", map[string]any{})
	configMap := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"namespace": "prod", "name": "cfg"},
		"data":       map[string]any{"key": "value"},
	}}

	targets := SecretReadTargets(withData, withStringData, stripped, emptyData, configMap, nil)

	require.Len(t, targets, 2)
	assert.Equal(t, ReadTarget{Kind: "Secret", ApiVersion: "v1", Namespace: "prod", Name: "db"}, targets[0])
	assert.Equal(t, "api", targets[1].Name)
}

func TestAddReadToAuditLogStoresCoordinatesOnly(t *testing.T) {
	newReadAuditTestStore(t, 0)

	// a fixture value no secret scanner mistakes for a credential
	secret := testSecret("prod", "db", map[string]any{"fixture-key": "Zml4dHVyZS12YWx1ZQ=="})
	AddReadsToAuditLog(nil, testReadAccess(ReadPatternSecret, "a@b.c", "ui"), SecretReadTargets(secret))

	entries := listAllAuditEntries(t)
	require.Len(t, entries, 1)
	entry := entries[0]
	assert.Equal(t, ReadPatternSecret, entry.Pattern)
	assert.Equal(t, "Secret", entry.Kind)
	assert.Equal(t, "prod", entry.Namespace)
	assert.Equal(t, "db", entry.Name)
	assert.Equal(t, "a@b.c", entry.User.Email)
	assert.Equal(t, "ui", entry.User.Source)
	assert.Equal(t, "ws-prod", entry.Workspace)
	assert.True(t, entry.Success)
	assert.Nil(t, entry.Result)
	assert.Empty(t, entry.Diff)
	assert.Equal(t, map[string]any{"via": "get/workload", "kind": "Secret", "apiVersion": "v1", "namespace": "prod", "name": "db"}, entry.Payload)

	raw, err := json.Marshal(entry)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "Zml4dHVyZS12YWx1ZQ==", "the value must not be stored")
	assert.NotContains(t, string(raw), "fixture-key", "not even the key names are stored")
}

func TestAddReadToAuditLogPodLogsAndFileTargets(t *testing.T) {
	newReadAuditTestStore(t, 0)

	AddReadToAuditLog(nil, testReadAccess(ReadPatternPodLogs, "a@b.c", "ui"), ReadTarget{Kind: "Pod", ApiVersion: "v1", Namespace: "prod", Name: "web-0", Container: "app"})
	AddReadToAuditLog(nil, testReadAccess(ReadPatternFile, "a@b.c", "ui"), ReadTarget{Kind: "Pod", ApiVersion: "v1", Namespace: "prod", Name: "web-0", Container: "app", Path: "/etc/app/config.yaml"})

	entries := listAllAuditEntries(t)
	logs := entriesWithPattern(entries, ReadPatternPodLogs)
	files := entriesWithPattern(entries, ReadPatternFile)
	require.Len(t, logs, 1)
	require.Len(t, files, 1)
	assert.Equal(t, "app", logs[0].Payload.(map[string]any)["container"])
	assert.Equal(t, "/etc/app/config.yaml", files[0].Payload.(map[string]any)["path"])
}

func TestAddReadToAuditLogDedupe(t *testing.T) {
	newReadAuditTestStore(t, 15*time.Minute)

	podLogs := func(container string) ReadTarget {
		return ReadTarget{Kind: "Pod", ApiVersion: "v1", Namespace: "prod", Name: "web-0", Container: container}
	}
	secretTarget := ReadTarget{Kind: "Secret", ApiVersion: "v1", Namespace: "prod", Name: "db"}

	// same user, source and target: one entry
	for range 5 {
		AddReadToAuditLog(nil, testReadAccess(ReadPatternSecret, "a@b.c", "ui"), secretTarget)
	}
	// another source of the same user is a separate access
	AddReadToAuditLog(nil, testReadAccess(ReadPatternSecret, "a@b.c", "ai-agent"), secretTarget)
	// another user
	AddReadToAuditLog(nil, testReadAccess(ReadPatternSecret, "d@e.f", "ui"), secretTarget)
	// the same Secret twice in one list
	AddReadsToAuditLog(nil, testReadAccess(ReadPatternSecret, "g@h.i", "ui"), []ReadTarget{secretTarget, secretTarget})
	// containers of one pod are separate targets
	AddReadToAuditLog(nil, testReadAccess(ReadPatternPodLogs, "a@b.c", "ui"), podLogs("app"))
	AddReadToAuditLog(nil, testReadAccess(ReadPatternPodLogs, "a@b.c", "ui"), podLogs("app"))
	AddReadToAuditLog(nil, testReadAccess(ReadPatternPodLogs, "a@b.c", "ui"), podLogs("sidecar"))

	entries := listAllAuditEntries(t)
	assert.Len(t, entriesWithPattern(entries, ReadPatternSecret), 4)
	assert.Len(t, entriesWithPattern(entries, ReadPatternPodLogs), 2)
}

func TestAddReadToAuditLogDedupeExpires(t *testing.T) {
	mr := newReadAuditTestStore(t, time.Minute)

	target := ReadTarget{Kind: "Secret", ApiVersion: "v1", Namespace: "prod", Name: "db"}
	AddReadToAuditLog(nil, testReadAccess(ReadPatternSecret, "a@b.c", "ui"), target)
	AddReadToAuditLog(nil, testReadAccess(ReadPatternSecret, "a@b.c", "ui"), target)
	mr.FastForward(2 * time.Minute)
	AddReadToAuditLog(nil, testReadAccess(ReadPatternSecret, "a@b.c", "ui"), target)

	assert.Len(t, entriesWithPattern(listAllAuditEntries(t), ReadPatternSecret), 2)
}

func TestAddReadToAuditLogDoesNotEvictChanges(t *testing.T) {
	newReadAuditTestStore(t, 0)
	AuditLogLimit = 100
	AuditLogReadLimit = 50

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	_, err := AddToAuditLog(structs.Datagram{
		Id:        "req-update",
		Pattern:   "update/workload",
		Payload:   map[string]any{"namespace": "prod", "name": "db"},
		CreatedAt: time.Now().Add(-time.Minute),
	}, logger, "ok", nil, nil, nil)
	require.NoError(t, err)

	target := ReadTarget{Kind: "Secret", ApiVersion: "v1", Namespace: "prod", Name: "db"}
	for i := range 200 {
		AddReadToAuditLog(nil, testReadAccess(ReadPatternSecret, fmt.Sprintf("user-%d@b.c", i), "ui"), target)
	}

	entries, _, err := ListAuditLog(10000, 0, []string{"prod"}, false, "ws-prod", "")
	require.NoError(t, err)
	assert.Len(t, entriesWithPattern(entries, "update/workload"), 1, "the change must survive 200 reads of the same resource")
	assert.Len(t, entriesWithPattern(entries, ReadPatternSecret), 50, "reads are capped by their own limit")
}

func TestAddReadToAuditLogPushesOnlySecretReads(t *testing.T) {
	newReadAuditTestStore(t, 0)
	events := captureAuditEvents(t)

	AddReadToAuditLog(nil, testReadAccess(ReadPatternSecret, "a@b.c", "ui"), ReadTarget{Kind: "Secret", Namespace: "prod", Name: "db"})
	AddReadToAuditLog(nil, testReadAccess(ReadPatternPodLogs, "a@b.c", "ui"), ReadTarget{Kind: "Pod", Namespace: "prod", Name: "web-0", Container: "app"})
	AddReadToAuditLog(nil, testReadAccess(ReadPatternFile, "a@b.c", "ui"), ReadTarget{Kind: "Pod", Namespace: "prod", Name: "web-0", Path: "/tmp/x"})

	pushed := drainAuditEvents(events)
	require.Len(t, pushed, 1)
	assert.Equal(t, ReadPatternSecret, pushed[0].Pattern)
}

func TestReadEntriesAppearInScanFallbackWithoutDedupeMarkers(t *testing.T) {
	newReadAuditTestStore(t, 15*time.Minute)

	AddReadToAuditLog(nil, testReadAccess(ReadPatternSecret, "a@b.c", "ui"), ReadTarget{Kind: "Secret", Namespace: "prod", Name: "db"})
	AddReadToAuditLog(nil, testReadAccess(ReadPatternSecret, "a@b.c", "ui"), ReadTarget{Kind: "Secret", Namespace: "staging", Name: "db"})

	entries, total, err := listAuditLogScan(100, 0, []string{"prod"}, false, "ws-prod", "", "")
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	require.Len(t, entries, 1)
	assert.Equal(t, "prod", entries[0].Namespace)

	all, _, err := listAuditLogScan(100, 0, nil, true, "", "", "")
	require.NoError(t, err)
	assert.Len(t, all, 2)
}

func TestSetupReadAudit(t *testing.T) {
	prevLimit, prevWindow := AuditLogReadLimit, AuditLogReadDedupeWindow
	t.Cleanup(func() { AuditLogReadLimit, AuditLogReadDedupeWindow = prevLimit, prevWindow })

	require.NoError(t, SetupReadAudit(42, "5m"))
	assert.Equal(t, int64(42), AuditLogReadLimit)
	assert.Equal(t, 5*time.Minute, AuditLogReadDedupeWindow)

	require.NoError(t, SetupReadAudit(0, "0s"))
	assert.Equal(t, int64(42), AuditLogReadLimit, "non-positive limit keeps the current value")
	assert.Equal(t, time.Duration(0), AuditLogReadDedupeWindow)

	assert.Error(t, SetupReadAudit(0, "soon"))
	assert.Error(t, SetupReadAudit(0, "-1m"))
}

func TestListAuditLogByCategory(t *testing.T) {
	newReadAuditTestStore(t, 0)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for i, name := range []string{"db", "api"} {
		_, err := AddToAuditLog(structs.Datagram{
			Id:        "req-" + name,
			Pattern:   "update/workload",
			Payload:   map[string]any{"namespace": "prod", "name": name},
			CreatedAt: time.Now().Add(-time.Duration(i+1) * time.Minute),
		}, logger, "ok", nil, nil, nil)
		require.NoError(t, err)
	}
	AddAiChatAuditLog(logger, "ai/chat", map[string]any{"question": "hi"}, nil, "", structs.User{Email: "a@b.c"}, "ws-prod")
	AddReadToAuditLog(nil, testReadAccess(ReadPatternSecret, "a@b.c", "ui"), ReadTarget{Kind: "Secret", Namespace: "prod", Name: "db"})
	AddReadToAuditLog(nil, testReadAccess(ReadPatternPodLogs, "a@b.c", "ui"), ReadTarget{Kind: "Pod", Namespace: "prod", Name: "web-0", Container: "app"})
	AddReadToAuditLog(nil, testReadAccess(ReadPatternSecret, "a@b.c", "ui"), ReadTarget{Kind: "Secret", Namespace: "staging", Name: "db"})

	countReads := func(entries []AuditLogEntry) int {
		reads := 0
		for _, entry := range entries {
			if IsReadAuditPattern(entry.Pattern) {
				reads++
			}
		}
		return reads
	}

	tests := []struct {
		name        string
		clusterWide bool
		namespaces  []string
		search      string
		category    string
		wantTotal   int
		wantReads   int
	}{
		{name: "cluster-wide all", clusterWide: true, wantTotal: 6, wantReads: 3},
		{name: "cluster-wide changes", clusterWide: true, category: AuditLogCategoryChanges, wantTotal: 3, wantReads: 0},
		{name: "cluster-wide reads", clusterWide: true, category: AuditLogCategoryReads, wantTotal: 3, wantReads: 3},
		{name: "workspace changes", namespaces: []string{"prod"}, category: AuditLogCategoryChanges, wantTotal: 3, wantReads: 0},
		{name: "workspace reads", namespaces: []string{"prod"}, category: AuditLogCategoryReads, wantTotal: 2, wantReads: 2},
		{name: "reads with search", clusterWide: true, search: "web-0", category: AuditLogCategoryReads, wantTotal: 1, wantReads: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workspace := ""
			if !tt.clusterWide {
				workspace = "ws-prod"
			}

			entries, total, err := ListAuditLogByCategory(100, 0, tt.namespaces, tt.clusterWide, workspace, tt.search, tt.category)
			require.NoError(t, err)
			assert.Equal(t, tt.wantTotal, total)
			assert.Len(t, entries, tt.wantTotal)
			assert.Equal(t, tt.wantReads, countReads(entries))

			// the scan fallback must agree with the index
			scanEntries, scanTotal, err := listAuditLogScan(100, 0, tt.namespaces, tt.clusterWide, workspace, tt.search, tt.category)
			require.NoError(t, err)
			assert.Equal(t, tt.wantTotal, scanTotal)
			assert.Equal(t, tt.wantReads, countReads(scanEntries))
		})
	}

	_, _, err := ListAuditLogByCategory(100, 0, nil, true, "", "", "everything")
	assert.Error(t, err)
}
