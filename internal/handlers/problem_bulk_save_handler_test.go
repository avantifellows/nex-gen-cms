package handlers

import (
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/avantifellows/nex-gen-cms/internal/extraction"
	"github.com/avantifellows/nex-gen-cms/internal/models"
	local_repo "github.com/avantifellows/nex-gen-cms/internal/repositories/local"
	remote_repo "github.com/avantifellows/nex-gen-cms/internal/repositories/remote"
	"github.com/avantifellows/nex-gen-cms/internal/services"
)

// fakeDB is a db-service that knows the chapter's topics and skills, finds the problems it is told are duplicates,
// and keeps the problems it is asked to create.
type fakeDB struct {
	mu         sync.Mutex
	created    []map[string]any
	similar    func(question string) string // the code of the duplicate of a question, or ""
	failCreate func(question string) bool
	batchDown  bool // the batch request itself fails
	requests   int  // how many batch requests came

	searchDelay   time.Duration // how long each duplicate search takes
	searching     int           // searches going on now
	mostSearching int           // the most searches that were going on at once
	batchSizes    []int         // how many problems each batch request had
	dropBatchAt   int           // the batch request, counted from 1, whose connection is closed without an answer
	rejectBatchAt int           // the batch request, counted from 1, that db-service answers with an error
}

func (db *fakeDB) createdProblems() []map[string]any {
	db.mu.Lock()
	defer db.mu.Unlock()
	return append([]map[string]any(nil), db.created...)
}

