package giftrequest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Tools exposed to the agent through the plugin's MCP server.
//
// There is deliberately NO submit tool. Submission is a surface action that
// requires an RM click (see hooks.json "require-human-gesture").

type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	ReadOnly    bool            `json:"readOnly"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

var ToolSpecs = []ToolSpec{
	{
		Name:        "request_gift.get_prefill_context",
		Description: "Read everything needed to prefill a gift request for a task: task, VIP profile, VIP OPS form schema, system-derived field values with provenance, 24 months of gift history and any open request. Call this first.",
		ReadOnly:    true,
		InputSchema: json.RawMessage(`{"type":"object","properties":{"task_id":{"type":"string"}},"required":["task_id"]}`),
	},
	{
		Name:        "request_gift.preview_eligibility",
		Description: "Preview the three direct-dispatch checks (tier threshold, source not Custom, no same-type gift in 12 months) for a gift type. For explanation only: the final decision is made by the system at submit time.",
		ReadOnly:    true,
		InputSchema: json.RawMessage(`{"type":"object","properties":{"task_id":{"type":"string"},"gift_type":{"type":"string"}},"required":["task_id","gift_type"]}`),
	},
	{
		Name:        "request_gift.save_draft",
		Description: "Write suggested values into the task's gift request draft shown in the right panel. Include a one-sentence evidence per field. Does not submit. Leave fields you cannot determine out; never set delivery_contact.",
		ReadOnly:    false,
		InputSchema: json.RawMessage(`{"type":"object","properties":{"task_id":{"type":"string"},"fields":{"type":"object"},"evidence":{"type":"object","additionalProperties":{"type":"string"}}},"required":["task_id","fields"]}`),
	},
}

// AgentFieldDenylist are fields the agent may not prefill.
var AgentFieldDenylist = map[string]bool{"delivery_contact": true}

type PrefillContext struct {
	Task         TaskView              `json:"task"`
	VIP          *VIPView              `json:"vip,omitempty"`
	VIPError     string                `json:"vip_error,omitempty"`
	Schema       FormSchema            `json:"schema"`
	SystemValues map[string]any        `json:"system_values"`
	Provenance   map[string]Provenance `json:"system_provenance"`
	GiftHistory  []GiftRecord          `json:"gift_history_24m"`
	OpenRequest  *OpenRequestView      `json:"open_request,omitempty"`
}

type TaskView struct {
	ID        string    `json:"id"`
	Type      string    `json:"type"`
	Signal    string    `json:"signal"`
	CreatedAt time.Time `json:"created_at"`
}

type VIPView struct {
	UID    string `json:"uid"`
	Name   string `json:"name"`
	Tier   int    `json:"tier"`
	Source string `json:"source"`
	Region string `json:"region"`
}

type OpenRequestView struct {
	ID            string         `json:"id"`
	State         State          `json:"state"`
	Round         int            `json:"round"`
	Fields        map[string]any `json:"fields"`
	ITSMTicketURL string         `json:"itsm_ticket_url,omitempty"`
	FailureReason string         `json:"failure_reason,omitempty"`
}

type Tools struct {
	Svc      *Service
	Profiles VIPProfiles
}

// Call dispatches a tool call. actor is the RM on whose behalf the agent acts.
func (t Tools) Call(ctx context.Context, actor Actor, trace, name string, args json.RawMessage) (any, error) {
	switch name {
	case "request_gift.get_prefill_context":
		var in struct {
			TaskID string `json:"task_id"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, err
		}
		return t.prefill(ctx, actor, in.TaskID)

	case "request_gift.preview_eligibility":
		var in struct {
			TaskID   string `json:"task_id"`
			GiftType string `json:"gift_type"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, err
		}
		task, err := t.Svc.Tasks.Get(ctx, in.TaskID)
		if err != nil {
			return nil, err
		}
		if task.AssigneeRM != actor.ID {
			return nil, ErrForbidden
		}
		return t.Svc.Eligibility.Evaluate(ctx, task.UID, in.GiftType, t.Svc.Clock.Now()), nil

	case "request_gift.save_draft":
		var in struct {
			TaskID   string            `json:"task_id"`
			Fields   map[string]any    `json:"fields"`
			Evidence map[string]string `json:"evidence"`
		}
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, err
		}
		for k := range in.Fields {
			if AgentFieldDenylist[k] {
				return nil, &ValidationError{[]FieldError{{k, "agent may not prefill this field; ask the RM"}}}
			}
		}
		agent := Actor{ID: actor.ID, Kind: "agent", Permissions: actor.Permissions}
		r, err := t.Svc.SaveDraft(ctx, DraftCommand{TaskID: in.TaskID, Actor: agent, Source: SourceAI, Fields: in.Fields, Evidence: in.Evidence, TraceID: trace})
		if err != nil {
			return nil, err
		}
		return map[string]any{"request_id": r.ID, "state": r.State, "saved_fields": keys(in.Fields)}, nil
	}
	return nil, fmt.Errorf("unknown tool %q", name)
}

func (t Tools) prefill(ctx context.Context, actor Actor, taskID string) (*PrefillContext, error) {
	s := t.Svc
	task, err := s.Tasks.Get(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if task.AssigneeRM != actor.ID {
		return nil, ErrForbidden
	}
	schema, err := s.Schemas.Current(ctx)
	if err != nil {
		return nil, err
	}
	out := &PrefillContext{
		Task:         TaskView{task.ID, task.Type, task.Signal, task.CreatedAt},
		Schema:       schema,
		SystemValues: map[string]any{"uid": task.UID},
		Provenance:   map[string]Provenance{"uid": {Source: SourceSystem, Evidence: "Task " + task.ID}},
	}
	if p, err := t.Profiles.Get(ctx, task.UID); err != nil {
		out.VIPError = err.Error()
	} else {
		out.VIP = &VIPView{p.UID, p.Name, p.Tier, p.Source, p.Region}
		if p.Name != "" {
			out.SystemValues["recipient_name"] = p.Name
			out.Provenance["recipient_name"] = Provenance{Source: SourceSystem, Evidence: "VIP profile name"}
		}
	}
	if hist, err := s.Eligibility.History.List(ctx, task.UID, s.Clock.Now().AddDate(-2, 0, 0)); err == nil {
		out.GiftHistory = hist
	}
	if r, err := s.Repo.FindOpenByTask(ctx, task.ID); err == nil && r != nil {
		out.OpenRequest = &OpenRequestView{r.ID, r.State, r.Round, r.Fields, r.ITSMTicketURL, r.FailureReason}
	} else if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	return out, nil
}
