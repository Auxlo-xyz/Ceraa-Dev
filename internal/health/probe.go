package health

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"ceraa/harness/llm"
	"ceraa/internal/httppool"
)

// probeTimeout bounds the optional reachability probe. Health collection
// must stay snappy even when the provider hangs.
const probeTimeout = 5 * time.Second

// ProbeModels is probeProviderModels for callers that hold the live
// provider selection (the daemon) rather than the config file's.
func ProbeModels(ctx context.Context, baseURL, apiKey string) (bool, string) {
	return probeProviderModels(ctx, baseURL, apiKey)
}

// probeProviderModels is the free reachability check: a GET on the
// provider's models route, the same probe doctor makes. It never sends a
// completion, so it cannot bill the account. Any answer below 500 proves
// the endpoint is reachable; a 404 on /models means the base path is
// wrong, which is a configuration fault worth naming as unreachable.
func probeProviderModels(ctx context.Context, baseURL, apiKey string) (bool, string) {
	if err := llm.ValidateProviderURL(baseURL); err != nil {
		return false, err.Error()
	}
	probeURL := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	probeURL = strings.TrimSuffix(probeURL, "/chat/completions")
	if !strings.HasSuffix(probeURL, "/models") {
		probeURL += "/models"
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
	if err != nil {
		return false, err.Error()
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	if err := llm.ScrubProviderRequest(req); err != nil {
		return false, err.Error()
	}
	resp, err := llm.GuardedProviderClient(httppool.With(probeTimeout)).Do(req)
	if err != nil {
		return false, "cannot reach provider: " + err.Error()
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return false, "no models route under the base URL (HTTP 404)"
	case resp.StatusCode >= 200 && resp.StatusCode < 500:
		return true, fmt.Sprintf("models route answered (HTTP %d)", resp.StatusCode)
	default:
		return false, fmt.Sprintf("provider returned HTTP %d", resp.StatusCode)
	}
}