func newSavingTestHandler(t *testing.T, extractor extraction.Extractor, db *fakeDB) *ProblemsHandler {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		switch {
		case request.URL.Path == "/topic":
			_, _ = responseWriter.Write([]byte(topicsJSON))
		case request.URL.Path == "/skill":
			_, _ = responseWriter.Write([]byte(skillsJSON))
		case request.URL.Path == "/problems/similar-search" && request.Method == http.MethodPost:
			var search struct {
				Languages []struct {
					Text string `json:"text"`
				} `json:"languages"`
			}
			_ = json.Unmarshal(body, &search)
			db.mu.Lock()
			db.searching++
			db.mostSearching = max(db.mostSearching, db.searching)
			db.mu.Unlock()
			time.Sleep(db.searchDelay)
			db.mu.Lock()
			db.searching--
			db.mu.Unlock()
			matches := []map[string]any{}
			if db.similar != nil {
				if code := db.similar(search.Languages[0].Text); code != "" {
					matches = append(matches, map[string]any{"id": 7, "code": code, "lang_code": "en", "match_score": 0.93})
				}
			}
			_ = json.NewEncoder(responseWriter).Encode(map[string]any{"problems": matches})
		case request.URL.Path == "/resources/problems/batch" && request.Method == http.MethodPost:
			var batch struct {
				Problems []map[string]any `json:"problems"`
			}
			_ = json.Unmarshal(body, &batch)
			db.mu.Lock()
			db.requests++
			request := db.requests
			db.batchSizes = append(db.batchSizes, len(batch.Problems))
			db.mu.Unlock()
			if db.dropBatchAt == request {
				connection, _, _ := responseWriter.(http.Hijacker).Hijack()
				_ = connection.Close()
				return
			}
			if db.batchDown || db.rejectBatchAt == request {
				http.Error(responseWriter, "down", http.StatusInternalServerError)
				return
			}
			failed := []map[string]any{}
			for index, problem := range batch.Problems {
				if db.failCreate != nil && db.failCreate(questionOf(problem)) {
					failed = append(failed, map[string]any{"index": index, "error": "invalid"})
					continue
				}
				db.mu.Lock()
				db.created = append(db.created, problem)
				db.mu.Unlock()
			}
			_ = json.NewEncoder(responseWriter).Encode(map[string]any{"created": []any{}, "failed": failed})
		default:
			http.NotFound(responseWriter, request)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("DB_SERVICE_ENDPOINT", server.URL+"/")

	cacheRepo := local_repo.NewCacheRepository(time.Minute, time.Minute)
	apiRepo := remote_repo.NewAPIRepository()
	return &ProblemsHandler{
		problemsService: services.NewService[models.Problem](cacheRepo, apiRepo),
		topicsService:   services.NewService[models.Topic](cacheRepo, apiRepo),
		skillsService:   services.NewService[models.Skill](cacheRepo, apiRepo),
		jobs:            extraction.NewJobs(extractor),
	}
}

func questionOf(problem map[string]any) string {
	versions, _ := problem["lang_versions"].([]any)
	if len(versions) == 0 {
		return ""
	}
	meta, _ := versions[0].(map[string]any)["meta_data"].(map[string]any)
	text, _ := meta["text"].(string)
	return text
}

// readTwoProblems uploads a PDF whose reading gives two problems, and returns the id of the finished job.
func readTwoProblems(t *testing.T, handler *ProblemsHandler) string {
	t.Helper()
	recorder := postBulkUploadTo(t, handler, validBulkUploadFields(), &bulkUploadFile{"paper.pdf", pdfBytes(1 << 10)})
	match := regexp.MustCompile(`job=([0-9a-f]+)`).FindStringSubmatch(recorder.Body.String())
	if match == nil {
		t.Fatalf("the result should carry the job it can save: %s", recorder.Body.String())
	}
	return match[1]
}

func twoProblems() *extraction.Result {
	first := extracted(extraction.SubtypeMCQSingleAnswer, "medium", "First question", []string{"2"}, []int16{12}, []int16{4})
	first.Problem.LangVersions[0].MetaData.Options = []template.HTML{"a", "b"}
	first.Problem.LangVersions[0].MetaData.Solutions = []models.Solution{{Type: "text", Value: "Because b."}}
	second := extracted(extraction.SubtypeIntegerType, "hard", "Second question", []string{"5"}, nil, nil)
	return &extraction.Result{Problems: []extraction.Extracted{first, second}}
}

// startBulkSave presses Save: the answer is the progress bar, since the saving goes on in the background.
func startBulkSave(handler *ProblemsHandler, jobID string, fields url.Values) *httptest.ResponseRecorder {
	request := asEditor(httptest.NewRequest(http.MethodPost, "/chapter/bulk-upload/save?job="+jobID, strings.NewReader(fields.Encode())))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recorder := httptest.NewRecorder()
	handler.SaveBulkUploadProblems(recorder, request)
	return recorder
}

func askSaveProgress(handler *ProblemsHandler, jobID string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	handler.BulkUploadSaveProgress(recorder, asEditor(httptest.NewRequest(http.MethodGet, "/chapter/bulk-upload/save/progress?job="+jobID, nil)))
	return recorder
}

// saveBulkProblems presses Save and asks how it went until the saving is done, as the page does. It returns what the
// page ends up showing, or the answer to Save itself when that was an error.
func saveBulkProblems(handler *ProblemsHandler, jobID string, fields url.Values) *httptest.ResponseRecorder {
	started := startBulkSave(handler, jobID, fields)
	if started.Code != http.StatusOK {
		return started
	}
	for range 400 {
		answer := askSaveProgress(handler, jobID)
		if !strings.Contains(answer.Body.String(), `id="bulk-upload-save-progress"`) {
			return answer
		}
		time.Sleep(10 * time.Millisecond)
	}
	panic("the saving did not end")
}

func saveFields() url.Values {
	fields := url.Values{}
	for name, value := range validBulkUploadFields() {
		fields.Set(name, value)
	}
	return fields
}

func TestSavingStoresEveryProblemTaggedForVerificationInTheChosenChapter(t *testing.T) {
	db := &fakeDB{}
	handler := newSavingTestHandler(t, &fakeExtractor{result: twoProblems()}, db)
	jobID := readTwoProblems(t, handler)

	recorder := saveBulkProblems(handler, jobID, saveFields())

	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "Saved 2 problems") {
		t.Fatalf("status %d: %s", recorder.Code, recorder.Body.String())
	}
	created := db.createdProblems()
	if len(created) != 2 {
		t.Fatalf("created %d problems", len(created))
	}
	first := created[0]
	if first["type"] != "problem" || first["subtype"] != extraction.SubtypeMCQSingleAnswer || first["difficulty_level"] != "medium" ||
		first["chapter_id"] != float64(12) || first["subject_id"] != float64(2) {
		t.Errorf("first = %v", first)
	}
	if tags, _ := first["tags"].([]any); len(tags) != 1 || tags[0] != "needs verification" {
		t.Errorf("tags = %v", first["tags"])
	}
	grades, _ := first["curriculum_grades"].([]any)
	if len(grades) != 1 || grades[0].(map[string]any)["curriculum_id"] != float64(1) || grades[0].(map[string]any)["grade_id"] != float64(11) {
		t.Errorf("curriculum_grades = %v", first["curriculum_grades"])
	}
	meta := first["lang_versions"].([]any)[0].(map[string]any)["meta_data"].(map[string]any)
	if meta["answer"].([]any)[0] != "2" || len(meta["options"].([]any)) != 2 || !strings.Contains(meta["solutions"].([]any)[0].(map[string]any)["value"].(string), "Because b.") {
		t.Errorf("meta_data = %v", meta)
	}
	if ids, _ := first["topic_ids"].([]any); len(ids) != 1 || ids[0] != float64(12) {
		t.Errorf("topic_ids = %v", first["topic_ids"])
	}

	// a problem with no topics or skills sends empty lists, not null, which db-service does not take
	second := created[1]
	for _, field := range []string{"topic_ids", "skill_ids"} {
		if list, ok := second[field].([]any); !ok || len(list) != 0 {
			t.Errorf("%s = %#v, want an empty list", field, second[field])
		}
	}
	if params, _ := second["type_params"].(map[string]any); params["test_ids"] == nil {
		t.Errorf("type_params = %v", second["type_params"])
	}
	if db.requests != 1 {
		t.Errorf("%d batch requests, want the problems sent together in one", db.requests)
	}
	if strings.Contains(recorder.Body.String(), "bulk-upload-save-failed") {
		t.Errorf("nothing failed: %s", recorder.Body.String())
	}
}

