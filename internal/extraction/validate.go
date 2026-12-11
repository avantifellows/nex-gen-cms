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

type output struct {
	Problems []problemOutput `json:"problems"`
}

const previewRunes = 90

var (
	integerPattern = regexp.MustCompile(`^-?\d+$`)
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
			result.Rejected = append(result.Rejected, Rejected{
				Number:  index + 1,
				Reason:  reason,
				Preview: preview(raw.Question),
			})
			continue
		}
		result.Problems = append(result.Problems, *problem)
	}
	return result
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

	var options, answers []string
	var reason string
	switch raw.Subtype {
	case SubtypeMCQSingleAnswer, SubtypeMCQMultipleAnswer, SubtypeMatrixMatch:
		options, answers, reason = choiceFields(raw)
	case SubtypeIntegerType:
		answers, reason = integerAnswer(raw)
	case SubtypeNumericalAnswer:
		answers, reason = numericalAnswer(raw)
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
		AnswerSolved: raw.AnswerSource == "solved",
	}, ""
}

// choiceFields checks the options and the answer letters of a multiple choice problem. The answers are turned
// into option numbers from 1 in ascending order, as the editor saves them.
func choiceFields(raw problemOutput) (options []string, answers []string, reason string) {
	if len(raw.Options) < 2 || len(raw.Options) > maxOptions {
		return nil, nil, fmt.Sprintf("It has %d options; between 2 and %d are needed.", len(raw.Options), maxOptions)
	}
	for position, option := range raw.Options {
		if strings.TrimSpace(option) == "" {
			return nil, nil, fmt.Sprintf("Option %c is empty.", 'A'+position)
		}
		options = append(options, optionToHTML(option))
	}

	var numbers []int
	for _, answer := range raw.Answers {
		letter := strings.ToUpper(strings.Trim(strings.TrimSpace(answer), "().[] "))
		if len(letter) != 1 || letter[0] < 'A' || int(letter[0]-'A') >= len(raw.Options) {
			return nil, nil, fmt.Sprintf("The answer %q is not one of the options.", answer)
		}
		number := int(letter[0]-'A') + 1
		if !slices.Contains(numbers, number) {
			numbers = append(numbers, number)
		}
	}
	slices.Sort(numbers)

	if len(numbers) == 0 {
		return nil, nil, "It has no answer."
	}
	if raw.Subtype == SubtypeMCQSingleAnswer && len(numbers) != 1 {
		return nil, nil, "A single answer problem must have exactly one answer."
	}
	for _, number := range numbers {
		answers = append(answers, fmt.Sprint(number))
	}
	return options, answers, ""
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
	text = strings.Join(strings.Fields(text), " ")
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
