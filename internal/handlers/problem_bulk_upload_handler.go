package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/thoas/go-funk"

	"github.com/avantifellows/nex-gen-cms/internal/auth"
	"github.com/avantifellows/nex-gen-cms/internal/constants"
	"github.com/avantifellows/nex-gen-cms/internal/dto"
	"github.com/avantifellows/nex-gen-cms/internal/extraction"
	"github.com/avantifellows/nex-gen-cms/internal/handlers/handlerutils"
	"github.com/avantifellows/nex-gen-cms/internal/models"
	"github.com/avantifellows/nex-gen-cms/internal/views"
)

const bulkUploadProblemsTemplate = "bulk_upload_problems.html"
const bulkUploadResultTemplate = "bulk_upload_result.html"
const bulkUploadProgressTemplate = "bulk_upload_progress.html"

const (
	// bulkUploadFormField is the name of the file input on the bulk upload form.
	bulkUploadFormField = "pdf"

	// maxBulkUploadPDFBytes caps one PDF. a request has to stay well under the provider limits and a PDF is sent
	// base64-encoded (a third larger), so 20 MB keeps a file safely inside that limit.
	maxBulkUploadPDFBytes = 20 << 20

	// bulkUploadFormOverheadBytes is what the multipart framing and the small form fields add to the file.
	bulkUploadFormOverheadBytes = 1 << 20

	// bulkUploadMemoryBytes is how much of the upload is parsed in memory; the rest of a large file goes to disk.
	bulkUploadMemoryBytes = 1 << 20

	// bulkUploadResultHeader marks the answers that the form shows even when their status is an error.
	bulkUploadResultHeader = "X-Bulk-Upload-Result"
)

// pdfSignature is how every PDF starts; the file extension and the browser's content type can say anything.
var pdfSignature = []byte("%PDF-")

// bulkUploadResult is what the bulk upload form shows below itself: an error, or what was read from the PDF.
type bulkUploadResult struct {
	Error      string
	JobID      string
	FileName   string
	Size       string
	TotalPages int
	Problems   []bulkUploadRow
	Rejected   []extraction.Rejected
	// Failed lists the pages that could not be read, when the rest could
	Failed []bulkUploadFailure
}

// bulkUploadFailure is a part of the PDF that could not be read.
type bulkUploadFailure struct {
	Pages   string
	Message string
}

// bulkUploadProgress is what the form shows while the PDF is being read: a bar that its page keeps asking about.
type bulkUploadProgress struct {
	ID         string
	FileName   string
	TotalPages int
	Total      int // chunks; 0 while the PDF is being cut up
	Done       int
	Percent    int
	// SolveTotal is how many problems the PDF gives no answer for, once everything is read; those are worked out
	// by the model, which is what the bar shows from then on.
	SolveTotal int
	SolveDone  int
}

// bulkUploadRow is a problem read from the PDF, as the result table shows it.
type bulkUploadRow struct {
	Number  int
	Pages   string
	Subtype string
	// SubtypeChoices are the types the problem can be changed to before it is saved, when there are any
	SubtypeChoices []bulkUploadSubtype
	Difficulty     string
	Topics         []string
	Skills         []string
	Question       template.HTML // already escaped by the extraction package, so safe to show as it is
	Options        []bulkUploadOption
	Answers        string
	Solution       template.HTML
	HasFigure      bool
	AnswerSolved   bool
}

// bulkUploadSubtype is a problem type as the dropdown of a row shows it.
type bulkUploadSubtype struct {
	Value string
	Label string
}

// bulkUploadSubtypeChoices are the types a problem read as this one can be changed to, or none when it has no
// other that keeps its answer.
func bulkUploadSubtypeChoices(subtype string) []bulkUploadSubtype {
	like := extraction.SubtypesLike(subtype)
	if len(like) < 2 {
		return nil
	}
	choices := make([]bulkUploadSubtype, 0, len(like))
	for _, value := range like {
		choices = append(choices, bulkUploadSubtype{Value: value, Label: strings.Title(strings.ReplaceAll(value, "_", " "))}) //nolint:staticcheck // plain ASCII names
	}
	return choices
}

