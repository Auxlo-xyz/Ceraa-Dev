// Package pellicle wires third-party mcp and MCP children into a local
// Pellicle proxy: placeholder credentials on the wire, CA trust for the
// MITM, and the MCP wrapper that enforces capability leases.
//
// It is driven entirely by the operator's environment, so a host without
// pellicle behaves exactly as before:
//
//	PELLICLE_BIN          pellicle binary (default: found on PATH as "pellicle")
//	PELLICLE_PROXY_URL    MITM proxy URL, e.g. http://127.0.0.1:8800
//	PELLICLE_CA_FILE      PEM the children must trust
//	PELLICLE_LEASE_TOKEN  lease the wrapped MCP children run under
//	PELLICLE_MCP_WRAP     "1"/"true" routes stdio MCP servers through mcp-wrap
package pellicle

import (
	"ceraa/internal/envs"
	"strconv"
	"strings"
)

// Config is what the operator's environment says about pellicle.
type Config struct {
	Bin        string
	ProxyURL   string
	CAFile     string
	LeaseToken string
	WrapMCP    bool
}

// FromEnv reads the operator's pellicle settings.
func FromEnv() Config {
	cfg := Config{
		Bin:        strings.TrimSpace(envs.Raw("PELLICLE_BIN")),
		ProxyURL:   strings.TrimSpace(envs.Raw("PELLICLE_PROXY_URL")),
		CAFile:     strings.TrimSpace(envs.Raw("PELLICLE_CA_FILE")),
		LeaseToken: strings.TrimSpace(envs.Raw("PELLICLE_LEASE_TOKEN")),
	}
	if cfg.Bin == "" {
		cfg.Bin = "pellicle"
	}
	cfg.WrapMCP = envBool("PELLICLE_MCP_WRAP")
	return cfg
}

func envBool(key string) bool {
	v, ok := envs.Lookup(key)
	if !ok {
		return false
	}
	b, err := strconv.ParseBool(strings.TrimSpace(v))
	return err == nil && b
}

// Enabled reports whether any pellicle wiring is configured.
func (c Config) Enabled() bool {
	return c.ProxyURL != "" || c.CAFile != "" || c.WrapMCP || c.LeaseToken != ""
}

// caVars are the variables the common runtimes read to locate a CA bundle.
var caVars = []string{
	"SSL_CERT_FILE",
	"NODE_EXTRA_CA_CERTS",
	"REQUESTS_CA_BUNDLE",
	"CURL_CA_BUNDLE",
	"GIT_SSL_CAINFO",
	"DENO_CERT",
	"AWS_CA_BUNDLE",
	"npm_config_cafile",
}

// Env is the child environment entries that point a tool at the proxy, the
// CA, and the lease. Nil when nothing is configured.
func (c Config) Env() []string {
	if !c.Enabled() {
		return nil
	}
	var env []string
	if c.ProxyURL != "" {
		env = append(env,
			"HTTPS_PROXY="+c.ProxyURL,
			"HTTP_PROXY="+c.ProxyURL,
			"ALL_PROXY="+c.ProxyURL,
		)
		if _, ok := envs.Lookup("NO_PROXY"); !ok {
			env = append(env, "NO_PROXY=localhost,127.0.0.1,::1")
		}
	}
	if c.CAFile != "" {
		for _, k := range caVars {
			env = append(env, k+"="+c.CAFile)
		}
	}
	if c.LeaseToken != "" {
		env = append(env, "PELLICLE_LEASE_TOKEN="+c.LeaseToken)
	}
	return env
}

// WrapMCPCommand routes one stdio MCP server through "pellicle mcp-wrap".
// name is the server id pellicle pins secrets to; it returns the original
// command untouched when wrapping is off.
func (c Config) WrapMCPCommand(name, bin string, args []string) (string, []string) {
	if !c.WrapMCP || name == "" {
		return bin, args
	}
	wrapped := []string{"mcp-wrap", "--server-id", name, "--", bin}
	wrapped = append(wrapped, args...)
	return c.Bin, wrapped
}
