package main

import (
	_ "embed"
	"strings"
)

// Both resources share one embedded stylesheet. No CDN, frontend service or
// request-time template rendering is needed, and no credentials are embedded.
//
//go:embed management.css
var managementStyles string

//go:embed usage.html
var managementHTMLTemplate string

//go:embed account_limits.html
var accountLimitsTemplate string

//go:embed management_auth.js
var managementAuthScript string

//go:embed management_providers.js
var managementProvidersScript string

//go:embed management_diagnostics.js
var managementDiagnosticsScript string

func renderManagementPage(template string) string {
	return strings.NewReplacer("/* CPA_MANAGEMENT_STYLES */", managementStyles, "/* CPA_MANAGEMENT_AUTH */", managementAuthScript, "/* CPA_MANAGEMENT_PROVIDERS */", managementProvidersScript, "/* CPA_MANAGEMENT_DIAGNOSTICS */", managementDiagnosticsScript).Replace(template)
}

var managementHTMLAuthenticated = renderManagementPage(managementHTMLTemplate)
var accountLimitsHTML = renderManagementPage(accountLimitsTemplate)
