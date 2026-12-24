package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/avantifellows/nex-gen-cms/internal/auth"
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

// pdfBytes is a real one-page PDF of the given size, padded with a comment, because the upload counts the pages
// of the file before it reads it.
func pdfBytes(size int) []byte { return pdfOfPages(1, size) }

// pdfOfPages is a real PDF of empty pages, padded to size bytes if it is smaller.
func pdfOfPages(pages, size int) []byte {
	build := func(padding int) []byte {
		var out bytes.Buffer
		offsets := make([]int, pages+3)
		object := func(number int, body string) {
			offsets[number] = out.Len()
			fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", number, body)
		}
		out.WriteString("%PDF-1.4\n")
		if padding > 0 {
			out.WriteString("%" + strings.Repeat("x", padding-2) + "\n")
		}
		object(1, "<< /Type /Catalog /Pages 2 0 R >>")
		kids := ""
		for page := 1; page <= pages; page++ {
			kids += fmt.Sprintf("%d 0 R ", page+2)
		}
		object(2, fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", kids, pages))
		for page := 1; page <= pages; page++ {
			object(page+2, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 100 200] >>")
		}
		xref := out.Len()
		fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", pages+3)
		for _, offset := range offsets[1:] {
			fmt.Fprintf(&out, "%010d 00000 n \n", offset)
		}
		fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", pages+3, xref)
		return out.Bytes()
	}
	base := build(0)
	if len(base) >= size {
		return base
	}
	padded := build(size - len(base))
	// the offset of the xref table gains digits, so the padding is trimmed by what it grew
	if extra := len(padded) - size; extra > 0 {
		padded = build(size - len(base) - extra)
	}
	return padded
}

// fakeExtractor stands in for the model: it returns a ready result, and keeps what it was asked to read. A job
// reads in the background, so everything here is behind a lock.
type fakeExtractor struct {
	result *extraction.Result
	err    error
	// gate, when set, holds every reading until it is closed
	gate chan struct{}

	mu       sync.Mutex
	calls    int
	pdf      []byte
	scopes   []extraction.Scope
	taxonomy extraction.Taxonomy
}

func (f *fakeExtractor) Extract(_ context.Context, pdf []byte, taxonomy extraction.Taxonomy, scope extraction.Scope) (*extraction.Result, error) {
	f.mu.Lock()
	f.calls++
	f.pdf = pdf
	f.scopes = append(f.scopes, scope)
	f.taxonomy = taxonomy
	f.mu.Unlock()
	if f.gate != nil {
		<-f.gate
	}
	return f.result, f.err
}

// Solve answers every question with the first option, as a model that works out the missing answers.
func (f *fakeExtractor) Solve(_ context.Context, questions []extraction.Question) ([]extraction.Worked, error) {
	worked := make([]extraction.Worked, len(questions))
	for i := range worked {
		worked[i] = extraction.Worked{Answers: []string{"A"}}
	}
	return worked, nil
}

func (f *fakeExtractor) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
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
	handler := &ProblemsHandler{
		topicsService: services.NewService[models.Topic](cacheRepo, apiRepo),
		skillsService: services.NewService[models.Skill](cacheRepo, apiRepo),
	}
	if extractor != nil {
		handler.jobs = extraction.NewJobs(extractor)
	}
	return handler
}

// postBulkUpload sends an upload to a handler whose extractor reads one problem from any PDF.
func postBulkUpload(t *testing.T, fields map[string]string, file *bulkUploadFile) *httptest.ResponseRecorder {
	t.Helper()
	return postBulkUploadTo(t, newBulkUploadTestHandler(t, &fakeExtractor{result: oneProblem()}, false), fields, file)
}

var progressJobPattern = regexp.MustCompile(`progress\?job=([0-9a-f]+)`)

// postBulkUploadTo sends an upload to the handler and, when the answer is that the reading has begun, asks
// about it the way the page does until the final answer comes.
func postBulkUploadTo(t *testing.T, handler *ProblemsHandler, fields map[string]string, file *bulkUploadFile) *httptest.ResponseRecorder {
	t.Helper()
	recorder := postBulkUploadOnce(t, handler, fields, file)
	for deadline := time.Now().Add(10 * time.Second); strings.Contains(recorder.Body.String(), `id="bulk-upload-progress"`); {
		if time.Now().After(deadline) {
			t.Fatalf("the reading did not finish: %s", recorder.Body.String())
		}
		time.Sleep(5 * time.Millisecond)
		recorder = askAboutBulkUpload(handler, progressJobPattern.FindStringSubmatch(recorder.Body.String())[1])
	}
	return recorder
}

func askAboutBulkUpload(handler *ProblemsHandler, jobID string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	handler.BulkUploadProgress(recorder, asEditor(httptest.NewRequest(http.MethodGet, "/chapter/bulk-upload/progress?job="+jobID, nil)))
	return recorder
}

