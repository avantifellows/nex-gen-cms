package handlers

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/avantifellows/nex-gen-cms/internal/constants"
	"github.com/avantifellows/nex-gen-cms/internal/dto"
	"github.com/avantifellows/nex-gen-cms/internal/extraction"
	"github.com/avantifellows/nex-gen-cms/internal/models"
	remote_repo "github.com/avantifellows/nex-gen-cms/internal/repositories/remote"
	"github.com/avantifellows/nex-gen-cms/internal/views"
	"github.com/avantifellows/nex-gen-cms/utils"
)

const bulkUploadSavedTemplate = "bulk_upload_saved.html"
const bulkUploadSaveProgressTemplate = "bulk_upload_save_progress.html"

// bulkUploadSaved is what the screen shows once the problems that were read have been saved.
type bulkUploadSaved struct {
	Saved int
	// Duplicates are the problems left out because the chapter's curriculum has them already
	Duplicates []bulkUploadSkipped
	// Failed are the problems that could not be saved right now
	Failed []bulkUploadSkipped
}

// bulkUploadSkipped is a problem that was not saved, by its number in the table of the result.
type bulkUploadSkipped struct {
	Number int
	Detail string
}

// bulkProblemsBatch is the body of the request that creates many problems at once.
type bulkProblemsBatch struct {
	Problems []bulkProblemPayload `json:"problems"`
}

// bulkProblemPayload is a new problem as db-service takes it. It is the shape the editor sends when it saves one
// problem, so a problem from a PDF is stored exactly like one typed in.
type bulkProblemPayload struct {
	Type             string                   `json:"type"`
	Subtype          string                   `json:"subtype"`
	SkillIDs         []int16                  `json:"skill_ids"`
	TypeParams       models.ProbTypeParams    `json:"type_params"`
	CurriculumGrades []models.CurriculumGrade `json:"curriculum_grades"`
	SubjectID        int8                     `json:"subject_id"`
	TopicIDs         []int16                  `json:"topic_ids"`
	ChapterID        int16                    `json:"chapter_id"`
	DifficultyLevel  string                   `json:"difficulty_level"`
	LangVersions     []models.LangVersion     `json:"lang_versions"`
	Tags             []string                 `json:"tags"`
}

