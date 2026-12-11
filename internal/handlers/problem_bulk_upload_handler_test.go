package handlers

import (
	"bytes"
	"context"
	"errors"
	"html/template"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/avantifellows/nex-gen-cms/internal/constants"
	"github.com/avantifellows/nex-gen-cms/internal/dto"
	"github.com/avantifellows/nex-gen-cms/internal/extraction"
	"github.com/avantifellows/nex-gen-cms/internal/models"
	local_repo "github.com/avantifellows/nex-gen-cms/internal/repositories/local"
	remote_repo "github.com/avantifellows/nex-gen-cms/internal/repositories/remote"
	"github.com/avantifellows/nex-gen-cms/internal/services"
)

// bulkUploadFile is the file part of an upload request; a nil one sends no file at all.
type bulkUploadFile struct {
	name    string
	content []byte
}

// validBulkUploadFields are the form fields a real upload carries along with its PDF.
func validBulkUploadFields() map[string]string {
	return map[string]string{
		QueryParamChapterID:      "12",
		CURRICULUM_DROPDOWN_NAME: "1",
		GRADE_DROPDOWN_NAME:      "11",
		SUBJECT_DROPDOWN_NAME:    "2",
	}
}

func pdfBytes(size int) []byte {
	content := bytes.Repeat([]byte("x"), size)
	copy(content, "%PDF-1.7\n")
	return content
}

// fakeExtractor stands in for the model: it returns a ready result, and keeps what it was asked to read.
type fakeExtractor struct {
	result   *extraction.Result
	err      error
	calls    int
	pdf      []byte
	taxonomy extraction.Taxonomy
}

func (f *fakeExtractor) Extract(_ context.Context, pdf []byte, taxonomy extraction.Taxonomy) (*extraction.Result, error) {
	f.calls++
	f.pdf = pdf
	f.taxonomy = taxonomy
	return f.result, f.err
}

// oneProblem is what a fake extractor reads from a PDF unless a test says otherwise.
func oneProblem() *extraction.Result {
	return &extraction.Result{Problems: []extraction.Extracted{
		extracted(extraction.SubtypeMCQSingleAnswer, "medium", "What is the SI unit of force?", []string{"1"}, []int16{12}, []int16{4}),
	}}
}

// extracted is a problem as the extractor returns it, with the preview and answers a test cares about.
func extracted(subtype, difficulty, question string, answers []string, topicIDs, skillIDs []int16) extraction.Extracted {
	return extraction.Extracted{
		Problem: models.Problem{
			Subtype: subtype, DifficultyLevel: difficulty, TopicIDs: topicIDs, SkillIDs: skillIDs,
			LangVersions: []models.LangVersion{{LangCode: "en", MetaData: models.ProbMetaData{Question: template.HTML(question), Answers: answers}}},
		},
	}
}

// The topics of chapter 12 as db-service sends them: two in use for curriculum 1, one archived, and one that
// belongs to another curriculum.
const topicsJSON = `[
	{"id":12,"code":"KIN","name":[{"lang_code":"en","topic":"Kinematics"}],"chapter_id":12,"curriculums":[{"curriculum_id":1}],"cms_status_id":0},
	{"id":13,"code":"DYN","name":[{"lang_code":"en","topic":"Dynamics"}],"chapter_id":12,"curriculums":[{"curriculum_id":1}],"cms_status_id":0},
	{"id":14,"code":"OLD","name":[{"lang_code":"en","topic":"Archived"}],"chapter_id":12,"curriculums":[{"curriculum_id":1}],"cms_status_id":1},
	{"id":15,"code":"OTH","name":[{"lang_code":"en","topic":"Other curriculum"}],"chapter_id":12,"curriculums":[{"curriculum_id":2}],"cms_status_id":0}
]`

const skillsJSON = `[{"id":3,"name":"Calculation"},{"id":4,"name":"Conceptual"}]`