func TestSavingLeavesOutAProblemTheCurriculumHasAndSaysWhich(t *testing.T) {
	db := &fakeDB{similar: func(question string) string {
		if question == "First question" {
			return "PRB-77"
		}
		return ""
	}}
	handler := newSavingTestHandler(t, &fakeExtractor{result: twoProblems()}, db)
	jobID := readTwoProblems(t, handler)

	recorder := saveBulkProblems(handler, jobID, saveFields())

	body := recorder.Body.String()
	if !strings.Contains(body, "Saved 1 problem,") || !strings.Contains(body, "Problem 1: PRB-77 (93% alike)") {
		t.Errorf("body: %s", body)
	}
	if created := db.createdProblems(); len(created) != 1 || questionOf(created[0]) != "Second question" {
		t.Errorf("created = %v", created)
	}
}

func TestSavingReportsWhatCouldNotBeSavedAndOffersToTryAgain(t *testing.T) {
	db := &fakeDB{failCreate: func(question string) bool { return question == "Second question" }}
	handler := newSavingTestHandler(t, &fakeExtractor{result: twoProblems()}, db)
	jobID := readTwoProblems(t, handler)

	recorder := saveBulkProblems(handler, jobID, saveFields())

	body := recorder.Body.String()
	for _, want := range []string{"Saved 1 problem,", "1 problem could not be saved", "Problem 2: It could not be saved right now."} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q: %s", want, body)
		}
	}
	if strings.Contains(body, "Save again") {
		t.Errorf("there is no second try on this screen: %s", body)
	}
}

func TestSavingWhenDBServiceIsDownReportsEveryProblemAsNotSaved(t *testing.T) {
	db := &fakeDB{batchDown: true}
	handler := newSavingTestHandler(t, &fakeExtractor{result: twoProblems()}, db)
	jobID := readTwoProblems(t, handler)

	body := saveBulkProblems(handler, jobID, saveFields()).Body.String()

	for _, want := range []string{"No problems were saved.", "2 problems could not be saved", "Problem 1:", "Problem 2:"} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q: %s", want, body)
		}
	}
}

