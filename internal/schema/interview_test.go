package schema

import (
	"errors"
	"strings"
	"testing"
)

func validSet() QuestionSet {
	return QuestionSet{Groups: []QuestionGroup{{
		ID:    "machine",
		Title: "Machine",
		Questions: []Question{
			{ID: "name", Title: "Machine name", Kind: KindText, Default: "lab-01", Pattern: `[a-z0-9-]+`, Required: true, Quick: true},
			{ID: "purpose", Title: "Purpose", Kind: KindSelect, Default: "agent-host", Options: []Option{{Value: "agent-host"}, {Value: "developer"}}},
			{ID: "token", Title: "Auth key", Kind: KindSecret},
			{ID: "ssh", Title: "Enable SSH", Kind: KindConfirm, Default: ConfirmNo},
		},
	}}}
}

func TestQuestionSetValidate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		mutate func(*QuestionSet)
		want   string
	}{
		{name: "valid", mutate: func(*QuestionSet) {}},
		{name: "no groups", mutate: func(s *QuestionSet) { s.Groups = nil }, want: "groups: no groups"},
		{name: "empty group", mutate: func(s *QuestionSet) { s.Groups[0].Questions = nil }, want: "no questions"},
		{name: "duplicate group", mutate: func(s *QuestionSet) {
			s.Groups = append(s.Groups, QuestionGroup{ID: "machine", Questions: []Question{{ID: "x", Title: "X", Kind: KindText}}})
		}, want: "duplicate machine"},
		{name: "duplicate question", mutate: func(s *QuestionSet) { s.Groups[0].Questions[1].ID = "name" }, want: "duplicate name"},
		{name: "empty title", mutate: func(s *QuestionSet) { s.Groups[0].Questions[0].Title = " " }, want: "title: empty"},
		{name: "unknown kind", mutate: func(s *QuestionSet) { s.Groups[0].Questions[0].Kind = "slider" }, want: "unknown kind"},
		{name: "secret default", mutate: func(s *QuestionSet) { s.Groups[0].Questions[2].Default = "x" }, want: "a secret has no default"},
		{name: "select default not an option", mutate: func(s *QuestionSet) { s.Groups[0].Questions[1].Default = "server" }, want: "not among the options"},
		{name: "select without options", mutate: func(s *QuestionSet) {
			s.Groups[0].Questions[1].Options = nil
			s.Groups[0].Questions[1].Default = ""
		}, want: "a select needs options"},
		{name: "select empty option value", mutate: func(s *QuestionSet) {
			s.Groups[0].Questions[1].Options = []Option{{Value: ""}, {Value: "agent-host"}}
		}, want: "options[0].value: empty"},
		{name: "select whitespace option value", mutate: func(s *QuestionSet) {
			s.Groups[0].Questions[1].Options = []Option{{Value: "   "}, {Value: "agent-host"}}
		}, want: "options[0].value: empty"},
		{name: "select duplicate option value", mutate: func(s *QuestionSet) {
			s.Groups[0].Questions[1].Options = []Option{{Value: "agent-host"}, {Value: "agent-host"}}
		}, want: "duplicate agent-host"},
		{name: "bad confirm default", mutate: func(s *QuestionSet) { s.Groups[0].Questions[3].Default = "yes" }, want: "must be true or false"},
		{name: "bad pattern", mutate: func(s *QuestionSet) { s.Groups[0].Questions[0].Pattern = "[" }, want: "does not compile"},
		{name: "pattern on select", mutate: func(s *QuestionSet) { s.Groups[0].Questions[1].Pattern = "x" }, want: "only text questions"},
		{name: "text default fails pattern", mutate: func(s *QuestionSet) { s.Groups[0].Questions[0].Default = "Lab 01" }, want: "does not match the expected format"},
		{name: "text default fails pattern with hint", mutate: func(s *QuestionSet) {
			s.Groups[0].Questions[0].PatternHint = "lower-case only"
			s.Groups[0].Questions[0].Default = "BAD"
		}, want: "lower-case only"},
		{name: "required text whitespace default", mutate: func(s *QuestionSet) {
			s.Groups[0].Questions[0].Pattern = ""
			s.Groups[0].Questions[0].Default = "   "
		}, want: "Machine name is required"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := validSet()
			tt.mutate(&s)
			err := s.Validate()
			if tt.want == "" {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate() = %v, want it to contain %q", err, tt.want)
			}
			if !errors.Is(err, ErrQuestionSet) || !errors.Is(err, ErrValidation) {
				t.Fatalf("Validate() = %v, want ErrQuestionSet and ErrValidation", err)
			}
			var ve *ValidationError
			if !errors.As(err, &ve) || len(ve.Issues) == 0 {
				t.Fatalf("Validate() = %v, want a *ValidationError with issues", err)
			}
		})
	}
}

