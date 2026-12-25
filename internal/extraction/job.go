package extraction

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/pdfcpu/pdfcpu/pkg/api"
)

const (
	// PagesPerChunk is how many pages one reading is responsible for. One page took a minute or two to read with
	// thinking, and a short reading shows progress sooner and loses less when it fails.
	PagesPerChunk = 2

	// MaxPages is the most pages one upload may have, which keeps one upload from costing too much.
	MaxPages = 80

	maxParallelChunks = 4

	// maxRunningPerOwner and maxRunningJobs cap the readings that go on at once, since each holds its PDF in memory and
	// makes paid calls to the model. The page itself starts one reading at a time.
	maxRunningPerOwner = 1
	maxRunningJobs     = 5
	chunkTimeout       = 5 * time.Minute

	// jobKeepFor is how long a finished job stays available. A job older than three times this is dropped even if
	// it never finished.
	jobKeepFor = time.Hour

	// maxFinishedJobs caps the finished jobs kept, oldest dropped first, since each holds its problems and figures.
	maxFinishedJobs = 20
)

// ChunkState is where the reading of one chunk is.
type ChunkState int

const (
	ChunkPending ChunkState = iota
	ChunkRunning
	ChunkDone
	ChunkFailed
)

// ChunkStatus is the progress of one chunk.
type ChunkStatus struct {
	Pages string
	State ChunkState
	Err   error // set when State is ChunkFailed
}

// JobInfo is what is known about the upload that a job reads.
type JobInfo struct {
	FileName  string
	SizeBytes int64
	// Curriculum, Grade and Subject are the ones chosen on the screen when the PDF was uploaded: the topics offered to
	// the model are those of that curriculum, so the problems must be saved under the same three.
	Curriculum, Grade, Subject int
}

// Snapshot is a job as it is at one moment, safe to read while the job goes on.
type Snapshot struct {
	ID         string
	Info       JobInfo
	TotalPages int
	Chunks     []ChunkStatus // empty while the PDF is being cut into chunks
	// SolveTotal is how many problems the PDF gave no answer for, once all chunks are read and the answer keys
	// are matched, and SolveDone how many of those the model has answered since. 0 until then.
	SolveTotal int
	SolveDone  int
	Finished   bool
	// Saving is true while the problems are being saved, SaveStage says what part of that is going on, and
	// SaveDone of SaveTotal how far it has got. SaveOutcome is what the last save ended with, as the saver gave it to
	// EndSave, and is nil until a save has ended.
	Saving      bool
	SaveStage   string
	SaveTotal   int
	SaveDone    int
	SaveOutcome any
	// Err is set when the PDF could not be cut into chunks, so that no chunk was read at all.
	Err      error
	Problems []Extracted // set when Finished: the problems of all chunks that were read, in page order
	Rejected []Rejected
	Taxonomy Taxonomy
}

// ChunksFinished counts the chunks that have been read, successfully or not.
func (s Snapshot) ChunksFinished() int {
	finished := 0
	for _, chunk := range s.Chunks {
		if chunk.State == ChunkDone || chunk.State == ChunkFailed {
			finished++
		}
	}
	return finished
}

// FailedChunks lists the chunks that could not be read.
func (s Snapshot) FailedChunks() []ChunkStatus {
	var failed []ChunkStatus
	for _, chunk := range s.Chunks {
		if chunk.State == ChunkFailed {
			failed = append(failed, chunk)
		}
	}
	return failed
}

// Jobs reads uploaded PDFs in the background, a few pages at a time, and keeps the outcome for a while so that
// the page can show progress. Jobs live in memory, so a restart of the server loses the ones in progress.
type Jobs struct {
	extractor Extractor
	// figures crops the figures out of the PDF; without it the model only describes them in words
	figures FigureFinder

	pagesPerChunk int
	maxPages      int
	parallel      int
	chunkTimeout  time.Duration
	keepFor       time.Duration
	now           func() time.Time

	mu   sync.Mutex
	jobs map[string]*job
}