func TestSavingNeedsTheScreensChoicesAndAFinishedJob(t *testing.T) {
	handler := newSavingTestHandler(t, &fakeExtractor{result: twoProblems()}, &fakeDB{})
	jobID := readTwoProblems(t, handler)

	withoutSubject := saveFields()
	withoutSubject.Del(SUBJECT_DROPDOWN_NAME)
	withoutChapter := saveFields()
	withoutChapter.Del(QueryParamChapterID)

	for name, test := range map[string]struct {
		job    string
		fields url.Values
		status int
	}{
		"no subject":    {jobID, withoutSubject, http.StatusUnprocessableEntity},
		"no chapter":    {jobID, withoutChapter, http.StatusBadRequest},
		"unknown job":   {"abc", saveFields(), http.StatusNotFound},
		"no job at all": {"", saveFields(), http.StatusNotFound},
	} {
		recorder := saveBulkProblems(handler, test.job, test.fields)
		if recorder.Code != test.status || recorder.Header().Get(bulkUploadResultHeader) == "" {
			t.Errorf("%s: status %d, want %d: %s", name, recorder.Code, test.status, recorder.Body.String())
		}
	}
}

func TestSavingIsRefusedWhileTheReadingGoesOnAndForAnotherPerson(t *testing.T) {
	extractor := &fakeExtractor{result: twoProblems(), gate: make(chan struct{})}
	handler := newSavingTestHandler(t, extractor, &fakeDB{})
	recorder := postBulkUploadOnce(t, handler, validBulkUploadFields(), &bulkUploadFile{"paper.pdf", pdfBytes(1 << 10)})
	jobID := progressJobPattern.FindStringSubmatch(recorder.Body.String())[1]

	if got := saveBulkProblems(handler, jobID, saveFields()); got.Code != http.StatusConflict {
		t.Errorf("while reading: status %d", got.Code)
	}
	close(extractor.gate)

	// somebody else's job is not there to them
	if _, err := handler.jobs.BeginSave(jobID, "someone@else.org"); err != extraction.ErrJobGone {
		t.Errorf("another owner: %v", err)
	}
}

func TestSavingTheSameProblemsAtTheSameTimeIsRefused(t *testing.T) {
	handler := newSavingTestHandler(t, &fakeExtractor{result: twoProblems()}, &fakeDB{})
	jobID := readTwoProblems(t, handler)

	if _, err := handler.jobs.BeginSave(jobID, bulkUploadOwner(asEditor(httptest.NewRequest(http.MethodGet, "/", nil)))); err != nil {
		t.Fatalf("first claim: %v", err)
	}
	if got := saveBulkProblems(handler, jobID, saveFields()); got.Code != http.StatusConflict {
		t.Errorf("while another save runs: status %d", got.Code)
	}
	handler.jobs.EndSave(jobID, nil)
	if got := saveBulkProblems(handler, jobID, saveFields()); got.Code != http.StatusOK {
		t.Errorf("after it ended: status %d", got.Code)
	}
}

func TestSavingRouteOnlyTakesPost(t *testing.T) {
	handler := newSavingTestHandler(t, &fakeExtractor{result: twoProblems()}, &fakeDB{})
	recorder := httptest.NewRecorder()
	handler.SaveBulkUploadProblems(recorder, httptest.NewRequest(http.MethodGet, "/chapter/bulk-upload/save", nil))
	if recorder.Code != http.StatusMethodNotAllowed || recorder.Header().Get("Allow") != http.MethodPost {
		t.Errorf("status %d, Allow %q", recorder.Code, recorder.Header().Get("Allow"))
	}
}

func TestTheResultOffersToSaveWhatWasRead(t *testing.T) {
	handler := newSavingTestHandler(t, &fakeExtractor{result: twoProblems()}, &fakeDB{})
	recorder := postBulkUploadTo(t, handler, validBulkUploadFields(), &bulkUploadFile{"paper.pdf", pdfBytes(1 << 10)})
	body := recorder.Body.String()

	for _, want := range []string{`id="bulk-upload-save-btn"`, "/chapter/bulk-upload/save?job=", "Save 2 problems to this chapter",
		`hx-encoding="application/x-www-form-urlencoded"`, `id="bulk-upload-save-outcome"`, "#curriculum-dropdown", "[name=chapter_id]"} {
		if !strings.Contains(body, want) {
			t.Errorf("result lacks %q", want)
		}
	}

	// with nothing read there is nothing to save
	empty := newSavingTestHandler(t, &fakeExtractor{result: &extraction.Result{}}, &fakeDB{})
	if got := postBulkUploadTo(t, empty, validBulkUploadFields(), &bulkUploadFile{"paper.pdf", pdfBytes(1 << 10)}); strings.Contains(got.Body.String(), "bulk-upload-save-btn") {
		t.Errorf("no save button for no problems: %s", got.Body.String())
	}
}

