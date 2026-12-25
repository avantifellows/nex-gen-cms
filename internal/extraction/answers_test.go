package extraction

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// problemRead is a multiple choice problem as an extractor returns it: numbered, and with the given answers, which
// are none when the PDF printed none with it.
func problemRead(t *testing.T, number string, answers ...string) Extracted {
	t.Helper()
	source := "pdf"
	if len(answers) == 0 {
		source = "none"
	}
	built, reason := buildProblem(problemOutput{
		Number: number, Question: "Question " + number, Subtype: SubtypeMCQSingleAnswer,
		Options: []string{"a", "b", "c", "d"}, Answers: answers, Difficulty: "easy", AnswerSource: source,
	}, idSet(testTaxonomy.Topics), idSet(testTaxonomy.Skills))
	if reason != "" {
		t.Fatalf("build problem %s: %s", number, reason)
	}
	return *built
}

func answersOf(problem Extracted) []string { return meta(problem).Answers }

func TestApplyKeyGivesEachProblemTheAnswerUnderItsNumber(t *testing.T) {
	problems := []Extracted{problemRead(t, "1"), problemRead(t, "2"), problemRead(t, "3")}
	key := []KeyEntry{
		{Number: 3, Answers: []string{"(1)"}, Solution: "Three."},
		{Number: 1, Answers: []string{"4"}, Solution: "One."},
		{Number: 2, Answers: []string{"B"}},
	}

	got, rejected := applyKey(problems, nil, key, testTaxonomy, false)

	if len(got) != 3 || len(rejected) != 0 {
		t.Fatalf("got %d problems, %d rejected", len(got), len(rejected))
	}
	for i, want := range [][]string{{"4"}, {"2"}, {"1"}} {
		if !slices.Equal(answersOf(got[i]), want) || got[i].Pending || got[i].AnswerSolved {
			t.Errorf("problem %d: answers %v pending %v solved %v, want %v from the key", i+1, answersOf(got[i]), got[i].Pending, got[i].AnswerSolved, want)
		}
	}
	if solutionOf(got[0]) != "<p>One.</p>" || solutionOf(got[1]) != "" {
		t.Errorf("solutions = %q and %q", solutionOf(got[0]), solutionOf(got[1]))
	}
}

// A paper whose numbering starts again in each section still lines up, because the nth problem with a number gets
// the nth entry with it.
func TestApplyKeyPairsRepeatedNumbersInOrder(t *testing.T) {
	problems := []Extracted{problemRead(t, "1"), problemRead(t, "2"), problemRead(t, "1"), problemRead(t, "2")}
	key := []KeyEntry{
		{Number: 1, Answers: []string{"A"}}, {Number: 2, Answers: []string{"B"}},
		{Number: 1, Answers: []string{"C"}}, {Number: 2, Answers: []string{"D"}},
	}

	got, _ := applyKey(problems, nil, key, testTaxonomy, false)

	answers := make([]string, 0, len(got))
	for _, problem := range got {
		answers = append(answers, answersOf(problem)...)
	}
	if !slices.Equal(answers, []string{"1", "2", "3", "4"}) {
		t.Errorf("answers = %v, want the two sections matched in order", answers)
	}
}

func TestApplyKeyNeverReplacesAnAnswerPrintedWithTheProblem(t *testing.T) {
	problems := []Extracted{problemRead(t, "1", "C")}

	got, _ := applyKey(problems, nil, []KeyEntry{{Number: 1, Answers: []string{"A"}, Solution: "Other."}}, testTaxonomy, false)

	if !slices.Equal(answersOf(got[0]), []string{"3"}) || solutionOf(got[0]) != "" {
		t.Errorf("the printed answer should stay: %v %q", answersOf(got[0]), solutionOf(got[0]))
	}
}

func TestApplyKeyLeavesWhatItCannotMatchPending(t *testing.T) {
	problems := []Extracted{problemRead(t, "1"), problemRead(t, ""), problemRead(t, "5"), problemRead(t, "6")}
	key := []KeyEntry{{Number: 1, Answers: nil, Solution: "No answer given."}, {Number: 6, Answers: []string{" "}}}

	got, rejected := applyKey(problems, nil, key, testTaxonomy, false)

	if len(got) != 4 || len(rejected) != 0 {
		t.Fatalf("got %d problems, %d rejected", len(got), len(rejected))
	}
	for i, problem := range got {
		if !problem.Pending {
			t.Errorf("problem %d should still be pending: %v", i+1, answersOf(problem))
		}
	}
}