// newBulkUploadTestHandler is a problems handler that reads topics and skills from a fake db-service, and
// reads PDFs with the given extractor. With brokenDB, the fake db-service fails every request.
func newBulkUploadTestHandler(t *testing.T, extractor extraction.Extractor, brokenDB bool) *ProblemsHandler {
	t.Helper()
	dbService := httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		switch {
		case brokenDB:
			http.Error(responseWriter, "down", http.StatusInternalServerError)
		case request.URL.Path == "/topic" && request.URL.Query().Get("chapter_id") == "12":
			_, _ = responseWriter.Write([]byte(topicsJSON))
		case request.URL.Path == "/skill":
			_, _ = responseWriter.Write([]byte(skillsJSON))
		default:
			http.NotFound(responseWriter, request)
		}
	}))
	t.Cleanup(dbService.Close)
	t.Setenv("DB_SERVICE_ENDPOINT", dbService.URL+"/")

	cacheRepo := local_repo.NewCacheRepository(time.Minute, time.Minute)
	apiRepo := remote_repo.NewAPIRepository()
	return &ProblemsHandler{
		topicsService: services.NewService[models.Topic](cacheRepo, apiRepo),
		skillsService: services.NewService[models.Skill](cacheRepo, apiRepo),
		extractor:     extractor,
	}
}

// postBulkUpload sends an upload to a handler whose extractor reads one problem from any PDF.
func postBulkUpload(t *testing.T, fields map[string]string, file *bulkUploadFile) *httptest.ResponseRecorder {
	t.Helper()
	return postBulkUploadTo(t, newBulkUploadTestHandler(t, &fakeExtractor{result: oneProblem()}, false), fields, file)
}

