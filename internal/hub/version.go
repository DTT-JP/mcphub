package hub

import (
	"net/http"
	"time"
)

const (
	// Version is the canonical semver string (without leading "v") shared by Hub, MCP, and CLIs.
	Version = "0.2.3"

	// APIVersion is the current HTTP API major version segment.
	APIVersion = "v1"

	// Minimum compatible client versions reported by GET /api/v1/meta.
	MinHubctlVersion = "0.2.0"
	MinWebUIVersion  = "0.2.0"
	MinAgentVersion  = "0.2.0"
)

// meta returns public Hub identity, version, and compatibility metadata (GET /api/v1/meta).
func (h *Hub) meta(_ *http.Request, _ *session) (int, any, *apiError) {
	return 200, map[string]any{
		"name":               "mcphub",
		"version":            Version,
		"api_version":        APIVersion,
		"min_hubctl_version": MinHubctlVersion,
		"min_webui_version":  MinWebUIVersion,
		"min_agent_version":  MinAgentVersion,
		"time":               h.now().UTC().Format(time.RFC3339),
	}, nil
}
