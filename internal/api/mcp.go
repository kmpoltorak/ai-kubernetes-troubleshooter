package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kmpoltorak/ai-kubernetes-troubleshooter/internal/domain"
	"github.com/kmpoltorak/ai-kubernetes-troubleshooter/internal/incidents"
	"github.com/kmpoltorak/ai-kubernetes-troubleshooter/internal/jobs"
	"github.com/kmpoltorak/ai-kubernetes-troubleshooter/internal/redact"
)

const (
	mcpPath            = "/mcp"
	mcpMinimumProtocol = "2025-06-18"
	mcpProtocolHeader  = "MCP-Protocol-Version"
)

type mcpPageArgs struct {
	Limit  int `json:"limit,omitempty" jsonschema:"Page size (default 20, maximum 100)"`
	Offset int `json:"offset,omitempty" jsonschema:"Number of results to skip"`
}

type mcpIncidentArgs struct {
	IncidentID string `json:"incident_id" jsonschema:"Incident UUID"`
}

type mcpHistoryArgs struct {
	mcpIncidentArgs
	mcpPageArgs
}

type mcpInvestigationArgs struct {
	mcpIncidentArgs
	InvestigationID string `json:"investigation_id" jsonschema:"Investigation UUID"`
}

type mcpJobArgs struct {
	mcpIncidentArgs
	JobID string `json:"job_id" jsonschema:"Job UUID"`
}

func (h *handler) mcpHandler(authEnabled bool) http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "ai-kubernetes-troubleshooter", Version: h.build.Version}, &mcp.ServerOptions{
		Capabilities:              &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
		SupportedProtocolVersions: slices.DeleteFunc(mcp.SupportedProtocolVersions(), func(v string) bool { return v < mcpMinimumProtocol }),
	})
	addMCPRead(server, h.log, "list_incidents", "List stored incident summaries, newest first.",
		func(ctx context.Context, args mcpPageArgs) (incidentPage, error) {
			return h.incidentPage(ctx, args.Limit, args.Offset)
		})
	addMCPRead(server, h.log, "get_incident", "Read a stored incident by ID.", mcpIncidentRead(h.incidents.Get))
	addMCPRead(server, h.log, "get_report", "Read the latest completed investigation, with its report and evidence.", mcpIncidentRead(h.incidents.Report))
	addMCPRead(server, h.log, "list_investigations", "List stored investigation attempts for an incident, including failures.",
		func(ctx context.Context, args mcpHistoryArgs) (incidents.InvestigationPage, error) {
			if err := validateMCPID("incident_id", args.IncidentID); err != nil {
				return incidents.InvestigationPage{}, err
			}
			return h.incidents.Investigations(ctx, args.IncidentID, args.Limit, args.Offset)
		})
	addMCPRead(server, h.log, "get_investigation", "Read a stored investigation attempt, with the evidence and report it produced.",
		func(ctx context.Context, args mcpInvestigationArgs) (domain.InvestigationRecord, error) {
			if err := errors.Join(validateMCPID("incident_id", args.IncidentID), validateMCPID("investigation_id", args.InvestigationID)); err != nil {
				return domain.InvestigationRecord{}, err
			}
			return h.incidents.Investigation(ctx, args.IncidentID, args.InvestigationID)
		})
	addMCPRead(server, h.log, "get_job", "Read the status and stored result of an existing investigation job.",
		func(ctx context.Context, args mcpJobArgs) (domain.JobRecord, error) {
			if err := errors.Join(validateMCPID("incident_id", args.IncidentID), validateMCPID("job_id", args.JobID)); err != nil {
				return domain.JobRecord{}, err
			}
			return h.jobs.Get(ctx, args.IncidentID, args.JobID)
		})
	stream := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, MaxRequestBodyBytes: maxBodyBytes, PropagateRequestCancellation: true,
	})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Keep the HTTP rate limit per MCP call by excluding legacy JSON-RPC batches.
		if r.Header.Get(mcpProtocolHeader) == "" {
			r.Header.Set(mcpProtocolHeader, mcpMinimumProtocol)
		}
		stream.ServeHTTP(w, r)
	})
	if authEnabled {
		// authenticate already checks Origin against the configured public URL.
		return handler
	}
	return http.NewCrossOriginProtection().Handler(handler)
}

func mcpIncidentRead[Out any](read func(context.Context, string) (Out, error)) func(context.Context, mcpIncidentArgs) (Out, error) {
	return func(ctx context.Context, args mcpIncidentArgs) (Out, error) {
		if err := validateMCPID("incident_id", args.IncidentID); err != nil {
			var zero Out
			return zero, err
		}
		return read(ctx, args.IncidentID)
	}
}

func validateMCPID(field, id string) error {
	if domain.IsUUID(id) {
		return nil
	}
	return &incidents.ValidationError{Field: field, Message: "must be a UUID"}
}

func addMCPRead[In, Out any](server *mcp.Server, log *slog.Logger, name, description string, read func(context.Context, In) (Out, error)) {
	mcp.AddTool(server, &mcp.Tool{
		Name: name, Description: description,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, args In) (*mcp.CallToolResult, any, error) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		out, err := read(ctx, args)
		if err == nil {
			return nil, out, nil
		}
		var validation *incidents.ValidationError
		switch {
		case errors.As(err, &validation), errors.Is(err, domain.ErrNotFound):
			return nil, nil, errors.New(redact.Text(err.Error()))
		case errors.Is(err, jobs.ErrUnavailable):
			log.WarnContext(ctx, "MCP job storage unavailable", "tool", name, "error", redact.Text(err.Error()))
			return nil, nil, jobs.ErrUnavailable
		default:
			log.WarnContext(ctx, "MCP read failed", "tool", name, "error", redact.Text(err.Error()))
			return nil, nil, errors.New("internal server error")
		}
	})
}