// NewJobs returns the jobs of an extractor.
func NewJobs(extractor Extractor) *Jobs {
	return &Jobs{
		extractor: extractor, pagesPerChunk: PagesPerChunk, maxPages: MaxPages, parallel: maxParallelChunks,
		chunkTimeout: chunkTimeout, keepFor: jobKeepFor, now: time.Now, jobs: map[string]*job{},
	}
}

// WithFigureFinder makes the jobs crop the figures out of the PDFs they read, so that problems carry their
// pictures. A nil finder leaves the figures to be described in words.
func (j *Jobs) WithFigureFinder(finder FigureFinder) *Jobs {
	if finder != nil {
		j.figures = finder
	}
	return j
}

type job struct {
	figures    map[int]Figure // by number
	mu         sync.Mutex
	id         string
	owner      string
	info       JobInfo
	totalPages int
	taxonomy   Taxonomy
	created    time.Time
	finishedAt time.Time
	chunks     []ChunkStatus
	results    []*Result
	solveTotal int
	solveDone  int
	finished   bool
	saving     bool
	saveStage  string
	saveTotal  int
	saveDone   int
	saveResult any
	err        error
	problems   []Extracted
	rejected   []Rejected
}

// Start begins reading a PDF and returns the id of the job. It answers at once, and before anything is paid for,
// when the file is not a PDF that can be opened or has too many pages.
func (j *Jobs) Start(owner string, info JobInfo, pdf []byte, taxonomy Taxonomy) (string, error) {
	total, err := countPages(pdf)
	if err != nil {
		return "", err
	}
	if total > j.maxPages {
		return "", fmt.Errorf("%w: %d pages, the limit is %d", ErrTooManyPages, total, j.maxPages)
	}

	id, err := newJobID()
	if err != nil {
		return "", err
	}
	started := &job{id: id, owner: owner, info: info, totalPages: total, taxonomy: taxonomy, created: j.now()}

	j.mu.Lock()
	j.dropOldJobs()
	if err := j.checkRunning(owner); err != nil {
		j.mu.Unlock()
		return "", err
	}
	j.jobs[id] = started
	j.mu.Unlock()

	go j.run(started, pdf)
	return id, nil
}

// checkRunning says why another reading cannot start now, or nil when it can: the owner has one going already
// (ErrOwnerBusy), or the server has as many as it takes (ErrTooManyJobs). j.mu must be held.
func (j *Jobs) checkRunning(owner string) error {
	running, runningForOwner := 0, 0
	for _, other := range j.jobs {
		other.mu.Lock()
		finished := other.finished
		other.mu.Unlock()
		if finished {
			continue
		}
		running++
		if other.owner == owner {
			runningForOwner++
		}
	}
	switch {
	case runningForOwner >= maxRunningPerOwner:
		return ErrOwnerBusy
	case running >= maxRunningJobs:
		return ErrTooManyJobs
	}
	return nil
}

// Get returns a job, only to the person who started it.
func (j *Jobs) Get(id, owner string) (*Snapshot, bool) {
	j.mu.Lock()
	found, ok := j.jobs[id]
	j.mu.Unlock()
	if !ok || found.owner != owner {
		return nil, false
	}

	found.mu.Lock()
	defer found.mu.Unlock()
	return &Snapshot{
		ID: found.id, Info: found.info, TotalPages: found.totalPages,
		Chunks: append([]ChunkStatus(nil), found.chunks...), Finished: found.finished, Err: found.err,
		SolveTotal: found.solveTotal, SolveDone: found.solveDone,
		Saving: found.saving, SaveStage: found.saveStage, SaveTotal: found.saveTotal, SaveDone: found.saveDone,
		SaveOutcome: found.saveResult,
		Problems:    found.problems, Rejected: found.rejected, Taxonomy: found.taxonomy,
	}, true
}

