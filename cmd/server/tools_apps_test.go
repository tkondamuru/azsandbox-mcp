package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// swap_image's rollout PATCH must go direct over ARM at 2024-03-01,
// not through the SDK's BeginUpdate (2022-03-01): Azure rejects
// writes at that version for apps carrying workload-profile
// configuration (WorkloadProfilePropertyNotSupportedInApiVersion) —
// which is what pata-website hit on Dec 11, 2026 swapping to
// rich-v1. These tests pin the PATCH bodies: template-only, and
// traffic-only, with no workload field anywhere (the SDK type has
// none, so the body cannot send one).
func TestSwappedTemplateKeepsEverythingElse(t *testing.T) {
	// A live template as the 2024-03-01 API returns it for an app with
	// attach_storage: app container + Litestream sidecar, a Litestream
	// init container and the shared EmptyDir volume. A swap must change
	// ONLY the first container's image and the suffix. The SDK's
	// 2022-03-01 Template type has no initContainers; round-tripping
	// through it dropped the restore step (found merging attach_storage).
	raw := `{
		"revisionSuffix": "old-suffix",
		"containers": [
			{"name": "pata-website", "image": "old-image", "env": [{"name": "DATABASE_PATH", "value": "/data/app.db"}],
			 "volumeMounts": [{"volumeName": "litestream-data", "mountPath": "/data"}]},
			{"name": "litestream", "image": "litestream-image"}
		],
		"initContainers": [{"name": "litestream-restore", "image": "litestream-image"}],
		"volumes": [{"name": "litestream-data", "storageType": "EmptyDir"}],
		"scale": {"minReplicas": 0, "maxReplicas": 1}
	}`
	var template map[string]any
	if err := json.Unmarshal([]byte(raw), &template); err != nil {
		t.Fatal(err)
	}
	got, err := swappedTemplate(template, "tkazsbxacr01.azurecr.io/pata-website@sha256:6e34342b", "rich-v1-m4x9k2")
	if err != nil {
		t.Fatalf("swappedTemplate: %v", err)
	}
	b, _ := json.Marshal(templatePatchBody(got))
	s := string(b)
	for _, want := range []string{
		"tkazsbxacr01.azurecr.io/pata-website@sha256:6e34342b", `"revisionSuffix":"rich-v1-m4x9k2"`,
		`"initContainers"`, "litestream-restore", `"storageType":"EmptyDir"`, `"name":"litestream"`,
		"DATABASE_PATH", `"maxReplicas":1`, `"template"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("PATCH body missing %q in:\n%s", want, s)
		}
	}
	for _, notWant := range []string{"old-image", "old-suffix", "configuration", "ingress", "customDomains", "workloadProfile"} {
		if strings.Contains(s, notWant) {
			t.Errorf("PATCH body must not contain %q:\n%s", notWant, s)
		}
	}
	if _, err := swappedTemplate(map[string]any{}, "x", "y"); err == nil {
		t.Error("empty template must be an error")
	}
}

func TestTrafficPatchBody(t *testing.T) {
	body := trafficPatchBody("pata-website--rich-v1-abc123")
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	s := string(raw)
	for _, want := range []string{"pata-website--rich-v1-abc123", `"weight":100`, `"traffic"`} {
		if !strings.Contains(s, want) {
			t.Errorf("traffic PATCH body missing %q in:\n%s", want, s)
		}
	}
}
