package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kmpoltorak/ai-kubernetes-troubleshooter/internal/domain"
	"github.com/kmpoltorak/ai-kubernetes-troubleshooter/internal/llm"
)

const mcpInitialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{
	"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`

var mcpHTTPHeaders = []string{"Content-Type", "application/json", "Accept", "application/json, text/event-stream"}

func TestMCPReadsStoredData(t *testing.T) {
	srv := newServer(t, llm.RulesProvider{}, nil)
	ctx := t.Context()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: srv.URL + mcpPath, DisableStandaloneSSE: true, HTTPClient: &http.Client{Timeout: 15 * time.Second},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	list, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Fatalf("tool %s missing read-only hint", tool.Name)
		}
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	if want := []string{"get_incident", "get_investigation", "get_job", "get_report", "list_incidents", "list_investigations"}; !slices.Equal(names, want) {
		t.Fatalf("tools = %v, want %v", names, want)
	}
	const raw = "password=synthetic-secret"
	resp, inc := do(t, "POST", srv.URL+"/api/v1/incidents", strings.Replace(incidentBody, "Pods are repeatedly restarting", raw, 1))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("fixture create: %d %v", resp.StatusCode, inc)
	}
	incidentID := inc["id"].(string)
	incident := map[string]any{"incident_id": incidentID}
	call := func(name string, args map[string]any) (*mcp.CallToolResult, error) {
		return session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	}
	if _, err := call("submit_job", incident); err == nil || !strings.Contains(err.Error(), "unknown tool") {
		t.Fatalf("write tool call error = %v", err)
	}
	for _, tc := range []struct {
		name, want string
		args       map[string]any
	}{
		{"get_report", "completed investigation not found", incident},
		{"get_incident", "must be a UUID", map[string]any{"incident_id": "invalid"}},
		{"list_investigations", "must not be negative", map[string]any{"incident_id": incidentID, "offset": -1}},
	} {
		out, err := call(tc.name, tc.args)
		if err != nil || !out.IsError || !strings.Contains(out.Content[0].(*mcp.TextContent).Text, tc.want) {
			t.Fatalf("%s failure = %v, %v, want %q", tc.name, out, err, tc.want)
		}
	}
	path := "/api/v1/incidents/" + incidentID
	resp, result := do(t, "POST", srv.URL+path+"/investigate", `{"scenario":"oom_killed"}`)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("fixture investigation: %d %v", resp.StatusCode, result)
	}
	jobPath := resp.Header.Get("Location")
	jobID := strings.TrimPrefix(jobPath, path+"/jobs/")
	invID := result["investigation"].(map[string]any)["id"].(string)
	for _, tc := range []struct {
		name, path string
		args       map[string]any
	}{
		{"list_incidents", "/api/v1/incidents?limit=1", map[string]any{"limit": 1}},
		{"get_incident", path, incident},
		{"get_report", path + "/report", incident},
		{"list_investigations", path + "/investigations?limit=1", map[string]any{"incident_id": incidentID, "limit": 1}},
		{"get_investigation", path + "/investigations/" + invID, map[string]any{"incident_id": incidentID, "investigation_id": invID}},
		{"get_job", jobPath, map[string]any{"incident_id": incidentID, "job_id": jobID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, want := do(t, "GET", srv.URL+tc.path, "")
			out, err := call(tc.name, tc.args)
			if resp.StatusCode != http.StatusOK || err != nil || out.IsError {
				t.Fatalf("MCP %s = %v, %v; GET status %d", tc.name, out, err, resp.StatusCode)
			}
			if !reflect.DeepEqual(out.StructuredContent, want) {
				t.Fatalf("MCP %s structured content differs from REST", tc.name)
			}
			data, err := json.Marshal(out)
			if err != nil || strings.Contains(string(data), "synthetic-secret") {
				t.Fatalf("invalid or unredacted tool response: %v %v", out, err)
			}
		})
	}
	if out, err := call("get_job", map[string]any{"incident_id": domain.NewID(), "job_id": jobID}); err != nil || !out.IsError {
		t.Fatalf("cross-incident job lookup = %v, %v", out, err)
	}
}

func TestMCPHTTP(t *testing.T) {
	srv := newServer(t, llm.RulesProvider{}, nil)
	const batch = `[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","id":2,"method":"ping"}]`
	for _, tc := range []struct {
		name, method, body string
		headers            []string
		status             int
	}{
		{"initialize", "POST", mcpInitialize, mcpHTTPHeaders, http.StatusOK},
		{"no batch", "POST", batch, mcpHTTPHeaders, http.StatusBadRequest},
		{"unsupported legacy version", "POST", mcpInitialize, append(mcpHTTPHeaders, mcpProtocolHeader, "2025-03-26"), http.StatusBadRequest},
		{"no SSE session", "GET", "", nil, http.StatusMethodNotAllowed},
		{"no DELETE session", "DELETE", "", nil, http.StatusMethodNotAllowed},
		{"cross origin", "POST", mcpInitialize, append(mcpHTTPHeaders, "Origin", "https://other.example.com"), http.StatusForbidden},
		{"large body", "POST", strings.Repeat(" ", maxBodyBytes+1), mcpHTTPHeaders, http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, _ := do(t, tc.method, srv.URL+mcpPath, tc.body, tc.headers...)
			if resp.StatusCode != tc.status || resp.Header.Get("Mcp-Session-Id") != "" || !strings.Contains(resp.Header.Get("Cache-Control"), "no-store") {
				t.Fatalf("status = %d, headers = %v", resp.StatusCode, resp.Header)
			}
		})
	}
	limited := newServerRPS(t, llm.RulesProvider{}, nil, 0.1)
	for _, status := range []int{http.StatusOK, http.StatusTooManyRequests} {
		if resp, _ := do(t, "POST", limited.URL+mcpPath, mcpInitialize, mcpHTTPHeaders...); resp.StatusCode != status {
			t.Fatalf("rate-limited status = %d, want %d", resp.StatusCode, status)
		}
	}
}