// ErrOwnerBusy and ErrTooManyJobs are why Start says no when readings are going on already: one of the person's own,
// or too many from everybody.
var (
	ErrOwnerBusy   = errors.New("a PDF of this person is being read already")
	ErrTooManyJobs = errors.New("too many PDFs are being read")
)

// ErrNotReady, ErrSaving and ErrJobGone are why BeginSave says no.
var (
	ErrJobGone  = errors.New("the upload is no longer available")
	ErrNotReady = errors.New("the PDF has not been read yet")
	ErrSaving   = errors.New("the problems are already being saved")
)

// BeginSave claims the right to save the problems of a finished job, so that a double click or a second tab does not
// save them twice at the same moment. The saving goes on in the background, reporting with SaveProgress, and EndSave
// ends it with its outcome. Saving the same problems again later is safe, because the similarity check finds what was
// saved already.
func (j *Jobs) BeginSave(id, owner string) (*Snapshot, error) {
	j.mu.Lock()
	found, ok := j.jobs[id]
	j.mu.Unlock()
	if !ok || found.owner != owner {
		return nil, ErrJobGone
	}
	found.mu.Lock()
	defer found.mu.Unlock()
	switch {
	case !found.finished || found.err != nil:
		return nil, ErrNotReady
	case found.saving:
		return nil, ErrSaving
	}
	found.saving = true
	found.saveStage, found.saveTotal, found.saveDone, found.saveResult = "", 0, 0, nil
	return &Snapshot{
		ID: found.id, Info: found.info, TotalPages: found.totalPages, Finished: true,
		Problems: found.problems, Rejected: found.rejected, Taxonomy: found.taxonomy,
	}, nil
}

// SaveProgress tells how far a save has got: done of total in the named stage.
func (j *Jobs) SaveProgress(id, stage string, done, total int) {
	j.mu.Lock()
	found, ok := j.jobs[id]
	j.mu.Unlock()
	if !ok {
		return
	}
	found.mu.Lock()
	found.saveStage, found.saveDone, found.saveTotal = stage, done, total
	found.mu.Unlock()
}

// EndSave ends what BeginSave began and keeps its outcome, for the page that asks how the save went.
func (j *Jobs) EndSave(id string, outcome any) {
	j.mu.Lock()
	found, ok := j.jobs[id]
	j.mu.Unlock()
	if !ok {
		return
	}
	found.mu.Lock()
	found.saving = false
	found.saveResult = outcome
	found.mu.Unlock()
}

// Drop forgets a job that is not needed any more, such as one whose problems were all saved. A job being saved stays.
func (j *Jobs) Drop(id, owner string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	found, ok := j.jobs[id]
	if !ok || found.owner != owner {
		return
	}
	found.mu.Lock()
	saving := found.saving
	found.mu.Unlock()
	if !saving {
		delete(j.jobs, id)
	}
}

func (j *Jobs) dropOldJobs() {
	now := j.now()
	for id, old := range j.jobs {
		old.mu.Lock()
		expired := !old.saving && ((old.finished && now.Sub(old.finishedAt) > j.keepFor) || now.Sub(old.created) > 3*j.keepFor)
		old.mu.Unlock()
		if expired {
			delete(j.jobs, id)
		}
	}

	var finished []string
	for id, old := range j.jobs {
		old.mu.Lock()
		if old.finished && !old.saving {
			finished = append(finished, id)
		}
		old.mu.Unlock()
	}
	if len(finished) > maxFinishedJobs {
		sort.Slice(finished, func(a, b int) bool { return j.jobs[finished[a]].finishedAt.Before(j.jobs[finished[b]].finishedAt) })
		for _, id := range finished[:len(finished)-maxFinishedJobs] {
			delete(j.jobs, id)
		}
	}
}

