package nativeprotocol

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// ClaudeQuestionTool is the Claude Code tool that asks the user questions.
	// Under --permission-prompt-tool stdio it arrives as a can_use_tool
	// control request; the answers travel back in the tool's updatedInput.
	ClaudeQuestionTool = "AskUserQuestion"
	// CodexQuestionMethod is Codex app-server's experimental server request
	// for the request_user_input tool.
	CodexQuestionMethod = "item/tool/requestUserInput"

	// Answer bounds, per question and in total.
	MaxAnswersPerQuestion = 32
	MaxAnswerBytes        = 4096
	MaxAnswerTotalBytes   = 64 << 10
)

// Question is one question of a pending question request, as a client
// answers it. ID is Codex's question id, or the question's 1-based position
// for Claude (whose answers are keyed by the question text).
type Question struct {
	ID          string           `json:"id"`
	Header      string           `json:"header,omitempty"`
	Question    string           `json:"question"`
	Options     []QuestionOption `json:"options,omitempty"`
	MultiSelect bool             `json:"multi_select,omitempty"`
	// AllowOther is true when an answer may be free text rather than one of
	// the options.
	AllowOther bool `json:"allow_other"`
	// Secret answers are never repeated in AgentD's events.
	Secret bool `json:"secret,omitempty"`
}

// QuestionOption is one offered answer.
type QuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// ParseQuestions reads the questions of a pending question request.
func ParseQuestions(provider Provider, p PendingApproval) ([]Question, error) {
	const op = "parse_questions"
	if !p.IsQuestion() {
		return nil, newError(CodeInvalidArgument, op, "request is not a question", nil)
	}
	var out []Question
	if provider == ProviderClaude {
		var req struct {
			Input struct {
				Questions []struct {
					Question    string           `json:"question"`
					Header      string           `json:"header"`
					Options     []QuestionOption `json:"options"`
					MultiSelect bool             `json:"multiSelect"`
				} `json:"questions"`
			} `json:"input"`
		}
		if err := json.Unmarshal(p.Params, &req); err != nil {
			return nil, newError(CodeInvalidState, op, "invalid AskUserQuestion input", err)
		}
		for i, q := range req.Input.Questions {
			// Claude Code always offers a free-text answer beside the options.
			out = append(out, Question{ID: strconv.Itoa(i + 1), Header: q.Header, Question: q.Question, Options: q.Options, MultiSelect: q.MultiSelect, AllowOther: true})
		}
	} else {
		var params struct {
			Questions []struct {
				ID       string           `json:"id"`
				Header   string           `json:"header"`
				Question string           `json:"question"`
				IsOther  bool             `json:"isOther"`
				IsSecret bool             `json:"isSecret"`
				Options  []QuestionOption `json:"options"`
			} `json:"questions"`
		}
		if err := json.Unmarshal(p.Params, &params); err != nil {
			return nil, newError(CodeInvalidState, op, "invalid requestUserInput params", err)
		}
		for _, q := range params.Questions {
			out = append(out, Question{ID: q.ID, Header: q.Header, Question: q.Question, Options: q.Options,
				MultiSelect: true, AllowOther: q.IsOther || len(q.Options) == 0, Secret: q.IsSecret})
		}
	}
	if len(out) == 0 {
		return nil, newError(CodeInvalidState, op, "question request has no questions", nil)
	}
	return out, nil
}

// ValidateAnswers checks answers against the questions: at least one known
// question answered, each with 1 to 32 printable answers within the size
// bounds, a single answer unless the question is multi-select, and only
// offered labels unless the question allows free text.
func ValidateAnswers(questions []Question, answers map[string][]string) error {
	const op = "validate_answers"
	if len(answers) == 0 {
		return newError(CodeInvalidArgument, op, "answers must answer at least one question", nil)
	}
	total := 0
	for id, values := range answers {
		i := slices.IndexFunc(questions, func(q Question) bool { return q.ID == id })
		if i < 0 {
			return newError(CodeInvalidArgument, op, fmt.Sprintf("no question has id %q", id), nil)
		}
		q := questions[i]
		if len(values) == 0 || len(values) > MaxAnswersPerQuestion {
			return newError(CodeInvalidArgument, op, fmt.Sprintf("question %q needs 1 to %d answers", id, MaxAnswersPerQuestion), nil)
		}
		if len(values) > 1 && !q.MultiSelect {
			return newError(CodeInvalidArgument, op, fmt.Sprintf("question %q takes one answer", id), nil)
		}
		for _, value := range values {
			total += len(value)
			if value == "" || len(value) > MaxAnswerBytes || !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
				return newError(CodeInvalidArgument, op, fmt.Sprintf("question %q: each answer must be non-empty UTF-8 text of at most %d bytes", id, MaxAnswerBytes), nil)
			}
			if !q.AllowOther && !slices.ContainsFunc(q.Options, func(o QuestionOption) bool { return o.Label == value }) {
				return newError(CodeInvalidArgument, op, fmt.Sprintf("question %q accepts only its option labels", id), nil)
			}
		}
	}
	if total > MaxAnswerTotalBytes {
		return newError(CodeInvalidArgument, op, fmt.Sprintf("answers exceed %d bytes", MaxAnswerTotalBytes), nil)
	}
	return nil
}