func TestCheckAnswer(t *testing.T) {
	t.Parallel()
	qs := validSet().Groups[0].Questions
	tests := []struct {
		name string
		q    Question
		v    string
		want string
	}{
		{name: "text ok", q: qs[0], v: "lab-02"},
		{name: "text required", q: qs[0], v: "  ", want: "Machine name is required"},
		{name: "text pattern is anchored", q: qs[0], v: "Lab 02", want: "does not match the expected format"},
		{name: "pattern hint", q: Question{Title: "N", Kind: KindText, Pattern: "[a-z]+", PatternHint: "lower-case letters only"}, v: "A", want: "lower-case letters only"},
		{name: "select ok", q: qs[1], v: "developer"},
		{name: "select unknown", q: qs[1], v: "server", want: "choose one of the listed options"},
		{name: "confirm ok", q: qs[3], v: ConfirmYes},
		{name: "confirm bad", q: qs[3], v: "maybe", want: "answer yes or no"},
		{name: "secret free", q: qs[2], v: "anything"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.q.CheckAnswer(tt.v)
			if tt.want == "" {
				if err != nil {
					t.Fatalf("CheckAnswer(%q) = %v, want nil", tt.v, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) || !errors.Is(err, ErrAnswer) {
				t.Fatalf("CheckAnswer(%q) = %v, want ErrAnswer containing %q", tt.v, err, tt.want)
			}
		})
	}
}

func TestCheckAnswerNeverEchoesValue(t *testing.T) {
	t.Parallel()
	q := Question{Title: "Auth key", Kind: KindText, Pattern: "[a-z]+"}
	const typed = "S3CRET-VALUE"
	if err := q.CheckAnswer(typed); err == nil || strings.Contains(err.Error(), typed) {
		t.Fatalf("CheckAnswer error %v must exist and not contain the answer", err)
	}
}

func TestQuestionAsked(t *testing.T) {
	t.Parallel()
	quick := Question{Quick: true}
	other := Question{}
	if !quick.Asked(InterviewQuick) || !quick.Asked(InterviewCustom) {
		t.Fatal("a quick question is asked in both modes")
	}
	if other.Asked(InterviewQuick) || !other.Asked(InterviewCustom) {
		t.Fatal("a non-quick question is asked only in custom mode")
	}
	if !ValidMode(InterviewQuick) || !ValidMode(InterviewCustom) || ValidMode("guided") {
		t.Fatal("ValidMode accepts exactly quick and custom")
	}
}

func TestQuestionDefaultValue(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		q    Question
		want string
	}{
		{name: "text default", q: Question{Kind: KindText, Default: "lab-01"}, want: "lab-01"},
		{name: "text empty", q: Question{Kind: KindText}, want: ""},
		{name: "secret empty", q: Question{Kind: KindSecret}, want: ""},
		{name: "secret ignores default", q: Question{Kind: KindSecret, Default: "nope"}, want: ""},
		{name: "confirm empty normalises to false", q: Question{Kind: KindConfirm}, want: ConfirmNo},
		{name: "confirm true", q: Question{Kind: KindConfirm, Default: ConfirmYes}, want: ConfirmYes},
		{name: "confirm false", q: Question{Kind: KindConfirm, Default: ConfirmNo}, want: ConfirmNo},
		{
			name: "select empty normalises to first option",
			q:    Question{Kind: KindSelect, Options: []Option{{Value: "agent-host"}, {Value: "developer"}}},
			want: "agent-host",
		},
		{
			name: "select explicit default",
			q:    Question{Kind: KindSelect, Default: "developer", Options: []Option{{Value: "agent-host"}, {Value: "developer"}}},
			want: "developer",
		},
		{name: "select empty without options", q: Question{Kind: KindSelect}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.q.DefaultValue(); got != tt.want {
				t.Fatalf("DefaultValue() = %q, want %q", got, tt.want)
			}
		})
	}
}
