package llm

// transportpool_test.go pins the shared-transport contract: clients built with
// the same shape and header window share one connection pool, so a run that
// builds a client per step stops parking HTTP/2 reader goroutines on
// abandoned pools.

import (
	"net/http"
	"testing"
	"time"
)

func TestPooledTransportSharesByShapeAndIdle(t *testing.T) {
	a := PooledTransport(false, 90*time.Second)
	b := PooledTransport(false, 90*time.Second)
	if a != b {
		t.Fatal("same shape and idle window returned two transports")
	}
	if PooledTransport(false, 120*time.Second) == a {
		t.Fatal("different idle windows shared one transport")
	}
	o := PooledTransport(true, 90*time.Second)
	if o == a {
		t.Fatal("the opencode shape must not serve a plain provider")
	}
	if o.ForceAttemptHTTP2 {
		t.Fatal("the opencode transport must keep HTTP/2 off")
	}
	if o.DialTLSContext == nil {
		t.Fatal("the opencode transport lost its dial layer")
	}
}

func TestNewReusesThePooledTransport(t *testing.T) {
	cfg := ProviderConfig{BaseURL: "https://api.example.com", Timeout: 60 * time.Second}
	c1, c2 := New(cfg), New(cfg)
	if c1.http.Transport != c2.http.Transport {
		t.Fatal("two clients with the same config built two transports")
	}
}

func TestCatalogClientUsesThePooledTransport(t *testing.T) {
	c := NewCatalogClient("", "", 0)
	if tr, ok := c.HTTPClient.Transport.(*http.Transport); !ok {
		t.Fatalf("catalog client transport is %T", c.HTTPClient.Transport)
	} else if tr != PooledTransport(false, 0) {
		t.Fatal("catalog client did not use the pooled transport")
	}
}