// SaveBulkUploadProblems starts saving the problems read from the PDF, each tagged as needing verification, and answers
// at once with a progress bar that the page keeps asking about (BulkUploadSaveProgress). A big PDF has hundreds of
// problems to check and store, which takes longer than a request may, so the saving goes on in the background.
func (h *ProblemsHandler) SaveBulkUploadProblems(responseWriter http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		responseWriter.Header().Set("Allow", http.MethodPost)
		http.Error(responseWriter, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if h.jobs == nil {
		writeBulkUploadError(responseWriter, http.StatusServiceUnavailable,
			"Reading PDFs is not set up on this server: it has no AWS credentials for Amazon Bedrock.")
		return
	}
	target, ok := readSaveTarget(responseWriter, request)
	if !ok {
		return
	}
	jobID := request.URL.Query().Get("job")
	snapshot, ok := h.beginSave(responseWriter, request, jobID)
	if !ok {
		return
	}

	// the topics were chosen for the curriculum of the upload, so another curriculum, grade or subject would save
	// them under the wrong one
	if info := snapshot.Info; info.Curriculum != int(target.CurriculumID) || info.Grade != int(target.GradeID) || info.Subject != int(target.SubjectID) {
		h.jobs.EndSave(jobID, nil)
		writeBulkUploadError(responseWriter, http.StatusConflict,
			"The curriculum, grade or subject was changed after the PDF was uploaded. Choose the ones you uploaded it under, or upload the PDF again.")
		return
	}

	// the types chosen on the screen, by the number of the problem, are read before the request ends
	chosen := make(map[int]string, len(snapshot.Problems))
	for index := range snapshot.Problems {
		if subtype := request.Form.Get(fmt.Sprintf("subtype-%d", index+1)); subtype != "" {
			chosen[index+1] = subtype
		}
	}
	go h.runBulkSave(jobID, snapshot.Problems, chosen, target)

	views.ExecuteTemplate(bulkUploadSaveProgressTemplate, responseWriter, bulkUploadSaveProgress{ID: jobID}, nil)
}

// readSaveTarget reads the chapter, curriculum, grade and subject of a save request, and answers the request with the
// reason when one is missing.
func readSaveTarget(responseWriter http.ResponseWriter, request *http.Request) (bulkSaveTarget, bool) {
	if err := request.ParseForm(); err != nil {
		writeBulkUploadError(responseWriter, http.StatusBadRequest, "The request could not be read. Try again.")
		return bulkSaveTarget{}, false
	}
	chapterID, err := utils.StringToIntType[int16](request.Form.Get(QueryParamChapterID))
	if err != nil || chapterID <= 0 {
		writeBulkUploadError(responseWriter, http.StatusBadRequest, "The chapter is missing. Go back and start again.")
		return bulkSaveTarget{}, false
	}
	curriculumID, gradeID, subjectID := getCurriculumGradeSubjectIds(request.Form)
	if curriculumID == 0 || gradeID == 0 || subjectID == 0 {
		writeBulkUploadError(responseWriter, http.StatusUnprocessableEntity,
			"Select a curriculum, grade and subject at the top of the screen first.")
		return bulkSaveTarget{}, false
	}
	return bulkSaveTarget{ChapterID: chapterID, CurriculumID: curriculumID, GradeID: gradeID, SubjectID: subjectID}, true
}

// beginSave claims the job for saving, and answers the request with the reason when it cannot be claimed.
func (h *ProblemsHandler) beginSave(responseWriter http.ResponseWriter, request *http.Request, jobID string) (*extraction.Snapshot, bool) {
	snapshot, err := h.jobs.BeginSave(jobID, bulkUploadOwner(request))
	switch {
	case errors.Is(err, extraction.ErrJobGone):
		writeBulkUploadError(responseWriter, http.StatusNotFound, "This upload is no longer available. Upload the PDF again.")
	case errors.Is(err, extraction.ErrSaving):
		writeBulkUploadError(responseWriter, http.StatusConflict, "These problems are being saved already. Wait a moment.")
	case err != nil:
		writeBulkUploadError(responseWriter, http.StatusConflict, "The PDF has not been read yet.")
	default:
		return snapshot, true
	}
	return nil, false
}

// bulkSaveTarget is where the problems are saved: the chapter, and the curriculum, grade and subject of the screen.
type bulkSaveTarget struct {
	ChapterID    int16
	CurriculumID int16
	GradeID      int8
	SubjectID    int8
}

// bulkUploadSaveProgress is what the screen shows while the problems are being saved.
type bulkUploadSaveProgress struct {
	ID      string
	Stage   string // "checking" or "saving"; empty before the first of them reports
	Done    int
	Total   int
	Percent int
}

// BulkUploadSaveProgress answers the page's question of how the saving has gone: with the progress bar again while it
// goes on, and with what was saved once it is done, which stops the asking.
func (h *ProblemsHandler) BulkUploadSaveProgress(responseWriter http.ResponseWriter, request *http.Request) {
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
	jobID := request.URL.Query().Get("job")
	snapshot, ok := h.jobs.Get(jobID, bulkUploadOwner(request))
	if !ok {
		writeBulkUploadError(responseWriter, http.StatusNotFound, "This upload is no longer available. Upload the PDF again.")
		return
	}
	if snapshot.Saving {
		progress := bulkUploadSaveProgress{ID: jobID, Stage: snapshot.SaveStage, Done: snapshot.SaveDone, Total: snapshot.SaveTotal}
		if progress.Total > 0 {
			progress.Percent = progress.Done * 100 / progress.Total
		}
		views.ExecuteTemplate(bulkUploadSaveProgressTemplate, responseWriter, progress, nil)
		return
	}
	if outcome, ok := snapshot.SaveOutcome.(bulkUploadSaved); ok {
		views.ExecuteTemplate(bulkUploadSavedTemplate, responseWriter, outcome, nil)
		h.jobs.Drop(jobID, bulkUploadOwner(request)) // the screen offers no second try, so the job is not needed
		return
	}
	writeBulkUploadError(responseWriter, http.StatusNotFound, "Nothing is being saved. Upload the PDF again.")
}

const (
	// saveCheckWorkers is how many duplicate checks go to db-service at the same time.
	saveCheckWorkers = 6
	// saveBatchSize is how many problems go to db-service in one request, so that no request is long and one that
	// fails takes only its own problems with it.
	saveBatchSize = 25
	// saveBatchBytes is the most a request holds, well under the 8 MB that db-service reads from one request.
	saveBatchBytes = 4 << 20
)

// runBulkSave checks the problems for duplicates, a few at a time, and sends the rest to db-service in batches. It
// ends the save with a bulkUploadSaved for the page to show, whatever happens, so that the page never waits for ever.
func (h *ProblemsHandler) runBulkSave(jobID string, problems []extraction.Extracted, chosen map[int]string, target bulkSaveTarget) {
	saved := bulkUploadSaved{}
	accounted := make([]bool, len(problems)) // problems that are in the outcome, whichever list
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf("bulk upload: saving job %s panicked: %v", jobID, recovered)
			// the problems that were not reached must not vanish from the outcome
			for index, done := range accounted {
				if !done {
					saved.Failed = append(saved.Failed, bulkUploadSkipped{Number: index + 1, Detail: "It was not saved: something went wrong. Look in this chapter's problems before uploading it again."})
				}
			}
			slices.SortFunc(saved.Failed, func(a, b bulkUploadSkipped) int { return a.Number - b.Number })
		}
		h.jobs.EndSave(jobID, saved)
	}()

	checked := h.checkForDuplicates(jobID, problems, chosen, target.CurriculumID)

	var payloads []bulkProblemPayload
	var numbers []int // the number in the result table of each payload
	for index, check := range checked {
		number := index + 1
		accounted[index] = check.reason != "" || check.duplicate != ""
		switch {
		case check.reason != "":
			saved.Failed = append(saved.Failed, bulkUploadSkipped{Number: number, Detail: check.reason})
		case check.duplicate != "":
			saved.Duplicates = append(saved.Duplicates, bulkUploadSkipped{Number: number, Detail: check.duplicate})
		default:
			payloads = append(payloads, newBulkProblemPayload(check.problem, target.ChapterID, target.CurriculumID, target.GradeID, target.SubjectID))
			numbers = append(numbers, number)
		}
	}

	for start := 0; start < len(payloads); {
		h.jobs.SaveProgress(jobID, "saving", start, len(payloads))
		end := batchEnd(payloads, start)
		failed := h.saveBatch(payloads[start:end])
		for offset := range payloads[start:end] {
			accounted[numbers[start+offset]-1] = true
			if reason, isFailed := failed[offset]; isFailed {
				saved.Failed = append(saved.Failed, bulkUploadSkipped{Number: numbers[start+offset], Detail: reason})
			} else {
				saved.Saved++
			}
		}
		start = end
	}
	slices.SortFunc(saved.Failed, func(a, b bulkUploadSkipped) int { return a.Number - b.Number })
}

