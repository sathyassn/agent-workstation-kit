package schema

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// InterviewMode selects which questions the interview shell asks.
type InterviewMode string

const (
	// InterviewQuick asks only the questions marked Quick; every other
	// question keeps its default.
	InterviewQuick InterviewMode = "quick"
	// InterviewCustom asks every question in the set.
	InterviewCustom InterviewMode = "custom"
)

// QuestionKind is the input control a question renders as.
type QuestionKind string

const (
	// KindText is a free-text input, checked against Pattern when one is set.
	KindText QuestionKind = "text"
	// KindSecret is a masked text input. It never carries a default.
	KindSecret QuestionKind = "secret"
	// KindSelect is a choice of one value from Options.
	KindSelect QuestionKind = "select"
	// KindConfirm is a yes or no question; its values are "true" and "false".
	KindConfirm QuestionKind = "confirm"
)

// Confirm answer values.
const (
	ConfirmYes = "true"
	ConfirmNo  = "false"
)

// Sentinel errors for interview definitions and answers. They must never be
// reassigned.
var (
	// ErrQuestionSet marks a question set that cannot be rendered.
	ErrQuestionSet = errors.New("invalid question set")
	// ErrAnswer marks an answer that fails its question's validation.
	ErrAnswer = errors.New("invalid answer")
)

// Option is one choice of a select question.
type Option struct {
	Value string
	Label string
}

// Question is one interview question with its why, risk and undo notes.
type Question struct {
	ID       string
	Title    string
	Kind     QuestionKind
	Default  string
	Options  []Option
	Required bool
	// Pattern is a regular expression a text answer must match in full.
	Pattern string
	// PatternHint is the message shown when Pattern does not match.
	PatternHint string
	// Quick marks a question asked in quick mode.
	Quick bool
	Why   string
	Risk  string
	Undo  string
}

// QuestionGroup is one page of related questions.
type QuestionGroup struct {
	ID        string
	Title     string
	Questions []Question
}

// QuestionSet is the ordered list of groups the shell renders.
type QuestionSet struct {
	Groups []QuestionGroup
}

// ValidMode reports whether m is a known interview mode.
func ValidMode(m InterviewMode) bool {
	return m == InterviewQuick || m == InterviewCustom
}

// Asked reports whether the question is asked in mode m.
func (q Question) Asked(m InterviewMode) bool {
	return m == InterviewCustom || q.Quick
}

// DefaultValue returns the effective default answer for q: ConfirmNo for a
// confirm question with no explicit default, the first option's value for a
// select question with no explicit default, empty for a secret, and Default
// otherwise.
func (q Question) DefaultValue() string {
	switch q.Kind {
	case KindSecret:
		return ""
	case KindConfirm:
		if q.Default == "" {
			return ConfirmNo
		}
	case KindSelect:
		if q.Default == "" && len(q.Options) > 0 {
			return q.Options[0].Value
		}
	case KindText:
	}
	return q.Default
}

// Validate checks the question set is renderable: unique IDs, known kinds,
// non-empty unique select options, valid defaults, compilable patterns, and no
// secret defaults. It returns a *ValidationError wrapping ErrQuestionSet.
func (s QuestionSet) Validate() error {
	var issues []Issue
	seen := map[string]bool{}
	groups := map[string]bool{}
	if len(s.Groups) == 0 {
		issues = append(issues, Issue{Path: "groups", Message: "no groups"})
	}
	for gi, g := range s.Groups {
		gp := fmt.Sprintf("groups[%d]", gi)
		if g.ID == "" {
			issues = append(issues, Issue{Path: gp + ".id", Message: "empty"})
		} else if groups[g.ID] {
			issues = append(issues, Issue{Path: gp + ".id", Message: "duplicate " + g.ID})
		}
		groups[g.ID] = true
		if len(g.Questions) == 0 {
			issues = append(issues, Issue{Path: gp + ".questions", Message: "no questions"})
		}
		for qi, q := range g.Questions {
			issues = append(issues, q.check(fmt.Sprintf("%s.questions[%d]", gp, qi), seen)...)
		}
	}
	if len(issues) > 0 {
		return fmt.Errorf("%w: %w", ErrQuestionSet, &ValidationError{Issues: issues})
	}
	return nil
}

func (q Question) check(path string, seen map[string]bool) []Issue {
	var issues []Issue
	add := func(field, msg string) { issues = append(issues, Issue{Path: path + "." + field, Message: msg}) }
	switch {
	case q.ID == "":
		add("id", "empty")
	case seen[q.ID]:
		add("id", "duplicate "+q.ID)
	}
	seen[q.ID] = true
	if strings.TrimSpace(q.Title) == "" {
		add("title", "empty")
	}
	switch q.Kind {
	case KindText:
	case KindSecret:
		if q.Default != "" {
			add("default", "a secret has no default")
		}
	case KindSelect:
		if len(q.Options) == 0 {
			add("options", "a select needs options")
		}
		optSeen := make(map[string]bool, len(q.Options))
		for oi, o := range q.Options {
			op := fmt.Sprintf("options[%d].value", oi)
			switch {
			case strings.TrimSpace(o.Value) == "":
				add(op, "empty")
			case optSeen[o.Value]:
				add(op, "duplicate "+o.Value)
			default:
				optSeen[o.Value] = true
			}
		}
		if q.Default != "" && !q.hasOption(q.Default) {
			add("default", "not among the options")
		}
	case KindConfirm:
		if q.Default != "" && q.Default != ConfirmYes && q.Default != ConfirmNo {
			add("default", "must be true or false")
		}
	default:
		add("kind", fmt.Sprintf("unknown kind %q", q.Kind))
	}
	patternOK := true
	if q.Pattern != "" {
		if q.Kind != KindText {
			add("pattern", "only text questions take a pattern")
			patternOK = false
		} else if _, err := regexp.Compile(q.Pattern); err != nil {
			add("pattern", "does not compile")
			patternOK = false
		}
	}
	if q.Kind == KindText && q.Default != "" && patternOK {
		if err := q.CheckAnswer(q.Default); err != nil {
			add("default", strings.TrimPrefix(err.Error(), ErrAnswer.Error()+": "))
		}
	}
	return issues
}

func (q Question) hasOption(v string) bool {
	return slices.ContainsFunc(q.Options, func(o Option) bool { return o.Value == v })
}

// CheckAnswer validates one answer against its question. The returned error
// wraps ErrAnswer and never contains the answer itself, so a secret is not
// echoed back.
func (q Question) CheckAnswer(v string) error {
	if q.Required && strings.TrimSpace(v) == "" {
		return fmt.Errorf("%w: %s is required", ErrAnswer, q.Title)
	}
	switch q.Kind {
	case KindSelect:
		if v != "" && !q.hasOption(v) {
			return fmt.Errorf("%w: choose one of the listed options", ErrAnswer)
		}
	case KindConfirm:
		if v != "" && v != ConfirmYes && v != ConfirmNo {
			return fmt.Errorf("%w: answer yes or no", ErrAnswer)
		}
	case KindText:
		if q.Pattern != "" && v != "" {
			re, err := regexp.Compile("^(?:" + q.Pattern + ")$")
			if err != nil {
				return fmt.Errorf("%w: pattern does not compile", ErrQuestionSet)
			}
			if !re.MatchString(v) {
				hint := q.PatternHint
				if hint == "" {
					hint = "does not match the expected format"
				}
				return fmt.Errorf("%w: %s", ErrAnswer, hint)
			}
		}
	case KindSecret:
	}
	return nil
}
