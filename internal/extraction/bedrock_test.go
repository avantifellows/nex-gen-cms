package extraction

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/avantifellows/nex-gen-cms/internal/models"
)

var testTaxonomy = Taxonomy{
	Topics: []Option{{ID: 12, Name: "KIN - Kinematics"}, {ID: 13, Name: "DYN - Dynamics"}},
	Skills: []Option{{ID: 3, Name: "Calculation"}, {ID: 4, Name: "Conceptual"}},
}

// reply is what the fake Bedrock answers with: the model's text and why it stopped, or an error.
type reply struct {
	stop types.StopReason
	text string
	err  error
	// noMessage answers with an output that holds no message
	noMessage bool
	// citedText answers with the text as a citations block, which is how a model answers when citations are on
	citedText bool
}

// replyWith is Bedrock's answer to a request that went well. finishReason is "stop", "length" or "content_filter".
func replyWith(t *testing.T, finishReason, text string) reply {
	t.Helper()
	stops := map[string]types.StopReason{
		"stop": types.StopReasonEndTurn, "length": types.StopReasonMaxTokens, "content_filter": types.StopReasonContentFiltered,
	}
	stop, ok := stops[finishReason]
	if !ok {
		t.Fatalf("unknown finish reason %q", finishReason)
	}
	return reply{stop: stop, text: text}
}

func answerWith(t *testing.T, problems ...problemOutput) reply {
	t.Helper()
	encoded, err := json.Marshal(output{Problems: problems})
	if err != nil {
		t.Fatalf("encode answer: %v", err)
	}
	return replyWith(t, "stop", string(encoded))
}

// sentRequest is the last call that the fake Bedrock received.
type sentRequest struct {
	input *bedrockruntime.ConverseInput
	// body is every piece of text in the call, the instructions first
	body string
}

// document is the PDF in the call, or nil when there is none.
func (s *sentRequest) document() *types.DocumentBlock {
	for _, message := range s.input.Messages {
		for _, block := range message.Content {
			if document, ok := block.(*types.ContentBlockMemberDocument); ok {
				return &document.Value
			}
		}
	}
	return nil
}

// fakeBedrock stands in for Bedrock. It answers with what respond says, or with the same reply every time.
type fakeBedrock struct {
	mu      sync.Mutex
	reply   reply
	respond func(sent *sentRequest) reply
	calls   int
	sent    sentRequest
}

func (f *fakeBedrock) Converse(ctx context.Context, input *bedrockruntime.ConverseInput, _ ...func(*bedrockruntime.Options)) (*bedrockruntime.ConverseOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var body []string
	for _, block := range input.System {
		if text, ok := block.(*types.SystemContentBlockMemberText); ok {
			body = append(body, text.Value)
		}
	}
	for _, message := range input.Messages {
		for _, block := range message.Content {
			if text, ok := block.(*types.ContentBlockMemberText); ok {
				body = append(body, text.Value)
			}
		}
	}

	f.mu.Lock()
	f.calls++
	f.sent = sentRequest{input: input, body: strings.Join(body, "\n---\n")}
	answer := f.reply
	if f.respond != nil {
		answer = f.respond(&f.sent)
	}
	f.mu.Unlock()

	if answer.err != nil {
		return nil, answer.err
	}
	output := &bedrockruntime.ConverseOutput{StopReason: answer.stop}
	if !answer.noMessage {
		var block types.ContentBlock = &types.ContentBlockMemberText{Value: answer.text}
		if answer.citedText {
			// the text in two pieces, the second with its own citation
			half := len(answer.text) / 2
			block = &types.ContentBlockMemberCitationsContent{Value: types.CitationsContentBlock{Content: []types.CitationGeneratedContent{
				&types.CitationGeneratedContentMemberText{Value: answer.text[:half]},
				&types.CitationGeneratedContentMemberText{Value: answer.text[half:]},
			}}}
		}
		output.Output = &types.ConverseOutputMemberMessage{Value: types.Message{Role: types.ConversationRoleAssistant, Content: []types.ContentBlock{block}}}
	}
	return output, nil
}

// extractorReturning is an extractor that talks to a fake Bedrock, which answers with r and records the call.
func extractorReturning(t *testing.T, r reply) (*BedrockExtractor, *sentRequest) {
	t.Helper()
	fake := &fakeBedrock{reply: r}
	extractor := newBedrockExtractor(fake)
	return extractor, &fake.sent
}

// meta is the English text of a problem, which is where the editor keeps the question, options and answers.
func meta(extracted Extracted) models.ProbMetaData { return extracted.Problem.LangVersions[0].MetaData }

