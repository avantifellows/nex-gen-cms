package handlers

import (
	"bytes"
	"html/template"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// The dialog offers the two ways to add problems; Single leads to the add screen that Add New Problem used to open.
func TestAddProblemDialogOffersSingleAndBulk(t *testing.T) {
	tmpl := template.Must(template.ParseFiles("../../web/html/add_problem_dialog.html"))
	var out bytes.Buffer
	if err := tmpl.Execute(&out, "12"); err != nil {
		t.Fatalf("execute: %v", err)
	}
	html := out.String()

	for _, want := range []string{
		"Single Upload",
		"Bulk Upload",
		// Single: exactly what the Add New Problem button opened before
		`hx-get="/chapter/add-problem?chapter_id=12" hx-target="body" hx-push-url="true"`,
		`hx-get="/chapter/bulk-upload?chapter_id=12" hx-target="body" hx-push-url="true"`,
		`id="add-problem-cancel-btn"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("the add problem dialog is missing %q", want)
		}
	}
	if strings.Index(html, "Single Upload") > strings.Index(html, "Bulk Upload") {
		t.Errorf("Single Upload should come before Bulk Upload")
	}
}

// A chapter id that is not a number never reaches the page; the dialog is only built from a real one.
func TestAddProblemDialogRejectsAnInvalidChapter(t *testing.T) {
	handler := &ProblemsHandler{}
	for _, query := range []string{"", "?chapter_id=", "?chapter_id=abc", "?chapter_id=1%22%3E%3Cscript%3E"} {
		recorder := httptest.NewRecorder()
		handler.LoadAddProblemDialog(recorder, httptest.NewRequest(http.MethodGet, "/chapter/add-problem-dialog"+query, nil))
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("query %q: got status %d, want %d", query, recorder.Code, http.StatusBadRequest)
		}
	}
}

// Both routes are for editors only; the dialog is also HTMX-only, like the copy dialog.
func TestAddProblemDialogAndBulkUploadRoutesAreGuarded(t *testing.T) {
	mainGo, err := os.ReadFile("../../cmd/main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	for _, want := range []string{
		`muxHandler.Handle("/chapter/add-problem-dialog", middleware.RequireHTMX(middleware.RequireRole(auth.RoleEditor, http.HandlerFunc(problemsHandler.LoadAddProblemDialog))))`,
		`muxHandler.HandleFunc("/chapter/bulk-upload", editor(problemsHandler.BulkUploadProblems))`,
	} {
		if !strings.Contains(string(mainGo), want) {
			t.Errorf("main.go should contain %q", want)
		}
	}
}
