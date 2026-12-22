package main

import (
	"encoding/json"
	"fmt"
	"strings"
)

// approvalPayload is the part of an approval.* event agentctl shows.
type approvalPayload struct {
	RequestID json.RawMessage `json:"request_id"`
	ExpiresAt string          `json:"expires_at"`
	Decision  string          `json:"decision"`
	DecidedBy string          `json:"decided_by"`
	Actor     string          `json:"actor"`
	Reason    string          `json:"reason"`
	Kind      string          `json:"kind"`
	Questions []struct {
		ID       string `json:"id"`
		Question string `json:"question"`
	} `json:"questions"`
	Answers         map[string][]string `json:"answers"`
	DeliveryUnknown bool                `json:"delivery_unknown"`
	Summary         struct {
		ToolName string `json:"tool_name"`
		Command  string `json:"command"`
		FilePath string `json:"file_path"`
		Message  string `json:"message"`
	} `json:"summary"`
	// Provider-derived control.approval.request fields.
	Request struct {
		Subtype string `json:"subtype"`
	} `json:"request"`
}

// isProviderApprovalRequest reports whether a provider control.approval.request
// asks for a decision. Claude sends other control requests under that type.
func isProviderApprovalRequest(e streamEvent) bool {
	var p approvalPayload
	_ = json.Unmarshal(e.Payload, &p)
	return p.Request.Subtype == "" || p.Request.Subtype == "can_use_tool"
}

// approvalText renders an AgentD approval or question lifecycle event in one
// line, or "" for any other event.
func approvalText(e streamEvent) string {
	if strings.HasPrefix(e.Type, "question.") {
		return questionText(e)
	}
	if !strings.HasPrefix(e.Type, "approval.") {
		return ""
	}
	var p approvalPayload
	_ = json.Unmarshal(e.Payload, &p)
	text := string(p.RequestID)
	if p.Kind == "question" && e.Type == "approval.requested" {
		text += " (question)"
	}
	switch e.Type {
	case "approval.requested":
		what := p.Summary.ToolName
		detail := p.Summary.Command
		if detail == "" {
			detail = p.Summary.FilePath
		}
		if detail == "" {
			detail = p.Summary.Message
		}
		if r := []rune(detail); len(r) > 120 {
			detail = string(r[:117]) + "..."
		}
		if what != "" && detail != "" {
			what += ": " + detail
		} else if detail != "" {
			what = detail
		}
		if what != "" {
			text += " " + what
		}
		if p.ExpiresAt != "" {
			text += fmt.Sprintf(" (expires %s)", p.ExpiresAt)
		}
	case "approval.resolved":
		text += " " + p.Decision
		if p.Actor != "" {
			text += " by " + p.Actor
		}
		if p.DeliveryUnknown {
			text += " (delivery unknown)"
		}
	case "approval.expired":
		text += " declined by agentd"
	case "approval.cancelled":
		text += " " + p.Reason
	}
	return text
}

// questionText renders a question.* event: the first question when asked,
// how many questions were answered, or how it ended.
func questionText(e streamEvent) string {
	var p approvalPayload
	_ = json.Unmarshal(e.Payload, &p)
	text := string(p.RequestID)
	switch e.Type {
	case "question.requested":
		if len(p.Questions) > 0 {
			q := p.Questions[0].Question
			if r := []rune(q); len(r) > 120 {
				q = string(r[:117]) + "..."
			}
			text += " " + q
			if more := len(p.Questions) - 1; more > 0 {
				text += fmt.Sprintf(" (+%d more)", more)
			}
		}
		if p.ExpiresAt != "" {
			text += fmt.Sprintf(" (expires %s)", p.ExpiresAt)
		}
	case "question.answered":
		if p.Decision == "answer" {
			text += fmt.Sprintf(" answered %d", len(p.Answers))
		} else {
			text += " " + p.Decision
		}
		if p.Actor != "" {
			text += " by " + p.Actor
		}
		if p.DeliveryUnknown {
			text += " (delivery unknown)"
		}
	case "question.expired":
		text += " declined by agentd"
	case "question.cancelled":
		text += " " + p.Reason
	default:
		return ""
	}
	return text
}
