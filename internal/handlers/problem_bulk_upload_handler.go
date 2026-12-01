package handlers

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"

	"github.com/avantifellows/nex-gen-cms/internal/dto"
	"github.com/avantifellows/nex-gen-cms/internal/handlers/handlerutils"
	"github.com/avantifellows/nex-gen-cms/internal/views"
	"github.com/avantifellows/nex-gen-cms/utils"
)

const bulkUploadProblemsTemplate = "bulk_upload_problems.html"
const bulkUploadResultTemplate = "bulk_upload_result.html"

const (
	// bulkUploadFormField is the name of the file input on the bulk upload form.
	bulkUploadFormField = "pdf"

	// maxBulkUploadPDFBytes caps one PDF. Claude accepts a request of up to 32 MB and a PDF is sent
	// base64-encoded (a third larger), so 20 MB keeps a file safely inside that limit.
	maxBulkUploadPDFBytes = 20 << 20

	// bulkUploadFormOverheadBytes is what the multipart framing and the small form fields add to the file.
	bulkUploadFormOverheadBytes = 1 << 20

	// bulkUploadMemoryBytes is how much of the upload is parsed in memory; the rest of a large file goes to disk.
	bulkUploadMemoryBytes = 1 << 20
)

// pdfSignature is how every PDF starts; the file extension and the browser's content type can say anything.
var pdfSignature = []byte("%PDF-")

// bulkUploadResult is what the bulk upload form shows below itself: an error, or the accepted file.
type bulkUploadResult struct {
	Error    string
	FileName string
	Size     string
}

// BulkUploadProblems serves the bulk upload screen (GET) and receives its PDF (POST).
func (h *ProblemsHandler) BulkUploadProblems(responseWriter http.ResponseWriter, request *http.Request) {
	switch request.Method {
	case http.MethodGet:
		h.loadBulkUploadPage(responseWriter, request)
	case http.MethodPost:
		h.uploadBulkProblemsPDF(responseWriter, request)
	default:
		responseWriter.Header().Set("Allow", "GET, POST")
		http.Error(responseWriter, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// loadBulkUploadPage serves the screen for adding many problems to a chapter from a PDF.
func (h *ProblemsHandler) loadBulkUploadPage(responseWriter http.ResponseWriter, request *http.Request) {
	chapterIDStr := request.URL.Query().Get(QueryParamChapterID)
	selectedChapterPtr, code, err := handlerutils.GetChapterByID(chapterIDStr, h.chaptersService)
	if err != nil {
		http.Error(responseWriter, err.Error(), code)
		return
	}

	data := dto.BulkUploadData{
		ChapterPtr: selectedChapterPtr,
		MaxSizeMB:  maxBulkUploadPDFBytes >> 20,
	}
	views.ExecuteTemplates(responseWriter, data, nil, baseTemplate, bulkUploadProblemsTemplate)
}

// uploadBulkProblemsPDF checks the uploaded PDF and answers with the HTML fragment the form shows below itself.
// Every check looks at the bytes received, never at what the browser claims about the file.
func (h *ProblemsHandler) uploadBulkProblemsPDF(responseWriter http.ResponseWriter, request *http.Request) {
	request.Body = http.MaxBytesReader(responseWriter, request.Body, maxBulkUploadPDFBytes+bulkUploadFormOverheadBytes)
	if err := request.ParseMultipartForm(bulkUploadMemoryBytes); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeBulkUploadError(responseWriter, http.StatusRequestEntityTooLarge, bulkUploadTooLargeMessage())
			return
		}
		writeBulkUploadError(responseWriter, http.StatusBadRequest, "The upload could not be read. Choose the PDF again.")
		return
	}
	defer func() { _ = request.MultipartForm.RemoveAll() }()

	if chapterID, err := utils.StringToIntType[int16](request.FormValue(QueryParamChapterID)); err != nil || chapterID <= 0 {
		writeBulkUploadError(responseWriter, http.StatusBadRequest, "The chapter is missing. Go back and start again.")
		return
	}
	// the problems are saved under the curriculum, grade and subject picked at the top of the screen
	curriculumID, gradeID, subjectID := getCurriculumGradeSubjectIds(request.Form)
	if curriculumID == 0 || gradeID == 0 || subjectID == 0 {
		writeBulkUploadError(responseWriter, http.StatusUnprocessableEntity,
			"Select a curriculum, grade and subject at the top of the screen first.")
		return
	}

	file, header, err := request.FormFile(bulkUploadFormField)
	if err != nil {
		writeBulkUploadError(responseWriter, http.StatusUnprocessableEntity, "Choose a PDF file to upload.")
		return
	}
	defer file.Close()

	fileName := path.Base(strings.ReplaceAll(header.Filename, `\`, "/"))
	switch {
	case header.Size > maxBulkUploadPDFBytes:
		writeBulkUploadError(responseWriter, http.StatusRequestEntityTooLarge, bulkUploadTooLargeMessage())
		return
	case header.Size == 0:
		writeBulkUploadError(responseWriter, http.StatusUnprocessableEntity, "The file is empty.")
		return
	case !strings.EqualFold(path.Ext(fileName), ".pdf"):
		writeBulkUploadError(responseWriter, http.StatusUnprocessableEntity, "Only PDF files can be uploaded.")
		return
	}

	signature := make([]byte, len(pdfSignature))
	if _, err := io.ReadFull(file, signature); err != nil || !bytes.Equal(signature, pdfSignature) {
		writeBulkUploadError(responseWriter, http.StatusUnprocessableEntity, "This file is not a valid PDF.")
		return
	}

	views.ExecuteTemplate(bulkUploadResultTemplate, responseWriter, bulkUploadResult{
		FileName: fileName,
		Size:     fmt.Sprintf("%.1f MB", float64(header.Size)/(1<<20)),
	}, nil)
}

func bulkUploadTooLargeMessage() string {
	return fmt.Sprintf("The PDF is too large. The limit is %d MB.", maxBulkUploadPDFBytes>>20)
}

// writeBulkUploadError answers with an error fragment. The form lets htmx swap 4xx responses, so the user sees it.
func writeBulkUploadError(responseWriter http.ResponseWriter, status int, message string) {
	responseWriter.Header().Set("Content-Type", "text/html; charset=utf-8")
	responseWriter.WriteHeader(status)
	views.ExecuteTemplate(bulkUploadResultTemplate, responseWriter, bulkUploadResult{Error: message}, nil)
}
