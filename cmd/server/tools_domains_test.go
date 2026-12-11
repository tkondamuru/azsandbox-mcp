package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/appcontainers/armappcontainers"
)

// The 2024-03-01 listCustomHostNameAnalysis response is FLAT
// (x-ms-client-flatten): fields at the top level, not under
// "properties". This test pins that shape, because unmarshalling it
// into the SDK's 2022-03-01 type silently yields nil Properties —
// which the tool read as "not verified" with no detail (Dec 10,
// 2026, pata.kondulabs.app).
func TestMapHostnameAnalysisFlatResponse(t *testing.T) {
	raw := `{
		"hostName": "pata.kondulabs.app",
		"isHostnameAlreadyVerified": false,
		"customDomainVerificationTest": "Passed",
		"hasConflictOnManagedEnvironment": false,
		"cNameRecords": ["pata-website.thankfulrock-f7b995a0.eastus.azurecontainerapps.io"],
		"txtRecords": ["579F53DE3916B4A750D758D6486A16DB375695A94A442F63C27B79DC27F18001"],
		"aRecords": ["134.33.237.62"]
	}`
	var flat hostnameAnalysisResult
	if err := json.Unmarshal([]byte(raw), &flat); err != nil {
		t.Fatalf("unmarshal flat response: %v", err)
	}
	props := mapHostnameAnalysis(flat)
	if props == nil {
		t.Fatal("mapHostnameAnalysis returned nil")
	}
	if strVal(props.HostName) != "pata.kondulabs.app" {
		t.Errorf("HostName = %q", strVal(props.HostName))
	}
	if props.CustomDomainVerificationTest == nil || string(*props.CustomDomainVerificationTest) != "Passed" {
		t.Errorf("CustomDomainVerificationTest = %v, want Passed", props.CustomDomainVerificationTest)
	}
	if got := strSlice(props.CNameRecords); len(got) != 1 || got[0] != "pata-website.thankfulrock-f7b995a0.eastus.azurecontainerapps.io" {
		t.Errorf("CNameRecords = %v", got)
	}
	if got := strSlice(props.TxtRecords); len(got) != 1 || !strings.HasPrefix(got[0], "579F53DE") {
		t.Errorf("TxtRecords = %v", got)
	}
	if got := strSlice(props.ARecords); len(got) != 1 || got[0] != "134.33.237.62" {
		t.Errorf("ARecords = %v", got)
	}
	// And the old shape must NOT parse into anything useful: the SDK
	// type nests everything under "properties", which the flat
	// response does not have.
	var nested struct {
		Properties *struct {
			CustomDomainVerificationTest string `json:"customDomainVerificationTest"`
		} `json:"properties"`
	}
	if err := json.Unmarshal([]byte(raw), &nested); err != nil {
		t.Fatalf("unmarshal nested probe: %v", err)
	}
	if nested.Properties != nil {
		t.Errorf("flat response unexpectedly has a properties object: %+v", nested.Properties)
	}
}

func TestAnalysisDetailShowsWhatAzureSees(t *testing.T) {
	props := mapHostnameAnalysis(hostnameAnalysisResult{
		HostName:                     "pata.kondulabs.app",
		CustomDomainVerificationTest: "Failed",
		CustomDomainVerificationFailureInfo: &struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}{Code: "DnsVerificationFailed", Message: "TXT record not found"},
		CNameRecords: []string{"pata-website.thankfulrock-f7b995a0.eastus.azurecontainerapps.io"},
		TxtRecords:   []string{"579F53DE3916B4A750D758D6486A16DB375695A94A442F63C27B79DC27F18001"},
	})
	detail := analysisDetail(props)
	for _, want := range []string{"Failed", "DnsVerificationFailed", "TXT record not found", "pata-website.thankfulrock", "579F53DE"} {
		if !strings.Contains(detail, want) {
			t.Errorf("analysisDetail missing %q in:\n%s", want, detail)
		}
	}
}

// Azure rejects a certificateId on a Disabled binding
// ("CertificateId is not allowed when binding is disabled") — the
// bind failed on exactly this on Dec 11, 2026, after the DNS gate
// finally passed: the final PATCH sent Disabled + the managed
// certificate id. A Disabled entry must never carry one.
func TestCustomDomainEntryDropsCertIDWhenDisabled(t *testing.T) {
	certID := "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.App/managedEnvironments/env/managedCertificates/pata-kondulabs-app"

	disabled := customDomainEntry("pata.kondulabs.app", armappcontainers.BindingTypeDisabled, certID)
	if _, ok := disabled["certificateId"]; ok {
		t.Errorf("Disabled entry carries certificateId: %v", disabled)
	}
	if disabled["bindingType"] != "Disabled" {
		t.Errorf("Disabled entry bindingType = %v", disabled["bindingType"])
	}

	sni := customDomainEntry("pata.kondulabs.app", armappcontainers.BindingTypeSniEnabled, certID)
	if sni["certificateId"] != certID {
		t.Errorf("SNI entry certificateId = %v, want %q", sni["certificateId"], certID)
	}
	if sni["bindingType"] != "SniEnabled" {
		t.Errorf("SNI entry bindingType = %v", sni["bindingType"])
	}

	noCert := customDomainEntry("pata.kondulabs.app", armappcontainers.BindingTypeSniEnabled, "")
	if _, ok := noCert["certificateId"]; ok {
		t.Errorf("SNI entry without a certificate id carries one: %v", noCert)
	}
}