func TestSavingUsesTheTypesChosenOnTheScreen(t *testing.T) {
	db := &fakeDB{}
	handler := newSavingTestHandler(t, &fakeExtractor{result: twoProblems()}, db)
	jobID := readTwoProblems(t, handler)

	fields := saveFields()
	fields.Set("subtype-1", extraction.SubtypeMCQMultipleAnswer)
	fields.Set("subtype-2", extraction.SubtypeNumericalAnswer)
	recorder := saveBulkProblems(handler, jobID, fields)

	if !strings.Contains(recorder.Body.String(), "Saved 2 problems") {
		t.Fatalf("body: %s", recorder.Body.String())
	}
	created := db.createdProblems()
	if len(created) != 2 || created[0]["subtype"] != extraction.SubtypeMCQMultipleAnswer || created[1]["subtype"] != extraction.SubtypeNumericalAnswer {
		t.Errorf("subtypes = %v, %v", created[0]["subtype"], created[1]["subtype"])
	}
	// a type that is not changed is saved as it was read
	again := saveBulkProblems(handler, readTwoProblems(t, handler), saveFields())
	if !strings.Contains(again.Body.String(), "Saved 2 problems") || db.createdProblems()[2]["subtype"] != extraction.SubtypeMCQSingleAnswer {
		t.Errorf("unchanged: %s", again.Body.String())
	}
}

func TestSavingRefusesATypeThatTheAnswerDoesNotFit(t *testing.T) {
	db := &fakeDB{}
	handler := newSavingTestHandler(t, &fakeExtractor{result: twoProblems()}, db)
	jobID := readTwoProblems(t, handler)

	fields := saveFields()
	fields.Set("subtype-1", extraction.SubtypeIntegerType) // choice answers cannot become a value
	fields.Set("subtype-2", "nonsense")
	body := saveBulkProblems(handler, jobID, fields).Body.String()

	for _, want := range []string{"No problems were saved.", "2 problems could not be saved", "Problem 1:", "Problem 2:", "cannot be changed"} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q: %s", want, body)
		}
	}
	if len(db.createdProblems()) != 0 {
		t.Errorf("nothing should have been saved: %v", db.createdProblems())
	}
}

func TestTheResultLetsTheTypeBeChangedWithinItsFamily(t *testing.T) {
	handler := newSavingTestHandler(t, &fakeExtractor{result: twoProblems()}, &fakeDB{})
	body := postBulkUploadTo(t, handler, validBulkUploadFields(), &bulkUploadFile{"paper.pdf", pdfBytes(1 << 10)}).Body.String()

	for _, want := range []string{`name="subtype-1"`, `name="subtype-2"`,
		`<option value="mcq_single_answer" selected>`, `<option value="mcq_multiple_answer">`, `<option value="matrix_match">`,
		`<option value="integer_type" selected>`, `<option value="numerical_answer">`, "#bulk-upload-problems select"} {
		if !strings.Contains(body, want) {
			t.Errorf("result lacks %q", want)
		}
	}
	if strings.Contains(body, `value="comprehension"`) || strings.Contains(body, `name="subtype-1"><option value="integer_type"`) {
		t.Errorf("only types of the same family are offered: %s", body)
	}
}

// problemsToSave is a PDF's worth of problems, each with a question of its own.
func problemsToSave(count int) *extraction.Result {
	result := &extraction.Result{}
	for i := 1; i <= count; i++ {
		result.Problems = append(result.Problems, extracted(extraction.SubtypeIntegerType, "easy", fmt.Sprintf("Question %d", i), []string{"5"}, nil, nil))
	}
	return result
}

func readProblems(t *testing.T, count int, db *fakeDB) (*ProblemsHandler, string) {
	t.Helper()
	handler := newSavingTestHandler(t, &fakeExtractor{result: problemsToSave(count)}, db)
	return handler, readTwoProblems(t, handler)
}

