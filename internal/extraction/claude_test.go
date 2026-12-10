package extraction

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/avantifellows/nex-gen-cms/internal/models"
)

var testTaxonomy = Taxonomy{
	Topics: []Option{{ID: 12, Name: "KIN - Kinematics"}, {ID: 13, Name: "DYN - Dynamics"}},
	Skills: []Option{{ID: 3, Name: "Calculation"}, {ID: 4, Name: "Conceptual"}},
}

// messageWith is what the API would return: one text block, or a refusal.
func messageWith(t *testing.T, stopReason, text string) *anthropic.BetaMessage {
	t.Helper()
	encodedText, err := json.Marshal(text)
	if err != nil {
		t.Fatalf("encode text: %v", err)
	}
	raw := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-5-5",` +
		`"content":[{"type":"text","text":` + string(encodedText) + `}],"stop_reason":"` + stopReason + `",` +
		`"usage":{"input_tokens":10,"output_tokens":20}}`
	if stopReason == "refusal" {
		raw = strings.Replace(raw, `"usage"`, `"stop_details":{"type":"refusal","category":"bio","explanation":"x"},"usage"`, 1)
	}
	var message anthropic.BetaMessage
	if err := json.Unmarshal([]byte(raw), &message); err != nil {
		t.Fatalf("build message: %v", err)
	}
	return &message
}

func answerWith(t *testing.T, problems ...problemOutput) *anthropic.BetaMessage {
	t.Helper()
	encoded, err := json.Marshal(output{Problems: problems})
	if err != nil {
		t.Fatalf("encode answer: %v", err)
	}
	return messageWith(t, "end_turn", string(encoded))
}

// extractorReturning is an extractor whose API call returns message, and records the request it was sent.
func extractorReturning(message *anthropic.BetaMessage, err error) (*ClaudeExtractor, *anthropic.BetaMessageNewParams) {
	sent := &anthropic.BetaMessageNewParams{}
	return &ClaudeExtractor{
		model: DefaultModel,
		stream: func(_ context.Context, params anthropic.BetaMessageNewParams) (*anthropic.BetaMessage, error) {
			*sent = params
			return message, err
		},
	}, sent
}

// meta is the English text of a problem, which is where the editor keeps the question, options and answers.
func meta(extracted Extracted) models.ProbMetaData { return extracted.Problem.LangVersions[0].MetaData }

func optionsOf(extracted Extracted) []string {
	var options []string
	for _, option := range meta(extracted).Options {
		options = append(options, string(option))
	}
	return options
}

func solutionOf(extracted Extracted) string {
	if solutions := meta(extracted).Solutions; len(solutions) > 0 {
		return string(solutions[0].Value)
	}
	return ""
}

func validSingleChoice() problemOutput {
	return problemOutput{
		Question: "What is the SI unit of force?", Subtype: SubtypeMCQSingleAnswer,
		Options: []string{"Newton", "Joule", "Watt", "Pascal"}, Answers: []string{"A"},
		Difficulty: "easy", TopicIDs: []int{12}, SkillIDs: []int{4}, AnswerSource: "pdf",
	}
}

func TestRequestHoldsThePDFAndOnlyTheChapterChoices(t *testing.T) {
	extractor, sent := extractorReturning(answerWith(t), nil)
	pdf := []byte("%PDF-1.7 some bytes")

	if _, err := extractor.Extract(context.Background(), pdf, testTaxonomy); err != nil {
		t.Fatalf("extract: %v", err)
	}

	body, err := json.Marshal(sent)
	if err != nil {
		t.Fatalf("encode request: %v", err)
	}
	request := string(body)
	for _, want := range []string{
		`"model":"claude-sonnet-5-5"`,
		`"max_tokens":64000`,
		// the PDF goes first as a base64 document block
		`"type":"document"`,
		`"media_type":"application/pdf"`,
		`"data":"` + base64.StdEncoding.EncodeToString(pdf) + `"`,
		// the chapter's topics and the skills, by id and name
		`- 12: KIN - Kinematics`,
		`- 13: DYN - Dynamics`,
		`- 3: Calculation`,
		// the answer is held to a schema whose ids can only be these
		`"type":"json_schema"`,
		`"enum":[12,13]`,
		`"enum":[3,4]`,
		`"enum":["easy","medium","hard"]`,
		`"effort":"medium"`,
		// a classifier that declines the PDF is retried on a fallback model
		`"fallbacks":"default"`,
	} {
		if !strings.Contains(request, want) {
			t.Errorf("the request is missing %q", want)
		}
	}
	if strings.Index(request, `"type":"document"`) > strings.Index(request, "Extract every problem") {
		t.Errorf("the PDF should come before the instructions")
	}
	if !slices.Contains(sent.Betas, anthropic.AnthropicBetaServerSideFallback2026_07_01) {
		t.Errorf("the fallback beta is missing: %v", sent.Betas)
	}
	// thinking is left to the model, and a forced tool is not used: neither can be set on this model
	for _, unwanted := range []string{`"thinking"`, `"tool_choice"`, `"temperature"`} {
		if strings.Contains(request, unwanted) {
			t.Errorf("the request should not set %s", unwanted)
		}
	}
}

