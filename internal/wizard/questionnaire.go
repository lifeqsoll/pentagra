// Package wizard builds bounded, data-driven questions about infrastructure
// facts that have not already been established with reliable evidence.
package wizard

import (
	"errors"
	"fmt"
	"strings"
)

const (
	Unknown                = "unknown"
	MinimumKnownConfidence = 0.85
	maxAnswerValues        = 8
	maxAnswerValueBytes    = 32
)

var (
	ErrInvalidAnswer      = errors.New("invalid questionnaire answer")
	ErrNoPreviousQuestion = errors.New("there is no previous question")
	ErrNoPendingQuestion  = errors.New("there is no pending question")
)

type Facts map[string]Fact

type Fact struct {
	Value      string
	Confidence float64
}

type Answers map[string]Answer

type Answer struct {
	Values  []string `json:"values,omitempty"`
	Skipped bool     `json:"skipped,omitempty"`
}

type Option struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

type Question struct {
	ID          string   `json:"id"`
	Prompt      string   `json:"prompt"`
	Options     []Option `json:"options"`
	MultiSelect bool     `json:"multi_select,omitempty"`
	Default     Answer   `json:"default"`
}

type Action string

const (
	ActionAnswered Action = "answered"
	ActionSkipped  Action = "skipped"
	ActionBack     Action = "back"
	ActionComplete Action = "complete"
)

type Questionnaire struct {
	questions  []Question
	answers    Answers
	persistent Answers
	current    int
}

// New constructs the standard adaptive questionnaire. Reliable facts and
// valid saved answers are retained and omitted from the interactive prompt.
// When nonInteractive is true, unresolved fields receive their documented
// default (unknown) and no prompts remain.
func New(known Facts, saved Answers, nonInteractive bool) (Questionnaire, error) {
	definitions := standardQuestions()
	byID := make(map[string]Question, len(definitions))
	for _, question := range definitions {
		byID[question.ID] = question
	}
	answers := make(Answers, len(saved)+len(known))
	validatedSaved, err := normalizeAnswers(saved)
	if err != nil {
		return Questionnaire{}, err
	}
	for field, answer := range validatedSaved {
		answers[field] = answer
	}
	for field, fact := range known {
		question, ok := byID[field]
		if !ok {
			return Questionnaire{}, fmt.Errorf("%w: unknown fact %q", ErrInvalidAnswer, field)
		}
		if fact.Confidence < 0 || fact.Confidence > 1 {
			return Questionnaire{}, fmt.Errorf("%w: confidence for %s must be between 0 and 1", ErrInvalidAnswer, field)
		}
		if fact.Confidence < MinimumKnownConfidence || strings.EqualFold(strings.TrimSpace(fact.Value), Unknown) || strings.TrimSpace(fact.Value) == "" {
			continue
		}
		answer, err := parseValues(question, fact.Value)
		if err != nil {
			return Questionnaire{}, fmt.Errorf("%w: reliable fact %s: %v", ErrInvalidAnswer, field, err)
		}
		answers[field] = answer
	}

	questionnaire := Questionnaire{answers: answers, persistent: cloneAnswers(validatedSaved)}
	for _, question := range definitions {
		if _, answered := answers[question.ID]; answered {
			continue
		}
		if nonInteractive {
			answers[question.ID] = cloneAnswer(question.Default)
			continue
		}
		questionnaire.questions = append(questionnaire.questions, cloneQuestion(question))
	}
	return questionnaire, nil
}

func standardQuestions() []Question {
	unknown := Answer{Values: []string{Unknown}}
	return []Question{
		{ID: "operating_system", Prompt: "Operating system", Options: options(
			"ubuntu:Ubuntu", "debian:Debian", "arch:Arch Linux", "rocky:Rocky Linux", "centos:CentOS", "fedora:Fedora", "windows:Windows Server", "other:Other", "unknown:Unknown",
		), Default: unknown},
		{ID: "vpn", Prompt: "VPN or tunnel technologies", MultiSelect: true, Options: options(
			"wireguard:WireGuard", "amneziawg:AmneziaWG", "openvpn:OpenVPN", "ipsec:IPsec", "xray:Xray", "hysteria:Hysteria", "other:Other", "unknown:Unknown",
		), Default: unknown},
		{ID: "access", Prompt: "Available access", MultiSelect: true, Options: options(
			"external:External", "authenticated:Authenticated", "administrator:Administrator", "unknown:Unknown",
		), Default: unknown},
		{ID: "configuration_access", Prompt: "Configuration access", Options: options(
			"yes:Yes", "no:No", "unknown:Unknown",
		), Default: unknown},
	}
}

func options(values ...string) []Option {
	result := make([]Option, 0, len(values))
	for _, value := range values {
		parts := strings.SplitN(value, ":", 2)
		result = append(result, Option{Value: parts[0], Label: parts[1]})
	}
	return result
}

func (q Questionnaire) Questions() []Question {
	result := make([]Question, len(q.questions))
	for index, question := range q.questions {
		result[index] = cloneQuestion(question)
	}
	return result
}

func (q Questionnaire) CurrentQuestion() (Question, bool) {
	if q.current < 0 || q.current >= len(q.questions) {
		return Question{}, false
	}
	return cloneQuestion(q.questions[q.current]), true
}

func (q Questionnaire) Answers() Answers {
	result := make(Answers, len(q.answers))
	for field, answer := range q.answers {
		result[field] = cloneAnswer(answer)
	}
	return result
}