// questionAnswerResponse encodes answers the way each provider reads them:
// Claude gets the tool allowed with its input plus "answers" keyed by
// question text (multi-select labels joined with ", ", as Claude Code's own
// dialog does); Codex gets answers keyed by question id.
func questionAnswerResponse(provider Provider, p PendingApproval, questions []Question, answers map[string][]string) ([]byte, error) {
	const op = "encode_question_answer"
	if provider == ProviderClaude {
		var req struct {
			Input map[string]json.RawMessage `json:"input"`
		}
		if json.Unmarshal(p.Params, &req) != nil || req.Input == nil {
			return nil, newError(CodeInvalidState, op, "invalid AskUserQuestion input", nil)
		}
		byText := map[string]string{}
		for _, q := range questions {
			if values, ok := answers[q.ID]; ok {
				byText[q.Question] = strings.Join(values, ", ")
			}
		}
		encoded, err := json.Marshal(byText)
		if err != nil {
			return nil, newError(CodeEncode, op, "encode answers", err)
		}
		input := make(map[string]json.RawMessage, len(req.Input)+1)
		for key, value := range req.Input {
			input[key] = value
		}
		input["answers"] = encoded
		return json.Marshal(map[string]any{"type": "control_response", "response": map[string]any{
			"subtype": "success", "request_id": p.RequestID,
			"response": map[string]any{"behavior": "allow", "updatedInput": input},
		}})
	}
	byID := make(map[string]any, len(answers))
	for id, values := range answers {
		byID[id] = map[string]any{"answers": values}
	}
	return json.Marshal(map[string]any{"id": p.RequestID, "result": map[string]any{"answers": byID}})
}

// QuestionSummary is the bounded copy of a question request that AgentD
// repeats in its events: at most 16 questions with 32 options each, every
// string cut to 512 bytes.
type QuestionSummary struct {
	Questions []Question `json:"questions"`
	Truncated bool       `json:"truncated,omitempty"`
}

const (
	maxSummaryQuestions = 16
	maxSummaryOptions   = 32
)

// SummarizeQuestions bounds the questions for an event. A request whose
// questions cannot be read gives an empty summary.
func SummarizeQuestions(provider Provider, p PendingApproval) QuestionSummary {
	questions, err := ParseQuestions(provider, p)
	summary := QuestionSummary{Questions: []Question{}}
	if err != nil {
		return summary
	}
	clip := func(value string) string {
		cut, truncated := clipString(value, maxApprovalSummaryField)
		summary.Truncated = summary.Truncated || truncated
		return cut
	}
	if len(questions) > maxSummaryQuestions {
		questions, summary.Truncated = questions[:maxSummaryQuestions], true
	}
	for _, q := range questions {
		q.ID, q.Header, q.Question = clip(q.ID), clip(q.Header), clip(q.Question)
		if len(q.Options) > maxSummaryOptions {
			q.Options, summary.Truncated = q.Options[:maxSummaryOptions], true
		}
		options := make([]QuestionOption, 0, len(q.Options))
		for _, o := range q.Options {
			options = append(options, QuestionOption{Label: clip(o.Label), Description: clip(o.Description)})
		}
		q.Options = options
		summary.Questions = append(summary.Questions, q)
	}
	return summary
}

// SummarizeAnswers bounds answers for an event and leaves out the answers of
// secret questions, listing only that they were answered.
func SummarizeAnswers(provider Provider, p PendingApproval, answers map[string][]string) (map[string][]string, bool) {
	questions, _ := ParseQuestions(provider, p)
	out := make(map[string][]string, len(answers))
	truncated := false
	for id, values := range answers {
		secret := slices.ContainsFunc(questions, func(q Question) bool { return q.ID == id && q.Secret })
		key, cut := clipString(id, maxApprovalSummaryField)
		truncated = truncated || cut
		if secret {
			out[key] = []string{}
			continue
		}
		kept := make([]string, 0, len(values))
		for _, value := range values {
			short, cut := clipString(value, maxApprovalSummaryField)
			truncated = truncated || cut
			kept = append(kept, short)
		}
		out[key] = kept
	}
	return out, truncated
}

func clipString(value string, limit int) (string, bool) {
	if len(value) <= limit {
		return value, false
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut], true
}