// An answer that is not one of the options means that the key and the problems are not lined up: the problem is
// reported, not saved with an answer that may belong to another question.
func TestApplyKeyRejectsAnAnswerThatDoesNotFit(t *testing.T) {
	problems := []Extracted{problemRead(t, "1"), problemRead(t, "2")}
	problems[0].Pages = "1-2"
	key := []KeyEntry{{Number: 1, Answers: []string{"7"}}, {Number: 2, Answers: []string{"D"}}}

	got, rejected := applyKey(problems, nil, key, testTaxonomy, false)

	if len(got) != 1 || len(rejected) != 1 {
		t.Fatalf("got %d problems, %d rejected", len(got), len(rejected))
	}
	if rejected[0].Number != 1 || rejected[0].Pages != "1-2" || !strings.Contains(rejected[0].Reason, "answer in the PDF does not fit") {
		t.Errorf("rejected = %+v", rejected[0])
	}
}

// resolveJob runs a whole job over a PDF of the given pages, where each chunk answers with what the script says.
func resolveJob(t *testing.T, extractor *scriptedExtractor, pages int) *Snapshot {
	t.Helper()
	jobs := NewJobs(extractor)
	id, err := jobs.Start("a@x.org", JobInfo{FileName: "paper.pdf"}, makePDF(pages), testTaxonomy)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	return waitUntilFinished(t, jobs, id, "a@x.org")
}

// Layout: the questions, then the key and solutions in other chunks. Nothing the key answers is worked out.
func TestJobTakesAnswersFromAKeyInAnotherChunk(t *testing.T) {
	extractor := &scriptedExtractor{answer: func(scope Scope) (*Result, error) {
		if scope.FirstPage == 1 { // the questions
			return &Result{Problems: []Extracted{problemRead(t, "1"), problemRead(t, "2"), problemRead(t, "3")}}, nil
		}
		// the key, which does not cover question 3
		return &Result{Key: []KeyEntry{{Number: 1, Answers: []string{"4"}, Solution: "One."}, {Number: 2, Answers: []string{"B"}}}}, nil
	}}

	snapshot := resolveJob(t, extractor, 4)

	if len(snapshot.Problems) != 3 || len(snapshot.Rejected) != 0 {
		t.Fatalf("got %d problems, %d rejected: %+v", len(snapshot.Problems), len(snapshot.Rejected), snapshot.Rejected)
	}
	for i, want := range []struct {
		answers []string
		solved  bool
	}{{[]string{"4"}, false}, {[]string{"2"}, false}, {[]string{"1"}, true}} {
		problem := snapshot.Problems[i]
		if !slices.Equal(answersOf(problem), want.answers) || problem.AnswerSolved != want.solved || problem.Pending {
			t.Errorf("problem %d: answers %v solved %v, want %v solved %v", i+1, answersOf(problem), problem.AnswerSolved, want.answers, want.solved)
		}
	}
	if len(extractor.solved) != 1 || len(extractor.solved[0]) != 1 || extractor.solved[0][0].Text != "Question 3" {
		t.Errorf("only question 3 should be sent to be worked out: %+v", extractor.solved)
	}
	if solutionOf(snapshot.Problems[0]) != "<p>One.</p>" {
		t.Errorf("the key's solution should be kept: %q", solutionOf(snapshot.Problems[0]))
	}
}

// Layout: each problem followed by its answer. The model is never asked to work anything out.
func TestJobDoesNotSolveWhatThePDFAnswers(t *testing.T) {
	extractor := &scriptedExtractor{answer: func(Scope) (*Result, error) {
		return &Result{Problems: []Extracted{problemRead(t, "1", "A"), problemRead(t, "2", "C")}}, nil
	}}

	snapshot := resolveJob(t, extractor, 2)

	if len(snapshot.Problems) != 2 || len(extractor.solved) != 0 {
		t.Errorf("%d problems, %d requests to work out answers", len(snapshot.Problems), len(extractor.solved))
	}
	if snapshot.SolveTotal != 0 {
		t.Errorf("nothing was worked out, but SolveTotal = %d", snapshot.SolveTotal)
	}
}

// Layout: only questions. The model answers all of them, and each is marked as solved by it.
func TestJobSolvesAPDFWithOnlyQuestions(t *testing.T) {
	extractor := &scriptedExtractor{answer: func(Scope) (*Result, error) {
		return &Result{Problems: []Extracted{problemRead(t, "1"), problemRead(t, "2"), problemRead(t, "3"), problemRead(t, "4"), problemRead(t, "5")}}, nil
	}}

	snapshot := resolveJob(t, extractor, 1)

	if len(snapshot.Problems) != 5 || snapshot.SolveTotal != 5 || snapshot.SolveDone != 5 {
		t.Fatalf("%d problems, solve %d of %d", len(snapshot.Problems), snapshot.SolveDone, snapshot.SolveTotal)
	}
	for i, problem := range snapshot.Problems {
		if !problem.AnswerSolved || problem.Pending || !slices.Equal(answersOf(problem), []string{"1"}) || solutionOf(problem) != "<p>Working.</p>" {
			t.Errorf("problem %d: %+v", i+1, problem)
		}
	}
	if len(extractor.solved) != 2 { // 5 questions in batches of 4
		t.Errorf("got %d requests, want 2", len(extractor.solved))
	}
}