func optionsOf(extracted Extracted) []string {
	options := make([]string, 0, len(meta(extracted).Options))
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
	extractor, sent := extractorReturning(t, answerWith(t))
	pdf := []byte("%PDF-1.7 some bytes")

	if _, err := extractor.Extract(context.Background(), pdf, testTaxonomy, Scope{}); err != nil {
		t.Fatalf("extract: %v", err)
	}

	input := sent.input
	if *input.ModelId != DefaultModel || *input.InferenceConfig.MaxTokens != defaultMaxOutputTokens {
		t.Errorf("model %q, max tokens %d", *input.ModelId, *input.InferenceConfig.MaxTokens)
	}
	// the PDF goes as a document, under a name of our own
	document := sent.document()
	source, _ := document.Source.(*types.DocumentSourceMemberBytes)
	if document.Citations == nil || !*document.Citations.Enabled {
		t.Errorf("citations are on by default, so that Claude reads the pages as images")
	}
	if input.OutputConfig != nil {
		t.Errorf("the schema is in the instructions unless the model is asked to enforce it")
	}
	if document == nil || document.Format != types.DocumentFormatPdf || *document.Name != documentName || source == nil || string(source.Value) != string(pdf) {
		t.Errorf("document = %+v", document)
	}
	for _, want := range []string{
		// the chapter's topics and the skills, by id and name
		`- 12: KIN - Kinematics`,
		`- 13: DYN - Dynamics`,
		`- 3: Calculation`,
		// the answer is held to a schema, given in the instructions, whose ids can only be these
		`Answer with one JSON object and nothing else`,
		`"enum":[12,13]`,
		`"enum":[3,4]`,
		`"enum":["easy","medium","hard"]`,
	} {
		if !strings.Contains(sent.body, want) {
			t.Errorf("the request is missing %q", want)
		}
	}
	// the instructions come first, then the PDF, then what to do with it
	content := input.Messages[0].Content
	if len(input.System) != 1 || len(content) != 2 {
		t.Fatalf("system blocks %d, user blocks %d", len(input.System), len(content))
	}
	if _, ok := content[0].(*types.ContentBlockMemberDocument); !ok {
		t.Errorf("the PDF should come before the text that says what to do with it")
	}
	if text, ok := content[1].(*types.ContentBlockMemberText); !ok || !strings.Contains(text.Value, "Extract every problem") {
		t.Errorf("the last block should say what to do")
	}
}

func TestStructuredOutputPutsTheSchemaInTheRequestNotTheInstructions(t *testing.T) {
	t.Setenv(structuredEnvVar, "on")
	t.Setenv(citationsEnvVar, "off")
	fake := &fakeBedrock{reply: answerWith(t)}
	extractor := newBedrockExtractor(fake)

	if _, err := extractor.Extract(context.Background(), []byte("%PDF-"), testTaxonomy, Scope{}); err != nil {
		t.Fatalf("extract: %v", err)
	}

	input := fake.sent.input
	format := input.OutputConfig.TextFormat
	schema, _ := format.Structure.(*types.OutputFormatStructureMemberJsonSchema)
	if format.Type != types.OutputFormatTypeJsonSchema || schema == nil || !strings.Contains(*schema.Value.Schema, `"enum":[12,13]`) {
		t.Errorf("output config = %+v", format)
	}
	if strings.Contains(fake.sent.body, "Answer with one JSON object") {
		t.Errorf("the instructions should not repeat the schema")
	}
	if document := fake.sent.document(); document.Citations != nil {
		t.Errorf("citations were switched off: %+v", document.Citations)
	}
	// working out answers is held to its own schema in the same way
	fake.reply = replyWith(t, "stop", `{"answers":[]}`)
	if _, err := extractor.Solve(context.Background(), []Question{{Subtype: SubtypeIntegerType, Text: "a"}}); err != nil {
		t.Fatalf("solve: %v", err)
	}
	if solved := fake.sent.input.OutputConfig; solved == nil || !strings.Contains(*solved.TextFormat.Structure.(*types.OutputFormatStructureMemberJsonSchema).Value.Schema, `"question"`) {
		t.Errorf("the answers should be held to their schema: %+v", solved)
	}
}

// With citations on, the model's text comes as a citations block, and it is read all the same.
func TestExtractReadsTheTextOfACitationsBlock(t *testing.T) {
	encoded, _ := json.Marshal(output{Problems: []problemOutput{validSingleChoice()}})
	r := replyWith(t, "stop", string(encoded))
	r.citedText = true
	extractor, _ := extractorReturning(t, r)

	result, err := extractor.Extract(context.Background(), []byte("%PDF-"), testTaxonomy, Scope{})

	if err != nil || len(result.Problems) != 1 {
		t.Errorf("got %+v, %v; want 1 problem", result, err)
	}
}