// bulkUploadOption is one option of a multiple choice problem, with its letter.
type bulkUploadOption struct {
	Label string
	Text  template.HTML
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

	// the problems are saved under the curriculum, grade and subject picked at the top of the screen
	target, ok := readSaveTarget(responseWriter, request)
	if !ok {
		return
	}
	upload, ok := h.readUploadedPDF(responseWriter, request)
	if !ok {
		return
	}

	taxonomy, err := h.bulkUploadTaxonomy(target.ChapterID, target.CurriculumID)
	if err != nil {
		log.Printf("bulk upload: loading the topics and skills: %v", err)
		writeBulkUploadError(responseWriter, http.StatusBadGateway,
			"The topics and skills of this chapter could not be loaded. Try again in a moment.")
		return
	}

	// the reading goes on in the background, a few pages at a time, and the page asks how far it has got
	owner := bulkUploadOwner(request)
	if owner == "" {
		writeBulkUploadError(responseWriter, http.StatusUnauthorized, "You are not signed in. Sign in and try again.")
		return
	}
	jobID, err := h.jobs.Start(owner, extraction.JobInfo{
		FileName: upload.name, SizeBytes: upload.size,
		Curriculum: int(target.CurriculumID), Grade: int(target.GradeID), Subject: int(target.SubjectID),
	}, upload.content, *taxonomy)
	if err != nil {
		status, message := bulkExtractionFailure(err)
		if status >= http.StatusInternalServerError {
			log.Printf("bulk upload: starting to read the PDF: %v", err)
		}
		writeBulkUploadError(responseWriter, status, message)
		return
	}
	snapshot, ok := h.jobs.Get(jobID, bulkUploadOwner(request))
	if !ok {
		writeBulkUploadError(responseWriter, http.StatusInternalServerError, "The PDF could not be read. Try uploading it again.")
		return
	}
	renderBulkUploadSnapshot(responseWriter, snapshot)
}

// uploadedPDF is the PDF of an upload, once it has been checked.
type uploadedPDF struct {
	name    string
	size    int64
	content []byte
}

