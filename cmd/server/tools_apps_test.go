package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/appcontainers/armappcontainers"
)

// swap_image's rollout PATCH must go direct over ARM at 2024-03-01,
// not through the SDK's BeginUpdate (2022-03-01): Azure rejects
// writes at that version for apps carrying workload-profile
// configuration (WorkloadProfilePropertyNotSupportedInApiVersion) —
// which is what pata-website hit on Dec 11, 2026 swapping to
// rich-v1. These tests pin the PATCH bodies: template-only, and
// traffic-only, with no workload field anywhere (the SDK type has
// none, so the body cannot send one).
func TestTemplatePatchBody(t *testing.T) {
	template := &armappcontainers.Template{
		Containers: []*armappcontainers.Container{
			{
				Name:  to.Ptr("pata-website"),
				Image: to.Ptr("tkazsbxacr01.azurecr.io/pata-website@sha256:6e34342bdace9e47688cdb6a6951471ed4be3282ee628f0c79804a597d90b6c8"),
			},
		},
		RevisionSuffix: to.Ptr("rich-v1-m4x9k2"),
	}
	body, err := templatePatchBody(template)
	if err != nil {
		t.Fatalf("templatePatchBody: %v", err)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	s := string(raw)
	for _, want := range []string{
		"tkazsbxacr01.azurecr.io/pata-website@sha256:6e34342b",
		"rich-v1-m4x9k2",
		`"template"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("template PATCH body missing %q in:\n%s", want, s)
		}
	}
	for _, notWant := range []string{"workloadProfile", "workloadProfiles", "configuration", "ingress", "customDomains"} {
		if strings.Contains(s, notWant) {
			t.Errorf("template PATCH body must not contain %q:\n%s", notWant, s)
		}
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
