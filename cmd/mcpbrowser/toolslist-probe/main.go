// Command toolslist-probe is a manual acceptance script for the running
// mcpbrowser: it speaks MCP streamable HTTP (initialize → notifications/
// initialized → tools/list) with plain JSON-RPC and prints the result
// verbatim. Stdlib-only on purpose: the pinned go-sdk v1.9.1 ships the
// streamable transport server-side only (WP-6 note in docs/wps/wp-4-notes.md).
//
//	go run ./cmd/mcpbrowser/toolslist-probe [mcp-url]   (default http://localhost:9101/)
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

type rpcReq struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

func main() {
	base := "http://localhost:9101/"
	if len(os.Args) > 1 {
		base = os.Args[1]
	}
	p := &peer{url: base, http: http.DefaultClient}

	initRes, err := p.call(1, "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "toolslist-probe", "version": "0.1.0"},
	})
	if err != nil {
		die("initialize: %v", err)
	}
	pretty(initRes)
	if err := p.notify("notifications/initialized", map[string]any{}); err != nil {
		die("initialized notify: %v", err)
	}
	list, err := p.call(2, "tools/list", map[string]any{})
	if err != nil {
		die("tools/list: %v", err)
	}

	tools, _ := list["tools"].([]any)
	fmt.Printf("# tools: %d\n", len(tools))
	for _, tv := range tools {
		t := tv.(map[string]any)
		schema, _ := json.Marshal(t["inputSchema"])
		fmt.Printf("%-15v %v\n    inputSchema: %s\n", t["name"], t["description"], schema)
	}
}

type peer struct {
	url       string
	http      *http.Client
	sessionID string
	next      int
}

func (p *peer) call(id int, method string, params any) (map[string]any, error) {
	res, err := p.post(rpcReq{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	if err != nil {
		return nil, err
	}
	if e, ok := res["error"]; ok {
		return nil, fmt.Errorf("%v", e)
	}
	out, _ := res["result"].(map[string]any)
	if out == nil {
		return nil, fmt.Errorf("no result in %v", res)
	}
	return out, nil
}

func (p *peer) notify(method string, params any) error {
	res, err := p.post(rpcReq{JSONRPC: "2.0", Method: method, Params: params})
	if err != nil {
		return err
	}
	if e, ok := res["error"]; ok {
		return fmt.Errorf("%v", e)
	}
	return nil
}

// post sends one JSON-RPC message and decodes the reply (plain JSON or SSE).
func (p *peer) post(msg rpcReq) (map[string]any, error) {
	body, _ := json.Marshal(msg)
	req, err := http.NewRequest(http.MethodPost, p.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if p.sessionID != "" {
		req.Header.Set("Mcp-Session-Id", p.sessionID)
	}
	res, err := p.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if sid := res.Header.Get("Mcp-Session-Id"); sid != "" {
		p.sessionID = sid
	}
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 400 {
		return nil, fmt.Errorf("http %d: %s", res.StatusCode, string(raw))
	}
	if strings.Contains(res.Header.Get("Content-Type"), "event-stream") {
		var last map[string]any
		sc := bufio.NewScanner(bytes.NewReader(raw))
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			line := sc.Text()
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				var m map[string]any
				if json.Unmarshal([]byte(data), &m) == nil {
					last = m
				}
			}
		}
		if last == nil {
			return nil, fmt.Errorf("no data lines in SSE reply")
		}
		return last, nil
	}
	if len(bytes.TrimSpace(raw)) == 0 { // notifications may get 202 Accepted
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("decode %q: %w", raw, err)
	}
	return m, nil
}

func pretty(v any) {
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
}

func die(f string, a ...any) {
	fmt.Fprintf(os.Stderr, f+"\n", a...)
	os.Exit(1)
}