func TestRequestForAChapterWithoutTopicsHasNoIdLimit(t *testing.T) {
	extractor, sent := extractorReturning(answerWith(t), nil)

	if _, err := extractor.Extract(context.Background(), []byte("%PDF-"), Taxonomy{}); err != nil {
		t.Fatalf("extract: %v", err)
	}

	body, _ := json.Marshal(sent)
	request := string(body)
	if !strings.Contains(request, "(none: return an empty list)") {
		t.Errorf("the prompt should say that there is nothing to choose from")
	}
	if strings.Contains(request, `"enum":[]`) {
		t.Errorf("an empty enum is not a valid schema: %s", request)
	}
}

func TestExtractBuildsEveryKindOfProblem(t *testing.T) {
	extractor, _ := extractorReturning(answerWith(t,
		problemOutput{
			Question: "Which of these are vectors?", Subtype: SubtypeMCQMultipleAnswer,
			Options: []string{"Velocity", "Speed", "Force"}, Answers: []string{"C", "A"},
			Difficulty: "medium", TopicIDs: []int{12, 13}, SkillIDs: []int{4},
			Solution: "Velocity and force have a direction.", AnswerSource: "pdf",
		},
		problemOutput{
			Question: "How many seconds in 2 minutes?", Subtype: SubtypeIntegerType,
			Answers: []string{"120"}, Difficulty: "easy", AnswerSource: "solved",
		},
		problemOutput{
			Question: "Find g in m/s².", Subtype: SubtypeNumericalAnswer,
			Answers: []string{"9.78", "9.83"}, Difficulty: "hard", HasFigure: true, AnswerSource: "pdf",
		},
		problemOutput{
			Question: "Match List-I with List-II.", Subtype: SubtypeMatrixMatch,
			Options: []string{"P-1, Q-2", "P-2, Q-1"}, Answers: []string{"b"},
			Difficulty: "medium", AnswerSource: "pdf",
		},
		validSingleChoice(),
	), nil)

	result, err := extractor.Extract(context.Background(), []byte("%PDF-"), testTaxonomy)

	if err != nil {
		t.Fatalf("extract: %v", err)
	}
	if len(result.Problems) != 5 || len(result.Rejected) != 0 {
		t.Fatalf("got %d problems and %d rejected, want 5 and 0: %+v", len(result.Problems), len(result.Rejected), result.Rejected)
	}

	multi := result.Problems[0]
	multiMeta := meta(multi)
	// letters become option numbers from 1, in ascending order, as the editor saves them
	if !slices.Equal(multiMeta.Answers, []string{"1", "3"}) {
		t.Errorf("answers = %v, want [1 3]", multiMeta.Answers)
	}
	if !slices.Equal(multi.Problem.TopicIDs, []int16{12, 13}) || !slices.Equal(multi.Problem.SkillIDs, []int16{4}) {
		t.Errorf("tags = %v %v", multi.Problem.TopicIDs, multi.Problem.SkillIDs)
	}
	if solutionOf(multi) != "<p>Velocity and force have a direction.</p>" || multi.AnswerSolved {
		t.Errorf("solution = %q, solved = %v", solutionOf(multi), multi.AnswerSolved)
	}

	integer := result.Problems[1]
	if !integer.AnswerSolved || len(meta(integer).Options) != 0 || !slices.Equal(meta(integer).Answers, []string{"120"}) {
		t.Errorf("integer problem = %+v", integer)
	}

	numerical := result.Problems[2]
	if !numerical.HasFigure || !slices.Equal(meta(numerical).Answers, []string{"9.78", "9.83"}) {
		t.Errorf("numerical problem = %+v", numerical)
	}

	matrix := result.Problems[3]
	if !slices.Equal(meta(matrix).Answers, []string{"2"}) {
		t.Errorf("matrix answers = %v, want [2]", meta(matrix).Answers)
	}

	single := result.Problems[4]
	if single.Problem.Subtype != SubtypeMCQSingleAnswer || string(meta(single).Question) != "<p>What is the SI unit of force?</p>" ||
		!slices.Equal(optionsOf(single), []string{"Newton", "Joule", "Watt", "Pascal"}) {
		t.Errorf("single choice problem = %+v", single)
	}
}

