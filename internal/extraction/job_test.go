package extraction

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pdfcpu/pdfcpu/pkg/api"

	"github.com/avantifellows/nex-gen-cms/internal/models"
)

// problemOn is a problem as an extractor returns it, with the given question.
func problemOn(question string) Extracted {
	return Extracted{Problem: models.Problem{
		Subtype:      SubtypeIntegerType,
		LangVersions: []models.LangVersion{{LangCode: "en", MetaData: models.ProbMetaData{Question: template.HTML(question)}}},
	}}
}

// scriptedExtractor answers each chunk by the first page it is responsible for, and records what it was asked.
type scriptedExtractor struct {
	mu        sync.Mutex
	scopes    []Scope
	pages     [][]int
	running   int
	maxActive int
	hold      time.Duration
	answer    func(scope Scope) (*Result, error)

	// solve answers the questions that no answer was found for; by default it answers every one with "A"
	solve  func(questions []Question) ([]Worked, error)
	solved [][]Question
}

func (e *scriptedExtractor) Solve(_ context.Context, questions []Question) ([]Worked, error) {
	e.mu.Lock()
	e.solved = append(e.solved, questions)
	solve := e.solve
	e.mu.Unlock()
	if solve != nil {
		return solve(questions)
	}
	worked := make([]Worked, len(questions))
	for i := range worked {
		worked[i] = Worked{Answers: []string{"A"}, Solution: "Working."}
	}
	return worked, nil
}

func (e *scriptedExtractor) Extract(_ context.Context, pdf []byte, _ Taxonomy, scope Scope) (*Result, error) {
	e.mu.Lock()
	e.running++
	e.maxActive = max(e.maxActive, e.running)
	e.scopes = append(e.scopes, scope)
	dims, _ := api.PageDims(bytes.NewReader(pdf), pdfConfig())
	pages := make([]int, 0, len(dims))
	for _, dim := range dims {
		pages = append(pages, int(dim.Width)-100)
	}
	e.pages = append(e.pages, pages)
	e.mu.Unlock()

	time.Sleep(e.hold)

	e.mu.Lock()
	e.running--
	e.mu.Unlock()
	return e.answer(scope)
}

