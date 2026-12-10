package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// ---------------------------------------------------------------------------
// App endpoints for list_apps / get_app: how to reach each app.
//
//   - public_url:     only for apps reachable from the internet (empty means
//                     internal-only)
//   - internal_url:   what OTHER APPS in the environment should use —
//                     https://<fqdn> for HTTP apps, <app>:<port> for TCP apps
//   - custom_domains: every bound custom domain, with whether TLS is active
//
// Read with a direct ARM call at containerAppsAPIVersion (same as
// create_app), because the armappcontainers SDK in go.mod predates TCP
// ingress and cannot see a TCP app's transport or exposedPort.
// ---------------------------------------------------------------------------

type CustomDomainInfo struct {
	Domain string `json:"domain"`
	URL    string `json:"url"`
	TLS    string `json:"tls"` // secured | no_tls
}

type appEndpoints struct {
	Transport     string
	PublicURL     string
	InternalURL   string
	ExposedPort   int32
	CustomDomains []CustomDomainInfo
}

// armAppIngress is the slice of the Container App ARM resource we need.
type armAppIngress struct {
	Name       string `json:"name"`
	Properties struct {
		Configuration *struct {
			Ingress *struct {
				Fqdn          string `json:"fqdn"`
				External      bool   `json:"external"`
				TargetPort    int32  `json:"targetPort"`
				ExposedPort   int32  `json:"exposedPort"`
				Transport     string `json:"transport"`
				CustomDomains []struct {
					Name        string `json:"name"`
					BindingType string `json:"bindingType"`
				} `json:"customDomains"`
			} `json:"ingress"`
		} `json:"configuration"`
	} `json:"properties"`
}

func endpointsFrom(a armAppIngress) appEndpoints {
	ep := appEndpoints{Transport: "none", CustomDomains: []CustomDomainInfo{}}
	if a.Properties.Configuration == nil || a.Properties.Configuration.Ingress == nil {
		return ep // no ingress: not reachable by anything
	}
	in := a.Properties.Configuration.Ingress
	if strings.EqualFold(in.Transport, "tcp") {
		ep.Transport = "tcp"
		ep.ExposedPort = in.ExposedPort
		if ep.ExposedPort == 0 {
			ep.ExposedPort = in.TargetPort
		}
		ep.InternalURL = fmt.Sprintf("%s:%d", a.Name, ep.ExposedPort)
		if in.External && in.Fqdn != "" {
			// Only possible in a custom-VNet environment; not in this sandbox.
			ep.PublicURL = fmt.Sprintf("%s:%d", in.Fqdn, ep.ExposedPort)
		}
	} else {
		ep.Transport = "http"
		if in.Fqdn != "" {
			ep.InternalURL = "https://" + in.Fqdn
			if in.External {
				ep.PublicURL = ep.InternalURL
			}
		}
	}
	for _, d := range in.CustomDomains {
		if d.Name == "" {
			continue
		}
		tls := "no_tls"
		if strings.EqualFold(d.BindingType, "SniEnabled") || strings.EqualFold(d.BindingType, "Auto") {
			tls = "secured"
		}
		ep.CustomDomains = append(ep.CustomDomains, CustomDomainInfo{Domain: d.Name, URL: "https://" + d.Name, TLS: tls})
	}
	return ep
}

func (c *azureClients) armAppURL(app string) string {
	return fmt.Sprintf("https://management.azure.com/subscriptions/%s/resourceGroups/%s/providers/Microsoft.App/containerApps/%s?api-version=%s",
		c.cfg.SubscriptionID, c.cfg.SandboxRG, app, containerAppsAPIVersion)
}

// appEndpoints reads one app's endpoints.
func (c *azureClients) appEndpoints(ctx context.Context, app string) (appEndpoints, error) {
	status, raw, err := c.armDo(ctx, http.MethodGet, c.armAppURL(app), nil)
	if err != nil {
		return appEndpoints{}, err
	}
	if status != http.StatusOK {
		return appEndpoints{}, armError(status, raw, "reading app "+app)
	}
	var a armAppIngress
	if err := json.Unmarshal(raw, &a); err != nil {
		return appEndpoints{}, fmt.Errorf("could not parse app %q: %w", app, err)
	}
	if a.Name == "" {
		a.Name = app
	}
	return endpointsFrom(a), nil
}

// allAppEndpoints reads every sandbox app's endpoints in one paged list call.
func (c *azureClients) allAppEndpoints(ctx context.Context) (map[string]appEndpoints, error) {
	out := map[string]appEndpoints{}
	next := fmt.Sprintf("https://management.azure.com/subscriptions/%s/resourceGroups/%s/providers/Microsoft.App/containerApps?api-version=%s",
		c.cfg.SubscriptionID, c.cfg.SandboxRG, containerAppsAPIVersion)
	for pages := 0; next != "" && pages < 20; pages++ {
		status, raw, err := c.armDo(ctx, http.MethodGet, next, nil)
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, armError(status, raw, "listing apps")
		}
		var page struct {
			Value    []armAppIngress `json:"value"`
			NextLink string          `json:"nextLink"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, fmt.Errorf("could not parse app list: %w", err)
		}
		for _, a := range page.Value {
			out[strings.ToLower(a.Name)] = endpointsFrom(a)
		}
		next = page.NextLink
	}
	return out, nil
}

// applyEndpoints copies endpoint info into a summary.
func (s *AppSummary) applyEndpoints(ep appEndpoints) {
	s.Transport = ep.Transport
	s.PublicURL = ep.PublicURL
	s.InternalURL = ep.InternalURL
	s.ExposedPort = ep.ExposedPort
	s.CustomDomains = ep.CustomDomains
}

// applyFallbackEndpoints fills endpoints from the SDK view when the ARM read
// fails: right for HTTP apps, and flagged so a TCP app is not misread.
func (s *AppSummary) applyFallbackEndpoints(reason string) {
	s.Transport = "unknown"
	s.CustomDomains = []CustomDomainInfo{}
	if s.FQDN != "" {
		s.InternalURL = "https://" + s.FQDN
		if s.ExternalIngress {
			s.PublicURL = s.InternalURL
		}
	}
	s.EndpointsNote = "endpoint details unavailable (" + reason + "); URLs assume an HTTP app — a TCP app is reached as <name>:<port> instead"
}
