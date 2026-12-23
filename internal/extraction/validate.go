package extraction

import (
	"fmt"
	"html"
	"html/template"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/avantifellows/nex-gen-cms/internal/models"
)

// problemOutput is one problem as the model returns it, before anything has been checked.
type problemOutput struct {
	Number       string   `json:"number"`
	Question     string   `json:"question"`
	Subtype      string   `json:"subtype"`
	Options      []string `json:"options"`
	Answers      []string `json:"answers"`
	Solution     string   `json:"solution"`
	Difficulty   string   `json:"difficulty"`
	TopicIDs     []int    `json:"topic_ids"`
	SkillIDs     []int    `json:"skill_ids"`
	HasFigure    bool     `json:"has_figure"`
	AnswerSource string   `json:"answer_source"`
}

// keyOutput is one entry of an answer key as the model returns it.
type keyOutput struct {
	Number   string   `json:"number"`
	Solution string   `json:"solution"`
	Answers  []string `json:"answers"`
}

type output struct {
	Problems  []problemOutput `json:"problems"`
	AnswerKey []keyOutput     `json:"answer_key"`
}

const previewRunes = 90

var (
	integerPattern = regexp.MustCompile(`^-?\d+$`)
	digitsPattern  = regexp.MustCompile(`\d+`)
	// the editor accepts at most 2 decimal places in a numerical answer
	numberPattern    = regexp.MustCompile(`^-?\d+(\.\d{1,2})?$`)
	blankLinePattern = regexp.MustCompile(`\n\s*\n`)
)

// buildResult checks every problem the model returned against what the editor would accept, and tags it only with
// topics and skills that exist. A problem that fails a check is listed as rejected, never saved half right.
func buildResult(out output, taxonomy Taxonomy) *Result {
	topicIDs := idSet(taxonomy.Topics)
	skillIDs := idSet(taxonomy.Skills)

	result := &Result{}
	for index, raw := range out.Problems {
		problem, reason := buildProblem(raw, topicIDs, skillIDs)
		if reason != "" {
			// the printed number, as the other rejections show, or the place among the problems when it has none
			number := printedNumber(raw.Number)
			if number == 0 {
				number = index + 1
			}
			result.Rejected = append(result.Rejected, Rejected{
				Number:  number,
				Reason:  reason,
				Preview: preview(raw.Question),
			})
			continue
		}
		result.Problems = append(result.Problems, *problem)
	}
	for _, entry := range out.AnswerKey {
		if number := printedNumber(entry.Number); number > 0 {
			result.Key = append(result.Key, KeyEntry{Number: number, Answers: entry.Answers, Solution: entry.Solution})
		}
	}
	return result
}

// printedNumber is the number in a label such as "7", "Q7." or "7)", and 0 when there is none.
func printedNumber(label string) int {
	digits := digitsPattern.FindString(label)
	if digits == "" || len(digits) > 5 {
		return 0
	}
	number := 0
	for _, digit := range digits {
		number = number*10 + int(digit-'0')
	}
	return number
}

// answered is how many answers the model gave, ignoring empty ones.
func answered(answers []string) []string {
	var given []string
	for _, answer := range answers {
		if strings.TrimSpace(answer) != "" {
			given = append(given, answer)
		}
	}
	return given
}

// withAnswer builds the problem again with an answer found later, in the answer key or by the model. The problem
// is checked as strictly as one that came with its answer, so an answer that does not fit is refused, with the
// reason.
func (e Extracted) withAnswer(answers []string, solution string, solved bool, taxonomy Taxonomy) (*Extracted, string) {
	raw := e.raw
	raw.Answers = answers
	if strings.TrimSpace(solution) != "" {
		raw.Solution = solution
	}
	raw.AnswerSource = "pdf"
	if solved {
		raw.AnswerSource = "solved"
	}
	completed, reason := buildProblem(raw, idSet(taxonomy.Topics), idSet(taxonomy.Skills))
	if reason != "" {
		return nil, reason
	}
	completed.Pages = e.Pages
	return completed, ""
}

// question is what the model is asked to work out for a pending problem.
func (e Extracted) question(figures map[int]Figure) Question {
	question := Question{Subtype: e.raw.Subtype, Text: e.raw.Question, Options: e.raw.Options}
	for _, number := range figureNumbers(e.raw.Question, e.raw.Options...) {
		if figure, ok := figures[number]; ok {
			question.Figures = append(question.Figures, figure)
		}
	}
	return question
}