// A figure cannot be sent as text, so the model would only guess. Such a problem is reported instead.
func TestJobDoesNotGuessAFigureProblemWithoutAnAnswer(t *testing.T) {
	figure := problemRead(t, "1")
	figure.HasFigure = true
	extractor := &scriptedExtractor{answer: func(Scope) (*Result, error) {
		return &Result{Problems: []Extracted{figure, problemRead(t, "2")}}, nil
	}}

	snapshot := resolveJob(t, extractor, 1)

	if len(snapshot.Problems) != 1 || snapshot.Problems[0].Number != 2 {
		t.Errorf("only the problem without a figure should remain: %+v", snapshot.Problems)
	}
	if len(snapshot.Rejected) != 1 || !strings.Contains(snapshot.Rejected[0].Reason, "depends on a figure") || snapshot.Rejected[0].Number != 1 {
		t.Errorf("rejected = %+v", snapshot.Rejected)
	}
	if len(extractor.solved) != 1 || len(extractor.solved[0]) != 1 {
		t.Errorf("the figure problem must not be sent to the model: %+v", extractor.solved)
	}
}

func TestJobReportsProblemsTheModelCouldNotAnswer(t *testing.T) {
	extractor := &scriptedExtractor{
		answer: func(Scope) (*Result, error) {
			return &Result{Problems: []Extracted{problemRead(t, "1"), problemRead(t, "2"), problemRead(t, "3")}}, nil
		},
		solve: func(_ []Question) ([]Worked, error) {
			return []Worked{{Answers: []string{"B"}}, {}, {Answers: []string{"Z"}}}, nil
		},
	}

	snapshot := resolveJob(t, extractor, 1)

	if len(snapshot.Problems) != 1 || snapshot.Problems[0].Number != 1 {
		t.Fatalf("problems = %+v", snapshot.Problems)
	}
	if len(snapshot.Rejected) != 2 || !strings.Contains(snapshot.Rejected[0].Reason, "could not work one out") ||
		!strings.Contains(snapshot.Rejected[1].Reason, "does not fit") {
		t.Errorf("rejected = %+v", snapshot.Rejected)
	}
}

func TestJobReportsProblemsWhenWorkingOutAnswersFails(t *testing.T) {
	extractor := &scriptedExtractor{
		answer: func(Scope) (*Result, error) {
			return &Result{Problems: []Extracted{problemRead(t, "1"), problemRead(t, "2")}}, nil
		},
		solve: func([]Question) ([]Worked, error) { return nil, errors.New("provider down") },
	}

	snapshot := resolveJob(t, extractor, 1)

	if len(snapshot.Problems) != 0 || len(snapshot.Rejected) != 2 {
		t.Fatalf("problems %d, rejected %d", len(snapshot.Problems), len(snapshot.Rejected))
	}
	if reason := snapshot.Rejected[0].Reason; !strings.Contains(reason, "failed") || strings.Contains(reason, "provider down") {
		t.Errorf("the reason should say it failed without the technical error: %q", reason)
	}
}

// A chunk that fails takes its key entries with it; what they would have answered is worked out instead.
func TestJobSolvesWhatAFailedChunkWouldHaveAnswered(t *testing.T) {
	extractor := &scriptedExtractor{answer: func(scope Scope) (*Result, error) {
		if scope.FirstPage == 1 {
			return &Result{Problems: []Extracted{problemRead(t, "1")}}, nil
		}
		return nil, fmt.Errorf("provider down")
	}}

	snapshot := resolveJob(t, extractor, 4)

	if len(snapshot.Problems) != 1 || !snapshot.Problems[0].AnswerSolved || len(snapshot.FailedChunks()) != 1 {
		t.Errorf("problems %+v, failed %d", snapshot.Problems, len(snapshot.FailedChunks()))
	}
}

