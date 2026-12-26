package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"
)

// From this revision on there is no handshake: every request names its version
// and its client in _meta. Clients of either kind may use one connection.
const statelessVersion = "2026-07-28"

// Error codes the revision defines, and JSON-RPC's own.
const (
	codeMethodNotFound     = -32601
	codeInvalidParams      = -32602
	codeHeaderMismatch     = -32020
	codeUnsupportedVersion = -32022
)

// toolListTTL is how long, in milliseconds, a client may reuse the tool list. It
// changes only when a connector is added or removed.
const toolListTTL = 5 * 60 * 1000

type requestMeta struct {
	Version      string          `json:"io.modelcontextprotocol/protocolVersion"`
	Capabilities json.RawMessage `json:"io.modelcontextprotocol/clientCapabilities"`
	Client       struct {
		Name string `json:"name"`
	} `json:"io.modelcontextprotocol/clientInfo"`
}

// meta reads what a stateless request says about itself. Version is empty on a
// request of an earlier revision.
func (r rpcRequest) meta() requestMeta {
	var p struct {
		Meta requestMeta `json:"_meta"`
	}
	_ = json.Unmarshal(r.Params, &p)
	return p.Meta
}

// refuse returns why a stateless request cannot be served, or nil.
func (m requestMeta) refuse() *rpcError {
	if m.Version != statelessVersion {
		return &rpcError{Code: codeUnsupportedVersion, Message: "Unsupported protocol version",
			Data: map[string]any{"supported": supportedVersions, "requested": m.Version}}
	}
	if len(m.Capabilities) == 0 || string(m.Capabilities) == "null" {
		return &rpcError{Code: codeInvalidParams, Message: "_meta lacks io.modelcontextprotocol/clientCapabilities"}
	}
	return nil
}

// handleStateless serves a request that carries its own version.
func (s *session) handleStateless(ctx context.Context, req rpcRequest, meta requestMeta) rpcResponse {
	refused := func(e *rpcError) rpcResponse { return rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: e} }
	if e := meta.refuse(); e != nil {
		return refused(e)
	}
	s.joinOnce.Do(func() { s.join(ctx, meta.Client.Name) })

	var result map[string]any
	switch req.Method {
	case "server/discover":
		result = map[string]any{
			"supportedVersions": supportedVersions,
			"capabilities":      map[string]any{"tools": map[string]any{}},
			"instructions":      instructions(s.me()),
			"ttlMs":             toolListTTL,
			"cacheScope":        "private",
		}
	case "tools/list":
		result = map[string]any{"tools": s.tools(ctx), "ttlMs": toolListTTL, "cacheScope": "private"}
	case "tools/call":
		resp := s.dispatch(ctx, req)
		if resp.Error != nil {
			return resp
		}
		result = maps.Clone(resp.Result.(map[string]any))
	default:
		return refused(&rpcError{Code: codeMethodNotFound, Message: "method not found: " + req.Method})
	}
	result["resultType"] = "complete"
	result["_meta"] = map[string]any{"io.modelcontextprotocol/serverInfo": serverInfo()}
	return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result}
}

func serverInfo() map[string]any {
	return map[string]any{"name": "open-board", "title": "Open-Board", "version": ServerVersion}
}

// postStateless answers one stateless request over HTTP. ok is false when the
// request is of an earlier revision.
func (h *HTTPHandler) postStateless(w http.ResponseWriter, r *http.Request, req rpcRequest) (ok bool) {
	meta := req.meta()
	if meta.Version == "" && r.Header.Get("MCP-Protocol-Version") != statelessVersion {
		return false
	}
	resp := rpcResponse{JSONRPC: "2.0", ID: req.ID}
	if resp.Error = checkHeaders(r.Header, req, meta); resp.Error == nil {
		resp.Error = meta.refuse()
	}
	if resp.Error == nil {
		resp = h.stateless(r, meta.Client.Name).handleStateless(r.Context(), req, meta)
	}
	status := http.StatusOK
	if resp.Error != nil {
		status = http.StatusBadRequest
		if resp.Error.Code == codeMethodNotFound {
			status = http.StatusNotFound
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(resp)
	return true
}

// checkHeaders refuses a request whose headers tell a proxy something else than
// its body tells this server.
func checkHeaders(header http.Header, req rpcRequest, meta requestMeta) *rpcError {
	want := map[string]string{"MCP-Protocol-Version": meta.Version, "Mcp-Method": req.Method}
	if req.Method == "tools/call" {
		var p struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(req.Params, &p)
		want["Mcp-Name"] = p.Name
	}
	for name, body := range want {
		got := header.Get(name)
		if name == "Mcp-Name" {
			if coded, ok := strings.CutPrefix(got, "=?base64?"); ok && strings.HasSuffix(coded, "?=") {
				if plain, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(coded, "?=")); err == nil {
					got = string(plain)
				}
			}
		}
		if got != body || got == "" {
			return &rpcError{Code: codeHeaderMismatch,
				Message: fmt.Sprintf("Header mismatch: %s header value %q does not match body value %q", name, got, body)}
		}
	}
	return nil
}

// stateless returns the state kept for a board name: its approvals and the room
// it last read belong to the name, not to a connection.
func (h *HTTPHandler) stateless(r *http.Request, client string) *session {
	s := h.newSession(r)
	name := s.agent
	if name == "" {
		name = SanitizeName(client)
	}
	// Session ids are hexadecimal, so no key can be one.
	key := "name:" + s.c.Channel + "/" + name
	if known := h.lookup(key); known != nil {
		return known
	}
	h.keep(key, s)
	return s
}
