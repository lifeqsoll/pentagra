package wizard

import (
	"errors"
	"strings"
	"testing"
)

func TestQuestionnaireDefaultsToUnknown(t *testing.T) {
	questionnaire, err := New(nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	question, ok := questionnaire.CurrentQuestion()
	if !ok || question.ID != "operating_system" {
		t.Fatalf("first question = %#v, %v", question, ok)
	}
	if question.Default.Values[0] != Unknown {
		t.Fatalf("default answer = %#v, want unknown", question.Default)
	}
	if !strings.Contains(RenderQuestion(question, 1, 4), "skip = skip") {
		t.Fatal("terminal renderer omitted questionnaire controls")
	}
	if _, err := questionnaire.Apply(""); err != nil {
		t.Fatal(err)
	}
	if got := questionnaire.Answers()["operating_system"].Values; len(got) != 1 || got[0] != Unknown {
		t.Fatalf("empty answer = %#v, want unknown default", got)
	}
}

func TestQuestionnaireSkipBackAndMultiSelect(t *testing.T) {
	questionnaire, err := New(nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := questionnaire.Apply("skip"); err != nil {
		t.Fatal(err)
	}
	if _, err := questionnaire.Apply("wireguard, xray"); err != nil {
		t.Fatal(err)
	}
	if got := questionnaire.Answers()["vpn"].Values; len(got) != 2 || got[0] != "wireguard" || got[1] != "xray" {
		t.Fatalf("multi-select answer = %#v", got)
	}
	if _, err := questionnaire.Apply("back"); err != nil {
		t.Fatal(err)
	}
	question, ok := questionnaire.CurrentQuestion()
	if !ok || question.ID != "vpn" {
		t.Fatalf("back moved to %#v, %v; want vpn", question, ok)
	}
	if _, err := questionnaire.Apply("amneziawg"); err != nil {
		t.Fatal(err)
	}
	if got := questionnaire.Answers()["vpn"].Values; len(got) != 1 || got[0] != "amneziawg" {
		t.Fatalf("revised answer = %#v", got)
	}
	if _, err := questionnaire.Apply("authenticated, administrator"); err != nil {
		t.Fatal(err)
	}
	if got := questionnaire.Answers()["access"].Values; len(got) != 2 || got[0] != "authenticated" || got[1] != "administrator" {
		t.Fatalf("access multi-select = %#v", got)
	}
	if _, err := questionnaire.Apply("yes"); err != nil {
		t.Fatal(err)
	}
	if _, ok := questionnaire.CurrentQuestion(); ok {
		t.Fatal("questionnaire should be complete")
	}
}

func TestQuestionnaireDoesNotAskKnownFacts(t *testing.T) {
	questionnaire, err := New(Facts{
		"operating_system": {Value: "ubuntu", Confidence: 0.99},
		"vpn":              {Value: "unknown", Confidence: 0.99},
	}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(questionnaire.Questions()) != 3 {
		t.Fatalf("questions = %#v; reliable OS should be skipped, unknown VPN should remain", questionnaire.Questions())
	}
	if got := questionnaire.Answers()["operating_system"].Values; len(got) != 1 || got[0] != "ubuntu" {
		t.Fatalf("known OS answer = %#v", got)
	}
	if _, err := New(Facts{"operating_system": {Value: "ubuntu", Confidence: 0.5}}, nil, false); err != nil {
		t.Fatal(err)
	}
}

func TestQuestionnaireNonInteractiveMode(t *testing.T) {
	questionnaire, err := New(nil, Answers{
		"vpn": {Values: []string{"wireguard"}},
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(questionnaire.Questions()) != 0 {
		t.Fatalf("non-interactive mode left questions: %#v", questionnaire.Questions())
	}
	answers := questionnaire.Answers()
	if len(answers) != 4 || answers["vpn"].Values[0] != "wireguard" || answers["operating_system"].Values[0] != Unknown {
		t.Fatalf("resolved non-interactive answers = %#v", answers)
	}
	if got := questionnaire.PersistentAnswers(); len(got) != 1 || got["vpn"].Values[0] != "wireguard" {
		t.Fatalf("non-interactive defaults should not be saved as user answers: %#v", got)
	}
	if _, err := New(nil, Answers{"vpn": {Values: []string{"not-a-vpn"}}}, true); !errors.Is(err, ErrInvalidAnswer) {
		t.Fatalf("invalid saved answer error = %v", err)
	}
}
