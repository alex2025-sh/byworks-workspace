// Package mcpserver serves the plugin's three agent tools over MCP
// (streamable HTTP). It wraps giftrequest.Tools and adds nothing else: there
// is no submit tool here by design.
package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	gr "bywork.internal/plugins/request-gift/giftrequest"
)

// Identify returns the RM the agent is acting for, from the gateway-injected
// headers of the HTTP request that carried the tool call.
type Identify func(h http.Header) (actor gr.Actor, trace string, err error)

var errNoIdentity = errors.New("no gateway identity on this tool call")

// New builds an MCP server with the plugin's tools.
func New(tools gr.Tools, identify Identify, version string) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "request-gift", Version: version}, nil)
	for _, spec := range gr.ToolSpecs {
		name := spec.Name
		s.AddTool(&mcp.Tool{
			Name:        spec.Name,
			Description: spec.Description,
			InputSchema: spec.InputSchema,
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: spec.ReadOnly, IdempotentHint: spec.ReadOnly},
		}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if req.Extra == nil || req.Extra.Header == nil {
				return toolError(errNoIdentity), nil
			}
			actor, trace, err := identify(req.Extra.Header)
			if err != nil {
				return toolError(err), nil
			}
			if actor.Kind != "rm" {
				return toolError(gr.ErrForbidden), nil
			}
			args := json.RawMessage(req.Params.Arguments)
			if len(args) == 0 {
				args = json.RawMessage(`{}`)
			}
			out, err := tools.Call(ctx, actor, trace, name, args)
			if err != nil {
				return toolError(err), nil
			}
			b, err := json.Marshal(out)
			if err != nil {
				return nil, err
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}, StructuredContent: json.RawMessage(b)}, nil
		})
	}
	return s
}

// Handler serves the MCP server over streamable HTTP. It is stateless so any
// replica can answer any call; identity is read per call from the headers.
func Handler(s *mcp.Server) http.Handler {
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
}

// toolError reports a failure to the model as a tool result rather than a
// protocol error, so it can explain it to the RM.
func toolError(err error) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}
}
