package llm

// transportpool_test.go pins the shared-transport contract: clients built
// with the same header window share one connection pool, so a run that
// builds a client per step stops parking HTTP/2 reader goroutines on
// abandoned pools. Zen uses the same standard transport as every other
// provider, so there is no second shape to keep apart.

import (
	"net/http"
	"testing"
	"time"
)

func TestPooledTransportSharesByIdle(t *testing.T) {
	a := PooledTransport(90 * time.Second)
	b := PooledTransport(90 * time.Second)
	if a != b {
		t.Fatal("same idle window returned two transports")
	}
	if PooledTransport(120*time.Second) == a {
		t.Fatal("different idle windows shared one transport")
	}
	if a.DialTLSContext != nil {
		t.Fatal("the standard transport grew a custom TLS dial layer")
	}
}

func TestNewReusesThePooledTransport(t *testing.T) {
	cfg := ProviderConfig{BaseURL: "https://api.example.com", Timeout: 60 * time.Second}
	c1, c2 := New(cfg), New(cfg)
	if c1.http.Transport != c2.http.Transport {
		t.Fatal("two clients with the same config built two transports")
	}
	zen := New(ProviderConfig{BaseURL: OpenCodeBaseURL, Timeout: 60 * time.Second})
	if zen.http.Transport != c1.http.Transport {
		t.Fatal("Zen did not use the standard pooled transport")
	}
}

func TestCatalogClientUsesThePooledTransport(t *testing.T) {
	c := NewCatalogClient("", "", 0)
	if tr, ok := c.HTTPClient.Transport.(*http.Transport); !ok {
		t.Fatalf("catalog client transport is %T", c.HTTPClient.Transport)
	} else if tr != PooledTransport(0) {
		t.Fatal("catalog client did not use the pooled transport")
	}
}
