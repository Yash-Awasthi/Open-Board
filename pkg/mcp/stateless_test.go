package mcp_test

import (
	"fmt"
	"strings"
	"testing"
)

const statelessMeta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28",` +
	`"io.modelcontextprotocol/clientInfo":{"name":"Web App","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}`

func TestStatelessClientOverHTTP(t *testing.T) {
	url := realBroker(t).URL + "/mcp"
	post := func(method, name, params string, header map[string]string) (int, map[string]any) {
		t.Helper()
		h := map[string]string{"MCP-Protocol-Version": "2026-07-28", "Mcp-Method": method, "Mcp-Name": name}
		for k, v := range header {
			h[k] = v
		}
		resp, out := postMCP(t, url, "", fmt.Sprintf(`{"jsonrpc":"2.0","id":7,"method":%q,"params":{%s}}`, method, params), h)
		if resp.Header.Get("Mcp-Session-Id") != "" {
			t.Errorf("%s: a stateless client got a session", method)
		}
		return resp.StatusCode, out
	}

	code, out := post("server/discover", "", statelessMeta, nil)
	result := out["result"].(map[string]any)
	if code != 200 || result["resultType"] != "complete" || result["supportedVersions"].([]any)[0] != "2026-07-28" ||
		result["ttlMs"] == nil || result["cacheScope"] == nil || !strings.Contains(result["instructions"].(string), "@web-app") {
		t.Fatalf("discover: %d %v", code, out)
	}
	if _, out = post("tools/list", "", statelessMeta, nil); out["result"].(map[string]any)["ttlMs"] == nil {
		t.Fatalf("tools/list: %v", out)
	}

	call := func(tool, args string) string {
		t.Helper()
		_, out := post("tools/call", tool, fmt.Sprintf(`"name":%q,"arguments":%s,%s`, tool, args, statelessMeta), nil)
		if out["result"].(map[string]any)["resultType"] != "complete" {
			t.Errorf("%s has no resultType: %v", tool, out)
		}
		return toolText(t, out)
	}
	if got := call("board_status", `{}`); !strings.Contains(got, "you are @web-app") {
		t.Fatalf("the name comes from _meta: %q", got)
	}
	// The room last read outlives the request.
	call("chat_send", `{"message":"hello","room":"s1"}`)
	call("chat_read", `{"room":"s1","limit":5}`)
	if got := call("chat_send", `{"message":"again"}`); !strings.HasSuffix(got, "in s1") {
		t.Fatalf("send after reading s1: %q", got)
	}

	errorOf := func(out map[string]any) map[string]any { return out["error"].(map[string]any) }
	code, out = post("tools/list", "", strings.Replace(statelessMeta, "2026-07-28", "2099-01-01", 1), map[string]string{"MCP-Protocol-Version": "2099-01-01"})
	if code != 400 || errorOf(out)["code"] != -32022.0 || errorOf(out)["data"].(map[string]any)["requested"] != "2099-01-01" {
		t.Errorf("unknown version: %d %v", code, out)
	}
	for name, c := range map[string]struct {
		method, params string
		header         map[string]string
		status         int
		code           float64
	}{
		"method header differs": {"tools/list", statelessMeta, map[string]string{"Mcp-Method": "ping"}, 400, -32020},
		"tool header differs":   {"tools/call", `"name":"board_status",` + statelessMeta, map[string]string{"Mcp-Name": "chat_send"}, 400, -32020},
		"no meta":               {"tools/list", "", nil, 400, -32020},
		"no capabilities":       {"tools/list", strings.Replace(statelessMeta, "clientCapabilities", "x", 1), nil, 400, -32602},
		"unknown method":        {"ping", statelessMeta, nil, 404, -32601},
	} {
		if code, out := post(c.method, "", c.params, c.header); code != c.status || errorOf(out)["code"] != c.code {
			t.Errorf("%s: %d %v", name, code, out)
		}
	}
	if code, _ := post("tools/call", "=?base64?Ym9hcmRfc3RhdHVz?=", `"name":"board_status",`+statelessMeta, nil); code != 200 {
		t.Errorf("an encoded tool name: %d", code)
	}
	// The key of a stateless name is no session id.
	if resp, _ := postMCP(t, url, "name:default/web-app", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, nil); resp.Header.Get("Mcp-Session-Id") != "" {
		t.Error("a name was accepted as a session")
	}
}

func TestStatelessClientOverStdio(t *testing.T) {
	ts := realBroker(t)
	a := startAgent(t, ts.URL, "alpha") // an older client may share the process
	meta := map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientCapabilities": map[string]any{}}
	out := a.rpc("tools/call", map[string]any{"name": "board_status", "arguments": map[string]any{}, "_meta": meta})
	if out["result"].(map[string]any)["resultType"] != "complete" || !strings.Contains(toolText(t, out), "you are @alpha") {
		t.Fatalf("call: %v", out)
	}
	if got := a.rpc("initialize", map[string]any{"protocolVersion": "2026-07-28"}); got["result"].(map[string]any)["protocolVersion"] == "2026-07-28" {
		t.Error("initialize cannot agree on a version that has none")
	}
}
