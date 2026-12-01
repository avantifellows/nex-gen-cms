package handlers

import (
	"bytes"
	"html/template"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/avantifellows/nex-gen-cms/internal/constants"
	"github.com/avantifellows/nex-gen-cms/internal/dto"
	"github.com/avantifellows/nex-gen-cms/internal/models"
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

// postBulkUpload sends an upload to the handler. The result fragment is rendered from the project's template
// folder, so the test runs from the project root, as the server does.
func postBulkUpload(t *testing.T, fields map[string]string, file *bulkUploadFile) *httptest.ResponseRecorder {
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
	(&ProblemsHandler{}).BulkUploadProblems(recorder, request)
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
			recorder := postBulkUpload(t, test.fields, test.file)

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
		})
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