// The key of a paper is printed as a list of answers and again as worked solutions, which gives two entries for
// each number. The problem gets the answer of the list and the solution of the second entry, whatever the order.
func TestApplyKeyJoinsAnAnswerListAndItsSolutions(t *testing.T) {
	problems := []Extracted{problemRead(t, "1"), problemRead(t, "2"), problemRead(t, "3")}
	key := []KeyEntry{
		{Number: 1, Answers: []string{"4"}}, {Number: 2, Answers: []string{"2"}}, {Number: 3, Answers: []string{"3"}},
		{Number: 1, Solution: "One is worked out."}, {Number: 2, Answers: []string{"2"}, Solution: "Two is worked out."},
		{Number: 3, Solution: "Three is worked out."},
	}

	got, rejected := applyKey(problems, nil, key, testTaxonomy, false)

	if len(got) != 3 || len(rejected) != 0 {
		t.Fatalf("got %d problems, %d rejected", len(got), len(rejected))
	}
	for i, want := range []struct{ answer, solution string }{
		{"4", "<p>One is worked out.</p>"}, {"2", "<p>Two is worked out.</p>"}, {"3", "<p>Three is worked out.</p>"},
	} {
		if answers := answersOf(got[i]); !slices.Equal(answers, []string{want.answer}) || solutionOf(got[i]) != want.solution {
			t.Errorf("problem %d: answers %v, solution %q; want %s and %q", i+1, answers, solutionOf(got[i]), want.answer, want.solution)
		}
		if got[i].AnswerSolved {
			t.Errorf("problem %d came from the key, not from the model", i+1)
		}
	}
}

// A paper that numbers its sections again keeps its sections apart, with the answer list and the solutions of each
// folded into it, when both are printed section by section.
func TestApplyKeyFoldsEachSectionOfARepeatedNumbering(t *testing.T) {
	problems := []Extracted{problemRead(t, "1"), problemRead(t, "1")}
	key := []KeyEntry{
		{Number: 1, Answers: []string{"A"}}, {Number: 1, Answers: []string{"B"}},
		{Number: 1, Solution: "First."}, {Number: 1, Solution: "Second."},
	}

	got, _ := applyKey(problems, nil, key, testTaxonomy, false)

	if len(got) != 2 || !slices.Equal(answersOf(got[0]), []string{"1"}) || !slices.Equal(answersOf(got[1]), []string{"2"}) ||
		solutionOf(got[0]) != "<p>First.</p>" {
		t.Errorf("got %+v", got)
	}
}

// keyOfTwoSections is an answers-only key of a paper whose two sections both number their problems 1 and 2.
func keyOfTwoSections() []KeyEntry {
	return []KeyEntry{
		{Number: 1, Answers: []string{"A"}}, {Number: 2, Answers: []string{"B"}},
		{Number: 1, Answers: []string{"C"}}, {Number: 2, Answers: []string{"D"}},
	}
}

// When a problem of one section is missing, its key entry cannot be told from the others of that number, so the
// problem that is left must not take the first entry, which belongs to the other section.
func TestApplyKeyDoesNotGuessWhenARejectedProblemSharesTheNumber(t *testing.T) {
	// the first problem 1 was rejected; what is left is 2, 1, 2
	problems := []Extracted{problemRead(t, "2"), problemRead(t, "1"), problemRead(t, "2")}
	rejected := []Rejected{{Number: 1, Reason: "no options"}}

	got, _ := applyKey(problems, rejected, keyOfTwoSections(), testTaxonomy, false)

	if len(got) != 3 {
		t.Fatalf("got %d problems", len(got))
	}
	if !got[1].Pending {
		t.Errorf("problem 1 took %v, which may be the answer of the rejected problem 1", answersOf(got[1]))
	}
	if got[0].Pending || got[2].Pending || !slices.Equal(answersOf(got[0]), []string{"2"}) || !slices.Equal(answersOf(got[2]), []string{"4"}) {
		t.Errorf("both problems 2 are unambiguous and should be answered: %v %v", answersOf(got[0]), answersOf(got[2]))
	}
}

// Pages that could not be read may have held a problem that left no trace, so extra entries are not folded.
func TestApplyKeyDoesNotFoldWhenSomePagesFailed(t *testing.T) {
	problems := []Extracted{problemRead(t, "1")}
	key := []KeyEntry{{Number: 1, Answers: []string{"A"}}, {Number: 1, Answers: []string{"C"}}}

	got, _ := applyKey(problems, nil, key, testTaxonomy, true)

	if !got[0].Pending {
		t.Errorf("the problem took an answer from entries that may belong to a problem that was not read: %v", answersOf(got[0]))
	}
}

// A key that holds answers only, or solutions only, is matched in order with no folding.
func TestApplyKeyMatchesAnswersOnlyAndSolutionsOnlyKeys(t *testing.T) {
	problems := []Extracted{problemRead(t, "1"), problemRead(t, "2"), problemRead(t, "1"), problemRead(t, "2")}

	got, _ := applyKey(problems, nil, keyOfTwoSections(), testTaxonomy, false)

	answers := make([]string, 0, len(got))
	for _, problem := range got {
		answers = append(answers, answersOf(problem)...)
	}
	if !slices.Equal(answers, []string{"1", "2", "3", "4"}) {
		t.Errorf("answers = %v", answers)
	}
}