// postBulkUploadOnce sends an upload to the handler and returns its first answer. The result fragment is
// rendered from the project's template folder, so the test runs from the project root, as the server does.
func postBulkUploadOnce(t *testing.T, handler *ProblemsHandler, fields map[string]string, file *bulkUploadFile) *httptest.ResponseRecorder {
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

	request := asEditor(httptest.NewRequest(http.MethodPost, "/chapter/bulk-upload", &body))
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
			if extractor.callCount() != 0 {
				t.Errorf("the extractor was called %d times for a rejected upload", extractor.callCount())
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
	if extractor.callCount() != 1 || !bytes.Equal(extractor.pdf, pdf) {
		t.Errorf("the extractor should read the whole PDF once: calls=%d, bytes=%d of %d", extractor.callCount(), len(extractor.pdf), len(pdf))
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
		"Problem 3 on pages 1: It has no answer. (Which one?)",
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

// A server with no AWS credentials still runs, and tells the user why a PDF cannot be read.
func TestBulkUploadWithoutAnExtractorSaysItIsNotSetUp(t *testing.T) {
	recorder := postBulkUploadTo(t, newBulkUploadTestHandler(t, nil, false), validBulkUploadFields(),
		&bulkUploadFile{"a.pdf", pdfBytes(1024)})

	if recorder.Code != http.StatusServiceUnavailable || !strings.Contains(recorder.Body.String(), "Amazon Bedrock") {
		t.Errorf("got status %d: %s", recorder.Code, recorder.Body.String())
	}
	if recorder.Header().Get(bulkUploadResultHeader) == "" {
		t.Errorf("the answer is missing the %s header", bulkUploadResultHeader)
	}
}

// Each way that reading a part of the PDF can fail tells the user which pages and what to do, and never shows the
// technical error. The pages that could be read are still shown.
func TestBulkUploadSaysWhyReadingFailed(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		wantMessage string
	}{
		{"the model declines", extraction.ErrRefused, "These pages could not be read."},
		{"too many problems", extraction.ErrTooLong, "Upload them as a smaller PDF."},
		{"it takes too long", context.DeadlineExceeded, "took too long"},
		{"the API is down", errors.New("secret internal detail"), "These pages could not be read right now."},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			extractor := &fakeExtractor{err: test.err}

			recorder := postBulkUploadTo(t, newBulkUploadTestHandler(t, extractor, false), validBulkUploadFields(),
				&bulkUploadFile{"a.pdf", pdfBytes(1024)})

			body := recorder.Body.String()
			for _, want := range []string{`id="bulk-upload-failed"`, "Pages 1: ", test.wantMessage} {
				if !strings.Contains(body, want) {
					t.Errorf("the answer is missing %q: %s", want, body)
				}
			}
			if recorder.Code != http.StatusOK {
				t.Errorf("got status %d, want 200 with the failed pages listed", recorder.Code)
			}
			if strings.Contains(body, "secret internal detail") {
				t.Errorf("the technical error must not be shown: %s", body)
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
	if extractor.callCount() != 0 {
		t.Errorf("the extractor should not be called without topics: %d calls", extractor.callCount())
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
		// the button stays off while a reading is in progress, which the request's own disabling does not cover
		`hx-on::after-swap="setTimeout(`, "bulk-upload-progress",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("the bulk upload screen is missing %q", want)
		}
	}
	if strings.Contains(html, "not available yet") {
		t.Errorf("the placeholder text should be gone")
	}
}

// The upload answers at once with a progress bar that asks about the reading, and the bar turns into the result.
func TestBulkUploadShowsProgressWhileThePDFIsBeingRead(t *testing.T) {
	extractor := &fakeExtractor{result: oneProblem(), gate: make(chan struct{})}
	handler := newBulkUploadTestHandler(t, extractor, false)

	first := postBulkUploadOnce(t, handler, validBulkUploadFields(), &bulkUploadFile{"paper.pdf", pdfOfPages(4, 0)})

	body := first.Body.String()
	for _, want := range []string{`id="bulk-upload-progress"`, `hx-trigger="every 5s"`, `hx-include="unset"`, "paper.pdf", "4 pages"} {
		if !strings.Contains(body, want) {
			t.Errorf("the progress is missing %q: %s", want, body)
		}
	}
	if strings.Contains(body, "bulk-upload-problems") {
		t.Errorf("no problems can be shown before anything is read")
	}
	// the answer must go into the form's result area, which stays in the page: an element that swaps itself is
	// detached when the MathJax extension looks at it, and the formulae would not be typeset
	if strings.Contains(body, "hx-target=") || strings.Contains(body, "hx-swap=") {
		t.Errorf("the progress must use the form's target and swap, not its own: %s", body)
	}
	jobID := progressJobPattern.FindStringSubmatch(body)[1]

	close(extractor.gate)
	var final *httptest.ResponseRecorder
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		final = askAboutBulkUpload(handler, jobID)
		if !strings.Contains(final.Body.String(), `id="bulk-upload-progress"`) {
			break
		}
	}
	// two chunks of two pages, each reading the same problem, which is only listed once
	if !strings.Contains(final.Body.String(), "Read 1 problem from paper.pdf (4 pages") {
		t.Errorf("the final answer: %s", final.Body.String())
	}
}

// A long PDF is read a few pages at a time, each part told which pages are its own.
func TestBulkUploadReadsALongPDFInParts(t *testing.T) {
	extractor := &fakeExtractor{result: &extraction.Result{}}

	recorder := postBulkUploadTo(t, newBulkUploadTestHandler(t, extractor, false), validBulkUploadFields(),
		&bulkUploadFile{"paper.pdf", pdfOfPages(5, 0)})

	if recorder.Code != http.StatusOK {
		t.Fatalf("got status %d: %s", recorder.Code, recorder.Body.String())
	}
	extractor.mu.Lock()
	defer extractor.mu.Unlock()
	if len(extractor.scopes) != 3 {
		t.Fatalf("5 pages should be read in 3 parts, got %d", len(extractor.scopes))
	}
	owned := 0
	for _, scope := range extractor.scopes {
		owned += scope.OwnPages
	}
	if owned != 5 {
		t.Errorf("the parts own %d pages between them, want all 5 once", owned)
	}
}

func TestBulkUploadRefusesAPDFWithTooManyPagesOrOneThatCannotBeOpened(t *testing.T) {
	tests := []struct {
		name string
		pdf  []byte
		want string
	}{
		{"too many pages", pdfOfPages(extraction.MaxPages+1, 0), "too many pages"},
		{"damaged", []byte("%PDF-1.7\nnothing a reader can open"), "could not be opened"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			extractor := &fakeExtractor{result: oneProblem()}

			recorder := postBulkUploadTo(t, newBulkUploadTestHandler(t, extractor, false), validBulkUploadFields(),
				&bulkUploadFile{"a.pdf", test.pdf})

			if recorder.Code != http.StatusUnprocessableEntity || !strings.Contains(recorder.Body.String(), test.want) {
				t.Errorf("got status %d, want 422 with %q: %s", recorder.Code, test.want, recorder.Body.String())
			}
			if recorder.Header().Get(bulkUploadResultHeader) == "" {
				t.Errorf("the answer is missing the %s header", bulkUploadResultHeader)
			}
			if extractor.callCount() != 0 {
				t.Errorf("nothing should be sent to the model")
			}
		})
	}
}

func TestBulkUploadProgressOfAnUnknownJob(t *testing.T) {
	if _, err := os.Stat("web/html"); err != nil {
		t.Chdir("../..")
	}
	constants.InitRuntimeConstant()
	handler := newBulkUploadTestHandler(t, &fakeExtractor{result: oneProblem()}, false)

	recorder := askAboutBulkUpload(handler, "0123456789abcdef")

	if recorder.Code != http.StatusNotFound || !strings.Contains(recorder.Body.String(), "Upload the PDF again") {
		t.Errorf("got status %d: %s", recorder.Code, recorder.Body.String())
	}
	if recorder.Header().Get(bulkUploadResultHeader) == "" {
		t.Errorf("the page only shows the answer when it has the %s header", bulkUploadResultHeader)
	}
}

func TestBulkUploadProgressRouteOnlyTakesGet(t *testing.T) {
	recorder := httptest.NewRecorder()
	(&ProblemsHandler{}).BulkUploadProgress(recorder, httptest.NewRequest(http.MethodPost, "/chapter/bulk-upload/progress", nil))

	if recorder.Code != http.StatusMethodNotAllowed {
		t.Errorf("got status %d, want 405", recorder.Code)
	}
}

// asEditor is the request as the editor middleware leaves it: with the claims of a signed-in editor.
func asEditor(request *http.Request) *http.Request {
	return request.WithContext(auth.WithSession(request.Context(), &auth.SessionClaims{Email: "editor@example.org"}))
}

// A request without the claims of a signed-in user is refused, so that no reading ever belongs to an empty owner.
func TestBulkUploadRefusesARequestWithoutClaims(t *testing.T) {
	handler := newBulkUploadTestHandler(t, &fakeExtractor{result: oneProblem()}, false)
	if _, err := os.Stat("web/html"); err != nil {
		t.Chdir("../..")
	}
	constants.InitRuntimeConstant()

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for name, value := range validBulkUploadFields() {
		_ = writer.WriteField(name, value)
	}
	part, _ := writer.CreateFormFile(bulkUploadFormField, "paper.pdf")
	_, _ = part.Write(pdfBytes(1024))
	_ = writer.Close()
	request := httptest.NewRequest(http.MethodPost, "/chapter/bulk-upload", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	recorder := httptest.NewRecorder()

	handler.BulkUploadProblems(recorder, request)

	if recorder.Code != http.StatusUnauthorized {
		t.Errorf("got status %d, want 401: %s", recorder.Code, recorder.Body.String())
	}
}