// postBulkUploadTo sends an upload to the handler. The result fragment is rendered from the project's template
// folder, so the test runs from the project root, as the server does.
func postBulkUploadTo(t *testing.T, handler *ProblemsHandler, fields map[string]string, file *bulkUploadFile) *httptest.ResponseRecorder {
	t.Helper()
	// a test that posts more than once is already at the project root after its first call
	if _, err := os.Stat("web/html"); err != nil {
		t.Chdir("../..")
	}
	constants.InitRuntimeConstant()

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for name, value := range fields {
		if err := writer.WriteField(name, value); err != nil {
			t.Fatalf("write field: %v", err)
		}
	}
	if file != nil {
		part, err := writer.CreateFormFile(bulkUploadFormField, file.name)
		if err != nil {
			t.Fatalf("create file part: %v", err)
		}
		if _, err := part.Write(file.content); err != nil {
			t.Fatalf("write file part: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}

	request := httptest.NewRequest(http.MethodPost, "/chapter/bulk-upload", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	recorder := httptest.NewRecorder()
	handler.BulkUploadProblems(recorder, request)
	return recorder
}

func TestBulkUploadAcceptsAPDF(t *testing.T) {
	recorder := postBulkUpload(t, validBulkUploadFields(), &bulkUploadFile{"chapter-3.pdf", pdfBytes(2 << 20)})

	if recorder.Code != http.StatusOK {
		t.Fatalf("got status %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	for _, want := range []string{`id="bulk-upload-accepted"`, "chapter-3.pdf", "2.0 MB"} {
		if !strings.Contains(body, want) {
			t.Errorf("the result is missing %q: %s", want, body)
		}
	}
	if strings.Contains(body, "bulk-upload-error") {
		t.Errorf("an accepted PDF should not show an error: %s", body)
	}
}

// A file is only taken when its bytes, its name and the form around it are all right, and each case says why not.
func TestBulkUploadRejectsWhatIsNotAPDFUpload(t *testing.T) {
	withoutField := func(name string) map[string]string {
		fields := validBulkUploadFields()
		delete(fields, name)
		return fields
	}

	tests := []struct {
		name        string
		fields      map[string]string
		file        *bulkUploadFile
		wantStatus  int
		wantMessage string
	}{
		{"no file chosen", validBulkUploadFields(), nil,
			http.StatusUnprocessableEntity, "Choose a PDF file to upload."},
		{"empty file", validBulkUploadFields(), &bulkUploadFile{"empty.pdf", nil},
			http.StatusUnprocessableEntity, "The file is empty."},
		{"a text file renamed to .pdf", validBulkUploadFields(), &bulkUploadFile{"notes.pdf", []byte("just some text")},
			http.StatusUnprocessableEntity, "This file is not a valid PDF."},
		{"a PDF named .txt", validBulkUploadFields(), &bulkUploadFile{"questions.txt", pdfBytes(1024)},
			http.StatusUnprocessableEntity, "Only PDF files can be uploaded."},
		{"a file shorter than the PDF signature", validBulkUploadFields(), &bulkUploadFile{"tiny.pdf", []byte("%PD")},
			http.StatusUnprocessableEntity, "This file is not a valid PDF."},
		{"one byte over the limit", validBulkUploadFields(), &bulkUploadFile{"big.pdf", pdfBytes(maxBulkUploadPDFBytes + 1)},
			http.StatusRequestEntityTooLarge, "The PDF is too large. The limit is 20 MB."},
		{"far over the limit", validBulkUploadFields(),
			&bulkUploadFile{"huge.pdf", pdfBytes(maxBulkUploadPDFBytes + bulkUploadFormOverheadBytes + 1)},
			http.StatusRequestEntityTooLarge, "The PDF is too large. The limit is 20 MB."},
		{"no chapter", withoutField(QueryParamChapterID), &bulkUploadFile{"a.pdf", pdfBytes(1024)},
			http.StatusBadRequest, "The chapter is missing."},
		{"a chapter that is not a number", func() map[string]string {
			fields := validBulkUploadFields()
			fields[QueryParamChapterID] = "abc"
			return fields
		}(), &bulkUploadFile{"a.pdf", pdfBytes(1024)},
			http.StatusBadRequest, "The chapter is missing."},
		{"no curriculum", withoutField(CURRICULUM_DROPDOWN_NAME), &bulkUploadFile{"a.pdf", pdfBytes(1024)},
			http.StatusUnprocessableEntity, "Select a curriculum, grade and subject"},
		{"no grade", withoutField(GRADE_DROPDOWN_NAME), &bulkUploadFile{"a.pdf", pdfBytes(1024)},
			http.StatusUnprocessableEntity, "Select a curriculum, grade and subject"},
		{"no subject", withoutField(SUBJECT_DROPDOWN_NAME), &bulkUploadFile{"a.pdf", pdfBytes(1024)},
			http.StatusUnprocessableEntity, "Select a curriculum, grade and subject"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			extractor := &fakeExtractor{result: oneProblem()}
			recorder := postBulkUploadTo(t, newBulkUploadTestHandler(t, extractor, false), test.fields, test.file)

			if recorder.Code != test.wantStatus {
				t.Errorf("got status %d, want %d: %s", recorder.Code, test.wantStatus, recorder.Body.String())
			}
			body := recorder.Body.String()
			if !strings.Contains(body, `id="bulk-upload-error"`) || !strings.Contains(body, test.wantMessage) {
				t.Errorf("the error should say %q: %s", test.wantMessage, body)
			}
			if strings.Contains(body, "bulk-upload-accepted") {
				t.Errorf("a rejected upload should not be shown as received: %s", body)
			}
			// the form shows an error answer only when it carries this header
			if recorder.Header().Get(bulkUploadResultHeader) == "" {
				t.Errorf("the error answer is missing the %s header", bulkUploadResultHeader)
			}
			// a file that fails a check is never sent to the model, which costs money
			if extractor.calls != 0 {
				t.Errorf("the extractor was called %d times for a rejected upload", extractor.calls)
			}
		})
	}
}

// What a valid upload sends to the model, and what comes back to the screen.
func TestBulkUploadReadsThePDFWithTheChaptersTopicsAndSkills(t *testing.T) {
	figureProblem := extracted(extraction.SubtypeNumericalAnswer, "hard", "<p>Find g in m/s&lt;sup&gt;.</p>", []string{"9.78", "9.83"}, nil, nil)
	figureProblem.HasFigure, figureProblem.AnswerSolved = true, true
	// a long question with maths, as the extraction package returns it: escaped HTML
	longQuestion := "<p>Four particles of mass \\(m_1 = 2m\\), \\(m_2 = 4m\\), \\(m_3 = m\\) and \\(m_4\\) are placed at four " +
		"corners of a square of side a. Find the position of the centre of mass of the system.</p>"
	choice := extracted(extraction.SubtypeMCQMultipleAnswer, "medium", longQuestion, []string{"1", "3"}, []int16{12, 13}, []int16{4})
	choice.Problem.LangVersions[0].MetaData.Options = []template.HTML{"Newton", "Joule", "Watt"}
	choice.Problem.LangVersions[0].MetaData.Solutions = []models.Solution{{Type: "text", Value: "<p>Use the formula.</p>"}}
	extractor := &fakeExtractor{result: &extraction.Result{
		Problems: []extraction.Extracted{
			choice,
			figureProblem,
		},
		Rejected: []extraction.Rejected{{Number: 3, Reason: "It has no answer.", Preview: "Which one?"}},
	}}
	pdf := pdfBytes(4096)

	recorder := postBulkUploadTo(t, newBulkUploadTestHandler(t, extractor, false), validBulkUploadFields(),
		&bulkUploadFile{"forces.pdf", pdf})

	if recorder.Code != http.StatusOK {
		t.Fatalf("got status %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	if extractor.calls != 1 || !bytes.Equal(extractor.pdf, pdf) {
		t.Errorf("the extractor should read the whole PDF once: calls=%d, bytes=%d of %d", extractor.calls, len(extractor.pdf), len(pdf))
	}
	// only the chapter's topics of the chosen curriculum that are still in use, and every skill
	wantTopics := []extraction.Option{{ID: 12, Name: "KIN - Kinematics"}, {ID: 13, Name: "DYN - Dynamics"}}
	wantSkills := []extraction.Option{{ID: 3, Name: "Calculation"}, {ID: 4, Name: "Conceptual"}}
	if !slices.Equal(extractor.taxonomy.Topics, wantTopics) || !slices.Equal(extractor.taxonomy.Skills, wantSkills) {
		t.Errorf("taxonomy = %+v, want topics %v and skills %v", extractor.taxonomy, wantTopics, wantSkills)
	}

	body := recorder.Body.String()
	for _, want := range []string{
		"Read 2 problems from forces.pdf",
		"Nothing has been saved yet.",
		"KIN - Kinematics, DYN - Dynamics", // topics by name, in order
		"Conceptual",
		"9.78 to 9.83", // a range answer
		"solved by AI",
		">figure<",
		// the whole question is shown, not the start of it, with its maths left for MathJax to typeset
		`\(m_1 = 2m\)`,
		"Find the position of the centre of mass of the system.",
		// options with their letters, and the answer as letters
		"A.</span> Newton",
		// the letters are the only numbering: a numbered list would show "1. A. Newton"
		`<ul class="list-none`,
		"C.</span> Watt",
		"<span class=\"font-medium\">Answer:</span> A, C",
		"<summary", "Use the formula.",
		// the question is already escaped by the extraction package; the page shows it as it is, once
		"Find g in m/s&lt;sup&gt;.",
		`data-mathjax="true"`,
		`id="bulk-upload-rejected"`,
		"1 problem could not be used",
		"Problem 3 in the PDF: It has no answer. (Which one?)",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the result is missing %q: %s", want, body)
		}
	}
	if strings.Contains(body, "&amp;lt;") {
		t.Errorf("a question must not be escaped twice: %s", body)
	}
	if strings.Contains(body, "…") {
		t.Errorf("a question must not be cut short: %s", body)
	}
}

func TestBulkUploadOfAPDFWithNoProblems(t *testing.T) {
	extractor := &fakeExtractor{result: &extraction.Result{}}

	recorder := postBulkUploadTo(t, newBulkUploadTestHandler(t, extractor, false), validBulkUploadFields(),
		&bulkUploadFile{"blank.pdf", pdfBytes(1024)})

	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "Read 0 problems from blank.pdf") {
		t.Errorf("got status %d: %s", recorder.Code, recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), "bulk-upload-problems") {
		t.Errorf("there should be no table without problems")
	}
}

// A server with no OPENROUTER_API_KEY still runs, and tells the user why a PDF cannot be read.
func TestBulkUploadWithoutAnExtractorSaysItIsNotSetUp(t *testing.T) {
	recorder := postBulkUploadTo(t, newBulkUploadTestHandler(t, nil, false), validBulkUploadFields(),
		&bulkUploadFile{"a.pdf", pdfBytes(1024)})

	if recorder.Code != http.StatusServiceUnavailable || !strings.Contains(recorder.Body.String(), "OPENROUTER_API_KEY") {
		t.Errorf("got status %d: %s", recorder.Code, recorder.Body.String())
	}
	if recorder.Header().Get(bulkUploadResultHeader) == "" {
		t.Errorf("the answer is missing the %s header", bulkUploadResultHeader)
	}
}

// Each way that reading can fail tells the user what to do, and never shows the technical error.
func TestBulkUploadSaysWhyReadingFailed(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		wantStatus  int
		wantMessage string
	}{
		{"the model declines", extraction.ErrRefused, http.StatusUnprocessableEntity, "could not be read."},
		{"too many problems", extraction.ErrTooLong, http.StatusUnprocessableEntity, "Split it into smaller PDFs."},
		{"it takes too long", context.DeadlineExceeded, http.StatusGatewayTimeout, "took too long"},
		{"the API is down", errors.New("secret internal detail"), http.StatusBadGateway, "Try again in a moment."},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			extractor := &fakeExtractor{err: test.err}

			recorder := postBulkUploadTo(t, newBulkUploadTestHandler(t, extractor, false), validBulkUploadFields(),
				&bulkUploadFile{"a.pdf", pdfBytes(1024)})

			if recorder.Code != test.wantStatus || !strings.Contains(recorder.Body.String(), test.wantMessage) {
				t.Errorf("got status %d, want %d with %q: %s", recorder.Code, test.wantStatus, test.wantMessage, recorder.Body.String())
			}
			if strings.Contains(recorder.Body.String(), "secret internal detail") {
				t.Errorf("the technical error must not be shown: %s", recorder.Body.String())
			}
			if recorder.Header().Get(bulkUploadResultHeader) == "" {
				t.Errorf("the answer is missing the %s header", bulkUploadResultHeader)
			}
		})
	}
}