// batchEnd is where the batch that starts at payloads[start] ends: after saveBatchSize problems, or sooner when their
// pictures would make the request longer than saveBatchBytes, which db-service refuses. A problem is never left out of
// a batch for its size alone, so a batch has at least one.
func batchEnd(payloads []bulkProblemPayload, start int) int {
	size, end := 0, start
	for end < len(payloads) && end-start < saveBatchSize {
		estimate := payloadSize(payloads[end])
		if end > start && size+estimate > saveBatchBytes {
			break
		}
		size += estimate
		end++
	}
	return end
}

// payloadSize estimates the bytes of a payload from the lengths of its texts, which hold the pictures, so that it is
// not encoded just to be measured. The limit is well under what db-service takes, which leaves room for the escaping.
func payloadSize(payload bulkProblemPayload) int {
	size := 1 << 10 // the fields that are not text
	for _, version := range payload.LangVersions {
		size += len(version.MetaData.Question)
		for _, option := range version.MetaData.Options {
			size += len(option)
		}
		for _, answer := range version.MetaData.Answers {
			size += len(answer)
		}
		for _, solution := range version.MetaData.Solutions {
			size += len(solution.Value)
		}
	}
	return size
}

// saveBatch sends payloads to db-service in one request. It returns the places of the ones that were not saved, with
// why, or an empty map when all were. db-service saves what it can and names the entries that failed by their place
// in the request. When the request itself fails, every entry failed: certainly so when db-service answered with an
// error, and possibly not so when there was no answer (the request timed out), since db-service may have stored them.
func (h *ProblemsHandler) saveBatch(payloads []bulkProblemPayload) (failed map[int]string) {
	var outcome struct {
		Failed []struct {
			Index int `json:"index"`
		} `json:"failed"`
	}
	failed = map[int]string{}
	if err := h.problemsService.Post(batchProblemsEndPoint, bulkProblemsBatch{Problems: payloads}, &outcome); err != nil {
		log.Printf("bulk upload: saving %d problems: %v", len(payloads), err)
		reason := "It could not be saved right now."
		var answered *remote_repo.APIError
		if !errors.As(err, &answered) {
			reason = "It may have been saved: look in this chapter's problems before uploading it again."
		}
		for index := range payloads {
			failed[index] = reason
		}
		return failed
	}
	for _, failure := range outcome.Failed {
		if failure.Index < 0 || failure.Index >= len(payloads) {
			// an entry that is not in the request cannot be matched to a problem, so none can be told apart
			log.Printf("bulk upload: db-service named a problem outside the request: %d of %d", failure.Index, len(payloads))
			for index := range payloads {
				failed[index] = "It could not be saved right now."
			}
			return failed
		}
		failed[failure.Index] = "It could not be saved right now."
	}
	return failed
}