func waitUntilFinished(t *testing.T, jobs *Jobs, id, owner string) *Snapshot {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		snapshot, ok := jobs.Get(id, owner)
		if !ok {
			t.Fatalf("the job is gone")
		}
		if snapshot.Finished {
			return snapshot
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("the job did not finish")
	return nil
}

func TestJobReadsEveryChunkAndMergesInPageOrder(t *testing.T) {
	extractor := &scriptedExtractor{hold: 20 * time.Millisecond, answer: func(scope Scope) (*Result, error) {
		// a problem per own page, and the first chunk also had a problem that it could not use
		result := &Result{}
		for page := scope.FirstPage; page < scope.FirstPage+scope.OwnPages; page++ {
			result.Problems = append(result.Problems, problemOn(fmt.Sprintf("<p>Question on page %d</p>", page)))
		}
		if scope.FirstPage == 1 {
			result.Rejected = []Rejected{{Number: 2, Reason: "It has no answer."}}
		}
		return result, nil
	}}
	jobs := NewJobs(extractor)
	taxonomy := Taxonomy{Topics: []Option{{ID: 1, Name: "T"}}}

	id, err := jobs.Start("a@x.org", JobInfo{FileName: "paper.pdf", SizeBytes: 123}, makePDF(7), taxonomy)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	snapshot := waitUntilFinished(t, jobs, id, "a@x.org")

	if snapshot.Err != nil || snapshot.TotalPages != 7 || len(snapshot.Chunks) != 4 || snapshot.ChunksFinished() != 4 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	if snapshot.Info.FileName != "paper.pdf" || !slices.Equal(snapshot.Taxonomy.Topics, taxonomy.Topics) {
		t.Errorf("info and taxonomy should be kept: %+v", snapshot)
	}
	questions := make([]string, 0, len(snapshot.Problems))
	pages := make([]string, 0, len(snapshot.Problems))
	for _, problem := range snapshot.Problems {
		questions = append(questions, string(problem.Problem.LangVersions[0].MetaData.Question))
		pages = append(pages, problem.Pages)
	}
	wantQuestions := []string{}
	for page := 1; page <= 7; page++ {
		wantQuestions = append(wantQuestions, fmt.Sprintf("<p>Question on page %d</p>", page))
	}
	if !slices.Equal(questions, wantQuestions) {
		t.Errorf("questions = %v, want page order", questions)
	}
	if !slices.Equal(pages, []string{"1-2", "1-2", "3-4", "3-4", "5-6", "5-6", "7"}) {
		t.Errorf("the pages of the problems = %v", pages)
	}
	if len(snapshot.Rejected) != 1 || snapshot.Rejected[0].Pages != "1-2" || snapshot.Rejected[0].Reason != "It has no answer." {
		t.Errorf("rejected = %+v", snapshot.Rejected)
	}

	// each chunk was given its own pages and one page after them, and told which were which
	byFirstPage := map[int][]int{}
	for i, scope := range extractor.scopes {
		byFirstPage[scope.FirstPage] = extractor.pages[i]
	}
	if !slices.Equal(byFirstPage[1], []int{1, 2, 3}) || !slices.Equal(byFirstPage[7], []int{7}) {
		t.Errorf("pages given to the chunks = %v", byFirstPage)
	}
}

func TestJobKeepsWhatWasReadWhenAChunkFails(t *testing.T) {
	broken := errors.New("provider down")
	extractor := &scriptedExtractor{answer: func(scope Scope) (*Result, error) {
		if scope.FirstPage == 3 {
			return nil, broken
		}
		return &Result{Problems: []Extracted{problemOn(fmt.Sprintf("<p>From %d</p>", scope.FirstPage))}}, nil
	}}
	jobs := NewJobs(extractor)

	id, err := jobs.Start("a@x.org", JobInfo{FileName: "paper.pdf"}, makePDF(6), Taxonomy{})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	snapshot := waitUntilFinished(t, jobs, id, "a@x.org")

	if len(snapshot.Problems) != 2 || snapshot.ChunksFinished() != 3 {
		t.Fatalf("problems = %d, finished chunks = %d", len(snapshot.Problems), snapshot.ChunksFinished())
	}
	failed := snapshot.FailedChunks()
	if len(failed) != 1 || failed[0].Pages != "3-4" || !errors.Is(failed[0].Err, broken) {
		t.Errorf("failed chunks = %+v", failed)
	}
}

// A model that reads a problem that began on another chunk's pages must not make it appear twice.
func TestJobDropsAProblemThatWasReadTwice(t *testing.T) {
	extractor := &scriptedExtractor{answer: func(scope Scope) (*Result, error) {
		return &Result{Problems: []Extracted{
			problemOn("<p>Same   question\n here</p>"), problemOn(fmt.Sprintf("<p>Only on %d</p>", scope.FirstPage)),
		}}, nil
	}}
	jobs := NewJobs(extractor)

	id, _ := jobs.Start("a@x.org", JobInfo{}, makePDF(4), Taxonomy{})
	snapshot := waitUntilFinished(t, jobs, id, "a@x.org")

	if len(snapshot.Problems) != 3 {
		t.Errorf("got %d problems, want the shared one once and one from each chunk", len(snapshot.Problems))
	}
	if snapshot.Problems[0].Pages != "1-2" {
		t.Errorf("the shared problem belongs to the first chunk that read it: %q", snapshot.Problems[0].Pages)
	}
}

// The same problem written differently the second time (a figure as a placeholder, then described in words) is still
// the same problem; a question that only shares its number, in a section that restarts the numbering, is not.
func TestJobDropsARepeatWordedDifferentlyButNotARestartedNumber(t *testing.T) {
	numbered := func(number int, question string) Extracted {
		problem := problemOn(question)
		problem.Number = number
		return problem
	}
	extractor := &scriptedExtractor{answer: func(scope Scope) (*Result, error) {
		if scope.FirstPage == 1 {
			return &Result{Problems: []Extracted{
				numbered(6, "<p>3, 3-Dimethyl-2-butanol cannot be prepared by : [Figure: 5 reactions labeled A to E]</p>"),
				numbered(1, "<p>Name the first compound</p>"),
			}}, nil
		}
		return &Result{Problems: []Extracted{
			numbered(6, "<p>3, 3-Dimethyl-2-butanol cannot be prepared by : A. [Figure: butanal with MeMgBr] B. [Figure: butene with H2O] Choose the correct answer</p>"),
			numbered(1, "<p>Find the speed of the car in the second section</p>"),
		}}, nil
	}}
	jobs := NewJobs(extractor)

	id, _ := jobs.Start("a@x.org", JobInfo{}, makePDF(4), Taxonomy{})
	snapshot := waitUntilFinished(t, jobs, id, "a@x.org")

	if len(snapshot.Problems) != 3 {
		t.Errorf("got %d problems, want the repeat of 6 dropped and the second 1 kept", len(snapshot.Problems))
	}
	// a repeat that was only very much alike is named, so that it can be seen
	if len(snapshot.Rejected) != 1 || snapshot.Rejected[0].Pages != "3-4" ||
		snapshot.Rejected[0].Number != 6 || !strings.Contains(snapshot.Rejected[0].Reason, "repeat of an earlier problem") {
		t.Errorf("rejected = %+v, want the dropped repeat of 6 on pages 3-4", snapshot.Rejected)
	}
}

// Problems that share a number and a generic stem but have other options are different problems, in different
// sections of the paper, and a question that only half matches is not a repeat either.
func TestJobKeepsProblemsThatOnlyShareANumberAndAStem(t *testing.T) {
	numbered := func(number int, question string, options ...string) Extracted {
		problem := problemOn(question)
		problem.Number = number
		for _, option := range options {
			content := &problem.Problem.LangVersions[0].MetaData
			content.Options = append(content.Options, template.HTML(option))
		}
		return problem
	}
	extractor := &scriptedExtractor{answer: func(scope Scope) (*Result, error) {
		if scope.FirstPage == 1 {
			return &Result{Problems: []Extracted{
				numbered(5, "<p>Which of the following is correct?</p>", "The speed is constant", "The force is zero", "Energy is lost", "Momentum grows"),
				numbered(7, "<p>Find the value of x in the equation shown here today</p>"),
			}}, nil
		}
		return &Result{Problems: []Extracted{
			numbered(5, "<p>Which of the following is correct?</p>", "Sodium is a metal", "Chlorine is a gas", "Argon reacts freely", "Neon is a solid"),
			numbered(7, "<p>Find the value of y in the equation given below please</p>"),
		}}, nil
	}}
	jobs := NewJobs(extractor)

	id, _ := jobs.Start("a@x.org", JobInfo{}, makePDF(4), Taxonomy{})
	snapshot := waitUntilFinished(t, jobs, id, "a@x.org")

	if len(snapshot.Problems) != 4 || len(snapshot.Rejected) != 0 {
		t.Errorf("got %d problems and %d rejected, want all 4 kept", len(snapshot.Problems), len(snapshot.Rejected))
	}
}

func TestJobNeverReadsMoreChunksAtOnceThanAllowed(t *testing.T) {
	extractor := &scriptedExtractor{hold: 30 * time.Millisecond, answer: func(Scope) (*Result, error) { return &Result{}, nil }}
	jobs := NewJobs(extractor)
	jobs.parallel = 2

	id, _ := jobs.Start("a@x.org", JobInfo{}, makePDF(12), Taxonomy{}) // 6 chunks
	waitUntilFinished(t, jobs, id, "a@x.org")

	if extractor.maxActive != 2 || len(extractor.scopes) != 6 {
		t.Errorf("at most %d at once over %d chunks, want 2 over 6", extractor.maxActive, len(extractor.scopes))
	}
}

// A bug in one reading must not end the server, which a panic in a goroutine would.
func TestJobSurvivesAPanicInAReading(t *testing.T) {
	extractor := &scriptedExtractor{answer: func(scope Scope) (*Result, error) {
		if scope.FirstPage == 1 {
			panic("boom")
		}
		return &Result{Problems: []Extracted{problemOn("<p>ok</p>")}}, nil
	}}
	jobs := NewJobs(extractor)

	id, _ := jobs.Start("a@x.org", JobInfo{}, makePDF(4), Taxonomy{})
	snapshot := waitUntilFinished(t, jobs, id, "a@x.org")

	if len(snapshot.FailedChunks()) != 1 || len(snapshot.Problems) != 1 {
		t.Errorf("failed = %+v, problems = %d", snapshot.FailedChunks(), len(snapshot.Problems))
	}
}

func TestJobStartRefusesBeforeAnythingIsRead(t *testing.T) {
	extractor := &scriptedExtractor{answer: func(Scope) (*Result, error) { return &Result{}, nil }}
	jobs := NewJobs(extractor)
	jobs.maxPages = 3

	if _, err := jobs.Start("a@x.org", JobInfo{}, makePDF(4), Taxonomy{}); !errors.Is(err, ErrTooManyPages) {
		t.Errorf("too many pages: err = %v", err)
	}
	if _, err := jobs.Start("a@x.org", JobInfo{}, []byte("%PDF-1.7 broken"), Taxonomy{}); !errors.Is(err, ErrUnreadablePDF) {
		t.Errorf("unreadable: err = %v", err)
	}
	if len(extractor.scopes) != 0 {
		t.Errorf("nothing should have been sent to the model: %d readings", len(extractor.scopes))
	}
}

// Only the person who uploaded a PDF can ask about it, and an unknown id gives nothing.
func TestJobIsOnlyForItsOwner(t *testing.T) {
	jobs := NewJobs(&scriptedExtractor{answer: func(Scope) (*Result, error) { return &Result{}, nil }})
	id, _ := jobs.Start("a@x.org", JobInfo{}, makePDF(1), Taxonomy{})
	waitUntilFinished(t, jobs, id, "a@x.org")

	if _, ok := jobs.Get(id, "b@x.org"); ok {
		t.Errorf("another person got the job")
	}
	if _, ok := jobs.Get("nothing", "a@x.org"); ok {
		t.Errorf("an unknown id gave a job")
	}
}

func TestJobsAreDroppedWhenOld(t *testing.T) {
	now := time.Now()
	jobs := NewJobs(&scriptedExtractor{answer: func(Scope) (*Result, error) { return &Result{}, nil }})
	jobs.now = func() time.Time { return now }

	oldID, _ := jobs.Start("a@x.org", JobInfo{}, makePDF(1), Taxonomy{})
	waitUntilFinished(t, jobs, oldID, "a@x.org")
	now = now.Add(2 * time.Hour)
	newID, _ := jobs.Start("a@x.org", JobInfo{}, makePDF(1), Taxonomy{})

	if _, ok := jobs.Get(oldID, "a@x.org"); ok {
		t.Errorf("a job finished two hours ago should be gone")
	}
	if _, ok := jobs.Get(newID, "a@x.org"); !ok {
		t.Errorf("the new job should be there")
	}
}

func TestJobsStartRefusesWhileTooManyAreRunning(t *testing.T) {
	release := make(chan struct{})
	jobs := NewJobs(&scriptedExtractor{answer: func(Scope) (*Result, error) {
		<-release
		return &Result{}, nil
	}})

	first, err := jobs.Start("a@x.org", JobInfo{}, makePDF(1), Taxonomy{})
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	// the same person has one reading going: another is refused
	if _, err := jobs.Start("a@x.org", JobInfo{}, makePDF(1), Taxonomy{}); !errors.Is(err, ErrOwnerBusy) {
		t.Errorf("second start by the same owner: got %v, want ErrOwnerBusy", err)
	}
	// another person is not held back by it, until the server-wide cap is reached
	for i := 1; i < maxRunningJobs; i++ {
		if _, err := jobs.Start(fmt.Sprintf("p%d@x.org", i), JobInfo{}, makePDF(1), Taxonomy{}); err != nil {
			t.Fatalf("start by owner %d: %v", i, err)
		}
	}
	if _, err := jobs.Start("late@x.org", JobInfo{}, makePDF(1), Taxonomy{}); !errors.Is(err, ErrTooManyJobs) {
		t.Errorf("start over the server-wide cap: got %v, want ErrTooManyJobs", err)
	}

	close(release)
	waitUntilFinished(t, jobs, first, "a@x.org")
	if _, err := jobs.Start("a@x.org", JobInfo{}, makePDF(1), Taxonomy{}); err != nil {
		t.Errorf("start after the reading finished: %v", err)
	}
}

// Finished jobs hold their problems and figures, so only the newest few are kept.
func TestFinishedJobsKeptAreCapped(t *testing.T) {
	jobs := NewJobs(&scriptedExtractor{})
	now := time.Now()
	jobs.now = func() time.Time { return now }
	for i := 0; i < maxFinishedJobs+5; i++ {
		id := fmt.Sprint(i)
		jobs.jobs[id] = &job{id: id, created: now, finished: true, finishedAt: now.Add(time.Duration(i) * time.Second)}
	}

	jobs.dropOldJobs()

	if len(jobs.jobs) != maxFinishedJobs || jobs.jobs["4"] != nil || jobs.jobs["5"] == nil {
		t.Errorf("kept %d jobs; want the newest %d", len(jobs.jobs), maxFinishedJobs)
	}
}
