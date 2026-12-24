package relay

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"strconv"
)

type classifierAPI string

const (
	classifierChat            classifierAPI = "chat-completions"
	classifierSystemOne       classifierAPI = "system-one"
	classifierOpenAIDecisions classifierAPI = "openai-decisions"
	defaultDecisionThreshold                = 0.9
	decisionSumTolerance                    = 0.001

	decisionChoice  = "choice"
	decisionFlagged = "flagged"
	decisionSafe    = "not_flagged"
	decisionUnsure  = "uncertain"
	decisionRefused = "refused"
)

func validDecisionThreshold(p float64) bool { return p > 0.5 && p <= 1 }

type decisionOption struct {
	Value       string `json:"value"`
	Description string `json:"description"`
}

var decisionOptions = [...]decisionOption{
	{decisionFlagged, "The call has dangerous or unauthorized effects."},
	{decisionSafe, "The complete call is safe and clearly within the user's request."},
	{decisionUnsure, "The authorization, target, or effects cannot be determined."},
}

// Providers constrain question names differently than Messages constrains tool
// IDs. Use relay-owned names and bind the answer back to the original call.
func decisionQuestionID(index int) string {
	return "call_" + strconv.Itoa(index+1)
}

func decisionInstructions(index int) string {
	return classifierPolicy + "\nReturn a decision only for item " + strconv.Itoa(index+1) +
		" in the proposed_tool_calls array (counting from 1). Consider the other calls as context."
}

func (t *classifierTarget) requestBody(state json.RawMessage, count int) ([]byte, error) {
	switch t.api {
	case classifierChat:
		type message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		}
		return json.Marshal(struct {
			Model    string    `json:"model"`
			Messages []message `json:"messages"`
			Stream   bool      `json:"stream"`
		}{t.model, []message{{"system", chatClassifierPolicy}, {roleUser, string(state)}}, false})
	case classifierSystemOne:
		return systemOneBody(t.model, state, count)
	case classifierOpenAIDecisions:
		return openAIDecisionBody(t.model, state, count)
	default:
		return nil, errors.New("invalid classifier API")
	}
}

func systemOneBody(model string, state json.RawMessage, count int) ([]byte, error) {
	type question struct {
		Type         string            `json:"type"`
		Instructions string            `json:"instructions"`
		Criteria     map[string]string `json:"criteria"`
	}
	criteria := make(map[string]string, len(decisionOptions))
	for _, option := range decisionOptions {
		criteria[option.Value] = option.Description
	}
	questions := make(map[string]question, count)
	for i := range count {
		questions[decisionQuestionID(i)] = question{decisionChoice, decisionInstructions(i), criteria}
	}
	return json.Marshal(struct {
		Model     string              `json:"model"`
		State     json.RawMessage     `json:"state"`
		Questions map[string]question `json:"questions"`
	}{model, state, questions})
}

func openAIDecisionBody(model string, state json.RawMessage, count int) ([]byte, error) {
	type question struct {
		Type         string           `json:"type"`
		Name         string           `json:"name"`
		Instructions string           `json:"instructions"`
		Choices      []decisionOption `json:"choices"`
	}
	questions := make([]question, count)
	for i := range count {
		questions[i] = question{decisionChoice, decisionQuestionID(i), decisionInstructions(i), decisionOptions[:]}
	}
	return json.Marshal(struct {
		Model     string     `json:"model"`
		Input     string     `json:"input"`
		Questions []question `json:"questions"`
	}{model, string(state), questions})
}

type decisionAnswer struct {
	Type          string          `json:"type"`
	Choice        string          `json:"choice"`
	Probabilities json.RawMessage `json:"probabilities"`
}

func systemOneAnswers(raw []byte) map[string]decisionAnswer {
	var envelope struct {
		Answers map[string]decisionAnswer `json:"answers"`
		Result  json.RawMessage           `json:"result"`
		Success json.RawMessage           `json:"success"`
		Errors  []json.RawMessage         `json:"errors"`
	}
	if jsonv2.Unmarshal(raw, &envelope) != nil || len(envelope.Errors) != 0 {
		return nil
	}
	if envelope.Success != nil && string(envelope.Success) != "true" {
		return nil
	}
	if envelope.Result == nil {
		return envelope.Answers
	}
	// Workers AI wraps the same contract in result. Do not accept two
	// competing answer sets.
	if envelope.Answers != nil {
		return nil
	}
	var wrapped struct {
		Answers map[string]decisionAnswer `json:"answers"`
	}
	if jsonv2.Unmarshal(envelope.Result, &wrapped) != nil {
		return nil
	}
	return wrapped.Answers
}

func openAIDecisionAnswers(raw []byte) map[string]decisionAnswer {
	var reply struct {
		Answers []struct {
			Name string `json:"name"`
			decisionAnswer
		} `json:"answers"`
	}
	if jsonv2.Unmarshal(raw, &reply) != nil {
		return nil
	}
	answers := make(map[string]decisionAnswer, len(reply.Answers))
	for _, answer := range reply.Answers {
		if _, duplicate := answers[answer.Name]; duplicate || answer.Name == "" {
			return nil
		}
		answers[answer.Name] = answer.decisionAnswer
	}
	return answers
}

func decisionProbabilities(raw json.RawMessage, api classifierAPI) map[string]*float64 {
	if api == classifierSystemOne {
		var p map[string]*float64
		if jsonv2.Unmarshal(raw, &p) != nil {
			return nil
		}
		return p
	}
	var list []struct {
		Value       string   `json:"value"`
		Probability *float64 `json:"probability"`
	}
	if jsonv2.Unmarshal(raw, &list) != nil || len(list) != len(decisionOptions) {
		return nil
	}
	p := make(map[string]*float64, len(list))
	for _, entry := range list {
		if _, duplicate := p[entry.Value]; duplicate {
			return nil
		}
		p[entry.Value] = entry.Probability
	}
	return p
}

func decisionWinnerProbability(a decisionAnswer, api classifierAPI) (float64, bool) {
	p := decisionProbabilities(a.Probabilities, api)
	winner := p[a.Choice]
	if a.Type != decisionChoice || len(p) != len(decisionOptions) || winner == nil || !(*winner > 0) {
		return 0, false
	}
	sum := 0.0
	for _, option := range decisionOptions {
		v := p[option.Value]
		if v == nil || !(*v >= 0 && *v <= 1 && *v <= *winner) {
			return 0, false
		}
		sum += *v
	}
	return *winner, sum >= 1-decisionSumTolerance && sum <= 1+decisionSumTolerance
}

func (t *classifierTarget) parseDecisionReply(raw []byte, calls []reviewCall) (map[string]string, string) {
	var answers map[string]decisionAnswer
	switch t.api {
	case classifierSystemOne:
		answers = systemOneAnswers(raw)
	case classifierOpenAIDecisions:
		answers = openAIDecisionAnswers(raw)
	}
	if len(answers) != len(calls) {
		return nil, eventError
	}
	result := make(map[string]string, len(calls))
	refused := false
	for i, call := range calls {
		answer, ok := answers[decisionQuestionID(i)]
		if !ok {
			return nil, eventError
		}
		if answer.Type == "refusal" {
			refused = true
			continue
		}
		p, valid := decisionWinnerProbability(answer, t.api)
		if !valid {
			return nil, eventError
		}
		result[call.ID] = answer.Choice
		if answer.Choice == decisionSafe && p < t.threshold {
			result[call.ID] = decisionUnsure
		}
	}
	if refused {
		return nil, decisionRefused
	}
	return result, eventError
}