// Saving a PDF's problems takes longer than a request may, so Save answers at once and the page asks how it went.
func TestSavingAnswersAtOnceWithAProgressBarThatTheServerKeepsCurrent(t *testing.T) {
	db := &fakeDB{searchDelay: 50 * time.Millisecond}
	handler, jobID := readProblems(t, 3, db)

	started := startBulkSave(handler, jobID, saveFields())
	body := started.Body.String()
	for _, want := range []string{`id="bulk-upload-save-progress"`, "/chapter/bulk-upload/save/progress?job=" + jobID, `hx-trigger="every 3s"`,
		`hx-target="#bulk-upload-save-outcome"`} {
		if started.Code != http.StatusOK || !strings.Contains(body, want) {
			t.Fatalf("status %d, lacks %q: %s", started.Code, want, body)
		}
	}
	if strings.Contains(body, "Saved ") {
		t.Errorf("nothing is saved yet: %s", body)
	}

	// while it goes on the answer is the progress bar again, and it is refused a second time
	if got := askSaveProgress(handler, jobID); !strings.Contains(got.Body.String(), `id="bulk-upload-save-progress"`) {
		t.Errorf("while saving: %s", got.Body.String())
	}
	if got := startBulkSave(handler, jobID, saveFields()); got.Code != http.StatusConflict {
		t.Errorf("a second Save while it goes on: status %d", got.Code)
	}
	// and then what was saved, once
	for range 400 {
		if got := askSaveProgress(handler, jobID); strings.Contains(got.Body.String(), "Saved 3 problems") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the saving never ended")
}

func TestSaveProgressHasNothingToSayForAJobThatIsNotSavingOrNotYours(t *testing.T) {
	handler, jobID := readProblems(t, 2, &fakeDB{})

	if got := askSaveProgress(handler, jobID); got.Code != http.StatusNotFound || got.Header().Get(bulkUploadResultHeader) == "" {
		t.Errorf("never saved: status %d", got.Code)
	}
	if got := askSaveProgress(handler, "abc"); got.Code != http.StatusNotFound {
		t.Errorf("unknown job: status %d", got.Code)
	}
	post := httptest.NewRecorder()
	handler.BulkUploadSaveProgress(post, httptest.NewRequest(http.MethodPost, "/chapter/bulk-upload/save/progress", nil))
	if post.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: status %d", post.Code)
	}
}

func TestDuplicateChecksRunSeveralAtATimeAndKeepTheOrder(t *testing.T) {
	db := &fakeDB{searchDelay: 30 * time.Millisecond, similar: func(question string) string {
		if question == "Question 7" {
			return "PRB-7"
		}
		return ""
	}}
	handler, jobID := readProblems(t, 12, db)

	body := saveBulkProblems(handler, jobID, saveFields()).Body.String()

	if !strings.Contains(body, "Saved 11 problems") || !strings.Contains(body, "Problem 7: PRB-7") {
		t.Errorf("body: %s", body)
	}
	if db.mostSearching < 2 || db.mostSearching > saveCheckWorkers {
		t.Errorf("%d searches at once, want between 2 and %d", db.mostSearching, saveCheckWorkers)
	}
	created := db.createdProblems()
	if len(created) != 11 || questionOf(created[0]) != "Question 1" || questionOf(created[6]) != "Question 8" {
		t.Errorf("the problems should be saved in the order of the PDF: %d created", len(created))
	}
}

func TestProblemsGoToDBServiceInBatchesAndOneBatchFailingLosesOnlyItsOwn(t *testing.T) {
	db := &fakeDB{rejectBatchAt: 2}
	handler, jobID := readProblems(t, 60, db)

	body := saveBulkProblems(handler, jobID, saveFields()).Body.String()

	if !slices.Equal(db.batchSizes, []int{25, 25, 10}) {
		t.Errorf("batches of %v", db.batchSizes)
	}
	// problems 26 to 50 were the second batch
	for _, want := range []string{"Saved 35 problems", "25 problems could not be saved", "Problem 26: It could not be saved right now.", "Problem 50:"} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q: %s", want, body)
		}
	}
	if strings.Contains(body, "Problem 25:") || strings.Contains(body, "Problem 51:") {
		t.Errorf("only the second batch failed: %s", body)
	}
	if len(db.createdProblems()) != 35 {
		t.Errorf("created %d", len(db.createdProblems()))
	}
}