// Text from the PDF reaches the question bank, and from there teachers' screens and printed test papers, so
// nothing Claude returns is ever kept as markup.
func TestExtractNeverKeepsMarkup(t *testing.T) {
	problem := validSingleChoice()
	problem.Question = "First paragraph with \\( a < b \\) and <script>alert(1)</script>.\n\nSecond paragraph\nsecond line"
	problem.Options = []string{"<img src=x onerror=alert(1)>", "B & C", "plain", "\\( x^2 \\)"}
	problem.Solution = "<b>bold</b>"
	extractor, _ := extractorReturning(answerWith(t, problem), nil)

	result, err := extractor.Extract(context.Background(), []byte("%PDF-"), testTaxonomy)

	if err != nil || len(result.Problems) != 1 {
		t.Fatalf("extract: %v, %+v", err, result)
	}
	got := result.Problems[0]
	wantQuestion := "<p>First paragraph with \\( a &lt; b \\) and &lt;script&gt;alert(1)&lt;/script&gt;.</p>" +
		"<p>Second paragraph<br>second line</p>"
	if string(meta(got).Question) != wantQuestion {
		t.Errorf("question = %q, want %q", string(meta(got).Question), wantQuestion)
	}
	if optionsOf(got)[0] != "&lt;img src=x onerror=alert(1)&gt;" || optionsOf(got)[1] != "B &amp; C" ||
		optionsOf(got)[3] != "\\( x^2 \\)" {
		t.Errorf("options = %q", optionsOf(got))
	}
	if solutionOf(got) != "<p>&lt;b&gt;bold&lt;/b&gt;</p>" {
		t.Errorf("solution = %q", solutionOf(got))
	}
}

// A problem that the editor would not accept is listed as rejected with the reason, and the others still go on.
func TestExtractRejectsWhatCannotBeSaved(t *testing.T) {
	with := func(change func(*problemOutput)) problemOutput {
		problem := validSingleChoice()
		change(&problem)
		return problem
	}
	tests := []struct {
		name       string
		problem    problemOutput
		wantReason string
	}{
		{"empty question", with(func(p *problemOutput) { p.Question = "  " }), "question is empty"},
		{"unknown type", with(func(p *problemOutput) { p.Subtype = "comprehension" }), "not supported"},
		{"unknown difficulty", with(func(p *problemOutput) { p.Difficulty = "impossible" }), "difficulty"},
		{"one option", with(func(p *problemOutput) { p.Options = []string{"Only"} }), "between 2 and 10"},
		{"eleven options", with(func(p *problemOutput) { p.Options = make([]string, 11) }), "between 2 and 10"},
		{"empty option", with(func(p *problemOutput) { p.Options[2] = " " }), "Option C is empty"},
		{"answer outside the options", with(func(p *problemOutput) { p.Answers = []string{"E"} }), "not one of the options"},
		{"answer that is not a letter", with(func(p *problemOutput) { p.Answers = []string{"Newton"} }), "not one of the options"},
		{"no answer", with(func(p *problemOutput) { p.Answers = nil }), "no answer"},
		{"two answers to a single answer problem", with(func(p *problemOutput) { p.Answers = []string{"A", "B"} }), "exactly one"},
		{"integer with a decimal", problemOutput{Question: "q", Subtype: SubtypeIntegerType, Answers: []string{"2.5"}, Difficulty: "easy"}, "whole number"},
		{"integer with two answers", problemOutput{Question: "q", Subtype: SubtypeIntegerType, Answers: []string{"1", "2"}, Difficulty: "easy"}, "whole number"},
		{"numerical with three decimals", problemOutput{Question: "q", Subtype: SubtypeNumericalAnswer, Answers: []string{"1.234"}, Difficulty: "easy"}, "2 decimal places"},
		{"numerical with text", problemOutput{Question: "q", Subtype: SubtypeNumericalAnswer, Answers: []string{"about 5"}, Difficulty: "easy"}, "2 decimal places"},
		{"numerical with minimum above maximum", problemOutput{Question: "q", Subtype: SubtypeNumericalAnswer, Answers: []string{"5", "2"}, Difficulty: "easy"}, "minimum"},
		{"numerical with no answer", problemOutput{Question: "q", Subtype: SubtypeNumericalAnswer, Difficulty: "easy"}, "one value"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			extractor, _ := extractorReturning(answerWith(t, validSingleChoice(), test.problem), nil)

			result, err := extractor.Extract(context.Background(), []byte("%PDF-"), testTaxonomy)

			if err != nil {
				t.Fatalf("extract: %v", err)
			}
			if len(result.Problems) != 1 || len(result.Rejected) != 1 {
				t.Fatalf("got %d problems and %d rejected, want 1 and 1", len(result.Problems), len(result.Rejected))
			}
			rejected := result.Rejected[0]
			if rejected.Number != 2 || !strings.Contains(rejected.Reason, test.wantReason) {
				t.Errorf("rejected = %+v, want problem 2 with a reason containing %q", rejected, test.wantReason)
			}
		})
	}
}