func buildProblem(raw problemOutput, topicIDs, skillIDs map[int16]bool) (*Extracted, string) {
	question := strings.TrimSpace(raw.Question)
	if question == "" {
		return nil, "The question is empty."
	}
	if !slices.Contains(subtypes, raw.Subtype) {
		return nil, fmt.Sprintf("The problem type %q is not supported.", raw.Subtype)
	}
	if !slices.Contains(difficulties, raw.Difficulty) {
		return nil, fmt.Sprintf("The difficulty %q is not valid.", raw.Difficulty)
	}

	// A problem with no answer is not refused: the answer may be in the answer key, or the model may be asked for
	// it. Its options are still checked, since they are not going to change.
	pending := len(answered(raw.Answers)) == 0
	raw.Answers = answered(raw.Answers)

	var options, answers []string
	var reason string
	switch raw.Subtype {
	case SubtypeMCQSingleAnswer, SubtypeMCQMultipleAnswer, SubtypeMatrixMatch:
		options, reason = choiceOptions(raw)
		if reason == "" && !pending {
			answers, reason = choiceAnswers(raw)
		}
	case SubtypeIntegerType:
		if !pending {
			answers, reason = integerAnswer(raw)
		}
	case SubtypeNumericalAnswer:
		if !pending {
			answers, reason = numericalAnswer(raw)
		}
	}
	if reason != "" {
		return nil, reason
	}

	metaData := models.ProbMetaData{
		Question:  template.HTML(textToHTML(question)),
		Answers:   answers,
		Solutions: []models.Solution{},
	}
	for _, option := range options {
		metaData.Options = append(metaData.Options, template.HTML(option))
	}
	if solution := textToHTML(raw.Solution); solution != "" {
		metaData.Solutions = append(metaData.Solutions, models.Solution{Type: "text", Value: template.HTML(solution)})
	}

	return &Extracted{
		Problem: models.Problem{
			Type:            "problem",
			Subtype:         raw.Subtype,
			DifficultyLevel: raw.Difficulty,
			LangVersions:    []models.LangVersion{{LangCode: "en", MetaData: metaData}},
			TopicIDs:        keepKnown(raw.TopicIDs, topicIDs),
			SkillIDs:        keepKnown(raw.SkillIDs, skillIDs),
		},
		HasFigure:    raw.HasFigure,
		AnswerSolved: !pending && raw.AnswerSource == "solved",
		Number:       printedNumber(raw.Number),
		Pending:      pending,
		raw:          raw,
	}, ""
}

// choiceOptions checks the options of a multiple choice problem and turns them into HTML.
func choiceOptions(raw problemOutput) (options []string, reason string) {
	if len(raw.Options) < 2 || len(raw.Options) > maxOptions {
		return nil, fmt.Sprintf("It has %d options; between 2 and %d are needed.", len(raw.Options), maxOptions)
	}
	for position, option := range raw.Options {
		if strings.TrimSpace(option) == "" {
			return nil, fmt.Sprintf("Option %c is empty.", 'A'+position)
		}
		options = append(options, optionToHTML(option))
	}
	return options, ""
}

// choiceAnswers turns the answers of a multiple choice problem into option numbers from 1 in ascending order, as
// the editor saves them. An answer is the letter of an option, or its number as an answer key prints it: options
// are labelled by position, so "B" and "2" both mean the second.
func choiceAnswers(raw problemOutput) (answers []string, reason string) {
	var numbers []int
	for _, answer := range raw.Answers {
		label := strings.ToUpper(strings.Trim(strings.TrimSpace(answer), "().[] "))
		number := 0
		switch {
		case len(label) == 1 && label[0] >= 'A' && label[0] <= 'Z':
			number = int(label[0]-'A') + 1
		case integerPattern.MatchString(label) && len(label) <= 2:
			number = printedNumber(label)
		}
		if number < 1 || number > len(raw.Options) {
			return nil, fmt.Sprintf("The answer %q is not one of the options.", answer)
		}
		if !slices.Contains(numbers, number) {
			numbers = append(numbers, number)
		}
	}
	slices.Sort(numbers)

	if len(numbers) == 0 {
		return nil, "It has no answer."
	}
	// the editor takes one answer for a matrix match, as for a single answer problem
	if (raw.Subtype == SubtypeMCQSingleAnswer || raw.Subtype == SubtypeMatrixMatch) && len(numbers) != 1 {
		return nil, "A single answer or matrix match problem must have exactly one answer."
	}
	for _, number := range numbers {
		answers = append(answers, fmt.Sprint(number))
	}
	return answers, ""
}

func integerAnswer(raw problemOutput) ([]string, string) {
	if len(raw.Answers) != 1 || !integerPattern.MatchString(strings.TrimSpace(raw.Answers[0])) {
		return nil, "An integer problem needs exactly one whole number as its answer."
	}
	return []string{strings.TrimSpace(raw.Answers[0])}, ""
}

// numericalAnswer takes a single value, or a minimum and a maximum.
func numericalAnswer(raw problemOutput) ([]string, string) {
	if len(raw.Answers) < 1 || len(raw.Answers) > 2 {
		return nil, "A numerical problem needs one value, or a minimum and a maximum."
	}
	var values []string
	for _, answer := range raw.Answers {
		value := strings.TrimSpace(answer)
		if !numberPattern.MatchString(value) {
			return nil, fmt.Sprintf("The answer %q is not a number with at most 2 decimal places.", answer)
		}
		values = append(values, value)
	}
	if len(values) == 2 && parseNumber(values[0]) > parseNumber(values[1]) {
		return nil, "The minimum answer is greater than the maximum."
	}
	return values, ""
}