// A batch that gets no answer may have been stored, so the page does not say it was not.
func TestABatchWithNoAnswerIsNotReportedAsNotSaved(t *testing.T) {
	db := &fakeDB{dropBatchAt: 1}
	handler, jobID := readProblems(t, 2, db)

	body := saveBulkProblems(handler, jobID, saveFields()).Body.String()

	if !strings.Contains(body, "may have been saved") || strings.Contains(body, "could not be saved right now") {
		t.Errorf("body: %s", body)
	}
}

// The topics were offered for the curriculum, grade and subject of the upload, so a save under others is refused,
// and it leaves the job free to be saved under the right ones.
func TestSavingUnderAnotherCurriculumGradeOrSubjectThanTheUploadIsRefused(t *testing.T) {
	db := &fakeDB{}
	handler := newSavingTestHandler(t, &fakeExtractor{result: twoProblems()}, db)
	jobID := readTwoProblems(t, handler)

	for _, name := range []string{CURRICULUM_DROPDOWN_NAME, GRADE_DROPDOWN_NAME, SUBJECT_DROPDOWN_NAME} {
		fields := saveFields()
		fields.Set(name, "99")
		recorder := startBulkSave(handler, jobID, fields)
		if recorder.Code != http.StatusConflict || !strings.Contains(recorder.Body.String(), "was changed after the PDF was uploaded") {
			t.Errorf("%s changed: status %d: %s", name, recorder.Code, recorder.Body.String())
		}
	}
	if len(db.createdProblems()) != 0 {
		t.Errorf("nothing should have been saved")
	}

	if recorder := saveBulkProblems(handler, jobID, saveFields()); recorder.Code != http.StatusOK {
		t.Errorf("saving under the upload's own choices afterwards: status %d: %s", recorder.Code, recorder.Body.String())
	}
	if len(db.createdProblems()) != 2 {
		t.Errorf("got %d problems saved, want 2", len(db.createdProblems()))
	}
}

func payloadWithQuestion(size int) bulkProblemPayload {
	question := template.HTML(strings.Repeat("x", size))
	return bulkProblemPayload{LangVersions: []models.LangVersion{{LangCode: "en", MetaData: models.ProbMetaData{Question: question}}}}
}

func TestBatchEndSplitsBySizeAndByBytesButNeverLeavesABatchEmpty(t *testing.T) {
	small := make([]bulkProblemPayload, 30)
	for i := range small {
		small[i] = payloadWithQuestion(10)
	}
	if end := batchEnd(small, 0); end != saveBatchSize {
		t.Errorf("small problems: the batch ends at %d, want %d", end, saveBatchSize)
	}
	if end := batchEnd(small, saveBatchSize); end != 30 {
		t.Errorf("the rest: the batch ends at %d, want 30", end)
	}

	third := saveBatchBytes / 3
	pictures := []bulkProblemPayload{payloadWithQuestion(third), payloadWithQuestion(third), payloadWithQuestion(third)}
	if end := batchEnd(pictures, 0); end != 2 {
		t.Errorf("problems of a third of the limit: the batch ends at %d, want 2", end)
	}

	huge := []bulkProblemPayload{payloadWithQuestion(saveBatchBytes + 1), payloadWithQuestion(10)}
	if end := batchEnd(huge, 0); end != 1 {
		t.Errorf("a problem over the limit goes alone: the batch ends at %d, want 1", end)
	}
	if end := batchEnd(huge, 1); end != 2 {
		t.Errorf("the next one: the batch ends at %d, want 2", end)
	}
}

