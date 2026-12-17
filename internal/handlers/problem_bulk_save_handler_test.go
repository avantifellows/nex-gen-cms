package handlers

import (
	"encoding/json"
	"html/template"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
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
			db.mu.Unlock()
			if db.batchDown {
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

func saveBulkProblems(handler *ProblemsHandler, jobID string, fields url.Values) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/chapter/bulk-upload/save?job="+jobID, strings.NewReader(fields.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recorder := httptest.NewRecorder()
	handler.SaveBulkUploadProblems(recorder, request)
	return recorder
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

	if _, err := handler.jobs.BeginSave(jobID, ""); err != nil {
		t.Fatalf("first claim: %v", err)
	}
	if got := saveBulkProblems(handler, jobID, saveFields()); got.Code != http.StatusConflict {
		t.Errorf("while another save runs: status %d", got.Code)
	}
	handler.jobs.EndSave(jobID)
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
	again := saveBulkProblems(handler, jobID, saveFields())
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