// Claude can only pick ids from the lists, and the answer is checked again in case it did not.
func TestExtractDropsTopicAndSkillIdsThatDoNotExist(t *testing.T) {
	problem := validSingleChoice()
	problem.TopicIDs = []int{99, 13, 13, -1, 40000, 12}
	problem.SkillIDs = []int{77}
	extractor, _ := extractorReturning(answerWith(t, problem), nil)

	result, err := extractor.Extract(context.Background(), []byte("%PDF-"), testTaxonomy)

	if err != nil || len(result.Problems) != 1 {
		t.Fatalf("extract: %v, %+v", err, result)
	}
	if got := result.Problems[0]; !slices.Equal(got.Problem.TopicIDs, []int16{13, 12}) || len(got.Problem.SkillIDs) != 0 {
		t.Errorf("topics = %v, skills = %v; want [13 12] and none", got.Problem.TopicIDs, got.Problem.SkillIDs)
	}
}

func TestExtractWithNoProblemsIsNotAnError(t *testing.T) {
	extractor, _ := extractorReturning(answerWith(t), nil)

	result, err := extractor.Extract(context.Background(), []byte("%PDF-"), testTaxonomy)

	if err != nil || len(result.Problems) != 0 || len(result.Rejected) != 0 {
		t.Errorf("got %+v, %v; want an empty result", result, err)
	}
}

func TestExtractReportsWhyReadingFailed(t *testing.T) {
	apiDown := errors.New("connection reset")
	tests := []struct {
		name    string
		message *anthropic.BetaMessage
		err     error
		check   func(error) bool
	}{
		{"the API fails", nil, apiDown, func(err error) bool { return errors.Is(err, apiDown) }},
		{"Claude refuses", messageWith(t, "refusal", ""), nil, func(err error) bool {
			return errors.Is(err, ErrRefused) && strings.Contains(err.Error(), "bio")
		}},
		{"the answer is cut off", messageWith(t, "max_tokens", `{"problems":[`), nil, func(err error) bool { return errors.Is(err, ErrTooLong) }},
		{"the answer is not JSON", messageWith(t, "end_turn", "Here are your problems:"), nil, func(err error) bool {
			return err != nil && !errors.Is(err, ErrTooLong) && !errors.Is(err, ErrRefused)
		}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			extractor, _ := extractorReturning(test.message, test.err)

			result, err := extractor.Extract(context.Background(), []byte("%PDF-"), testTaxonomy)

			if result != nil || !test.check(err) {
				t.Errorf("got %+v, %v", result, err)
			}
		})
	}
}

// A server without a key still starts, and only says that reading PDFs is not set up.
func TestNewClaudeExtractorNeedsAKey(t *testing.T) {
	t.Setenv(apiKeyEnvVar, "")
	if extractor := NewClaudeExtractor(); extractor != nil {
		t.Errorf("without a key the extractor should be nil, got %T", extractor)
	}

	t.Setenv(apiKeyEnvVar, "test-key")
	t.Setenv(modelEnvVar, "")
	extractor, ok := NewClaudeExtractor().(*ClaudeExtractor)
	if !ok || extractor.model != DefaultModel {
		t.Errorf("with a key the model should be %q, got %+v", DefaultModel, extractor)
	}

	t.Setenv(modelEnvVar, "claude-opus-5-5")
	if extractor := NewClaudeExtractor().(*ClaudeExtractor); extractor.model != "claude-opus-5-5" {
		t.Errorf("ANTHROPIC_MODEL should choose the model, got %q", extractor.model)
	}
}