// readUploadedPDF takes the PDF out of the upload form, and answers the request with the reason when the file is not
// one that can be read.
func (h *ProblemsHandler) readUploadedPDF(responseWriter http.ResponseWriter, request *http.Request) (uploadedPDF, bool) {
	file, header, err := request.FormFile(bulkUploadFormField)
	if err != nil {
		writeBulkUploadError(responseWriter, http.StatusUnprocessableEntity, "Choose a PDF file to upload.")
		return uploadedPDF{}, false
	}
	defer file.Close()

	fileName := path.Base(strings.ReplaceAll(header.Filename, `\`, "/"))
	switch {
	case header.Size > maxBulkUploadPDFBytes:
		writeBulkUploadError(responseWriter, http.StatusRequestEntityTooLarge, bulkUploadTooLargeMessage())
		return uploadedPDF{}, false
	case header.Size == 0:
		writeBulkUploadError(responseWriter, http.StatusUnprocessableEntity, "The file is empty.")
		return uploadedPDF{}, false
	case !strings.EqualFold(path.Ext(fileName), ".pdf"):
		writeBulkUploadError(responseWriter, http.StatusUnprocessableEntity, "Only PDF files can be uploaded.")
		return uploadedPDF{}, false
	}

	signature := make([]byte, len(pdfSignature))
	if _, err := io.ReadFull(file, signature); err != nil || !bytes.Equal(signature, pdfSignature) {
		writeBulkUploadError(responseWriter, http.StatusUnprocessableEntity, "This file is not a valid PDF.")
		return uploadedPDF{}, false
	}

	if h.jobs == nil {
		writeBulkUploadError(responseWriter, http.StatusServiceUnavailable,
			"Reading PDFs is not set up on this server: it has no AWS credentials for Amazon Bedrock.")
		return uploadedPDF{}, false
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		writeBulkUploadError(responseWriter, http.StatusBadRequest, "The upload could not be read. Choose the PDF again.")
		return uploadedPDF{}, false
	}
	content, err := io.ReadAll(file)
	if err != nil {
		writeBulkUploadError(responseWriter, http.StatusBadRequest, "The upload could not be read. Choose the PDF again.")
		return uploadedPDF{}, false
	}
	return uploadedPDF{name: fileName, size: header.Size, content: content}, true
}

// BulkUploadProgress answers the page's question of how far the reading of its PDF has got: with the progress
// bar again while it goes on, and with the problems that were read once it is done.
func (h *ProblemsHandler) BulkUploadProgress(responseWriter http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet {
		responseWriter.Header().Set("Allow", http.MethodGet)
		http.Error(responseWriter, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if h.jobs == nil {
		writeBulkUploadError(responseWriter, http.StatusServiceUnavailable,
			"Reading PDFs is not set up on this server: it has no AWS credentials for Amazon Bedrock.")
		return
	}
	snapshot, ok := h.jobs.Get(request.URL.Query().Get("job"), bulkUploadOwner(request))
	if !ok {
		// the server was restarted, or the upload is more than an hour old
		writeBulkUploadError(responseWriter, http.StatusNotFound, "This upload is no longer available. Upload the PDF again.")
		return
	}
	renderBulkUploadSnapshot(responseWriter, snapshot)
}

// bulkUploadOwner is who a reading belongs to. Only that person can ask about it.
func bulkUploadOwner(request *http.Request) string {
	if claims := auth.FromContext(request.Context()); claims != nil {
		return claims.Email
	}
	return ""
}

func renderBulkUploadSnapshot(responseWriter http.ResponseWriter, snapshot *extraction.Snapshot) {
	if !snapshot.Finished {
		progress := bulkUploadProgress{
			ID: snapshot.ID, FileName: snapshot.Info.FileName, TotalPages: snapshot.TotalPages,
			Total: len(snapshot.Chunks), Done: snapshot.ChunksFinished(),
		}
		if progress.Total > 0 {
			progress.Percent = progress.Done * 100 / progress.Total
		}
		if snapshot.SolveTotal > 0 {
			progress.SolveTotal, progress.SolveDone = snapshot.SolveTotal, snapshot.SolveDone
			progress.Percent = progress.SolveDone * 100 / progress.SolveTotal
		}
		views.ExecuteTemplate(bulkUploadProgressTemplate, responseWriter, progress, nil)
		return
	}

	if snapshot.Err != nil {
		status, message := bulkExtractionFailure(snapshot.Err)
		writeBulkUploadError(responseWriter, status, message)
		return
	}
	result := bulkUploadResult{
		JobID:      snapshot.ID,
		FileName:   snapshot.Info.FileName,
		Size:       fmt.Sprintf("%.1f MB", float64(snapshot.Info.SizeBytes)/(1<<20)),
		TotalPages: snapshot.TotalPages,
		Problems:   newBulkUploadRows(snapshot.Problems, snapshot.Taxonomy),
		Rejected:   snapshot.Rejected,
	}
	for _, failed := range snapshot.FailedChunks() {
		_, message := bulkExtractionFailure(failed.Err)
		result.Failed = append(result.Failed, bulkUploadFailure{Pages: failed.Pages, Message: message})
	}
	views.ExecuteTemplate(bulkUploadResultTemplate, responseWriter, result, nil)
}

// bulkUploadTaxonomy is what the problems of the chapter can be tagged with: the chapter's topics of the chosen
// curriculum that are still in use, and the skills.
func (h *ProblemsHandler) bulkUploadTaxonomy(chapterID, curriculumID int16) (*extraction.Taxonomy, error) {
	topics, err := h.topicsService.GetList(
		fmt.Sprintf("%s?chapter_id=%d", handlerutils.TopicsEndPoint, chapterID), handlerutils.TopicsKey, false, true)
	if err != nil {
		return nil, fmt.Errorf("topics: %w", err)
	}
	skills, err := h.skillsService.GetList(skillsEndPoint, skillsKey, false, false)
	if err != nil {
		return nil, fmt.Errorf("skills: %w", err)
	}

	taxonomy := &extraction.Taxonomy{}
	for _, topic := range funk.Filter(*topics, func(t *models.Topic) bool {
		return t.StatusID != constants.StatusArchived && t.HasCurriculumID(curriculumID)
	}).([]*models.Topic) {
		taxonomy.Topics = append(taxonomy.Topics, extraction.Option{
			ID:   topic.ID,
			Name: strings.TrimSpace(topic.Code + " - " + topic.GetNameByLang("en")),
		})
	}
	for _, skill := range *skills {
		taxonomy.Skills = append(taxonomy.Skills, extraction.Option{ID: skill.ID, Name: skill.Name})
	}
	return taxonomy, nil
}

func newBulkUploadRows(problems []extraction.Extracted, taxonomy extraction.Taxonomy) []bulkUploadRow {
	names := func(options []extraction.Option, ids []int16) []string {
		var found []string
		for _, id := range ids {
			for _, option := range options {
				if option.ID == id {
					found = append(found, option.Name)
				}
			}
		}
		return found
	}

	rows := make([]bulkUploadRow, 0, len(problems))
	for index, extracted := range problems {
		problem := extracted.Problem
		content := problem.LangVersions[0].MetaData
		rows = append(rows, bulkUploadRow{
			Number:         index + 1,
			Pages:          extracted.Pages,
			Subtype:        problem.Subtype,
			SubtypeChoices: bulkUploadSubtypeChoices(problem.Subtype),
			Difficulty:     problem.DifficultyLevel,
			Topics:         names(taxonomy.Topics, problem.TopicIDs),
			Skills:         names(taxonomy.Skills, problem.SkillIDs),
			Question:       content.Question,
			Options:        bulkUploadOptions(content.Options),
			Answers:        bulkUploadAnswers(content),
			Solution:       bulkUploadSolution(content),
			HasFigure:      extracted.HasFigure,
			AnswerSolved:   extracted.AnswerSolved,
		})
	}
	return rows
}

func bulkUploadOptions(options []template.HTML) []bulkUploadOption {
	labeled := make([]bulkUploadOption, 0, len(options))
	for position, text := range options {
		labeled = append(labeled, bulkUploadOption{Label: string(rune('A' + position)), Text: text})
	}
	return labeled
}

// bulkUploadAnswers shows the answer the way a teacher reads it: option letters for a problem with options,
// the value itself otherwise. The stored answer of a multiple choice problem is the option numbers from 1.
func bulkUploadAnswers(content models.ProbMetaData) string {
	if len(content.Options) == 0 {
		return strings.Join(content.Answers, " to ")
	}
	var letters []string
	for _, answer := range content.Answers {
		if number, err := strconv.Atoi(answer); err == nil && number >= 1 && number <= len(content.Options) {
			letters = append(letters, string(rune('A'+number-1)))
		}
	}
	return strings.Join(letters, ", ")
}

func bulkUploadSolution(content models.ProbMetaData) template.HTML {
	if len(content.Solutions) == 0 {
		return ""
	}
	return content.Solutions[0].Value
}

// bulkExtractionFailure says what to tell the user when the model could not read the PDF.
func bulkExtractionFailure(err error) (int, string) {
	switch {
	case errors.Is(err, extraction.ErrOwnerBusy):
		return http.StatusTooManyRequests, "Your previous PDF is still being read. Wait for it to finish, then upload this one."
	case errors.Is(err, extraction.ErrTooManyJobs):
		return http.StatusTooManyRequests, "The server is busy reading other PDFs. Try again in a few minutes."
	case errors.Is(err, extraction.ErrRefused):
		return http.StatusUnprocessableEntity, "These pages could not be read."
	case errors.Is(err, extraction.ErrTooLong):
		return http.StatusUnprocessableEntity, "These pages have too many problems to read in one go. Upload them as a smaller PDF."
	case errors.Is(err, extraction.ErrTooManyPages):
		return http.StatusUnprocessableEntity, fmt.Sprintf("This PDF has too many pages. The limit is %d pages. Split it and upload the parts one by one.", extraction.MaxPages)
	case errors.Is(err, extraction.ErrUnreadablePDF):
		return http.StatusUnprocessableEntity, "This PDF could not be opened. It may be damaged or protected by a password."
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout, "Reading these pages took too long."
	default:
		return http.StatusBadGateway, "These pages could not be read right now."
	}
}

func bulkUploadTooLargeMessage() string {
	return fmt.Sprintf("The PDF is too large. The limit is %d MB.", maxBulkUploadPDFBytes>>20)
}

// writeBulkUploadError answers with an error fragment. The form swaps an error status only when the answer
// carries bulkUploadResultHeader, so that an error page from a proxy in front of the server is not swapped in.
func writeBulkUploadError(responseWriter http.ResponseWriter, status int, message string) {
	responseWriter.Header().Set("Content-Type", "text/html; charset=utf-8")
	responseWriter.Header().Set(bulkUploadResultHeader, "error")
	responseWriter.WriteHeader(status)
	views.ExecuteTemplate(bulkUploadResultTemplate, responseWriter, bulkUploadResult{Error: message}, nil)
}