// Without the chapter's topics and the skills there is nothing to tag with, so the model is not asked.
func TestBulkUploadWhenTopicsCannotBeLoaded(t *testing.T) {
	extractor := &fakeExtractor{result: oneProblem()}

	recorder := postBulkUploadTo(t, newBulkUploadTestHandler(t, extractor, true), validBulkUploadFields(),
		&bulkUploadFile{"a.pdf", pdfBytes(1024)})

	if recorder.Code != http.StatusBadGateway || !strings.Contains(recorder.Body.String(), "topics and skills") {
		t.Errorf("got status %d: %s", recorder.Code, recorder.Body.String())
	}
	if extractor.calls != 0 {
		t.Errorf("the extractor should not be called without topics: %d calls", extractor.calls)
	}
}

// The grade dropdown has a "common" choice, sent as -1, and problems can be saved under it, so it is a valid grade.
func TestBulkUploadTakesTheCommonGrade(t *testing.T) {
	fields := validBulkUploadFields()
	fields[GRADE_DROPDOWN_NAME] = "-1"

	recorder := postBulkUpload(t, fields, &bulkUploadFile{"common.pdf", pdfBytes(1024)})

	if recorder.Code != http.StatusOK {
		t.Errorf("got status %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
}

// A dropdown value that is not a usable id is refused, the same way as one that is missing.
func TestBulkUploadRejectsUnusableDropdownValues(t *testing.T) {
	for _, field := range []string{CURRICULUM_DROPDOWN_NAME, GRADE_DROPDOWN_NAME, SUBJECT_DROPDOWN_NAME} {
		for _, value := range []string{"0", "abc", ""} {
			fields := validBulkUploadFields()
			fields[field] = value

			recorder := postBulkUpload(t, fields, &bulkUploadFile{"a.pdf", pdfBytes(1024)})

			if recorder.Code != http.StatusUnprocessableEntity {
				t.Errorf("%s=%q: got status %d, want 422", field, value, recorder.Code)
			}
		}
	}
}

// A file exactly at the limit still goes through.
func TestBulkUploadAcceptsAPDFAtTheLimit(t *testing.T) {
	recorder := postBulkUpload(t, validBulkUploadFields(),
		&bulkUploadFile{"limit.pdf", pdfBytes(maxBulkUploadPDFBytes)})

	if recorder.Code != http.StatusOK {
		t.Errorf("got status %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
}

// The name comes from the user's computer: only its last part is shown, and nothing in it becomes markup.
func TestBulkUploadShowsTheFileNameSafely(t *testing.T) {
	recorder := postBulkUpload(t, validBulkUploadFields(),
		&bulkUploadFile{`C:\fakepath\<b>bold<i>.pdf`, pdfBytes(1024)})

	body := recorder.Body.String()
	if !strings.Contains(body, "&lt;b&gt;bold&lt;i&gt;.pdf") {
		t.Errorf("the name should be escaped: %s", body)
	}
	if strings.Contains(body, "<b>") || strings.Contains(body, "fakepath") {
		t.Errorf("the name should be escaped and without its folders: %s", body)
	}
}

func TestBulkUploadRouteOnlyTakesGetAndPost(t *testing.T) {
	recorder := httptest.NewRecorder()
	(&ProblemsHandler{}).BulkUploadProblems(recorder, httptest.NewRequest(http.MethodPut, "/chapter/bulk-upload", nil))

	if recorder.Code != http.StatusMethodNotAllowed {
		t.Errorf("got status %d, want 405", recorder.Code)
	}
	if recorder.Header().Get("Allow") != "GET, POST" {
		t.Errorf("Allow = %q, want %q", recorder.Header().Get("Allow"), "GET, POST")
	}
}

// The screen sends the PDF as a multipart request with the chapter and the header dropdowns, shows the answer in
// its result box, and lets htmx swap the 4xx answers that hold the error messages.
func TestBulkUploadScreenForAChapter(t *testing.T) {
	tmpl := template.Must(template.ParseFiles("../../web/html/bulk_upload_problems.html"))
	var out bytes.Buffer
	data := dto.BulkUploadData{ChapterPtr: &models.Chapter{ID: 12, Code: "PH-11-03"}, MaxSizeMB: 20}
	if err := tmpl.ExecuteTemplate(&out, "content", data); err != nil {
		t.Fatalf("execute: %v", err)
	}
	html := out.String()

	for _, want := range []string{
		`hx-post="/chapter/bulk-upload"`,
		`hx-encoding="multipart/form-data"`,
		`hx-include="#curriculum-dropdown, #grade-dropdown, #subject-dropdown"`,
		`hx-target="#bulk-upload-result"`,
		`name="chapter_id" value="12"`,
		`type="file" id="bulk-upload-file" name="pdf" accept="application/pdf,.pdf" required`,
		"PDF only, up to 20 MB.",
		// an error answer is shown only when it carries the header, so a proxy's error page is not
		`event.detail.xhr.getResponseHeader('X-Bulk-Upload-Result')`,
		"event.detail.shouldSwap = true",
		"Chapter PH-11-03",
		`id="bulk-upload-btn"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("the bulk upload screen is missing %q", want)
		}
	}
	if strings.Contains(html, "not available yet") {
		t.Errorf("the placeholder text should be gone")
	}
}
