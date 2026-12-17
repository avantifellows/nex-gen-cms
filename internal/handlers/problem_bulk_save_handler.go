package handlers

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"

	"github.com/avantifellows/nex-gen-cms/internal/constants"
	"github.com/avantifellows/nex-gen-cms/internal/dto"
	"github.com/avantifellows/nex-gen-cms/internal/extraction"
	"github.com/avantifellows/nex-gen-cms/internal/models"
	"github.com/avantifellows/nex-gen-cms/internal/views"
	"github.com/avantifellows/nex-gen-cms/utils"
)

const bulkUploadSavedTemplate = "bulk_upload_saved.html"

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

// SaveBulkUploadProblems saves the problems read from the PDF, each tagged as needing verification, and answers with
// the HTML fragment that says how many were saved. A problem the curriculum already has is left out and named.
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
	if err := request.ParseForm(); err != nil {
		writeBulkUploadError(responseWriter, http.StatusBadRequest, "The request could not be read. Try again.")
		return
	}

	chapterID, err := utils.StringToIntType[int16](request.Form.Get(QueryParamChapterID))
	if err != nil || chapterID <= 0 {
		writeBulkUploadError(responseWriter, http.StatusBadRequest, "The chapter is missing. Go back and start again.")
		return
	}
	curriculumID, gradeID, subjectID := getCurriculumGradeSubjectIds(request.Form)
	if curriculumID == 0 || gradeID == 0 || subjectID == 0 {
		writeBulkUploadError(responseWriter, http.StatusUnprocessableEntity,
			"Select a curriculum, grade and subject at the top of the screen first.")
		return
	}

	jobID := request.URL.Query().Get("job")
	snapshot, err := h.jobs.BeginSave(jobID, bulkUploadOwner(request))
	switch {
	case errors.Is(err, extraction.ErrJobGone):
		writeBulkUploadError(responseWriter, http.StatusNotFound, "This upload is no longer available. Upload the PDF again.")
		return
	case errors.Is(err, extraction.ErrSaving):
		writeBulkUploadError(responseWriter, http.StatusConflict, "These problems are being saved already. Wait a moment.")
		return
	case err != nil:
		writeBulkUploadError(responseWriter, http.StatusConflict, "The PDF has not been read yet.")
		return
	}
	defer h.jobs.EndSave(jobID)

	// the curriculum's duplicates are found one problem at a time, and what is left goes to db-service in one request
	saved := bulkUploadSaved{}
	var payloads []bulkProblemPayload
	var numbers []int // the number in the result table of each payload
	for index, extracted := range snapshot.Problems {
		number := index + 1
		// the type that was chosen on the screen, when it is not the one the model read
		if chosen := request.Form.Get(fmt.Sprintf("subtype-%d", number)); chosen != "" {
			changed, reason := extracted.WithSubtype(chosen)
			if reason != "" {
				saved.Failed = append(saved.Failed, bulkUploadSkipped{Number: number, Detail: reason})
				continue
			}
			extracted = *changed
		}
		duplicate, err := h.similarProblemCodes(extracted.Problem, curriculumID)
		if err != nil {
			log.Printf("bulk upload: checking problem %d for duplicates: %v", number, err)
			saved.Failed = append(saved.Failed, bulkUploadSkipped{Number: number, Detail: "It could not be checked for duplicates."})
			continue
		}
		if duplicate != "" {
			saved.Duplicates = append(saved.Duplicates, bulkUploadSkipped{Number: number, Detail: duplicate})
			continue
		}
		payloads = append(payloads, newBulkProblemPayload(extracted.Problem, chapterID, curriculumID, gradeID, subjectID))
		numbers = append(numbers, number)
	}

	if len(payloads) > 0 {
		var outcome struct {
			Failed []struct {
				Index int `json:"index"`
			} `json:"failed"`
		}
		failedAt := map[int]bool{}
		if err := h.problemsService.Post(batchProblemsEndPoint, bulkProblemsBatch{Problems: payloads}, &outcome); err != nil {
			log.Printf("bulk upload: saving %d problems: %v", len(payloads), err)
			for index := range payloads {
				failedAt[index] = true
			}
		}
		// db-service saves what it can and names the entries that failed by their place in the request
		for _, failure := range outcome.Failed {
			log.Printf("bulk upload: db-service could not save problem %d", numbers[min(max(failure.Index, 0), len(numbers)-1)])
			failedAt[failure.Index] = true
		}
		for index, number := range numbers {
			if failedAt[index] {
				saved.Failed = append(saved.Failed, bulkUploadSkipped{Number: number, Detail: "It could not be saved right now."})
			} else {
				saved.Saved++
			}
		}
		slices.SortFunc(saved.Failed, func(a, b bulkUploadSkipped) int { return a.Number - b.Number })
	}

	views.ExecuteTemplate(bulkUploadSavedTemplate, responseWriter, saved, nil)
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

// similarProblemCodes is the codes of the problems that the curriculum has already and that this one matches, joined
// for showing, or "" when there are none.
func (h *ProblemsHandler) similarProblemCodes(problem models.Problem, curriculumID int16) (string, error) {
	languages := extractSimilarityLanguages(problem)
	if len(languages) == 0 {
		return "", nil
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