func parseNumber(value string) float64 {
	var number float64
	_, _ = fmt.Sscanf(value, "%g", &number)
	return number
}

func idSet(options []Option) map[int16]bool {
	set := make(map[int16]bool, len(options))
	for _, option := range options {
		set[option.ID] = true
	}
	return set
}

// keepKnown keeps the ids that exist, once each and in the order given.
func keepKnown(ids []int, known map[int16]bool) []int16 {
	var kept []int16
	for _, id := range ids {
		if id < 1 || id > 32767 {
			continue
		}
		id16 := int16(id)
		if known[id16] && !slices.Contains(kept, id16) {
			kept = append(kept, id16)
		}
	}
	return kept
}

func preview(text string) string {
	text = strings.Join(strings.Fields(figureMarker.ReplaceAllString(text, "[figure]")), " ")
	if utf8.RuneCountInString(text) <= previewRunes {
		return text
	}
	return string([]rune(text)[:previewRunes]) + "…"
}

// textToHTML turns plain text into paragraphs. Everything is escaped, so no markup written by the model, or by a
// PDF that tries to steer it, ever reaches a page: a problem is shown to teachers and printed into test PDFs.
// Math is written as \( ... \) in the text, which is how the editor keeps it.
func textToHTML(text string) string {
	text = dollarMathToParens(strings.ReplaceAll(strings.TrimSpace(text), "\r\n", "\n"))
	if text == "" {
		return ""
	}
	var paragraphs []string
	for _, paragraph := range blankLinePattern.Split(text, -1) {
		paragraph = strings.TrimSpace(paragraph)
		if paragraph == "" {
			continue
		}
		paragraphs = append(paragraphs, "<p>"+lineBreaks(paragraph)+"</p>")
	}
	return strings.Join(paragraphs, "")
}

// optionToHTML is textToHTML for an option, which is a short run of text without paragraphs.
func optionToHTML(text string) string {
	text = dollarMathToParens(strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n")))
	return lineBreaks(delimitBareLatex(text))
}

var (
	displayMathPattern  = regexp.MustCompile(`(?s)\$\$(.+?)\$\$`)
	latexCommandPattern = regexp.MustCompile(`\\[a-zA-Z]+`)
	mathDelimiters      = []string{`\(`, `\[`, `$`}
)

// delimitBareLatex puts \( and \) around an option that is LaTeX but has no math delimiters, which the model
// sometimes forgets for an option that is only a formula. Without them the page would show the raw LaTeX.
func delimitBareLatex(text string) string {
	for _, delimiter := range mathDelimiters {
		if strings.Contains(text, delimiter) {
			return text
		}
	}
	if !latexCommandPattern.MatchString(text) {
		return text
	}
	return `\(` + text + `\)`
}

func lineBreaks(text string) string {
	return strings.ReplaceAll(html.EscapeString(text), "\n", "<br>")
}

// dollarMathToParens turns $...$ and $$...$$ into \( ... \) and \[ ... \], the delimiters the app typesets. The
// model often copies the dollar signs that the PDF reader puts around formulas. A dollar sign is only taken as a
// delimiter when it pairs with another on the same line, has no space inside it and is not followed by a digit, so
// that prices such as "$5 and $10" stay as they are.
func dollarMathToParens(text string) string {
	if !strings.Contains(text, "$") {
		return text
	}
	text = displayMathPattern.ReplaceAllString(text, `\[$1\]`)

	runes := []rune(text)
	var out strings.Builder
	for i := 0; i < len(runes); i++ {
		if runes[i] != '$' || (i > 0 && runes[i-1] == '\\') {
			out.WriteRune(runes[i])
			continue
		}
		end := closingDollar(runes, i)
		if end < 0 {
			out.WriteRune(runes[i])
			continue
		}
		out.WriteString(`\(` + string(runes[i+1:end]) + `\)`)
		i = end
	}
	return out.String()
}

// closingDollar finds the dollar sign that closes the formula opened at runes[open], or -1 if there is none.
func closingDollar(runes []rune, open int) int {
	if open+1 >= len(runes) || unicode.IsSpace(runes[open+1]) || runes[open+1] == '$' {
		return -1
	}
	for j := open + 1; j < len(runes); j++ {
		switch {
		case runes[j] == '\n':
			return -1
		case runes[j] != '$' || runes[j-1] == '\\':
			continue
		case unicode.IsSpace(runes[j-1]), j+1 < len(runes) && unicode.IsDigit(runes[j+1]):
			return -1
		}
		return j
	}
	return -1
}