// PersistentAnswers returns saved or explicitly answered values. Generated
// non-interactive defaults and detected facts are not written as user answers.
func (q Questionnaire) PersistentAnswers() Answers { return cloneAnswers(q.persistent) }

func (q Questionnaire) Position() (int, int) {
	if len(q.questions) == 0 {
		return 0, 0
	}
	return q.current + 1, len(q.questions)
}

// RenderQuestion provides a compact terminal prompt shared by CLI and TUI.
func RenderQuestion(question Question, position, total int) string {
	var output strings.Builder
	if position > 0 && total > 0 {
		fmt.Fprintf(&output, "Question %d/%d: ", position, total)
	}
	output.WriteString(question.Prompt)
	output.WriteByte('\n')
	for _, option := range question.Options {
		fmt.Fprintf(&output, "  %-16s %s\n", option.Value, option.Label)
	}
	if question.MultiSelect {
		output.WriteString("Choose comma-separated values. ")
	}
	output.WriteString("Enter = unknown; ? = unknown; skip = skip; back = previous.\n> ")
	return output.String()
}

// Apply records an answer, skip, or back action. Empty input accepts the
// question's default, and "?" explicitly selects unknown.
func (q *Questionnaire) Apply(input string) (Action, error) {
	if q == nil || q.current >= len(q.questions) {
		return "", ErrNoPendingQuestion
	}
	input = strings.TrimSpace(input)
	if strings.EqualFold(input, "back") {
		if q.current == 0 {
			return "", ErrNoPreviousQuestion
		}
		q.current--
		return ActionBack, nil
	}
	question := q.questions[q.current]
	if strings.EqualFold(input, "skip") {
		answer := Answer{Skipped: true}
		q.answers[question.ID] = answer
		q.persistent[question.ID] = answer
		q.current++
		return q.advanceAction(ActionSkipped), nil
	}
	var answer Answer
	var err error
	switch {
	case input == "" || strings.EqualFold(input, "default"):
		answer = cloneAnswer(question.Default)
	case input == "?" || strings.EqualFold(input, Unknown):
		answer = Answer{Values: []string{Unknown}}
	default:
		answer, err = parseValues(question, input)
	}
	if err != nil {
		return "", fmt.Errorf("%w: %s: %v", ErrInvalidAnswer, question.ID, err)
	}
	q.answers[question.ID] = answer
	q.persistent[question.ID] = cloneAnswer(answer)
	q.current++
	return q.advanceAction(ActionAnswered), nil
}

func (q Questionnaire) advanceAction(action Action) Action {
	if q.current >= len(q.questions) {
		return ActionComplete
	}
	return action
}

func parseValues(question Question, input string) (Answer, error) {
	parts := strings.Split(input, ",")
	selected := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		value := strings.TrimSpace(part)
		if value == "" || len(value) > maxAnswerValueBytes {
			return Answer{}, errors.New("empty or oversized choice")
		}
		var canonical string
		for _, option := range question.Options {
			if strings.EqualFold(value, option.Value) || strings.EqualFold(value, option.Label) {
				canonical = option.Value
				break
			}
		}
		if canonical == "" {
			return Answer{}, fmt.Errorf("unsupported choice %q", value)
		}
		selected[canonical] = struct{}{}
	}
	if len(selected) == 0 || len(selected) > maxAnswerValues {
		return Answer{}, errors.New("answer must contain between 1 and 8 choices")
	}
	if !question.MultiSelect && len(selected) != 1 {
		return Answer{}, errors.New("this question accepts one choice")
	}
	if _, hasUnknown := selected[Unknown]; hasUnknown && len(selected) > 1 {
		return Answer{}, errors.New("unknown cannot be combined with another choice")
	}
	values := make([]string, 0, len(selected))
	for _, option := range question.Options {
		if _, ok := selected[option.Value]; ok {
			values = append(values, option.Value)
		}
	}
	return Answer{Values: values}, nil
}

func validateAnswer(question Question, answer Answer) (Answer, error) {
	if answer.Skipped {
		if len(answer.Values) != 0 {
			return Answer{}, errors.New("a skipped answer cannot contain values")
		}
		return Answer{Skipped: true}, nil
	}
	if len(answer.Values) == 0 {
		return Answer{}, errors.New("answer is empty")
	}
	parsed, err := parseValues(question, strings.Join(answer.Values, ","))
	if err != nil {
		return Answer{}, err
	}
	return parsed, nil
}

func normalizeAnswers(answers Answers) (Answers, error) {
	definitions := standardQuestions()
	byID := make(map[string]Question, len(definitions))
	for _, question := range definitions {
		byID[question.ID] = question
	}
	result := make(Answers, len(answers))
	for field, answer := range answers {
		question, ok := byID[field]
		if !ok {
			return nil, fmt.Errorf("%w: unknown field %q", ErrInvalidAnswer, field)
		}
		normalized, err := validateAnswer(question, answer)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %v", ErrInvalidAnswer, field, err)
		}
		result[field] = normalized
	}
	return result, nil
}

func cloneQuestion(question Question) Question {
	question.Options = append([]Option(nil), question.Options...)
	question.Default = cloneAnswer(question.Default)
	return question
}

func cloneAnswer(answer Answer) Answer {
	answer.Values = append([]string(nil), answer.Values...)
	return answer
}
