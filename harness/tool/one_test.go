package tool

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ceraa/harness/operation"
)

// oneTestKey is a fake secret; the tests assert it reaches the header and
// never the output or an error.
const oneTestKey = "sk_test_0123456789abcdef"

// withOneServer points the tool at a local server and stubs the secret.
func withOneServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	// The production client rides the netguard transport; the local
	// test server needs the explicit loopback override.
	t.Setenv("CERAA_ALLOW_PRIVATE_NET", "127.0.0.0/8")
	srv := httptest.NewServer(handler)
	oldBase, oldLookup := oneAPIBase, oneLookupSecret
	oneAPIBase = srv.URL
	oneLookupSecret = func() (string, bool) { return oneTestKey, true }
	t.Cleanup(func() {
		oneAPIBase, oneLookupSecret = oldBase, oldLookup
		srv.Close()
	})
	return srv
}

func TestOneSearchSendsKeyAndQuery(t *testing.T) {
	var gotPath, gotQuery, gotKey string
	withOneServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery, gotKey = r.URL.Path, r.URL.RawQuery, r.Header.Get("X-One-Secret")
		w.Write([]byte(`[{"systemId":"conn_mod_def::x","method":"GET","path":"/gmail/v1/users/me/labels","access":"read"}]`))
	})
	tool := &OneTool{}
	spec, err := tool.Translate(map[string]any{"op": "search", "platform": "gmail", "query": "list labels", "include_knowledge": true})
	if err != nil {
		t.Fatal(err)
	}
	out, err := tool.RunContext(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if gotKey != oneTestKey {
		t.Errorf("X-One-Secret = %q, want the stored key", gotKey)
	}
	if gotPath != "/v1/available-actions/search/gmail" {
		t.Errorf("path = %q", gotPath)
	}
	if gotQuery != "query=list+labels&includeKnowledge=true" {
		t.Errorf("query = %q", gotQuery)
	}
	if !strings.Contains(out, "conn_mod_def::x") {
		t.Errorf("output lost the action: %q", out)
	}
}

func TestOneRunSendsPassthroughHeaders(t *testing.T) {
	var gotMethod, gotPath, gotQuery, gotKey, gotConn, gotAction, gotBody string
	withOneServer(t, func(w http.ResponseWriter, r *http.Request) {
		raw := make([]byte, 64)
		n, _ := r.Body.Read(raw)
		gotMethod, gotPath, gotQuery = r.Method, r.URL.Path, r.URL.RawQuery
		gotKey = r.Header.Get("X-One-Secret")
		gotConn = r.Header.Get("X-One-Connection-Key")
		gotAction = r.Header.Get("X-One-Action-Id")
		gotBody = string(raw[:n])
		w.Write([]byte(`{"id":"1"}`))
	})
	tool := &OneTool{}
	spec, err := tool.Translate(map[string]any{
		"op": "run", "method": "post", "action_id": "conn_mod_def::abc",
		"connection_key": "live::hubspot::default::k1", "path": "crm/v3/objects/contacts",
		"query_string": "limit=10", "body": `{"email":"a@b.c"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := tool.RunContext(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPost || gotPath != "/v1/passthrough/crm/v3/objects/contacts" || gotQuery != "limit=10" {
		t.Errorf("request = %s %s?%s", gotMethod, gotPath, gotQuery)
	}
	if gotKey != oneTestKey || gotConn != "live::hubspot::default::k1" || gotAction != "conn_mod_def::abc" {
		t.Errorf("headers = key %q conn %q action %q", gotKey, gotConn, gotAction)
	}
	if gotBody != `{"email":"a@b.c"}` {
		t.Errorf("body = %q", gotBody)
	}
	if out != `{"id":"1"}` {
		t.Errorf("output = %q", out)
	}
}

func TestOneRunNeedsConfirmForDestructiveMethods(t *testing.T) {
	tool := &OneTool{}
	base := map[string]any{"op": "run", "action_id": "a", "connection_key": "k", "path": "/p"}
	for _, method := range []string{"DELETE", "PUT", "PATCH"} {
		args := map[string]any{"method": method}
		for k, v := range base {
			args[k] = v
		}
		if _, err := tool.Translate(args); err == nil {
			t.Errorf("%s without confirm was accepted", method)
		}
		args["confirm"] = true
		if _, err := tool.Translate(args); err != nil {
			t.Errorf("%s with confirm = %v", method, err)
		}
	}
}

func TestOneRefusesWithoutSecret(t *testing.T) {
	old := oneLookupSecret
	oneLookupSecret = func() (string, bool) { return "", false }
	t.Cleanup(func() { oneLookupSecret = old })

	tool := &OneTool{}
	_, err := tool.RunContext(context.Background(), specFor(t, tool, map[string]any{"op": "accounts"}))
	if err == nil || !strings.Contains(err.Error(), oneSecretName) {
		t.Fatalf("accounts without a key = %v, want an error naming %s", err, oneSecretName)
	}
}

func TestOneAPIErrorKeepsTheKeyOut(t *testing.T) {
	withOneServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"message":"access rules do not allow this action"}`))
	})
	tool := &OneTool{}
	_, err := tool.RunContext(context.Background(), specFor(t, tool, map[string]any{"op": "accounts"}))
	if err == nil {
		t.Fatal("403 was accepted")
	}
	if !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "access rules") {
		t.Errorf("error lost One's answer: %v", err)
	}
	if strings.Contains(err.Error(), oneTestKey) {
		t.Errorf("error leaked the key: %v", err)
	}
}

func TestOneAccountsFormatsRows(t *testing.T) {
	withOneServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/connections" {
			t.Errorf("path = %q", r.URL.Path)
		}
		w.Write([]byte(`{"total":1,"rows":[{"platform":"hubspot","key":"live::hubspot::default::k1","displayLabel":"Acme CRM","viewerAccessLevel":"read","state":"operational"}]}`))
	})
	tool := &OneTool{}
	out, err := tool.RunContext(context.Background(), specFor(t, tool, map[string]any{"op": "accounts"}))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"hubspot", "live::hubspot::default::k1", "Acme CRM", "read", "operational", "1 of 1"} {
		if !strings.Contains(out, want) {
			t.Errorf("accounts output misses %q: %q", want, out)
		}
	}
}

func TestOneTranslateRejectsBadArgs(t *testing.T) {
	tool := &OneTool{}
	for _, args := range []map[string]any{
		{},
		{"op": "nope"},
		{"op": "search", "platform": "gmail"},
		{"op": "run", "method": "TRACE", "action_id": "a", "connection_key": "k", "path": "/p"},
		{"op": "run", "method": "GET", "path": "/p"},
	} {
		if _, err := tool.Translate(args); err == nil {
			t.Errorf("Translate(%v) was accepted", args)
		}
	}
}

// specFor translates args and fails the test if the tool refuses them.
func specFor(t *testing.T, tool *OneTool, args map[string]any) operation.Spec {
	t.Helper()
	spec, err := tool.Translate(args)
	if err != nil {
		t.Fatal(err)
	}
	return spec
}
