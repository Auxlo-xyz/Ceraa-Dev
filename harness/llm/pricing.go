package llm

import (
	"ceraa/internal/envs"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const DefaultModelCatalogURL = "https://openrouter.ai/api/v1/models"

var ErrModelNotFound = errors.New("model not found in OpenRouter model catalog")

type PriceTier struct {
	Cost string `json:"cost"`
	Min  int    `json:"min"`
	Max  int    `json:"max,omitempty"`
}

type TokenPrice struct {
	Base  string      `json:"base,omitempty"`
	Tiers []PriceTier `json:"tiers,omitempty"`
}

func (p TokenPrice) MarshalJSON() ([]byte, error) {
	if len(p.Tiers) == 0 {
		return json.Marshal(p.Base)
	}
	return json.Marshal(struct {
		Cost  string      `json:"cost"`
		Tiers []PriceTier `json:"tiers"`
	}{Cost: p.Base, Tiers: p.Tiers})
}

func (p *TokenPrice) UnmarshalJSON(data []byte) error {
	var direct string
	if err := json.Unmarshal(data, &direct); err == nil {
		p.Base = direct
		p.Tiers = nil
		return nil
	}
	var object struct {
		Cost  string      `json:"cost"`
		Tiers []PriceTier `json:"tiers"`
	}
	if err := json.Unmarshal(data, &object); err != nil {
		return err
	}
	p.Base = object.Cost
	p.Tiers = object.Tiers
	return nil
}

func (p TokenPrice) rate(tokens int) (float64, bool) {
	if len(p.Tiers) > 0 {
		var selected *PriceTier
		for i := range p.Tiers {
			tier := &p.Tiers[i]
			if tokens >= tier.Min && (tier.Max == 0 || tokens <= tier.Max) {
				selected = tier
			}
		}
		if selected == nil && tokens >= p.Tiers[len(p.Tiers)-1].Min {
			selected = &p.Tiers[len(p.Tiers)-1]
		}
		if selected != nil && selected.Cost != "" {
			value, err := strconv.ParseFloat(selected.Cost, 64)
			if err == nil {
				return value, true
			}
		}
	}
	if p.Base == "" {
		return 0, false
	}
	value, err := strconv.ParseFloat(p.Base, 64)
	return value, err == nil
}

type ModelPricing struct {
	Input            TokenPrice  `json:"input,omitempty"`
	Output           TokenPrice  `json:"output,omitempty"`
	CacheRead        TokenPrice  `json:"input_cache_read,omitempty"`
	CacheWrite       TokenPrice  `json:"input_cache_write,omitempty"`
	InputTiers       []PriceTier `json:"input_tiers,omitempty"`
	OutputTiers      []PriceTier `json:"output_tiers,omitempty"`
	CacheReadTiers   []PriceTier `json:"input_cache_read_tiers,omitempty"`
	CacheWriteTiers  []PriceTier `json:"input_cache_write_tiers,omitempty"`
	VariesByProvider bool        `json:"varies_by_provider,omitempty"`
}

func (p ModelPricing) inputPrice() TokenPrice {
	if len(p.Input.Tiers) == 0 {
		p.Input.Tiers = p.InputTiers
	}
	return p.Input
}

func (p ModelPricing) outputPrice() TokenPrice {
	if len(p.Output.Tiers) == 0 {
		p.Output.Tiers = p.OutputTiers
	}
	return p.Output
}

func (p ModelPricing) cacheReadPrice() TokenPrice {
	if len(p.CacheRead.Tiers) == 0 {
		p.CacheRead.Tiers = p.CacheReadTiers
	}
	return p.CacheRead
}

func (p ModelPricing) cacheWritePrice() TokenPrice {
	if len(p.CacheWrite.Tiers) == 0 {
		p.CacheWrite.Tiers = p.CacheWriteTiers
	}
	return p.CacheWrite
}

func (p *ModelPricing) UnmarshalJSON(data []byte) error {
	var raw struct {
		Input            TokenPrice  `json:"input"`
		Output           TokenPrice  `json:"output"`
		Prompt           TokenPrice  `json:"prompt"`
		Completion       TokenPrice  `json:"completion"`
		CacheRead        TokenPrice  `json:"input_cache_read"`
		CacheWrite       TokenPrice  `json:"input_cache_write"`
		InputTiers       []PriceTier `json:"input_tiers"`
		OutputTiers      []PriceTier `json:"output_tiers"`
		CacheReadTiers   []PriceTier `json:"input_cache_read_tiers"`
		CacheWriteTiers  []PriceTier `json:"input_cache_write_tiers"`
		VariesByProvider bool        `json:"varies_by_provider"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.Input.Base == "" && len(raw.Input.Tiers) == 0 {
		raw.Input = raw.Prompt
	}
	if raw.Output.Base == "" && len(raw.Output.Tiers) == 0 {
		raw.Output = raw.Completion
	}
	p.Input = raw.Input
	p.Output = raw.Output
	p.CacheRead = raw.CacheRead
	p.CacheWrite = raw.CacheWrite
	p.InputTiers = raw.InputTiers
	p.OutputTiers = raw.OutputTiers
	p.CacheReadTiers = raw.CacheReadTiers
	p.CacheWriteTiers = raw.CacheWriteTiers
	p.VariesByProvider = raw.VariesByProvider
	return nil
}

type ModelMetadata struct {
	ID               string         `json:"id"`
	Name             string         `json:"name,omitempty"`
	OwnedBy          string         `json:"owned_by,omitempty"`
	ContextWindow    int            `json:"context_window,omitempty"`
	MaxTokens        int            `json:"max_tokens,omitempty"`
	Reasoning        ModelReasoning `json:"reasoning,omitempty"`
	ReasoningOptions []string       `json:"reasoning_options,omitempty"`
	Pricing          ModelPricing   `json:"pricing"`
	PricingCurrent   bool           `json:"-"`
	PricingFetchedAt time.Time      `json:"-"`
}

func (m ModelMetadata) PricingUsable() bool {
	if !m.PricingCurrent || m.Pricing.VariesByProvider {
		return false
	}
	_, inputOK := m.Pricing.inputPrice().rate(0)
	_, outputOK := m.Pricing.outputPrice().rate(0)
	return inputOK && outputOK
}

// CacheEconomics returns the input and cache-read rates for a model in dollars
// per million tokens, and whether they can be used at all.
//
// ok is false when pricing is not current, when it varies by provider, or when
// the model bills no separate cache-read rate. The third case is the one worth
// naming: a provider that does not distinguish a read bills the whole prompt at
// input price, so a keepalive would cost the same as the rewrite it prevents and
// the decision downstream has to be free to refuse it.
func (m ModelMetadata) CacheEconomics() (inputPerMTok, cacheReadPerMTok float64, ok bool) {
	if !m.PricingUsable() {
		return 0, 0, false
	}
	input, inputOK := m.Pricing.inputPrice().rate(0)
	read, readOK := m.Pricing.cacheReadPrice().rate(0)
	if !inputOK || !readOK {
		return 0, 0, false
	}
	// Catalog rates are dollars per token; the keepalive works in per million so
	// its arithmetic stays in readable numbers.
	return input * 1e6, read * 1e6, true
}

func (m ModelMetadata) PricingStatus(err error) string {
	if err != nil {
		if errors.Is(err, ErrModelNotFound) {
			return "model_not_found"
		}
		if m.ID != "" && !m.PricingCurrent {
			return "stale"
		}
		return "unavailable"
	}
	if !m.PricingCurrent {
		return "stale"
	}
	if m.Pricing.VariesByProvider {
		return "varies_by_provider"
	}
	if !m.PricingUsable() {
		return "price_unavailable"
	}
	return "current"
}

type CostInfo struct {
	InputUSD      float64 `json:"input_usd,omitempty"`
	OutputUSD     float64 `json:"output_usd,omitempty"`
	CacheReadUSD  float64 `json:"cache_read_usd,omitempty"`
	CacheWriteUSD float64 `json:"cache_write_usd,omitempty"`
	TotalUSD      float64 `json:"total_usd,omitempty"`
	Known         bool    `json:"known"`
}

func (c *CostInfo) Add(other CostInfo) {
	if !other.Known {
		return
	}
	c.InputUSD += other.InputUSD
	c.OutputUSD += other.OutputUSD
	c.CacheReadUSD += other.CacheReadUSD
	c.CacheWriteUSD += other.CacheWriteUSD
	c.TotalUSD += other.TotalUSD
	c.Known = true
}

func (m ModelMetadata) Cost(usage UsageInfo) (CostInfo, bool) {
	if !m.PricingUsable() {
		return CostInfo{}, false
	}
	usage = usage.normalized()
	inputRate, inputOK := m.Pricing.inputPrice().rate(usage.InputTokens)
	outputRate, outputOK := m.Pricing.outputPrice().rate(usage.InputTokens)
	if !inputOK || !outputOK {
		return CostInfo{}, false
	}
	cost := CostInfo{
		InputUSD:  float64(usage.UncachedInputTokens()) * inputRate,
		OutputUSD: float64(usage.OutputTokens) * outputRate,
	}
	if usage.CachedInputTokens > 0 {
		rate, ok := m.Pricing.cacheReadPrice().rate(usage.InputTokens)
		if !ok {
			rate = inputRate
		}
		cost.CacheReadUSD = float64(usage.CachedInputTokens) * rate
	}
	if usage.CacheWriteTokens > 0 {
		rate, ok := m.Pricing.cacheWritePrice().rate(usage.InputTokens)
		if !ok {
			rate = inputRate
		}
		cost.CacheWriteUSD = float64(usage.CacheWriteTokens) * rate
	}
	cost.TotalUSD = cost.InputUSD + cost.OutputUSD + cost.CacheReadUSD + cost.CacheWriteUSD
	cost.Known = true
	return cost, true
}

type ReasoningOption struct {
	Type   string   `json:"type"`
	Values []string `json:"values,omitempty"`
	Min    int      `json:"min,omitempty"`
	Max    int      `json:"max,omitempty"`
}

// ModelReasoning is the model's thinking capability as the catalog declares it.
//
// The vocabularies differ per vendor and are not derivable: gpt-5 takes
// high/medium/low/minimal, deepseek-v4-flash takes xhigh/high, deepseek-v4.1
// takes max/high/low, and an old deepseek-chat takes none of them. A level the
// model does not list is either 400'd or silently replaced by its default, so
// this is the only place the answer comes from.
type ModelReasoning struct {
	// Mandatory means the model always thinks and cannot be turned off.
	Mandatory bool `json:"mandatory,omitempty"`
	// DefaultEnabled means thinking is on when the caller sends nothing.
	DefaultEnabled bool `json:"default_enabled,omitempty"`
	// SupportedEfforts is the accepted effort vocabulary, most first. Empty
	// means the model declared no reasoning at all.
	SupportedEfforts []string `json:"supported_efforts,omitempty"`
	// DefaultEffort is what the model falls back to when none is sent.
	DefaultEffort string `json:"default_effort,omitempty"`
}

// Declared reports whether the model listed an effort vocabulary, which is the
// signal to clamp against it. A model with reasoning but no list, Claude's
// shape, is left to its own default rather than guessed at.
func (r ModelReasoning) Declared() bool { return len(r.SupportedEfforts) > 0 }

type catalogModel struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	OwnedBy       string `json:"owned_by"`
	ContextWindow int    `json:"context_window"`
	MaxTokens     int    `json:"max_tokens"`
	ContextLength int    `json:"context_length"`
	TopProvider   struct {
		ContextLength       int `json:"context_length"`
		MaxCompletionTokens int `json:"max_completion_tokens"`
	} `json:"top_provider"`
	ReasoningOptions    []ReasoningOption `json:"reasoning_options"`
	Reasoning           ModelReasoning    `json:"reasoning"`
	SupportedParameters []string          `json:"supported_parameters"`
	Pricing             ModelPricing      `json:"pricing"`
}

type catalogResponse struct {
	Data []catalogModel `json:"data"`
}

type modelCatalogCache struct {
	Source    string                   `json:"source,omitempty"`
	FetchedAt time.Time                `json:"fetched_at"`
	Models    map[string]ModelMetadata `json:"models"`
}

type CatalogClient struct {
	mu              sync.Mutex
	URL             string
	CachePath       string
	RefreshInterval time.Duration
	HTTPClient      *http.Client
	Now             func() time.Time
	cache           *modelCatalogCache
}

func DefaultModelCatalogCachePath() string {
	base := envs.Raw("XDG_CONFIG_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "ceraa", "model-catalog.json")
}

func NewCatalogClient(url, cachePath string, refreshInterval time.Duration) *CatalogClient {
	if url == "" {
		url = DefaultModelCatalogURL
	}
	if cachePath == "" {
		cachePath = DefaultModelCatalogCachePath()
	}
	if refreshInterval <= 0 {
		refreshInterval = 24 * time.Hour
	}
	return &CatalogClient{
		URL:             url,
		CachePath:       cachePath,
		RefreshInterval: refreshInterval,
		HTTPClient:      &http.Client{Timeout: 30 * time.Second, Transport: PooledTransport(0)},
		Now:             time.Now,
	}
}

func (c *CatalogClient) List(ctx context.Context) ([]ModelMetadata, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cache == nil {
		c.cache, _ = c.readCache()
	}
	if c.cache != nil && c.fresh() {
		return c.modelsLocked(), nil
	}
	if err := c.refreshLocked(ctx); err != nil {
		if c.cache != nil {
			return c.modelsLocked(), err
		}
		return nil, err
	}
	return c.modelsLocked(), nil
}

func (c *CatalogClient) modelsLocked() []ModelMetadata {
	models := make([]ModelMetadata, 0, len(c.cache.Models))
	for _, model := range c.cache.Models {
		models = append(models, model)
	}
	return models
}

func (c *CatalogClient) Lookup(ctx context.Context, model string) (ModelMetadata, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cache == nil {
		c.cache, _ = c.readCache()
	}
	if c.cache != nil && c.fresh() {
		return c.lookupLocked(model)
	}
	if err := c.refreshLocked(ctx); err != nil {
		if c.cache != nil {
			if metadata, lookupErr := c.lookupLocked(model); lookupErr == nil {
				metadata.PricingCurrent = false
				return metadata, fmt.Errorf("I could not refresh the model list right now. Try again in a moment.")
			}
		}
		return ModelMetadata{}, fmt.Errorf("I cannot see the model list right now. Try again in a moment.")
	}
	return c.lookupLocked(model)
}

func (c *CatalogClient) lookupLocked(model string) (ModelMetadata, error) {
	if c.cache == nil {
		return ModelMetadata{}, ErrModelNotFound
	}
	metadata, ok := c.cache.Models[model]
	if !ok {
		if matched, unique := c.lookupByBareNameLocked(model); unique {
			metadata = matched
			ok = true
		}
	}
	if !ok {
		return ModelMetadata{}, fmt.Errorf("%w: %s", ErrModelNotFound, model)
	}
	metadata.PricingCurrent = c.fresh()
	metadata.PricingFetchedAt = c.cache.FetchedAt
	return metadata, nil
}

// lookupByBareNameLocked resolves a model named without its namespace, which is
// what every provider reports and never what a catalog keyed by
// "namespace/name" is indexed by.
//
// Without it the harness prices nothing: all 327 recorded runs carry
// pricing_status=model_not_found and cost.known=false, because "gpt-5.6-luna"
// is absent from a catalog that holds "openai/gpt-5.6-luna". Every cost figure
// this harness has ever printed was therefore missing, on every provider.
//
// Only an unambiguous match counts. Two catalog entries can share a bare name
// ("openai/x" and "azure/x"), and guessing between them would put a confident
// wrong price on a bill, which is worse than reporting none. When the name is
// ambiguous the result is no match and the caller reports model_not_found,
// exactly as before.
func (c *CatalogClient) lookupByBareNameLocked(model string) (ModelMetadata, bool) {
	bare := strings.TrimSpace(model)
	if bare == "" {
		return ModelMetadata{}, false
	}
	var found ModelMetadata
	matches := 0
	for id, metadata := range c.cache.Models {
		if slash := strings.IndexByte(id, '/'); slash >= 0 && id[slash+1:] == bare {
			if matches == 0 {
				found = metadata
				found.ID = bare
			}
			matches++
			if matches > 1 {
				return ModelMetadata{}, false
			}
		}
	}
	return found, matches == 1
}

func (c *CatalogClient) fresh() bool {
	return c.cache != nil && c.now().Sub(c.cache.FetchedAt) >= 0 && c.now().Sub(c.cache.FetchedAt) < c.RefreshInterval
}

func (c *CatalogClient) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *CatalogClient) refreshLocked(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if err := ValidateProviderURL(c.URL); err != nil {
		return err
	}
	resp, err := GuardedProviderClient(c.HTTPClient).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("catalog request %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var payload catalogResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 10*1024*1024)).Decode(&payload); err != nil {
		return err
	}
	cache := &modelCatalogCache{Source: c.URL, FetchedAt: c.now(), Models: make(map[string]ModelMetadata, len(payload.Data))}
	for _, model := range payload.Data {
		contextWindow := model.ContextWindow
		if contextWindow == 0 {
			contextWindow = model.ContextLength
		}
		if contextWindow == 0 {
			contextWindow = model.TopProvider.ContextLength
		}
		maxTokens := model.MaxTokens
		if maxTokens == 0 {
			maxTokens = model.TopProvider.MaxCompletionTokens
		}
		ownedBy := model.OwnedBy
		if ownedBy == "" {
			ownedBy = strings.SplitN(model.ID, "/", 2)[0]
		}
		metadata := ModelMetadata{
			ID:            model.ID,
			Name:          model.Name,
			OwnedBy:       ownedBy,
			ContextWindow: contextWindow,
			MaxTokens:     maxTokens,
			Reasoning:     model.Reasoning,
			Pricing:       model.Pricing,
		}
		for _, option := range model.ReasoningOptions {
			value := option.Type
			if len(option.Values) > 0 {
				value += ":" + strings.Join(option.Values, ",")
			}
			if option.Min > 0 || option.Max > 0 {
				value += fmt.Sprintf(":%d-%d", option.Min, option.Max)
			}
			metadata.ReasoningOptions = append(metadata.ReasoningOptions, value)
		}
		for _, parameter := range model.SupportedParameters {
			if parameter == "reasoning" || parameter == "include_reasoning" {
				metadata.ReasoningOptions = append(metadata.ReasoningOptions, "supported:"+parameter)
			}
		}
		cache.Models[model.ID] = metadata
	}
	if len(cache.Models) == 0 {
		return errors.New("catalog returned no models")
	}
	if err := c.writeCache(cache); err != nil {
		return err
	}
	c.cache = cache
	return nil
}

func (c *CatalogClient) readCache() (*modelCatalogCache, error) {
	data, err := os.ReadFile(c.CachePath)
	if err != nil {
		return nil, err
	}
	var cache modelCatalogCache
	if err := json.Unmarshal(data, &cache); err != nil {
		return nil, err
	}
	if cache.Source != c.URL {
		return nil, fmt.Errorf("catalog cache source %q does not match %q", cache.Source, c.URL)
	}
	return &cache, nil
}

func (c *CatalogClient) writeCache(cache *modelCatalogCache) error {
	if err := os.MkdirAll(filepath.Dir(c.CachePath), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cache, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(c.CachePath), ".model-catalog-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, c.CachePath)
}

// NormalizeCatalogModel maps a configured model id onto the catalog's key.
//
// Two of Ceraa's own defaults name a free variant of a model that the catalog
// lists without it: opencode signs in as space-bunny-free and hermes as
// solar-pro4:free, while the catalog carries space-bunny and solar-pro4. The
// suffix is dropped in both spellings, because the paid and free builds of a
// model share one reasoning profile and the alias otherwise resolves to
// nothing.
func NormalizeCatalogModel(model string) string {
	trimmed := strings.TrimSpace(model)
	for _, suffix := range []string{":free", "-free"} {
		if len(trimmed) > len(suffix) && strings.EqualFold(trimmed[len(trimmed)-len(suffix):], suffix) {
			return strings.TrimSpace(trimmed[:len(trimmed)-len(suffix)])
		}
	}
	return trimmed
}