// duplicateCheck is what is known of one problem before it is sent: the problem with the type chosen for it, or why it
// cannot be saved, or the codes of the problems that it matches.
type duplicateCheck struct {
	problem   models.Problem
	reason    string
	duplicate string
}

// checkForDuplicates looks, a few problems at a time, for what the curriculum has already. The answer is in the order
// of the problems.
func (h *ProblemsHandler) checkForDuplicates(jobID string, problems []extraction.Extracted, chosen map[int]string, curriculumID int16) []duplicateCheck {
	checks := make([]duplicateCheck, len(problems))
	var done atomic.Int64
	var wait sync.WaitGroup
	slots := make(chan struct{}, saveCheckWorkers)
	for index := range problems {
		wait.Add(1)
		slots <- struct{}{}
		go func() {
			defer wait.Done()
			defer func() { <-slots }()
			checks[index] = h.checkForDuplicate(problems[index], index+1, chosen[index+1], curriculumID)
			h.jobs.SaveProgress(jobID, "checking", int(done.Add(1)), len(problems))
		}()
	}
	wait.Wait()
	return checks
}

func (h *ProblemsHandler) checkForDuplicate(extracted extraction.Extracted, number int, subtype string, curriculumID int16) (check duplicateCheck) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf("bulk upload: checking problem %d panicked: %v", number, recovered)
			check = duplicateCheck{reason: "It could not be checked for duplicates."}
		}
	}()
	// the type that was chosen on the screen, when it is not the one the model read
	if subtype != "" {
		changed, reason := extracted.WithSubtype(subtype)
		if reason != "" {
			return duplicateCheck{reason: reason}
		}
		extracted = *changed
	}
	duplicate, err := h.similarProblemCodes(extracted.Problem, curriculumID)
	if err != nil {
		log.Printf("bulk upload: checking problem %d for duplicates: %v", number, err)
		return duplicateCheck{reason: "It could not be checked for duplicates."}
	}
	return duplicateCheck{problem: extracted.Problem, duplicate: duplicate}
}

// newBulkProblemPayload is the problem read from the PDF, placed in the chapter that was chosen and tagged for a
// person to check, as nobody has looked at it yet.
func newBulkProblemPayload(problem models.Problem, chapterID, curriculumID int16, gradeID, subjectID int8) bulkProblemPayload {
	// a list that is nil would be sent as null, which db-service does not take for these
	orEmpty := func(ids []int16) []int16 {
		if ids == nil {
			return []int16{}
		}
		return ids
	}
	return bulkProblemPayload{
		Type:             "problem",
		Subtype:          problem.Subtype,
		SkillIDs:         orEmpty(problem.SkillIDs),
		TypeParams:       models.ProbTypeParams{TestIds: []int{}},
		CurriculumGrades: []models.CurriculumGrade{{CurriculumID: curriculumID, GradeID: gradeID}},
		SubjectID:        subjectID,
		TopicIDs:         orEmpty(problem.TopicIDs),
		ChapterID:        chapterID,
		DifficultyLevel:  problem.DifficultyLevel,
		LangVersions:     problem.LangVersions,
		Tags:             []string{constants.TagNeedsVerification},
	}
}

// imageTags matches the <img> elements that figures are written as.
var imageTags = regexp.MustCompile(`(?is)<img\b[^>]*>`)

// similarProblemCodes is the codes of the problems that the curriculum has already and that this one matches, joined
// for showing, or "" when there are none.
func (h *ProblemsHandler) similarProblemCodes(problem models.Problem, curriculumID int16) (string, error) {
	languages := extractSimilarityLanguages(problem)
	if len(languages) == 0 {
		return "", nil
	}
	// the figures are pictures inside the text, which would swamp its words and make the request huge; the copies
	// sent here are stripped of them, the problem itself keeps its pictures
	for i := range languages {
		languages[i].Text = imageTags.ReplaceAllString(languages[i].Text, " ")
		for j, option := range languages[i].Options {
			languages[i].Options[j] = imageTags.ReplaceAllString(option, " ")
		}
	}
	var response dto.SimilarSearchResponse
	if err := h.problemsService.Post(similarSearchEndPoint,
		dto.SimilarSearchRequest{CurriculumID: curriculumID, Languages: languages}, &response); err != nil {
		return "", fmt.Errorf("similar problems: %w", err)
	}

	var codes []string
	for _, match := range response.Problems {
		label := match.Code
		if label == "" {
			label = fmt.Sprintf("#%d", match.ID)
		}
		codes = append(codes, fmt.Sprintf("%s (%d%% alike)", label, int(match.MatchScore*100+0.5)))
	}
	return strings.Join(codes, ", "), nil
}
