package main

import (
	"encoding/json"
	"html"
	"math"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Gold is what the PDFs should give, written by hand from the printed answer keys.
type Gold struct {
	PDFs map[string]GoldPDF `json:"pdfs"`
}

type GoldPDF struct {
	Pages    int           `json:"pages"`
	Notes    string        `json:"notes"`
	Problems []GoldProblem `json:"problems"`
}

type GoldProblem struct {
	N           int    `json:"n"`
	Type        string `json:"type"`
	Options     *int   `json:"options"`
	Answer      string `json:"answer"`
	Figure      bool   `json:"figure"`
	Key         string `json:"key"`
	Format      string `json:"format"`
	Note        string `json:"note"`
	DisputedKey string `json:"disputed_key"`
}

func loadGold(path string) (*Gold, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var gold Gold
	return &gold, json.Unmarshal(data, &gold)
}

// Metrics is how one reading compares with the gold.
type Metrics struct {
	Gold, Found, Extra           int
	TypeOK, OptionsOK, OptionsOf int
	AnswerOK, FigureOK, StemOK   int
	Rejected, FailedChunks       int
}

// Per-problem outcome, for the side-by-side view.
type Verdict struct {
	Found      bool
	TypeOK     bool
	OptionsOK  bool
	AnswerOK   bool
	FigureOK   bool
	StemOK     bool
	HasPicture bool
}

func score(gold GoldPDF, run RunResult) (Metrics, map[int]Verdict) {
	metrics := Metrics{Gold: len(gold.Problems), Rejected: len(run.Rejected)}
	for _, chunk := range run.Chunks {
		if chunk.Failed {
			metrics.FailedChunks++
		}
	}
	byNumber := map[int]ProblemOut{}
	seen := map[int]bool{}
	for _, problem := range run.Problems {
		if seen[problem.Number] || problem.Number == 0 {
			metrics.Extra++
			continue
		}
		seen[problem.Number] = true
		byNumber[problem.Number] = problem
	}
	verdicts := map[int]Verdict{}
	for _, expected := range gold.Problems {
		got, ok := byNumber[expected.N]
		if !ok {
			verdicts[expected.N] = Verdict{}
			continue
		}
		delete(byNumber, expected.N)
		metrics.Found++
		verdict := Verdict{Found: true}
		verdict.TypeOK = typeMatches(expected, got.Subtype)
		if expected.Options != nil {
			metrics.OptionsOf++
			verdict.OptionsOK = len(got.Options) == *expected.Options
			if verdict.OptionsOK {
				metrics.OptionsOK++
			}
		} else {
			verdict.OptionsOK = true
		}
		verdict.AnswerOK = answersMatch(expected, got.Answers)
		verdict.StemOK = expected.Key == "" || strings.Contains(squash(plain(got.Question)), squash(expected.Key))
		verdict.HasPicture = strings.Contains(got.Question, "<img") || slices.ContainsFunc(got.Options, func(o string) bool { return strings.Contains(o, "<img") })
		// the pipeline clears the flag once it has attached the picture, so a picture counts as a figure found
		verdict.FigureOK = (got.HasFigure || verdict.HasPicture) == expected.Figure
		if verdict.TypeOK {
			metrics.TypeOK++
		}
		if verdict.AnswerOK {
			metrics.AnswerOK++
		}
		if verdict.FigureOK {
			metrics.FigureOK++
		}
		if verdict.StemOK {
			metrics.StemOK++
		}
		verdicts[expected.N] = verdict
	}
	metrics.Extra += len(byNumber)
	return metrics, verdicts
}

func typeMatches(expected GoldProblem, subtype string) bool {
	switch expected.Type {
	case "single_correct":
		return subtype == "mcq_single_answer" || (expected.Format == "matching" && subtype == "matrix_match")
	case "multi_correct":
		return subtype == "mcq_multiple_answer"
	case "numerical":
		return subtype == "numerical_answer" || subtype == "integer_type"
	}
	return false
}

// answersMatch compares with the key: option answers as sets of option numbers, numerical answers as numbers.
func answersMatch(expected GoldProblem, answers []string) bool {
	if expected.Type == "numerical" {
		want, err := strconv.ParseFloat(expected.Answer, 64)
		if err != nil || len(answers) != 1 {
			return false
		}
		got, err := strconv.ParseFloat(strings.TrimSpace(answers[0]), 64)
		return err == nil && math.Abs(got-want) < 0.011
	}
	var want []int
	for _, part := range strings.Split(expected.Answer, ",") {
		part = strings.ToLower(strings.TrimSpace(part))
		if len(part) == 1 && part[0] >= 'a' && part[0] <= 'z' {
			want = append(want, int(part[0]-'a')+1)
		} else if n, err := strconv.Atoi(part); err == nil {
			want = append(want, n)
		}
	}
	var got []int
	for _, answer := range answers {
		if n, err := strconv.Atoi(strings.TrimSpace(answer)); err == nil {
			got = append(got, n)
		}
	}
	sort.Ints(want)
	sort.Ints(got)
	return slices.Equal(want, got)
}

var (
	tags   = regexp.MustCompile(`<[^>]*>`)
	imgTag = regexp.MustCompile(`<img[^>]*>`)
)

// plain is the text of a piece of HTML, with a picture shown as [figure].
func plain(htmlText string) string {
	withFigures := imgTag.ReplaceAllString(htmlText, " [figure] ")
	withBreaks := strings.NewReplacer("<br>", " ", "<br/>", " ", "</p>", " ", "</li>", " ").Replace(withFigures)
	return strings.Join(strings.Fields(html.UnescapeString(tags.ReplaceAllString(withBreaks, ""))), " ")
}

// squash removes everything but letters and digits, so that a comparison ignores spacing and punctuation.
func squash(text string) string {
	return nonWord.ReplaceAllString(strings.ToLower(text), "")
}

var (
	texCommands = regexp.MustCompile(`\\(mathrm|mathbf|text|textbf|hat|left|right|displaystyle|,|;|!)`)
	subscripts  = strings.NewReplacer("₀", "0", "₁", "1", "₂", "2", "₃", "3", "₄", "4", "₅", "5", "₆", "6", "₇", "7", "₈", "8", "₉", "9",
		"⁺", "+", "⁻", "-")
)

// optionKey is an option with the ways of writing it that do not change what it says taken out: the LaTeX styling
// commands, subscript letters, spacing and punctuation. What is left is compared between models.
func optionKey(option string) string {
	text := subscripts.Replace(plain(option))
	text = texCommands.ReplaceAllString(text, "")
	return squash(text)
}

// optionDifferences compares the options of a reading with those of the baseline, problem by problem, for the
// problems that both read and that have options. It returns how many were compared, how many differ, and which.
func optionDifferences(base, run RunResult) (compared, differ int, differs map[int]bool) {
	differs = map[int]bool{}
	baseline := map[int]ProblemOut{}
	for _, problem := range base.Problems {
		if _, dup := baseline[problem.Number]; !dup {
			baseline[problem.Number] = problem
		}
	}
	seen := map[int]bool{}
	for _, problem := range run.Problems {
		if seen[problem.Number] {
			continue
		}
		seen[problem.Number] = true
		reference, ok := baseline[problem.Number]
		if !ok || (len(reference.Options) == 0 && len(problem.Options) == 0) {
			continue
		}
		compared++
		same := len(reference.Options) == len(problem.Options)
		for i := 0; same && i < len(problem.Options); i++ {
			same = optionKey(reference.Options[i]) == optionKey(problem.Options[i])
		}
		if !same {
			differ++
			differs[problem.Number] = true
		}
	}
	return compared, differ, differs
}