func TestRequestForAChapterWithoutTopicsHasNoIdLimit(t *testing.T) {
	extractor, sent := extractorReturning(t, answerWith(t))

	if _, err := extractor.Extract(context.Background(), []byte("%PDF-"), Taxonomy{}, Scope{}); err != nil {
		t.Fatalf("extract: %v", err)
	}

	request := sent.body
	if !strings.Contains(request, "(none: return an empty list)") {
		t.Errorf("the prompt should say that there is nothing to choose from")
	}
	if strings.Contains(request, `"enum":[]`) {
		t.Errorf("an empty enum is not a valid schema: %s", request)
	}
}

func TestExtractBuildsEveryKindOfProblem(t *testing.T) {
	extractor, _ := extractorReturning(t, answerWith(t,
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
	))

	result, err := extractor.Extract(context.Background(), []byte("%PDF-"), testTaxonomy, Scope{})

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
// nothing the model returns is ever kept as markup.
func TestExtractNeverKeepsMarkup(t *testing.T) {
	problem := validSingleChoice()
	problem.Question = "First paragraph with \\( a < b \\) and <script>alert(1)</script>.\n\nSecond paragraph\nsecond line"
	problem.Options = []string{"<img src=x onerror=alert(1)>", "B & C", "plain", "\\( x^2 \\)"}
	problem.Solution = "<b>bold</b>"
	extractor, _ := extractorReturning(t, answerWith(t, problem))

	result, err := extractor.Extract(context.Background(), []byte("%PDF-"), testTaxonomy, Scope{})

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
		{"two answers to a single answer problem", with(func(p *problemOutput) { p.Answers = []string{"A", "B"} }), "exactly one"},
		{"two answers to a matrix match problem", with(func(p *problemOutput) { p.Subtype = SubtypeMatrixMatch; p.Answers = []string{"A", "B"} }), "exactly one"},
		{"integer with a decimal", problemOutput{Question: "q", Subtype: SubtypeIntegerType, Answers: []string{"2.5"}, Difficulty: "easy"}, "whole number"},
		{"integer with two answers", problemOutput{Question: "q", Subtype: SubtypeIntegerType, Answers: []string{"1", "2"}, Difficulty: "easy"}, "whole number"},
		{"numerical with three decimals", problemOutput{Question: "q", Subtype: SubtypeNumericalAnswer, Answers: []string{"1.234"}, Difficulty: "easy"}, "2 decimal places"},
		{"numerical with text", problemOutput{Question: "q", Subtype: SubtypeNumericalAnswer, Answers: []string{"about 5"}, Difficulty: "easy"}, "2 decimal places"},
		{"numerical with minimum above maximum", problemOutput{Question: "q", Subtype: SubtypeNumericalAnswer, Answers: []string{"5", "2"}, Difficulty: "easy"}, "minimum"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			extractor, _ := extractorReturning(t, answerWith(t, validSingleChoice(), test.problem))

			result, err := extractor.Extract(context.Background(), []byte("%PDF-"), testTaxonomy, Scope{})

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

// The model can only pick ids from the lists, and the answer is checked again in case it did not.
func TestExtractDropsTopicAndSkillIdsThatDoNotExist(t *testing.T) {
	problem := validSingleChoice()
	problem.TopicIDs = []int{99, 13, 13, -1, 40000, 12}
	problem.SkillIDs = []int{77}
	extractor, _ := extractorReturning(t, answerWith(t, problem))

	result, err := extractor.Extract(context.Background(), []byte("%PDF-"), testTaxonomy, Scope{})

	if err != nil || len(result.Problems) != 1 {
		t.Fatalf("extract: %v, %+v", err, result)
	}
	if got := result.Problems[0]; !slices.Equal(got.Problem.TopicIDs, []int16{13, 12}) || len(got.Problem.SkillIDs) != 0 {
		t.Errorf("topics = %v, skills = %v; want [13 12] and none", got.Problem.TopicIDs, got.Problem.SkillIDs)
	}
}

func TestExtractWithNoProblemsIsNotAnError(t *testing.T) {
	extractor, _ := extractorReturning(t, answerWith(t))

	result, err := extractor.Extract(context.Background(), []byte("%PDF-"), testTaxonomy, Scope{})

	if err != nil || len(result.Problems) != 0 || len(result.Rejected) != 0 {
		t.Errorf("got %+v, %v; want an empty result", result, err)
	}
}

func TestExtractReportsWhyReadingFailed(t *testing.T) {
	tests := []struct {
		name  string
		reply reply
		check func(error) bool
	}{
		{"Bedrock fails", reply{err: errors.New("ServiceUnavailableException: upstream down")}, func(err error) bool {
			return err != nil && strings.Contains(err.Error(), "upstream down")
		}},
		{"the answer has no message", reply{stop: types.StopReasonEndTurn, noMessage: true}, func(err error) bool { return err != nil }},
		{"a guardrail stops it", reply{stop: types.StopReasonGuardrailIntervened}, func(err error) bool { return errors.Is(err, ErrRefused) }},
		{"a filter stops it", replyWith(t, "content_filter", ""), func(err error) bool { return errors.Is(err, ErrRefused) }},
		{"the answer is cut off", replyWith(t, "length", `{"problems":[`), func(err error) bool { return errors.Is(err, ErrTooLong) }},
		{"the answer is not JSON", replyWith(t, "stop", "Here are your problems:"), func(err error) bool {
			return err != nil && !errors.Is(err, ErrTooLong) && !errors.Is(err, ErrRefused)
		}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			extractor, _ := extractorReturning(t, test.reply)

			result, err := extractor.Extract(context.Background(), []byte("%PDF-"), testTaxonomy, Scope{})

			if result != nil || !test.check(err) {
				t.Errorf("got %+v, %v", result, err)
			}
		})
	}
}

// Some models wrap their JSON in a code fence even when asked not to; the answer is still read.
func TestExtractReadsAnAnswerInACodeFence(t *testing.T) {
	encoded, _ := json.Marshal(output{Problems: []problemOutput{validSingleChoice()}})
	extractor, _ := extractorReturning(t, replyWith(t, "stop", "```json\n"+string(encoded)+"\n```"))

	result, err := extractor.Extract(context.Background(), []byte("%PDF-"), testTaxonomy, Scope{})

	if err != nil || len(result.Problems) != 1 {
		t.Errorf("got %+v, %v; want 1 problem", result, err)
	}
}

// A canceled or timed out request stops the call, so that the caller's deadline is the one that counts.
func TestExtractStopsWhenTheContextEnds(t *testing.T) {
	extractor, _ := extractorReturning(t, answerWith(t))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := extractor.Extract(ctx, []byte("%PDF-"), testTaxonomy, Scope{}); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v, want a canceled context", err)
	}
}

func TestBedrockExtractorTakesItsModelAndLimitFromTheEnvironment(t *testing.T) {
	t.Setenv(modelEnvVar, "")
	t.Setenv(maxTokensEnvVar, "")
	t.Setenv(citationsEnvVar, "")
	t.Setenv(structuredEnvVar, "")
	extractor := newBedrockExtractor(&fakeBedrock{})
	if extractor.modelID != DefaultModel || extractor.maxTokens != defaultMaxOutputTokens || !extractor.citations || extractor.structured {
		t.Errorf("defaults: %+v", extractor)
	}

	t.Setenv(modelEnvVar, "deepseek.v3.2")
	t.Setenv(maxTokensEnvVar, "16000")
	extractor = newBedrockExtractor(&fakeBedrock{})
	if extractor.modelID != "deepseek.v3.2" || extractor.maxTokens != 16000 {
		t.Errorf("BEDROCK_MODEL_ID and BEDROCK_MAX_OUTPUT_TOKENS should be used: %q, %d", extractor.modelID, extractor.maxTokens)
	}

	t.Setenv(citationsEnvVar, "off")
	t.Setenv(structuredEnvVar, "ON")
	if extractor = newBedrockExtractor(&fakeBedrock{}); extractor.citations || !extractor.structured {
		t.Errorf("the switches should follow the environment: %+v", extractor)
	}

	t.Setenv(maxTokensEnvVar, "many")
	if extractor = newBedrockExtractor(&fakeBedrock{}); extractor.maxTokens != defaultMaxOutputTokens {
		t.Errorf("a limit that is not a number is ignored, got %d", extractor.maxTokens)
	}
}

// An option that is only a formula is shown as maths even when the model forgot the delimiters, and text that is
// already delimited, or has no LaTeX in it, is left alone.
func TestOptionsWithBareLatexGetDelimiters(t *testing.T) {
	tests := []struct{ option, want string }{
		{`\left(\frac{15l}{14},\frac{6l}{7}\right)`, `\(\left(\frac{15l}{14},\frac{6l}{7}\right)\)`},
		{`\left(l,\frac{l}{2}\right)`, `\(\left(l,\frac{l}{2}\right)\)`},
		{`\( \frac{b}{5} \)`, `\( \frac{b}{5} \)`},
		{`$x^2$`, `\(x^2\)`}, // dollar delimiters are converted, see dollarMathToParens
		{`(l, l)`, `(l, l)`},
		{`b/5`, `b/5`},
		{`Newton`, `Newton`},
	}
	for _, test := range tests {
		if got := optionToHTML(test.option); got != test.want {
			t.Errorf("optionToHTML(%q) = %q, want %q", test.option, got, test.want)
		}
	}
}

// A model that is not held to the schema can answer with the bare list of problems; that is read too.
func TestExtractReadsABareListOfProblems(t *testing.T) {
	encoded, _ := json.Marshal([]problemOutput{validSingleChoice(), validSingleChoice()})
	extractor, _ := extractorReturning(t, replyWith(t, "stop", string(encoded)))

	result, err := extractor.Extract(context.Background(), []byte("%PDF-"), testTaxonomy, Scope{})

	if err != nil || len(result.Problems) != 2 {
		t.Errorf("got %+v, %v; want 2 problems", result, err)
	}
}

// The other shapes a provider that ignores the schema has answered with.
func TestParseOutputAcceptsTheShapesModelsAnswerWith(t *testing.T) {
	problem := `{"question":"Q","subtype":"integer_type","answers":["4"],"difficulty":"easy"}`
	tests := []struct {
		name, content string
		want          int
	}{
		{"the object", `{"problems":[` + problem + `]}`, 1},
		{"the bare list", `[` + problem + `,` + problem + `]`, 2},
		{"a list holding the object", `[{"problems":[` + problem + `,` + problem + `]}]`, 2},
		{"a single problem", problem, 1},
		{"in a code fence", "```json\n[" + problem + "]\n```", 1},
		{"an empty object", `{}`, 0},
		{"another structure", `{"result":"done"}`, 0},
	}
	for _, test := range tests {
		got, err := parseOutput(test.content)
		if err != nil || len(got.Problems) != test.want {
			t.Errorf("%s: got %+v, %v; want %d problems", test.name, got, err, test.want)
		}
	}
	if _, err := parseOutput("Here are your problems:"); err == nil {
		t.Errorf("text that is not JSON should be an error")
	}
}

// The PDF reader puts formulas between dollar signs and the model copies them; the app typesets \( \) only.
func TestDollarMathBecomesParenthesisMath(t *testing.T) {
	tests := []struct{ text, want string }{
		{`$b/5$`, `\(b/5\)`},
		{`mass $m_1 = 2m$, $m_2 = 4m$ and $m_4$ are`, `mass \(m_1 = 2m\), \(m_2 = 4m\) and \(m_4\) are`},
		{`$$x^2 + y^2$$`, `\[x^2 + y^2\]`},
		{`line $a$` + "\n" + `line $b$`, `line \(a\)` + "\n" + `line \(b\)`},
		{`It costs $5 and $10 in total`, `It costs $5 and $10 in total`},
		{`a lone $ sign`, `a lone $ sign`},
		{`an escaped \$x\$ stays`, `an escaped \$x\$ stays`},
		{`already \( x \) and plain`, `already \( x \) and plain`},
		{`no maths`, `no maths`},
	}
	for _, test := range tests {
		if got := dollarMathToParens(test.text); got != test.want {
			t.Errorf("dollarMathToParens(%q) = %q, want %q", test.text, got, test.want)
		}
	}
	if got := optionToHTML(`$4b/5$`); got != `\(4b/5\)` {
		t.Errorf("an option in dollars = %q", got)
	}
	if got := textToHTML(`Find $m_4$.`); got != `<p>Find \(m_4\).</p>` {
		t.Errorf("a question in dollars = %q", got)
	}
}

// The model writes the fields in the order of the schema, so the question comes before the options, and the
// working ("solution") before the answers that must follow from it. A Go map would sort them alphabetically.
func TestSchemaFieldOrderPutsTheWorkingBeforeTheAnswers(t *testing.T) {
	encoded, err := json.Marshal(outputSchema(testTaxonomy))
	if err != nil {
		t.Fatalf("encode schema: %v", err)
	}
	// the problem's fields, which come after the answer key's in the encoded schema, whose keys are sorted
	schema := string(encoded)
	schema = schema[strings.Index(schema, `"problems":`):]

	order := []string{`"number":`, `"question":`, `"subtype":`, `"options":`, `"answer_source":`, `"solution":`, `"answers":`,
		`"difficulty":`, `"topic_ids":`, `"skill_ids":`}
	previous := -1
	for _, key := range order {
		at := strings.Index(schema, key)
		if at < 0 || at < previous {
			t.Fatalf("%s is missing or out of order in the schema: %s", key, schema)
		}
		previous = at
	}
	// everything that is written is also required, or the model may leave it out
	for _, key := range []string{"question", "options", "answer_source", "solution", "answers", "has_figure"} {
		if !strings.Contains(schema, `"`+key+`"`) {
			t.Errorf("%s is not in the schema", key)
		}
	}
}

// An answers-and-solutions section restates questions, and read on its own, a chunk would turn each of those into a
// new problem. The prompts must say that none of them is one.
func TestPromptsSayThatAnswersAndSolutionsAreNotProblems(t *testing.T) {
	for _, want := range []string{"Answer keys", "Never turn an answer, a solution or an explanation into a problem", "return an empty list of problems",
		"answer_key", "Never work out an answer yourself",
		"An entry of a solutions section is never a problem, even when its working is only a picture",
		"is still the solution", "never leave \"solution\" empty because the working is drawn",
		"never describe it in words"} {
		if !strings.Contains(systemPrompt, want) {
			t.Errorf("the system prompt is missing %q", want)
		}
	}
	if prompt := userPrompt(testTaxonomy, Scope{FirstPage: 5, OwnPages: 2}); !strings.Contains(prompt, "no problems to extract") {
		t.Errorf("a chunk's prompt should say that answer pages hold nothing to extract:\n%s", prompt)
	}
}

// A chunk of a longer document is told which pages are its own, so that every problem is read once.
func TestUserPromptTellsTheChunkWhichPagesAreItsOwn(t *testing.T) {
	tests := []struct {
		name  string
		scope Scope
		want  []string
		not   []string
	}{
		{"the whole document", Scope{}, nil, []string{"part of a longer document"}},
		{"the first chunk", Scope{FirstPage: 1, OwnPages: 2, Lookahead: true},
			[]string{"first 2 page(s) are pages 1 to 2", "page 3 of the document", "Do not extract any problem or entry that begins on that page"},
			[]string{"end of a problem or answer-key entry that began on the page before"}},
		{"a middle chunk", Scope{FirstPage: 5, OwnPages: 2, Lookahead: true},
			[]string{"pages 5 to 6", "page 7 of the document", "end of a problem or answer-key entry that began on the page before"}, nil},
		{"the last chunk", Scope{FirstPage: 9, OwnPages: 1},
			[]string{"pages 9 to 9", "end of a problem or answer-key entry that began on the page before"},
			[]string{"is only there so that you can finish"}},
	}
	for _, test := range tests {
		prompt := userPrompt(testTaxonomy, test.scope)
		for _, want := range test.want {
			if !strings.Contains(prompt, want) {
				t.Errorf("%s: the prompt is missing %q:\n%s", test.name, want, prompt)
			}
		}
		for _, not := range test.not {
			if strings.Contains(prompt, not) {
				t.Errorf("%s: the prompt should not say %q", test.name, not)
			}
		}
	}
}

// A problem with no answer printed with it is not refused: its answer may be in the key, or the model is asked.
func TestExtractLeavesAProblemWithoutAnAnswerPending(t *testing.T) {
	tests := map[string]problemOutput{
		"multiple choice": func() problemOutput {
			problem := validSingleChoice()
			problem.Number, problem.Answers, problem.AnswerSource = "Q7.", nil, "none"
			return problem
		}(),
		"integer":   {Number: "7", Question: "q", Subtype: SubtypeIntegerType, Difficulty: "easy", AnswerSource: "none"},
		"numerical": {Number: "7", Question: "q", Subtype: SubtypeNumericalAnswer, Difficulty: "easy", Answers: []string{" "}},
	}
	for name, problem := range tests {
		t.Run(name, func(t *testing.T) {
			extractor, _ := extractorReturning(t, answerWith(t, problem))

			result, err := extractor.Extract(context.Background(), []byte("%PDF-"), testTaxonomy, Scope{})

			if err != nil || len(result.Problems) != 1 || len(result.Rejected) != 0 {
				t.Fatalf("got %d problems and %d rejected, err %v", len(result.Problems), len(result.Rejected), err)
			}
			got := result.Problems[0]
			if !got.Pending || got.AnswerSolved || got.Number != 7 || len(meta(got).Answers) != 0 {
				t.Errorf("want a pending problem numbered 7 with no answers: %+v", got)
			}
		})
	}
}

// Its options are still checked, since they are not going to change when the answer is found.
func TestPendingProblemStillNeedsValidOptions(t *testing.T) {
	problem := validSingleChoice()
	problem.Answers, problem.Options = nil, []string{"Only"}
	extractor, _ := extractorReturning(t, answerWith(t, problem))

	result, _ := extractor.Extract(context.Background(), []byte("%PDF-"), testTaxonomy, Scope{})

	if len(result.Problems) != 0 || len(result.Rejected) != 1 || !strings.Contains(result.Rejected[0].Reason, "between 2 and 10") {
		t.Errorf("got %+v", result)
	}
}

// The answer key of a chunk is returned even when the chunk holds no problem, as with an "Answers and
// Solutions" section.
func TestExtractReadsTheEntriesOfAnAnswerKey(t *testing.T) {
	key := `{"problems":[],"answer_key":[{"number":"3.","solution":"Because.","answers":["(4)"]},{"number":"x","answers":["B"]},{"number":"4","answers":["B"]}]}`
	extractor, _ := extractorReturning(t, replyWith(t, "stop", key))

	result, err := extractor.Extract(context.Background(), []byte("%PDF-"), testTaxonomy, Scope{FirstPage: 6, OwnPages: 2})

	if err != nil || len(result.Problems) != 0 {
		t.Fatalf("problems %d, err %v", len(result.Problems), err)
	}
	want := []KeyEntry{{Number: 3, Answers: []string{"(4)"}, Solution: "Because."}, {Number: 4, Answers: []string{"B"}}}
	if len(result.Key) != 2 || result.Key[0].Number != want[0].Number || result.Key[0].Solution != "Because." ||
		!slices.Equal(result.Key[0].Answers, want[0].Answers) || result.Key[1].Number != 4 {
		t.Errorf("key = %+v, want %+v (an entry with no number is dropped)", result.Key, want)
	}
}

// An answer key prints the options of a problem as 1, 2, 3, 4 or as letters; the options are labeled by
// position, so both mean the same option.
func TestAnAnswerFoundLaterCanBeALetterOrAnOptionNumber(t *testing.T) {
	pending := func() Extracted {
		problem := validSingleChoice()
		problem.Answers, problem.AnswerSource = nil, "none"
		built, _ := buildProblem(problem, idSet(testTaxonomy.Topics), idSet(testTaxonomy.Skills))
		return *built
	}
	for _, answer := range []string{"B", "b", "2", "(2)", "(b)"} {
		completed, reason := pending().withAnswer([]string{answer}, "Because.", false, testTaxonomy)
		if reason != "" || !slices.Equal(meta(*completed).Answers, []string{"2"}) || completed.AnswerSolved || completed.Pending {
			t.Errorf("answer %q: %+v, %q", answer, completed, reason)
		}
		if solutionOf(*completed) != "<p>Because.</p>" {
			t.Errorf("answer %q: the solution is %q", answer, solutionOf(*completed))
		}
	}
	for _, answer := range []string{"5", "0", "E", "Newton"} {
		if _, reason := pending().withAnswer([]string{answer}, "", false, testTaxonomy); !strings.Contains(reason, "not one of the options") {
			t.Errorf("answer %q should not fit four options: %q", answer, reason)
		}
	}
	if solved, _ := pending().withAnswer([]string{"A"}, "", true, testTaxonomy); !solved.AnswerSolved {
		t.Errorf("an answer from the model is marked as solved")
	}
}

// Solving sends the questions as text, with no PDF, and gives each answer back in the order asked.
func TestSolveAnswersQuestionsAsText(t *testing.T) {
	answers := `{"answers":[{"question":2,"solution":"Two.","answers":["3"]},{"question":1,"solution":"One.","answers":["B"," "]}]}`
	extractor, sent := extractorReturning(t, replyWith(t, "stop", answers))

	worked, err := extractor.Solve(context.Background(), []Question{
		{Subtype: SubtypeMCQSingleAnswer, Text: "Pick one.", Options: []string{"x", "y"}},
		{Subtype: SubtypeIntegerType, Text: "How many?"},
	})

	if err != nil || len(worked) != 2 {
		t.Fatalf("worked %+v, err %v", worked, err)
	}
	if !slices.Equal(worked[0].Answers, []string{"B"}) || worked[0].Solution != "One." || !slices.Equal(worked[1].Answers, []string{"3"}) {
		t.Errorf("answers are not in the order asked: %+v", worked)
	}
	for _, want := range []string{"Pick one.", "B. y", "How many?"} {
		if !strings.Contains(sent.body, want) {
			t.Errorf("the request is missing %q: %s", want, sent.body)
		}
	}
	if sent.document() != nil {
		t.Errorf("no PDF should be sent to work out answers")
	}
	// no PDF means no citations, so the schema is enforced even though the PDF call keeps it in the instructions
	if sent.input.OutputConfig == nil || strings.Contains(sent.body, "Answer with one JSON object") {
		t.Errorf("the answers should be held to their schema by the request: %+v", sent.input.OutputConfig)
	}
}

// A model that reads without citations and without an enforced schema, such as Nova, is asked in the instructions.
func TestSolveKeepsTheSchemaInTheInstructionsForAModelThatCannotEnforceIt(t *testing.T) {
	t.Setenv(citationsEnvVar, "off")
	extractor, sent := extractorReturning(t, replyWith(t, "stop", `{"answers":[]}`))

	if _, err := extractor.Solve(context.Background(), []Question{{Subtype: SubtypeIntegerType, Text: "a"}}); err != nil {
		t.Fatalf("solve: %v", err)
	}

	if sent.input.OutputConfig != nil || !strings.Contains(sent.body, "Answer with one JSON object") {
		t.Errorf("the schema should be in the instructions: %+v", sent.input.OutputConfig)
	}
}

func TestSolveLeavesAQuestionUnansweredWhenTheModelSkipsIt(t *testing.T) {
	extractor, _ := extractorReturning(t, replyWith(t, "stop", `{"answers":[{"question":1,"solution":"","answers":[]}]}`))

	worked, err := extractor.Solve(context.Background(), []Question{{Subtype: SubtypeIntegerType, Text: "a"}, {Subtype: SubtypeIntegerType, Text: "b"}})

	if err != nil || len(worked) != 2 || len(worked[0].Answers) != 0 || len(worked[1].Answers) != 0 {
		t.Errorf("worked %+v, err %v", worked, err)
	}
}

func TestSolveReportsFailures(t *testing.T) {
	extractor, _ := extractorReturning(t, replyWith(t, "length", `{"answers":[`))
	if _, err := extractor.Solve(context.Background(), []Question{{Subtype: SubtypeIntegerType, Text: "a"}}); !errors.Is(err, ErrTooLong) {
		t.Errorf("a cut-off answer: err = %v", err)
	}
	extractor, _ = extractorReturning(t, replyWith(t, "stop", "not json"))
	if _, err := extractor.Solve(context.Background(), []Question{{Subtype: SubtypeIntegerType, Text: "a"}}); err == nil {
		t.Errorf("an answer that is not JSON should be an error")
	}
}

func TestSolveSendsLongListsInBatches(t *testing.T) {
	fake := &fakeBedrock{respond: func(sent *sentRequest) reply {
		count := strings.Count(sent.body, "\nQuestion ")
		var items []string
		for i := 1; i <= count; i++ {
			items = append(items, `{"question":`+string(rune('0'+i))+`,"solution":"s","answers":["1"]}`)
		}
		return reply{stop: types.StopReasonEndTurn, text: `{"answers":[` + strings.Join(items, ",") + `]}`}
	}}
	extractor := newBedrockExtractor(fake)

	questions := make([]Question, 6)
	for i := range questions {
		questions[i] = Question{Subtype: SubtypeIntegerType, Text: "q"}
	}
	worked, err := extractor.Solve(context.Background(), questions)

	if err != nil || fake.calls != 2 || len(worked) != 6 || len(worked[5].Answers) != 1 {
		t.Errorf("requests %d, worked %d, err %v", fake.calls, len(worked), err)
	}
}

// Bedrock refuses an enforced schema whose arrays have a minimum other than 0 or 1, or a maximum, so the schemas that
// are enforced must not have them; what the model returns is checked in code instead.
func TestEnforcedSchemasHaveNoArrayLimitsBedrockRefuses(t *testing.T) {
	var walk func(path string, node any)
	walk = func(path string, node any) {
		switch value := node.(type) {
		case map[string]any:
			if minimum, ok := value["minItems"]; ok && minimum != 0 && minimum != 1 {
				t.Errorf("%s: minItems %v is not accepted", path, minimum)
			}
			if _, ok := value["maxItems"]; ok {
				t.Errorf("%s: maxItems is not accepted", path)
			}
			for key, child := range value {
				walk(path+"."+key, child)
			}
		case orderedProperties:
			for _, property := range value {
				walk(path+"."+property.name, property.schema)
			}
		}
	}
	walk("solve", solveSchema())
	walk("locate", locateSchema())
	walk("problems", outputSchema(testTaxonomy))
}