func (j *Jobs) run(running *job, pdf []byte) {
	defer func() {
		// a panic in a background goroutine would end the whole server
		if recovered := recover(); recovered != nil {
			log.Printf("bulk upload: reading job %s panicked: %v", running.id, recovered)
			running.complete(nil, nil, fmt.Errorf("reading the PDF failed unexpectedly"), j.now())
		}
	}()

	chunks, _, err := SplitPDF(pdf, j.pagesPerChunk, j.maxPages)
	if err != nil {
		log.Printf("bulk upload: cutting the PDF into chunks: %v", err)
		running.complete(nil, nil, err, j.now())
		return
	}
	running.setChunks(chunks)
	figures := j.findFigures(running, pdf)

	var wait sync.WaitGroup
	slots := make(chan struct{}, j.parallel)
	for i := range chunks {
		wait.Add(1)
		slots <- struct{}{}
		go func() {
			defer wait.Done()
			defer func() { <-slots }()
			j.readChunk(running, chunks[i], figures)
		}()
	}
	wait.Wait()

	// the answers are in the PDF next to the problems, or in a key somewhere else in it, and only what is still
	// without an answer is worked out by the model
	problems, rejected, key := running.merge()
	problems, rejected = applyKey(problems, rejected, key, running.taxonomy, running.hasFailedChunk())
	problems, rejected = j.solve(running, problems, rejected)
	attachFigures(problems, running.figures)
	running.figures = nil
	running.complete(problems, rejected, nil, j.now())
}

// findFigures crops the figures out of the PDF. When that fails the PDF is still read, with its figures described
// in words, since a picture is worth less than the problems around it.
func (j *Jobs) findFigures(running *job, pdf []byte) []Figure {
	if j.figures == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), findTimeout)
	defer cancel()
	found, err := j.figures.Find(ctx, pdf)
	if err != nil {
		log.Printf("bulk upload: finding the figures of job %s: %v", running.id, err)
		return nil
	}
	running.figures = make(map[int]Figure, len(found))
	for _, figure := range found {
		running.figures[figure.Number] = figure
	}
	return found
}

func (j *Jobs) readChunk(running *job, chunk Chunk, figures []Figure) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf("bulk upload: reading pages %s panicked: %v", chunk.Pages(), recovered)
			running.chunkDone(chunk.Index, nil, fmt.Errorf("reading the pages failed unexpectedly"))
		}
	}()

	running.chunkRunning(chunk.Index)
	// the request that started the job has long been answered, so the reading has a time limit of its own
	ctx, cancel := context.WithTimeout(context.Background(), j.chunkTimeout)
	defer cancel()

	scope := chunk.Scope()
	last := chunk.LastPage
	if chunk.Lookahead {
		last++
	}
	scope.Figures = figuresOnPages(figures, chunk.FirstPage, last)
	result, err := j.extractor.Extract(ctx, chunk.PDF, running.taxonomy, scope)
	if err != nil {
		log.Printf("bulk upload: reading pages %s: %v", chunk.Pages(), err)
	}
	running.chunkDone(chunk.Index, result, err)
}

func (r *job) setChunks(chunks []Chunk) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.chunks = make([]ChunkStatus, len(chunks))
	r.results = make([]*Result, len(chunks))
	for i, chunk := range chunks {
		r.chunks[i] = ChunkStatus{Pages: chunk.Pages()}
	}
}

func (r *job) chunkRunning(index int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.chunks[index].State = ChunkRunning
}

func (r *job) chunkDone(index int, result *Result, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		r.chunks[index].State, r.chunks[index].Err = ChunkFailed, err
		return
	}
	r.chunks[index].State = ChunkDone
	r.results[index] = result
}

// hasFailedChunk says whether some pages could not be read, so that problems may be missing from what was read.
func (r *job) hasFailedChunk() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, chunk := range r.chunks {
		if chunk.State == ChunkFailed {
			return true
		}
	}
	return false
}