// The pictures of a problem are cut out of the text that db-service compares, but stay in the problem that is saved.
func TestTheDuplicateCheckDoesNotSendThePicturesOfAProblem(t *testing.T) {
	var sent []string
	var mu sync.Mutex
	db := &fakeDB{similar: func(question string) string {
		mu.Lock()
		sent = append(sent, question)
		mu.Unlock()
		return ""
	}}
	picture := `<img src="data:image/png;base64,AAAA" alt="Figure" style="width:100pt">`
	result := &extraction.Result{Problems: []extraction.Extracted{
		extracted(extraction.SubtypeIntegerType, "easy", "Look at "+picture+" and answer", []string{"5"}, nil, nil),
	}}
	handler := newSavingTestHandler(t, &fakeExtractor{result: result}, db)
	jobID := readTwoProblems(t, handler)

	saveBulkProblems(handler, jobID, saveFields())

	if len(sent) != 1 || strings.Contains(sent[0], "<img") || !strings.Contains(sent[0], "Look at") || !strings.Contains(sent[0], "and answer") {
		t.Errorf("the check was sent %q, want the words without the picture", sent)
	}
	created := db.createdProblems()
	if len(created) != 1 || !strings.Contains(questionOf(created[0]), "<img") {
		t.Errorf("the saved problem should keep its picture: %d created", len(created))
	}
}

// A panic in the middle of a save must not make the problems it never reached vanish from what the page shows.
func TestAPanicWhileSavingReportsTheProblemsNotReached(t *testing.T) {
	handler, jobID := readProblems(t, 2, &fakeDB{})
	snapshot, err := handler.jobs.BeginSave(jobID, bulkUploadOwner(asEditor(httptest.NewRequest(http.MethodGet, "/", nil))))
	if err != nil {
		t.Fatalf("begin save: %v", err)
	}
	// problems with no text need no duplicate check, so the first call to db-service is the save, which panics here
	empty := func() extraction.Extracted {
		return extraction.Extracted{Problem: models.Problem{Subtype: extraction.SubtypeIntegerType, LangVersions: []models.LangVersion{{LangCode: "en"}}}}
	}
	problems := []extraction.Extracted{empty(), empty(), empty()}
	handler.problemsService = nil
	target := bulkSaveTarget{ChapterID: 12, CurriculumID: 1, GradeID: 10, SubjectID: 2}

	handler.runBulkSave(jobID, problems, nil, target)

	snapshot, _ = handler.jobs.Get(jobID, bulkUploadOwner(asEditor(httptest.NewRequest(http.MethodGet, "/", nil))))
	outcome, ok := snapshot.SaveOutcome.(bulkUploadSaved)
	if !ok || outcome.Saved != 0 || len(outcome.Failed) != 3 {
		t.Fatalf("outcome = %+v, want the 3 problems reported as not saved", snapshot.SaveOutcome)
	}
	for index, failed := range outcome.Failed {
		if failed.Number != index+1 || !strings.Contains(failed.Detail, "was not saved") {
			t.Errorf("failed[%d] = %+v", index, failed)
		}
	}
}

// A job that was saved is not needed again, so it is dropped once the page has been told.
func TestAJobIsDroppedOnceAllItsProblemsAreSaved(t *testing.T) {
	handler := newSavingTestHandler(t, &fakeExtractor{result: twoProblems()}, &fakeDB{})
	jobID := readTwoProblems(t, handler)
	owner := bulkUploadOwner(asEditor(httptest.NewRequest(http.MethodGet, "/", nil)))

	if got := saveBulkProblems(handler, jobID, saveFields()); !strings.Contains(got.Body.String(), "Saved 2 problems") {
		t.Fatalf("body: %s", got.Body.String())
	}

	if _, ok := handler.jobs.Get(jobID, owner); ok {
		t.Error("the job is still kept after all its problems were saved")
	}
}

// A job is dropped when some problems could not be saved too, since the screen offers no second try.
func TestAJobIsDroppedWhenSomeProblemsCouldNotBeSavedToo(t *testing.T) {
	db := &fakeDB{failCreate: func(question string) bool { return question == "Second question" }}
	handler := newSavingTestHandler(t, &fakeExtractor{result: twoProblems()}, db)
	jobID := readTwoProblems(t, handler)
	owner := bulkUploadOwner(asEditor(httptest.NewRequest(http.MethodGet, "/", nil)))

	saveBulkProblems(handler, jobID, saveFields())

	if _, ok := handler.jobs.Get(jobID, owner); ok {
		t.Error("the job is still kept after the save ended")
	}
}