// merge puts together what the chunks read, in page order. A problem that is the same as one already read, in its
// question and its options, is dropped: the reading of each chunk is told to skip what began on another chunk's
// pages, and this catches a model that did not. One that is only very much like an earlier problem is dropped too,
// but named in the rejected list, so that nobody loses a problem without being able to see it.
func (r *job) merge() (problems []Extracted, rejected []Rejected, key []KeyEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()

	seen := map[string]bool{}
	byNumber := map[int][]string{} // the questions and options kept so far, by printed number
	for i, result := range r.results {
		if result == nil {
			continue
		}
		pages := r.chunks[i].Pages
		for _, problem := range result.Problems {
			text := questionKey(problem)
			if seen[text] {
				continue
			}
			if sameProblemAgain(byNumber[problem.Number], text) {
				rejected = append(rejected, Rejected{
					Number:  problem.Number, // as printed in the PDF
					Pages:   pages,
					Reason:  "Left out: it looks like a repeat of an earlier problem with the same number.",
					Preview: preview(problem.raw.Question),
				})
				continue
			}
			seen[text] = true
			if problem.Number > 0 {
				byNumber[problem.Number] = append(byNumber[problem.Number], text)
			}
			problem.Pages = pages
			problems = append(problems, problem)
		}
		for _, entry := range result.Rejected {
			entry.Pages = pages
			rejected = append(rejected, entry)
		}
		key = append(key, result.Key...)
	}
	r.results = nil
	return problems, rejected, key
}

// complete marks the job as done with what it found.
func (r *job) complete(problems []Extracted, rejected []Rejected, err error, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.problems, r.rejected = problems, rejected
	r.err = err
	r.finished = true
	r.finishedAt = at
}

// repeatSimilarity is the share of the words of the shorter problem that the other has too, from which they are
// taken for one problem. It is the bar that db-service sets for a look-alike.
const repeatSimilarity = 0.75

// figureText is what the model writes in place of a figure, which it words differently each time it reads one.
var figureText = regexp.MustCompile(`\[\[\s*figure\s+\d+\s*\]\]|\[figure[^\]]*\]`)

// sameProblemAgain tells whether a problem (its question and options) is one already kept under the same printed
// number, even if the model wrote it out differently the second time. How a figure is worded is left out of the
// comparison, since that is what differs. Numbering that restarts in another section has problems that share few
// words, so it is not taken for a repeat.
func sameProblemAgain(kept []string, text string) bool {
	words := wordSet(text)
	for _, earlier := range kept {
		other := wordSet(earlier)
		smaller := min(len(words), len(other))
		if smaller < 3 {
			continue
		}
		shared := 0
		for word := range words {
			if other[word] {
				shared++
			}
		}
		if float64(shared) >= repeatSimilarity*float64(smaller) {
			return true
		}
	}
	return false
}

func wordSet(text string) map[string]bool {
	words := map[string]bool{}
	for _, word := range strings.FieldsFunc(figureText.ReplaceAllString(text, " "), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		words[word] = true
	}
	return words
}

// questionKey is the question and the options with their case, spacing and markup removed, so that the same problem
// read twice is found. The options are part of it: two problems can share a stem such as "Which of the following is
// correct?" and differ only there.
func questionKey(problem Extracted) string {
	if len(problem.Problem.LangVersions) == 0 {
		return ""
	}
	content := problem.Problem.LangVersions[0].MetaData
	text := string(content.Question)
	for _, option := range content.Options {
		text += " | " + string(option)
	}
	return strings.Join(strings.Fields(strings.NewReplacer("<p>", " ", "</p>", " ", "<br>", " ").Replace(strings.ToLower(text))), " ")
}

func countPages(pdf []byte) (int, error) {
	total, err := api.PageCount(bytes.NewReader(pdf), pdfConfig())
	if err != nil || total < 1 {
		return 0, fmt.Errorf("%w: %v", ErrUnreadablePDF, err)
	}
	return total, nil
}

func newJobID() (string, error) {
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	return hex.EncodeToString(random), nil
}
