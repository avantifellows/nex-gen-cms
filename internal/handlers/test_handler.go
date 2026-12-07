package handlers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	"github.com/thoas/go-funk"

	"github.com/avantifellows/nex-gen-cms/internal/constants"
	"github.com/avantifellows/nex-gen-cms/internal/dto"
	"github.com/avantifellows/nex-gen-cms/internal/handlers/handlerutils"
	"github.com/avantifellows/nex-gen-cms/internal/models"
	"github.com/avantifellows/nex-gen-cms/internal/services"
	"github.com/avantifellows/nex-gen-cms/internal/storage"
	"github.com/avantifellows/nex-gen-cms/internal/views"
	"github.com/avantifellows/nex-gen-cms/utils"
)

const TESTTYPE_DROPDOWN_NAME = "testtype-dropdown"

const testsTemplate = "tests.html"
const testsFilterViewTemplate = "tests_filter_view.html"
const testsSearchViewTemplate = "tests_search_view.html"
const testRowTemplate = "test_row.html"
const testSearchRowTemplate = "test_search_row.html"
const testLockButtonTemplate = "test_lock_button.html"
const testLockResponseTemplate = "test_lock_response.html"
const testActionsCellTemplate = "test_actions_cell.html"
const testEditButtonTemplate = "test_edit_button.html"
const addTestSearchRowTemplate = "add_test_search_row.html"
const testTemplate = "test.html"
const testProblemRowTemplate = "test_problem_row.html"
const testLangModalTemplate = "test_lang_modal.html"
const addTestTemplate = "add_test.html"
const testTypeOptionsTemplate = "test_type_options.html"
const testChipEditorTemplate = "test_chip_editor.html"
const addTestDestProblemRowWithoutHeadersTemplate = "dest_problem_row_without_headers.html"
const addTestDestProblemRowWithSubtypeTemplate = "dest_problem_row_with_subtype.html"
const addTestDestProblemRowWithHeadersTemplate = "dest_problem_row_with_headers.html"
const addTestDestProblemRowTemplate = "dest_problem_row.html"
const addTestDestSubtypeRowTemplate = "dest_subtype_row.html"
const addTestDestSubjectRowTemplate = "dest_subject_row.html"
const testInstructionsModalTemplate = "test_instructions_modal.html"
const addTestSearchedTemplate = "add_test_searched.html"
const testSequenceOptionsTemplate = "test_sequence_options.html"
const chipBoxCellTemplate = "chip_box_cells.html"
const addTestModalTemplate = "add_test_modal.html"
const curriculumGradeSelectsTemplate = "curriculum_grade_selects.html"
const addCurriculumGradeSelectsTemplate = "add_curriculum_grade_selects.html"
const questionPaperTemplate = "question_paper.html"
const questionPaperWithAnswersTemplate = "question_paper_with_answers.html"
const answerSolutionSheetTemplate = "answer_sheet.html"
const pdfSharedTemplate = "test_pdf_shared.html"

// pdfCacheVersion is mixed into pdfContentHash. Bump it when buildPdfTasks's
// PrintToPDF settings change, since those never appear in the hashed string.
const pdfCacheVersion = "1"

const testProblemsEndPoint = "resource/test/%d/problems"
const testRulesEndPoint = "test-rule"
const testSequencesEndPoint = "resources/test-sequences"

const testsKey = "tests"
const testRulesKey = "testRules"

type TestsHandler struct {
	testsService       *services.Service[models.Test]
	subjectsService    *services.Service[models.Subject]
	problemsService    *services.Service[models.Problem]
	testRulesService   *services.Service[models.TestRule]
	curriculumsService *services.Service[models.Curriculum]
	gradesService      *services.Service[models.Grade]
	examsService       *services.Service[models.Exam]
	chaptersService    *services.Service[models.Chapter]
	pdfStore           *storage.PdfStore
}

func NewTestsHandler(testsService *services.Service[models.Test], subjectsService *services.Service[models.Subject],
	problemsService *services.Service[models.Problem], testRulesService *services.Service[models.TestRule],
	curriculumsService *services.Service[models.Curriculum], gradesService *services.Service[models.Grade],
	examsService *services.Service[models.Exam], chaptersService *services.Service[models.Chapter],
	pdfStore *storage.PdfStore) *TestsHandler {
	return &TestsHandler{
		testsService:       testsService,
		subjectsService:    subjectsService,
		problemsService:    problemsService,
		testRulesService:   testRulesService,
		curriculumsService: curriculumsService,
		gradesService:      gradesService,
		examsService:       examsService,
		chaptersService:    chaptersService,
		pdfStore:           pdfStore,
	}
}

func (h *TestsHandler) LoadTests(responseWriter http.ResponseWriter, request *http.Request) {
	urlVals := request.URL.Query()
	mode := urlVals.Get("mode")

	switch mode {
	case "filter":
		// return filter-view content
		views.ExecuteTemplate(testsFilterViewTemplate, responseWriter, nil, nil)

	case "search":
		// return search-view content
		views.ExecuteTemplate(testsSearchViewTemplate, responseWriter, nil, nil)

	default:
		// Initial tests page load
		views.ExecuteTemplates(responseWriter, nil, template.FuncMap{
			"slice": utils.Slice,
			"add":   utils.Add,
		}, baseTemplate, testsTemplate, testTypeOptionsTemplate)
	}
}

func (h *TestsHandler) GetTests(responseWriter http.ResponseWriter, request *http.Request) {
	urlVals := request.URL.Query()

	curriculumId, gradeId, _ := getCurriculumGradeSubjectIds(urlVals)
	if curriculumId == 0 || gradeId == 0 {
		return
	}

	tests, err := h.listTests(curriculumId, gradeId, urlVals.Get(TESTTYPE_DROPDOWN_NAME),
		urlVals.Get("sortColumn"), urlVals.Get("sortOrder"))
	if err != nil {
		http.Error(responseWriter, fmt.Sprintf("Error fetching tests: %v", err), http.StatusInternalServerError)
		return
	}

	views.ExecuteTemplates(responseWriter, tests, template.FuncMap{"dict": utils.Dict},
		testRowTemplate, testActionsCellTemplate, testLockButtonTemplate, testEditButtonTemplate)
}

// listTests fetches active tests for a curriculum/grade/subtype, sorted. Shared by the HTMX
// row view (GetTests) and the service JSON API (GetTestsJSON). The subject filter on the tests
// list screen is applied client-side instead, so a subject change never round-trips here.
func (h *TestsHandler) listTests(curriculumID int16, gradeID int8, testtype,
	sortColumn, sortOrder string) (*[]*models.Test, error) {
	queryParams := fmt.Sprintf("?"+QUERY_PARAM_CURRICULUM_ID+"=%d&grade_id=%d&type=test&subtype=%s", curriculumID, gradeID, testtype)

	tests, err := h.testsService.GetList(resourcesCurriculumEndPoint+queryParams, testsKey, false, true)
	if err != nil {
		return nil, err
	}

	filterActiveTests(tests)
	sortTests(*tests, sortColumn, sortOrder, nil, nil)
	return tests, nil
}

// GetChapterTests renders the chapter tests belonging to a single chapter, for the chapter
// view's Tests sub-tab. It lists chapter_tests for the curriculum/grade and keeps only those
// whose type_params.chapter_id matches the chapter.
func (h *TestsHandler) GetChapterTests(responseWriter http.ResponseWriter, request *http.Request) {
	urlVals := request.URL.Query()

	chapterId, err := utils.StringToIntType[int16](urlVals.Get("chapterId"))
	if err != nil {
		http.Error(responseWriter, "Invalid Chapter ID", http.StatusBadRequest)
		return
	}
	curriculumId, err := utils.StringToIntType[int16](urlVals.Get(QUERY_PARAM_CURRICULUM_ID))
	if err != nil {
		http.Error(responseWriter, "Invalid Curriculum ID", http.StatusBadRequest)
		return
	}
	gradeId, err := utils.StringToIntType[int8](urlVals.Get("grade_id"))
	if err != nil {
		http.Error(responseWriter, "Invalid Grade ID", http.StatusBadRequest)
		return
	}

	tests, err := h.listTests(curriculumId, gradeId, "chapter_test", urlVals.Get("sortColumn"), urlVals.Get("sortOrder"))
	if err != nil {
		http.Error(responseWriter, fmt.Sprintf("Error fetching tests: %v", err), http.StatusInternalServerError)
		return
	}

	// keep only tests linked to this chapter (chapter_id lives in type_params)
	filtered := (*tests)[:0]
	for _, t := range *tests {
		if t.TypeParams.ChapterID != nil && *t.TypeParams.ChapterID == chapterId {
			filtered = append(filtered, t)
		}
	}
	*tests = filtered

	views.ExecuteTemplates(responseWriter, tests, template.FuncMap{"dict": utils.Dict},
		testRowTemplate, testActionsCellTemplate, testLockButtonTemplate, testEditButtonTemplate)
}

// GetTestSequenceOptions renders the Sequence dropdown's <option> list, bolding sequence
// numbers already used for the given program/type_code/year query params.
func (h *TestsHandler) GetTestSequenceOptions(responseWriter http.ResponseWriter, request *http.Request) {
	urlVals := request.URL.Query()
	program := urlVals.Get("program")
	typeCode := urlVals.Get("type_code")
	year := urlVals.Get("year")

	usedSequences := map[int]bool{}
	if program != "" && typeCode != "" && year != "" {
		queryParams := "?program=" + url.QueryEscape(program) + "&type_code=" + url.QueryEscape(typeCode) +
			"&year=" + url.QueryEscape(year)

		var resp dto.TestSequencesResponse
		if err := h.testsService.Get(testSequencesEndPoint+queryParams, &resp); err != nil {
			http.Error(responseWriter, fmt.Sprintf("Error fetching used test sequences: %v", err), http.StatusInternalServerError)
			return
		}
		for _, seq := range resp.UsedSequences {
			usedSequences[seq] = true
		}
	}

	data := dto.TestSequenceOptionsData{
		Sequences:     utils.Seq(1, 199),
		UsedSequences: usedSequences,
		Selected:      urlVals.Get("sequence"),
	}

	views.ExecuteTemplate(testSequenceOptionsTemplate, responseWriter, data, nil)
}

// removes archived tests from the slice
func filterActiveTests(tests *[]*models.Test) {
	filtered := (*tests)[:0] // zero-length slice, same backing array
	for _, t := range *tests {
		if t.StatusID != constants.StatusArchived {
			filtered = append(filtered, t)
		}
	}
	*tests = filtered // assign filtered slice back to original
}

func (h *TestsHandler) GetSearchTests(responseWriter http.ResponseWriter, request *http.Request) {
	urlVals := request.URL.Query()
	search := urlVals.Get("search")
	limit := utils.StringToInt(urlVals.Get("limit"))
	sortColumn := urlVals.Get("sortColumn")
	sortOrder := urlVals.Get("sortOrder")
	view := urlVals.Get("view")
	queryParams := "?search=" + url.QueryEscape(search) + "&type=test&limit=" + strconv.Itoa(limit) + "&offset=" + urlVals.Get("offset")

	// Add sorting params if present
	if sortColumn != "" {
		var sortBy string
		switch sortColumn {
		case "1":
			sortBy = "code"
		case "2":
			sortBy = "name"
		case "5":
			sortBy = "subtype"
		default:
			sortBy = "" // no valid mapping
		}

		if sortBy != "" {
			queryParams += "&sort_by=" + url.QueryEscape(sortBy) + "&sort_order=" + url.QueryEscape(sortOrder)
		}
	}
	tests, err := h.testsService.GetList(resourcesEndPoint+queryParams, testsKey, false, true)
	if err != nil {
		http.Error(responseWriter, fmt.Sprintf("Error fetching tests: %v", err), http.StatusInternalServerError)
		return
	}

	// Decide hasMore BEFORE filtering
	hasMore := len(*tests) >= limit // true if more pages should exist

	filterActiveTests(tests)

	curriculums, err := h.curriculumsService.GetList(getCurriculumsEndPoint, curriculumsKey, false, false)
	if err != nil {
		http.Error(responseWriter, fmt.Sprintf("Error fetching curriculums: %v", err), http.StatusInternalServerError)
		return
	}

	// Convert curriculums slice → map[id] = name
	curriculumMap := make(map[int16]string)
	for _, c := range *curriculums {
		curriculumMap[c.ID] = c.Name
	}

	grades, err := h.gradesService.GetList(getGradesEndPoint, gradesKey, false, false)
	if err != nil {
		http.Error(responseWriter, fmt.Sprintf("Error fetching grades: %v", err), http.StatusInternalServerError)
		return
	}

	// Convert grades slice → map[id] = number
	gradeMap := make(map[int8]int8)
	for _, g := range *grades {
		gradeMap[g.ID] = g.Number
	}

	var tmpl string
	if view == "add-test" {
		tmpl = addTestSearchRowTemplate
	} else {
		tmpl = testSearchRowTemplate

		if !hasMore {
			responseWriter.Header().Set("hasMore", "false")
		}
	}

	// Pass both tests and curriculum map to template
	data := struct {
		Tests       *[]*models.Test
		Curriculums map[int16]string
		Grades      map[int8]int8
	}{
		Tests:       tests,
		Curriculums: curriculumMap,
		Grades:      gradeMap,
	}
	if tmpl == testSearchRowTemplate {
		views.ExecuteTemplates(responseWriter, data, template.FuncMap{
			"dict": utils.Dict,
		}, tmpl, testActionsCellTemplate, testLockButtonTemplate, testEditButtonTemplate)
	} else {
		views.ExecuteTemplate(tmpl, responseWriter, data, template.FuncMap{
			"dict": utils.Dict,
		})
	}
}

func sortTests(testPtrs []*models.Test, sortColumn string, sortOrder string, curriculumMap map[int16]string,
	gradeMap map[int8]int8) {
	slices.SortStableFunc(testPtrs, func(t1, t2 *models.Test) int {
		sortResult := compareTestsByColumn(t1, t2, sortColumn, curriculumMap, gradeMap)
		if constants.SortOrder(sortOrder) == constants.SortOrderDesc {
			return -sortResult
		}
		return sortResult
	})
}

// compareTestsByColumn returns the ascending ordering of t1 vs t2 for the given
// sort column. A non-nil curriculumMap/gradeMap signals the search view, which
// sorts some columns differently from the normal list view.
func compareTestsByColumn(t1, t2 *models.Test, sortColumn string, curriculumMap map[int16]string,
	gradeMap map[int8]int8) int {
	switch sortColumn {
	case "1":
		return strings.Compare(t1.Code, t2.Code)
	case "2":
		return strings.Compare(t1.Name[0].Resource, t2.Name[0].Resource)
	case "3":
		return compareByCurriculumOrProblemCount(t1, t2, curriculumMap)
	case "4":
		return compareByGradeOrMarks(t1, t2, gradeMap)
	case "5":
		return compareBySubtypeOrDuration(t1, t2, curriculumMap)
	default:
		return 0
	}
}

func compareByCurriculumOrProblemCount(t1, t2 *models.Test, curriculumMap map[int16]string) int {
	if curriculumMap == nil {
		// Normal case: sort by problem count
		return t1.ProblemCount() - t2.ProblemCount()
	}
	// Search case: sort by curriculum name
	var c1, c2 string
	if len(t1.CurriculumGrades) > 0 {
		c1 = curriculumMap[t1.CurriculumGrades[0].CurriculumID]
	}
	if len(t2.CurriculumGrades) > 0 {
		c2 = curriculumMap[t2.CurriculumGrades[0].CurriculumID]
	}
	return strings.Compare(c1, c2)
}

func compareByGradeOrMarks(t1, t2 *models.Test, gradeMap map[int8]int8) int {
	if gradeMap == nil {
		// Normal case: sort by marks
		return int(t1.TypeParams.Marks - t2.TypeParams.Marks)
	}
	// Search case: sort by grade number
	var g1, g2 int8
	if len(t1.CurriculumGrades) > 0 {
		g1 = gradeMap[t1.CurriculumGrades[0].GradeID]
	}
	if len(t2.CurriculumGrades) > 0 {
		g2 = gradeMap[t2.CurriculumGrades[0].GradeID]
	}
	return int(g1 - g2)
}

func compareBySubtypeOrDuration(t1, t2 *models.Test, curriculumMap map[int16]string) int {
	if curriculumMap != nil {
		return strings.Compare(t1.DisplaySubtype(), t2.DisplaySubtype())
	}
	return utils.StringToInt(t1.TypeParams.Duration) - utils.StringToInt(t2.TypeParams.Duration)
}

func (h *TestsHandler) GetTest(responseWriter http.ResponseWriter, request *http.Request) {
	selectedTestPtr, code, err := h.getTest(responseWriter, request)
	if err != nil {
		http.Error(responseWriter, err.Error(), code)
		return
	}

	// curriculum_id/grade_id are no longer passed in the /test URL, so the test's own
	// curriculum-grade association is the only source; a test without one can't be rendered
	if len(selectedTestPtr.CurriculumGrades) == 0 {
		http.Error(responseWriter, "test has no curriculum/grade association", http.StatusUnprocessableEntity)
		return
	}

	data := dto.TestData{
		HomeData: dto.HomeData{
			CurriculumID: selectedTestPtr.CurriculumGrades[0].CurriculumID,
			GradeID:      selectedTestPtr.CurriculumGrades[0].GradeID,
		},
		TestPtr: selectedTestPtr,
	}

	views.ExecuteTemplates(responseWriter, data, template.FuncMap{
		"langName":  utils.LangName,
		"langCodes": utils.LangCodes,
	}, baseTemplate, testTemplate)
}

func (h *TestsHandler) GetSubjectwiseTestProblems(responseWriter http.ResponseWriter, request *http.Request) {
	selectedTestPtr, code, err := h.getTest(responseWriter, request)
	if err != nil {
		http.Error(responseWriter, err.Error(), code)
		return
	}

	problems := h.getTestProblems(responseWriter, request)
	if problems == nil {
		return
	}
	problemsMap := make(map[int]*models.Problem)
	for _, p := range *problems {
		problemsMap[p.ID] = p
	}

	selectedIDs := map[int]bool{}
	selectedIdsParam := request.URL.Query().Get("selected-ids")
	if selectedIdsParam != "" {
		// Build a set of already-selected problem IDs
		for _, idStr := range strings.Split(selectedIdsParam, ",") {
			selectedIDs[utils.StringToInt(idStr)] = true
		}
	}

	data := dto.AddTestSearchData{
		TestPtr:     selectedTestPtr,
		Problems:    problemsMap,
		SelectedIDs: selectedIDs,
	}

	views.ExecuteTemplates(responseWriter, data, template.FuncMap{
		"emptySlice": utils.EmptySlice[*models.Problem],
		"append":     utils.Append[*models.Problem],
		"isSelected": func(id int, m map[int]bool) bool { return m[id] },
	}, addTestSearchedTemplate, srcProblemRowTemplate)
}

func (h *TestsHandler) getTest(responseWriter http.ResponseWriter, request *http.Request) (*models.Test, int, error) {
	urlVals := request.URL.Query()
	testIdStr := urlVals.Get("id")
	testId := utils.StringToInt(testIdStr)

	selectedTestPtr, err := h.testsService.GetObject(testIdStr,
		func(test *models.Test) bool {
			return (*test).ID == testId
		}, testsKey, resourcesEndPoint, false)
	if err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("error fetching test: %v", err)
	}

	// Fill subject names in test
	h.fillSubjectNames(responseWriter, selectedTestPtr)

	return selectedTestPtr, http.StatusOK, nil
}

func (h *TestsHandler) fillSubjectNames(responseWriter http.ResponseWriter, testPtr *models.Test) {
	subjectPtrs, err := h.subjectsService.GetList(handlerutils.SubjectsEndPoint, handlerutils.SubjectsKey, false, false)
	if err != nil {
		http.Error(responseWriter, fmt.Sprintf("Error fetching subjects: %v", err), http.StatusInternalServerError)
	} else {
		// Create a map to quickly lookup subject names by their ID
		subjectIdToNameMap := make(map[int8]string)

		// fill the map with the address of each subject
		for _, subjectPtr := range *subjectPtrs {
			subjectIdToNameMap[subjectPtr.ID] = subjectPtr.GetNameByLang("en")
		}

		// loop through subjects of test and update subject name
		for i, testSubject := range testPtr.TypeParams.Subjects {
			/**
			updating name directly on testSubject will change it in copy of actual subjects instead of
			original subjects under testPtr, hence we are assigning it to testPtr.TypeParams.Subjects[i].Name
			*/
			testPtr.TypeParams.Subjects[i].Name = subjectIdToNameMap[testSubject.SubjectID]
		}
	}
}

func (h *TestsHandler) GetDownloadModal(responseWriter http.ResponseWriter, request *http.Request) {
	urlVals := request.URL.Query()
	baseURL := fmt.Sprintf("/download-pdf?id=%s&type=%s", urlVals.Get("id"), urlVals.Get("type"))
	h.renderLangModal(responseWriter, request, baseURL, "Download PDF", "Download", "download")
}

func (h *TestsHandler) GetCopyLinkModal(responseWriter http.ResponseWriter, request *http.Request) {
	baseURL := fmt.Sprintf("/test?id=%s", request.URL.Query().Get("id"))
	h.renderLangModal(responseWriter, request, baseURL, "Copy Link", "Copy", "copy")
}

func (h *TestsHandler) renderLangModal(responseWriter http.ResponseWriter, request *http.Request, baseURL, title, confirmLabel, action string) {
	problems := h.getTestProblems(responseWriter, request)
	if problems == nil {
		return
	}
	regionalLangs := map[string]bool{}
	for _, p := range *problems {
		for _, lv := range p.LangVersions {
			if lv.LangCode != "en" {
				regionalLangs[lv.LangCode] = true
			}
		}
	}
	if len(regionalLangs) == 0 {
		if action == "download" {
			fmt.Fprintf(responseWriter, `<script>window.open('%s', '_blank');document.getElementById('download-modal-container').innerHTML='';</script>`, baseURL)
		} else {
			fmt.Fprintf(responseWriter, `<script>copyToClipboard(window.location.origin+'%s');document.getElementById('download-modal-container').innerHTML='';</script>`, baseURL)
		}
		return
	}
	views.ExecuteTemplate(testLangModalTemplate, responseWriter, dto.LangModalData{
		RegionalLangs: regionalLangs,
		BaseURL:       baseURL,
		Title:         title,
		ConfirmLabel:  confirmLabel,
		Action:        action,
	}, template.FuncMap{
		"langName": utils.LangName,
	})
}

func (h *TestsHandler) GetTestProblems(responseWriter http.ResponseWriter, request *http.Request) {
	problems := h.getTestProblems(responseWriter, request)
	if problems == nil {
		return
	}

	urlVals := request.URL.Query()
	subjectId, err := utils.StringToIntType[int8](urlVals.Get("subject_id"))
	if err != nil {
		fmt.Println("invalid subject id")
		return
	}

	// start is the number of problems returned for the subjects before this one, so numbering
	// continues across subjects without gaps even if type_params and the returned rows disagree
	prevSubjectIDs := map[int8]bool{}
	for _, idStr := range strings.Split(urlVals.Get("prev_subject_ids"), ",") {
		if id, err := utils.StringToIntType[int8](idStr); err == nil {
			prevSubjectIDs[id] = true
		}
	}
	start := 0
	for _, p := range *problems {
		if prevSubjectIDs[p.SubjectID] {
			start++
		}
	}

	*problems = funk.Filter(*problems, func(p *models.Problem) bool {
		return p.SubjectID == subjectId
	}).([]*models.Problem)

	views.ExecuteTemplate(testProblemRowTemplate, responseWriter, problems, template.FuncMap{
		"sno": func(index int) int { return start + index + 1 },
	})
}

func (h *TestsHandler) getTestProblems(responseWriter http.ResponseWriter, request *http.Request) *[]*models.Problem {
	urlVals := request.URL.Query()
	testIdStr := urlVals.Get("id")
	testId := utils.StringToInt(testIdStr)

	endPointWithID := fmt.Sprintf(testProblemsEndPoint, testId)
	problems, err := h.problemsService.GetList(endPointWithID, problemsKey, false, true)

	if err != nil {
		http.Error(responseWriter, fmt.Sprintf("Error fetching problems: %v", err), http.StatusInternalServerError)
	}

	h.fillProblemSubjects(responseWriter, problems)

	return problems
}

func (h *TestsHandler) fillProblemSubjects(responseWriter http.ResponseWriter, problems *[]*models.Problem) {
	subjectPtrs, err := h.subjectsService.GetList(handlerutils.SubjectsEndPoint, handlerutils.SubjectsKey, false, false)
	if err != nil {
		http.Error(responseWriter, fmt.Sprintf("Error fetching subjects: %v", err), http.StatusInternalServerError)
	} else {
		// Create a map to quickly lookup subjects by their ID
		subjectIdToSubMap := make(map[int8]models.Subject)

		// fill the map with each subject
		for _, subjectPtr := range *subjectPtrs {
			subjectIdToSubMap[subjectPtr.ID] = *subjectPtr
		}
		// loop through problems and update subject inside it
		for _, problem := range *problems {
			problem.Subject = subjectIdToSubMap[problem.SubjectID]
		}
	}
}

func (h *TestsHandler) AddTest(responseWriter http.ResponseWriter, request *http.Request) {
	data, err := h.buildTestData(request)
	if err != nil {
		http.Error(responseWriter, err.Error(), http.StatusBadRequest)
		return
	}

	views.ExecuteTemplates(responseWriter, data, template.FuncMap{
		"split":                    strings.Split,
		"slice":                    utils.Slice,
		"seq":                      utils.Seq,
		"getName":                  getTestName,
		"add":                      utils.Add,
		"joinInt16":                utils.JoinInt16,
		"dict":                     utils.Dict,
		"getSectionName":           views.GetSectionName,
		"sectionSubtypeForProblem": views.SectionSubtypeForProblem,
		"examIdFromTest":           views.ExamIDFromTest,
		"toJson":                   utils.ToJson,
		"getParentId":              getParentSubjectId,
		"currentYear":              utils.GetCurrentYearLast2Digits,
		"defaultInstructionsMap":   defaultInstructionsMap,
		"currentInstructionsMap":   currentInstructionsMap,
	}, baseTemplate, addTestTemplate, problemTypeOptionsTemplate, testTypeOptionsTemplate, testChipEditorTemplate,
		addTestDestSubjectRowTemplate, addTestDestSubtypeRowTemplate, addTestDestProblemRowTemplate, chipBoxCellTemplate,
		testInstructionsModalTemplate, editorTemplate)
}

func (h *TestsHandler) buildTestData(request *http.Request) (dto.TestData, error) {
	if err := request.ParseForm(); err != nil {
		return dto.TestData{}, fmt.Errorf("invalid form data: %w", err)
	}

	curriculums := request.Form["curriculum[]"]
	grades := request.Form["grade[]"]
	testType := request.FormValue("modal-testType")

	var curriculumGrades []models.CurriculumGrade
	for i := range curriculums {
		curriculumId, err := utils.StringToIntType[int16](curriculums[i])
		if err != nil {
			return dto.TestData{}, fmt.Errorf("invalid curriculum id at index %d", i)
		}

		gradeId, err := utils.StringToIntType[int8](grades[i])
		if err != nil {
			return dto.TestData{}, fmt.Errorf("invalid grade id at index %d", i)
		}

		curriculumGrades = append(curriculumGrades, models.CurriculumGrade{
			CurriculumID: curriculumId,
			GradeID:      gradeId,
		})
	}

	examId, err := utils.StringToIntType[int8](request.FormValue("modal-examType"))
	if err != nil {
		return dto.TestData{}, fmt.Errorf("invalid exam id")
	}

	testRule, err := h.getTestRule(testType, examId)
	if err != nil {
		fmt.Println(err.Error())
	}

	data := dto.TestData{
		TestPtr: &models.Test{
			ExamIDs:          []int8{examId},
			Subtype:          testType,
			CurriculumGrades: curriculumGrades,
		},
		TestRule: testRule,
	}
	data.JeeAdvancedExamID = h.resolveJeeAdvancedExamID()

	return data, nil
}

// resolveJeeAdvancedExamID finds the exam id for views.JeeAdvancedExamName in the exams API response.
func (h *TestsHandler) resolveJeeAdvancedExamID() int16 {
	exams, err := h.examsService.GetList(examsEndPoint, examsKey, false, false)
	if err != nil || exams == nil {
		return 0
	}
	for _, e := range *exams {
		if strings.EqualFold(strings.TrimSpace(e.Name), views.JeeAdvancedExamName) {
			return e.ID
		}
	}
	return 0
}

func (h *TestsHandler) AddQuestionToTest(responseWriter http.ResponseWriter, request *http.Request) {
	problemIDStr := request.FormValue("id")
	problemID := utils.StringToInt(problemIDStr)

	endPointWithID := fmt.Sprintf(problemEndPoint, problemID)

	// In problemEndPoint problem id is already included in path segment, hence passing blank as first argument
	problemPtr, err := h.problemsService.GetObject("",
		func(problem *models.Problem) bool {
			return problem.ID == problemID
		}, problemsKey, endPointWithID, false)
	if err != nil {
		http.Error(responseWriter, err.Error(), http.StatusInternalServerError)
	}

	subjectPtr, statusCode, err := handlerutils.FetchSelectedSubject(utils.IntToString(problemPtr.SubjectID),
		h.subjectsService)
	if err != nil {
		http.Error(responseWriter, err.Error(), statusCode)
		return
	}
	// set subject as its name is required to be displayed under right hand side table for add/edit test screen
	problemPtr.Subject = *subjectPtr

	insertAfterId := request.FormValue("insert-after-id")
	subjectExists := request.FormValue("subject-exists") == "true"
	subtypeExists := request.FormValue("subtype-exists") == "true"
	readOnlyMarks := request.FormValue("read-only-marks") == "true"
	canSaveSingleSubject := request.FormValue("can-save-single-subject") == "true" // for edit test scenario
	testId := request.FormValue("test-id")
	examID, _ := utils.StringToIntType[int8](request.FormValue("exam-id"))
	sectionSubtype := views.SectionSubtypeForProblem(problemPtr.Subtype, examID, h.resolveJeeAdvancedExamID())

	var filename string
	var data any

	switch {
	case !subjectExists && !subtypeExists:
		// Need subject + subtype header
		filename = addTestDestProblemRowWithHeadersTemplate
		data = map[string]any{
			"Problem":              problemPtr,
			"SectionSubtype":       sectionSubtype,
			"ReadOnlyMarks":        readOnlyMarks,
			"CanSaveSingleSubject": canSaveSingleSubject,
			"TestId":               testId,
		}

	case subjectExists && !subtypeExists:
		// Only subtype header needed
		filename = addTestDestProblemRowWithSubtypeTemplate
		data = map[string]any{
			"Problem":        problemPtr,
			"SectionSubtype": sectionSubtype,
			"InsertAfterId":  insertAfterId,
			"ReadOnlyMarks":  readOnlyMarks,
		}

	case subtypeExists:
		// Just problem row
		filename = addTestDestProblemRowWithoutHeadersTemplate
		data = map[string]any{
			"Problem":        problemPtr,
			"SectionSubtype": sectionSubtype,
			"InsertAfterId":  insertAfterId,
			"ReadOnlyMarks":  readOnlyMarks,
		}
	}

	views.ExecuteTemplates(responseWriter, data, template.FuncMap{
		"getParentName":  getParentSubjectName,
		"getParentId":    getParentSubjectId,
		"joinInt16":      utils.JoinInt16,
		"dict":           utils.Dict,
		"getSectionName": views.GetSectionName,
	}, filename, addTestDestSubjectRowTemplate, addTestDestSubtypeRowTemplate, addTestDestProblemRowTemplate, chipBoxCellTemplate)
}

func (h *TestsHandler) CreateTest(responseWriter http.ResponseWriter, request *http.Request) {
	// Declare a variable to hold the parsed JSON
	var testObj models.Test

	// Decode the JSON body into the testData map
	err := json.NewDecoder(request.Body).Decode(&testObj)
	if err != nil {
		http.Error(responseWriter, "Error parsing JSON", http.StatusBadRequest)
		return
	}

	if err := testObj.TypeParams.ValidateMarks(); err != nil {
		http.Error(responseWriter, err.Error(), http.StatusBadRequest)
		return
	}

	_, err = h.testsService.AddObject(testObj, testsKey, resourcesEndPoint)
	if err != nil {
		handlerutils.WriteRemoteAPIError(responseWriter, "Error adding test", err)
		return
	}
}

func (h *TestsHandler) EditTest(responseWriter http.ResponseWriter, request *http.Request) {
	selectedTestPtr, code, err := h.getTest(responseWriter, request)
	if err != nil {
		http.Error(responseWriter, err.Error(), code)
		return
	}

	if selectedTestPtr.IsLocked() {
		http.Error(responseWriter, "Cannot edit a locked test", http.StatusForbidden)
		return
	}

	problems := h.getTestProblems(responseWriter, request)
	if problems == nil {
		return
	}
	problemsMap := make(map[int]*models.Problem)
	for _, p := range *problems {
		problemsMap[p.ID] = p
	}

	var testRule *models.TestRule // nil by default
	if len(selectedTestPtr.ExamIDs) > 0 {
		tr, err := h.getTestRule(selectedTestPtr.Subtype, selectedTestPtr.ExamIDs[0])
		if err != nil {
			fmt.Println(err.Error())
		} else {
			testRule = tr
		}
	}

	data := dto.TestData{
		TestPtr:  selectedTestPtr,
		Problems: problemsMap,
		TestRule: testRule,
	}
	data.JeeAdvancedExamID = h.resolveJeeAdvancedExamID()

	views.ExecuteTemplates(responseWriter, data, template.FuncMap{
		"split":                    strings.Split,
		"slice":                    utils.Slice,
		"seq":                      utils.Seq,
		"getName":                  getTestName,
		"add":                      utils.Add,
		"joinInt16":                utils.JoinInt16,
		"dict":                     utils.Dict,
		"getSectionName":           views.GetSectionName,
		"sectionSubtypeForProblem": views.SectionSubtypeForProblem,
		"examIdFromTest":           views.ExamIDFromTest,
		"toJson":                   utils.ToJson,
		"getParentId":              getParentSubjectId,
		"currentYear":              utils.GetCurrentYearLast2Digits,
		"defaultInstructionsMap":   defaultInstructionsMap,
		"currentInstructionsMap":   currentInstructionsMap,
	}, baseTemplate, addTestTemplate, problemTypeOptionsTemplate, testTypeOptionsTemplate, testChipEditorTemplate,
		addTestDestSubjectRowTemplate, addTestDestSubtypeRowTemplate, addTestDestProblemRowTemplate, chipBoxCellTemplate,
		testInstructionsModalTemplate, editorTemplate)
}

func (h *TestsHandler) UpdateTest(responseWriter http.ResponseWriter, request *http.Request) {
	// Declare a variable to hold the parsed JSON
	var testObj models.Test

	// Decode the JSON body into the testData map
	err := json.NewDecoder(request.Body).Decode(&testObj)
	if err != nil {
		http.Error(responseWriter, "Error parsing JSON", http.StatusBadRequest)
		return
	}

	if err := testObj.TypeParams.ValidateMarks(); err != nil {
		http.Error(responseWriter, err.Error(), http.StatusBadRequest)
		return
	}

	testIdStr := request.URL.Query().Get("id")
	testId := utils.StringToInt(testIdStr)

	if locked, err := h.isTestLocked(testIdStr, testId); err != nil {
		http.Error(responseWriter, fmt.Sprintf("Error fetching test: %v", err), http.StatusInternalServerError)
		return
	} else if locked {
		http.Error(responseWriter, "Cannot edit a locked test", http.StatusForbidden)
		return
	}

	// The browser checks this too; repeated here so a chapter test never leaves its chapter's curriculums and grade
	if message, err := h.updateChapterLinkMessage(testIdStr, testId, &testObj); err != nil {
		http.Error(responseWriter, fmt.Sprintf("Error checking the chapter: %v", err), http.StatusInternalServerError)
		return
	} else if message != "" {
		http.Error(responseWriter, message, http.StatusUnprocessableEntity)
		return
	}

	_, err = h.testsService.UpdateObject(testIdStr, resourcesEndPoint, testObj, testsKey,
		func(test *models.Test) bool {
			return (*test).ID == testId
		})
	if err != nil {
		handlerutils.WriteRemoteAPIError(responseWriter, "Error updating test", err)
		return
	}
}

// isTestLocked reports whether the test is currently locked, for handlers that block edits
// on a locked test but don't otherwise need to fetch the full existing object.
func (h *TestsHandler) isTestLocked(testIDStr string, testID int) (bool, error) {
	existing, err := h.testsService.GetObject(testIDStr,
		func(test *models.Test) bool { return test.ID == testID },
		testsKey, resourcesEndPoint, false)
	if err != nil {
		return false, err
	}
	return existing.IsLocked(), nil
}

func (h *TestsHandler) UpdateTestSubject(responseWriter http.ResponseWriter, request *http.Request) {
	// Declare a variable to hold the parsed JSON
	var incomingSubject models.ResSubject

	// Decode the JSON body into the subject object
	if err := json.NewDecoder(request.Body).Decode(&incomingSubject); err != nil {
		http.Error(responseWriter, "Error parsing JSON", http.StatusBadRequest)
		return
	}

	if err := incomingSubject.ValidateMarks(); err != nil {
		http.Error(responseWriter, err.Error(), http.StatusBadRequest)
		return
	}

	// Fetch existing test
	test, _, err := h.getTest(responseWriter, request)
	if err != nil {
		http.Error(responseWriter, "Test not found", http.StatusNotFound)
		return
	}

	if test.IsLocked() {
		http.Error(responseWriter, "Cannot edit a locked test", http.StatusForbidden)
		return
	}

	// Find & update ONLY the matching subject
	updated := false
	for i, subj := range test.TypeParams.Subjects {
		if subj.SubjectID == incomingSubject.SubjectID {
			test.TypeParams.Subjects[i] = incomingSubject
			updated = true
			break
		}
	}

	if !updated {
		// If subject not found, append it
		test.TypeParams.Subjects = append(test.TypeParams.Subjects, incomingSubject)
	}

	// Recalculate total marks from subject marks
	test.RecalculateTotalMarksFromSubjects()

	// Persist updated test
	if _, err = h.testsService.UpdateObject(strconv.Itoa(test.ID), resourcesEndPoint, test, testsKey,
		func(t *models.Test) bool {
			return (*t).ID == test.ID
		}); err != nil {
		http.Error(responseWriter, fmt.Sprintf("Error updating subject: %v", err), http.StatusInternalServerError)
		return
	}

	responseWriter.WriteHeader(http.StatusOK)
}

func (h *TestsHandler) ArchiveTest(responseWriter http.ResponseWriter, request *http.Request) {
	testIdStr := request.URL.Query().Get("id")
	testId := utils.StringToInt(testIdStr)
	body := map[string]any{
		"cms_status_id": constants.StatusArchived,
	}

	err := h.testsService.ArchiveObject(testIdStr, resourcesEndPoint, body, testsKey,
		func(test *models.Test) bool {
			return test.ID != testId
		})
	if err != nil {
		http.Error(responseWriter, fmt.Sprintf("Error archiving test: %v", err), http.StatusInternalServerError)
		return
	}
}

func (h *TestsHandler) LockTest(responseWriter http.ResponseWriter, request *http.Request) {
	testIDStr := request.URL.Query().Get("id")
	testID := utils.StringToInt(testIDStr)
	locked := request.URL.Query().Get("locked") == "true"

	// blank/null clears the lock status back out, mirroring how archive sets cms_status_id
	var statusValue any
	if locked {
		statusValue = constants.StatusLocked
	}

	body := map[string]any{
		"cms_status_id": statusValue,
	}

	updated, err := h.testsService.UpdateObject(testIDStr, resourcesEndPoint, body, testsKey,
		func(test *models.Test) bool {
			return test.ID == testID
		})
	if err != nil {
		http.Error(responseWriter, fmt.Sprintf("Error updating test lock status: %v", err), http.StatusInternalServerError)
		return
	}

	views.ExecuteTemplates(responseWriter, updated, template.FuncMap{"dict": utils.Dict},
		testLockResponseTemplate, testLockButtonTemplate, testEditButtonTemplate)
}

func getTestName(t models.Test, lang string) string {
	return t.GetNameByLang(lang)
}

// defaultInstructionsMap returns the test rule's instructions per language code, omitting
// languages with no content. Used to prefill the instructions modal and to detect whether
// a test has customized instructions away from the rule's default.
func defaultInstructionsMap(rule *models.TestRule) map[string]string {
	m := map[string]string{}
	if rule == nil {
		return m
	}
	for _, code := range utils.LangCodes() {
		if v := models.ResolveInstructions(rule.Config.Instructions, rule.Config.InstructionLangVersions, code); v != "" {
			m[code] = string(v)
		}
	}
	return m
}

// currentInstructionsMap returns the test's own instructions per language, falling back to
// the test rule's default for any language the test hasn't overridden yet.
func currentInstructionsMap(test *models.Test, rule *models.TestRule) map[string]string {
	m := map[string]string{}
	for _, code := range utils.LangCodes() {
		v := ""
		if test != nil {
			v = string(models.ResolveInstructions(test.TypeParams.Instructions, test.TypeParams.InstructionLangVersions, code))
		}
		if v == "" && rule != nil {
			v = string(models.ResolveInstructions(rule.Config.Instructions, rule.Config.InstructionLangVersions, code))
		}
		if v != "" {
			m[code] = v
		}
	}
	return m
}

// ResolvedTestInstructions is the English + regional instructions text to render in a
// test's PDF, for a given RegionalLangCode (empty if no regional language was requested).
type ResolvedTestInstructions struct {
	English  template.HTML
	Regional template.HTML
}

// resolveTestInstructions decides which instructions a test's PDF should show. If the test
// has any instructions of its own (legacy or per-language), it owns its instructions outright
// — resolved purely from the test, with no cascade, so a language missing from the test's own
// data renders blank rather than silently picking up the rule's default. Only when the test
// has no instructions at all does it cascade to the matching SubjectRule (for single-subject
// tests) and then the TestRule's own default, for every language.
func resolveTestInstructions(test *models.Test, rule *models.TestRule, regionalLangCode string) ResolvedTestInstructions {
	if test == nil {
		return ResolvedTestInstructions{}
	}

	hasOwnInstructions := test.TypeParams.Instructions != "" || len(test.TypeParams.InstructionLangVersions) > 0
	if hasOwnInstructions {
		return ResolvedTestInstructions{
			English:  models.ResolveInstructions(test.TypeParams.Instructions, test.TypeParams.InstructionLangVersions, "en"),
			Regional: models.ResolveInstructions(test.TypeParams.Instructions, test.TypeParams.InstructionLangVersions, regionalLangCode),
		}
	}
	if rule == nil {
		return ResolvedTestInstructions{}
	}

	if rule.Config.SingleSubject && len(test.TypeParams.Subjects) > 0 {
		subjectID := test.TypeParams.Subjects[0].SubjectID
		for _, subjectRule := range rule.Config.Subjects {
			if subjectRule.SubjectID != subjectID {
				continue
			}
			if subjectRule.Instructions != "" || len(subjectRule.InstructionLangVersions) > 0 {
				return ResolvedTestInstructions{
					English:  models.ResolveInstructions(subjectRule.Instructions, subjectRule.InstructionLangVersions, "en"),
					Regional: models.ResolveInstructions(subjectRule.Instructions, subjectRule.InstructionLangVersions, regionalLangCode),
				}
			}
		}
	}

	return ResolvedTestInstructions{
		English:  models.ResolveInstructions(rule.Config.Instructions, rule.Config.InstructionLangVersions, "en"),
		Regional: models.ResolveInstructions(rule.Config.Instructions, rule.Config.InstructionLangVersions, regionalLangCode),
	}
}

func (h *TestsHandler) AddTestModal(responseWriter http.ResponseWriter, request *http.Request) {
	var data dto.AddTestDialogData

	query := request.URL.Query()

	if len(query) > 0 {
		// prefilled scenario: copying a test, or changing the configuration of the test being edited
		subtype := query.Get("subtype")
		examIdStr := query.Get("exam_id")
		curriculumGradesStr := query.Get("curriculum_grades")

		// Decode exam_id
		examId, _ := utils.StringToIntType[int8](examIdStr)
		chapterID, _ := utils.StringToIntType[int16](query.Get(QueryParamChapterID))

		// Decode curriculum_grades JSON string
		var curriculumGrades []models.CurriculumGrade
		if err := json.Unmarshal([]byte(curriculumGradesStr), &curriculumGrades); err != nil {
			log.Println("Error decoding curriculum_grades:", err)
		}

		// Both copy and configuration prefill the dialog; only the explicit "configuration" value switches modes.
		mode := dto.AddTestDialogModeCopy
		if query.Get("mode") == dto.AddTestDialogModeConfiguration {
			mode = dto.AddTestDialogModeConfiguration
		}

		data = dto.AddTestDialogData{
			Mode:             mode,
			Subtype:          subtype,
			CurriculumGrades: curriculumGrades,
			ExamID:           examId,
			ChapterID:        chapterID,
		}

	} else {
		// new test creation scenario
		data = dto.AddTestDialogData{Mode: dto.AddTestDialogModeNew}
	}

	views.ExecuteTemplates(responseWriter, data, template.FuncMap{
		"slice": utils.Slice,
		"add":   utils.Add,
		"dict":  utils.Dict,
	}, addTestModalTemplate, testTypeOptionsTemplate, curriculumGradeSelectsTemplate)
}

func (h *TestsHandler) AddCurriculumGradeDropdowns(responseWriter http.ResponseWriter, _ *http.Request) {
	views.ExecuteTemplates(responseWriter, nil, nil, addCurriculumGradeSelectsTemplate, curriculumGradeSelectsTemplate)
}

func (h *TestsHandler) getTestRule(testType string, examId int8) (*models.TestRule, error) {
	testRules, err := h.testRulesService.GetList(testRulesEndPoint, testRulesKey, false, false)
	if err != nil {
		return nil, fmt.Errorf("error fetching test rules: %v", err)
	}

	for _, rule := range *testRules {
		if rule.ExamID == examId && rule.TestType == testType {
			return rule, nil
		}
	}

	return nil, nil
}

func (h *TestsHandler) DownloadPdf(responseWriter http.ResponseWriter, request *http.Request) {
	selectedTestPtr, code, err := h.getTest(responseWriter, request)
	if err != nil {
		http.Error(responseWriter, err.Error(), code)
		return
	}
	problems := h.getTestProblems(responseWriter, request)

	problemsMap := make(map[int]*models.Problem)
	for _, p := range *problems {
		problemsMap[p.ID] = p
	}

	urlVals := request.URL.Query()
	pdfType := urlVals.Get("type") // "questions", "questions_with_answers", or "answers"

	pdfTemplate, headerTxt, pdfSuffix, testRule := h.resolvePdfParams(selectedTestPtr, pdfType)

	if pdfTemplate == "" {
		http.Error(responseWriter, `Invalid type: use "questions", "questions_with_answers", or "answers"`, http.StatusBadRequest)
		return
	}

	// Load template
	tmplPath := filepath.Join(constants.GetHtmlFolderPath(), pdfTemplate)
	sharedTmplPath := filepath.Join(constants.GetHtmlFolderPath(), pdfSharedTemplate)
	tmpl, err := template.New(pdfTemplate).Funcs(template.FuncMap{
		"getName":                 getTestName,
		"add":                     utils.Add,
		"labels":                  optionLabels,
		"dict":                    utils.Dict,
		"capitalize":              utils.Capitalize,
		"getSectionName":          views.GetSectionName,
		"stringToInt":             utils.StringToInt,
		"trim":                    strings.TrimSpace,
		"isEmptyHTML":             utils.IsEmptyHTML,
		"getChapterName":          getProblemChapterName,
		"langName":                utils.LangName,
		"resolveTestInstructions": resolveTestInstructions,
	}).ParseFiles(sharedTmplPath, tmplPath)
	if err != nil {
		http.Error(responseWriter, "Template parsing error: "+err.Error(), http.StatusInternalServerError)
		return
	}

	regionalLangCode := urlVals.Get("lang_code")
	if regionalLangCode != "" && !slices.Contains(utils.LangCodes(), regionalLangCode) {
		http.Error(responseWriter, "Invalid lang_code", http.StatusBadRequest)
		return
	}
	data := dto.PaperData{
		TestPtr:          selectedTestPtr,
		ProblemsMap:      problemsMap,
		TestRule:         testRule,
		RegionalLangCode: regionalLangCode,
	}

	// Render HTML to buffer
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, pdfTemplate, data); err != nil {
		http.Error(responseWriter, "Template execution error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	htmlContent := buf.String()

	testName := selectedTestPtr.GetNameByLang("en")
	var filename string
	if regionalLangCode != "" {
		filename = fmt.Sprintf("%s - %s - %s.pdf", testName, pdfSuffix, utils.LangName(regionalLangCode))
	} else {
		filename = fmt.Sprintf("%s - %s.pdf", testName, pdfSuffix)
	}

	// pdfCacheKey identifies this (pdfType, language) variant within the test's cached
	// PdfUrls, and doubles as the S3 object key's filename component.
	pdfCacheKey := pdfType
	if regionalLangCode != "" {
		pdfCacheKey += "_" + regionalLangCode
	}

	// for tailwind css lib. Including it from here, because chromedp is unable to resolve it using relative path in html <link>
	cssBytes, err := os.ReadFile("web/static/css/output.css")
	if err != nil {
		http.Error(responseWriter, "CSS read error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	// output.css sets html/body to the app warm beige; question papers need a white page.
	// font/span selectors neutralize inline <font face="..."> and <span style="font-size:...">
	// injected by rich-text editors and stored verbatim in the DB.
	// print-color-adjust:exact stops Chrome's print-economy mode from normalizing distinct
	// dark colors (e.g. --color-ink vs text-gray-800) to the same fallback gray in the PDF.
	pdfPageStyle := `<style>*{-webkit-print-color-adjust:exact!important;print-color-adjust:exact!important;color-adjust:exact!important}html,body{background:#fff!important;background-color:#fff!important;min-height:auto!important}mjx-num{padding-bottom:0.1em!important}mjx-den{padding-top:0.1em!important}font,span{font-family:inherit!important;font-size:inherit!important}</style>`
	htmlContent = strings.Replace(htmlContent, "</head>", "<style>"+string(cssBytes)+"</style>"+pdfPageStyle+"</head>", 1)

	headerHTML := fmt.Sprintf(`
		<div style="width:100%%; font-size:12px; font-family:Arial; text-align:center; padding:0 40px;">
			<div style="margin-bottom:4px;">%s</div>
			<hr style="border:0; border-top:1px solid #000; margin:4px 0 0 0;">
		</div>`, headerTxt)

	// Hash post-injection content plus headerHTML so CSS/style/header
	// changes also invalidate the cache.
	contentHash := pdfContentHash(pdfCacheVersion, htmlContent, headerHTML)

	if redirectURL, ok := h.cachedPdfRedirectURL(request.Context(), selectedTestPtr, pdfCacheKey, contentHash, filename); ok {
		http.Redirect(responseWriter, request, redirectURL, http.StatusFound)
		return
	}

	var ctx context.Context
	var cancel context.CancelFunc

	if utils.DoesPlaywrightDirectoryExist() {
		ec2ChromiumPath, err := utils.FindChromiumPath()
		if err != nil {
			http.Error(responseWriter, "Playwright Chromium not found: "+err.Error(), http.StatusInternalServerError)
			return
		}

		// We are on EC2 → use custom execPath
		opts := append(
			chromedp.DefaultExecAllocatorOptions[:],
			chromedp.ExecPath(ec2ChromiumPath),
			chromedp.Flag("no-sandbox", true),
			chromedp.Flag("disable-gpu", true),
			chromedp.Flag("headless", true),
		)

		allocCtx, c := chromedp.NewExecAllocator(context.Background(), opts...)
		defer c()

		ctx, cancel = chromedp.NewContext(allocCtx)
		defer cancel()

	} else {
		// Local machine → normal Chromedp
		ctx, cancel = chromedp.NewContext(context.Background())
		defer cancel()
	}

	// Set a global timeout (for safety)
	ctx, cancel = context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	var pdfData []byte
	tasks := buildPdfTasks(htmlContent, headerHTML, pdfType, &pdfData)

	if err := chromedp.Run(ctx, tasks); err != nil {
		http.Error(responseWriter, "PDF generation failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// Send as response
	responseWriter.Header().Set("Content-Type", "application/pdf")
	responseWriter.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	_, _ = responseWriter.Write(pdfData)

	// Run in the background on a context decoupled from the request, so a
	// closed download tab can't abort the S3 upload and the client isn't
	// held waiting on it before its download finishes.
	bgCtx := context.WithoutCancel(request.Context())
	go h.cachePdf(bgCtx, selectedTestPtr.ID, pdfCacheKey, contentHash, pdfData)
}

// cachedPdfRedirectURL returns a presigned S3 URL to reuse the cached PDF for
// (pdfCacheKey, contentHash) on test, plus true, if one is cached and its
// hash still matches. Any miss, hash mismatch, or S3 error returns ("",
// false) — the caller always falls back to regenerating; a cache-layer
// problem must never fail the download.
func (h *TestsHandler) cachedPdfRedirectURL(ctx context.Context, test *models.Test, pdfCacheKey,
	contentHash, filename string) (string, bool) {
	if h.pdfStore == nil {
		return "", false
	}

	entry, cached := test.TypeParams.PdfUrls[pdfCacheKey]
	if !cached || entry.Hash != contentHash {
		return "", false
	}

	exists, err := h.pdfStore.Exists(ctx, entry.Key)
	if err != nil {
		log.Printf("pdf cache: HeadObject failed for test %d key %s: %v", test.ID, entry.Key, err)
		return "", false
	}
	if !exists {
		return "", false
	}

	url, err := h.pdfStore.PresignGetURL(ctx, entry.Key, filename)
	if err != nil {
		log.Printf("pdf cache: presign failed for test %d key %s: %v", test.ID, entry.Key, err)
		return "", false
	}
	return url, true
}

// cachePdf uploads a freshly generated PDF to S3 and records the cache entry
// via UpdateObject, so the next DownloadPdf request for the same content can
// skip chromedp entirely. Best-effort: errors are logged, never returned —
// the PDF has already been written to the client by the time this runs.
func (h *TestsHandler) cachePdf(ctx context.Context, testID int, pdfCacheKey, contentHash string, pdfData []byte) {
	if h.pdfStore == nil {
		return
	}

	key := fmt.Sprintf("tests/%d/%s.pdf", testID, pdfCacheKey)
	if err := h.pdfStore.Put(ctx, key, pdfData); err != nil {
		log.Printf("pdf cache: upload failed for test %d key %s: %v", testID, key, err)
		return
	}

	// Re-fetch instead of reusing the test from before the (up to 60s) render:
	// PATCHing that stale copy back could revert a concurrent edit to it.
	// cacheKey is unused here since onlyRemote skips the cached-list lookup.
	freshTest, err := h.testsService.GetObject(strconv.Itoa(testID),
		func(t *models.Test) bool { return t.ID == testID }, "", resourcesEndPoint, true)
	if err != nil {
		log.Printf("pdf cache: refetch failed for test %d: %v", testID, err)
		return
	}

	if freshTest.TypeParams.PdfUrls == nil {
		freshTest.TypeParams.PdfUrls = make(map[string]models.PdfCacheEntry)
	}
	freshTest.TypeParams.PdfUrls[pdfCacheKey] = models.PdfCacheEntry{Key: key, Hash: contentHash}

	if _, err := h.testsService.UpdateObject(strconv.Itoa(testID), resourcesEndPoint, freshTest, testsKey,
		func(t *models.Test) bool { return (*t).ID == testID }); err != nil {
		log.Printf("pdf cache: failed to persist cache entry for test %d: %v", testID, err)
	}
}

// resolvePdfParams maps a pdfType ("questions", "questions_with_answers",
// "answers") to its template, header text and filename suffix, plus the test
// rule used by question papers. An unknown pdfType yields an empty pdfTemplate,
// which the caller treats as a bad request.
func (h *TestsHandler) resolvePdfParams(test *models.Test, pdfType string) (pdfTemplate, headerTxt,
	pdfSuffix string, testRule *models.TestRule) {
	switch pdfType {
	case "questions":
		pdfTemplate = questionPaperTemplate
		headerTxt = test.DisplaySubtype()
		pdfSuffix = "Question Paper"
		testRule = h.ruleForTest(test)
	case "questions_with_answers":
		pdfTemplate = questionPaperWithAnswersTemplate
		headerTxt = test.DisplaySubtype() + " - Questions & Answers"
		pdfSuffix = "Question Paper with Answers"
		testRule = h.ruleForTest(test)
	case "answers":
		pdfTemplate = answerSolutionSheetTemplate
		headerTxt = test.DisplaySubtype() + " - Answer Sheet"
		pdfSuffix = "Answer Sheet"
	}
	return
}

// ruleForTest fetches the test rule for the test's first exam, returning nil
// (and logging) when there is no exam or the lookup fails.
func (h *TestsHandler) ruleForTest(test *models.Test) *models.TestRule {
	if len(test.ExamIDs) == 0 {
		return nil
	}
	testRule, err := h.getTestRule(test.Subtype, test.ExamIDs[0])
	if err != nil {
		fmt.Println(err.Error())
		return nil
	}
	return testRule
}

// pdfContentHash returns a hex-encoded SHA-256 digest of parts, each
// length-prefixed so concatenation can't create ambiguity.
func pdfContentHash(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		_, _ = fmt.Fprintf(h, "%d:", len(part))
		_, _ = h.Write([]byte(part))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// buildPdfTasks builds the chromedp pipeline that loads htmlContent, waits for
// MathJax typesetting and fonts to settle, then renders an A4 PDF into *pdfData.
func buildPdfTasks(htmlContent, headerHTML, pdfType string, pdfData *[]byte) chromedp.Tasks {
	return chromedp.Tasks{
		chromedp.Navigate("about:blank"),
		// Set page content
		chromedp.ActionFunc(func(ctx context.Context) error {
			tree, err := page.GetFrameTree().Do(ctx)
			if err != nil {
				return fmt.Errorf("get frame tree: %w", err)
			}
			return page.SetDocumentContent(tree.Frame.ID, htmlContent).Do(ctx)
		}),
		// Wait for deferred scripts (e.g. MathJax CDN) before polling typeset completion.
		chromedp.Evaluate(`new Promise(resolve => {
			if (document.readyState === 'complete') resolve();
			else window.addEventListener('load', resolve, {once: true});
		})`, nil, evalAwaitPromise),

		// mathjax-done is set in pageReady after defaultPageReady() (initial typeset) finishes.
		chromedp.ActionFunc(func(ctx context.Context) error {
			const maxPolls = 500
			for i := 0; i < maxPolls; i++ {
				var doneText string
				if err := chromedp.Evaluate(`document.getElementById('mathjax-done') ? document.getElementById('mathjax-done').textContent : ''`, &doneText).Do(ctx); err != nil {
					return err
				}
				if doneText == "true" {
					return nil
				}
				time.Sleep(100 * time.Millisecond)
			}
			return fmt.Errorf("MathJax typeset did not complete within %ds (pdf type=%s)", maxPolls/10, pdfType)
		}),

		// Flush web fonts and layout after MathJax mutates the DOM.
		chromedp.Evaluate(`(async () => {
			await document.fonts.ready;
			await new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r)));
		})()`, nil, evalAwaitPromise),

		// Generate PDF using CDP low-level API.
		// Changing any option below isn't reflected in pdfContentHash - bump
		// pdfCacheVersion so cached PDFs don't keep serving the old output.
		chromedp.ActionFunc(func(ctx context.Context) error {
			var err error
			*pdfData, _, err = page.PrintToPDF().
				WithPrintBackground(true).
				WithPaperWidth(8.27).   // A4 width in inches
				WithPaperHeight(11.69). // A4 height in inches
				WithMarginTop(0.5).
				WithMarginBottom(1.0).
				WithMarginLeft(0.3).
				WithMarginRight(0.3).
				WithDisplayHeaderFooter(true).
				WithHeaderTemplate(headerHTML).
				WithFooterTemplate(`
				<div style="width:100%; font-size:12px; font-family:Arial; position:relative; height:30px; padding:0 40px;">
					<div style="position:absolute; top:0; left:40px; right:40px;">
						<hr style="border:0; border-top:1px solid #000; margin:0;">
					</div>
					<div style="display:flex; justify-content:space-between; align-items:flex-end; height:100%; color:#444;">
						<span></span>
						<span>Avanti Fellows. All rights reserved.</span>
						<span>Page - <span class="pageNumber"></span> / <span class="totalPages"></span></span>
					</div>
				</div>
				`).
				Do(ctx)
			return err
		}),
	}
}

func evalAwaitPromise(p *runtime.EvaluateParams) *runtime.EvaluateParams {
	return p.WithAwaitPromise(true)
}

func optionLabels() []string {
	return []string{"A)", "B)", "C)", "D)", "E)", "F)", "G)", "H)", "I)", "J)"}
}

func (h *TestsHandler) CopyTest(responseWriter http.ResponseWriter, request *http.Request) {
	selectedTestPtr, code, err := h.getTest(responseWriter, request)
	if err != nil {
		http.Error(responseWriter, err.Error(), code)
		return
	}

	// Make a copy so the original is not mutated
	copiedTest := *selectedTestPtr
	copiedTest.ID = 0

	problems := h.getTestProblems(responseWriter, request)
	if problems == nil {
		return
	}
	problemsMap := make(map[int]*models.Problem)
	for _, p := range *problems {
		problemsMap[p.ID] = p
	}

	data := dto.TestData{
		TestPtr:  &copiedTest,
		Problems: problemsMap,
	}
	data.JeeAdvancedExamID = h.resolveJeeAdvancedExamID()

	views.ExecuteTemplates(responseWriter, data, template.FuncMap{
		"split":                    strings.Split,
		"slice":                    utils.Slice,
		"seq":                      utils.Seq,
		"getName":                  getTestName,
		"add":                      utils.Add,
		"joinInt16":                utils.JoinInt16,
		"dict":                     utils.Dict,
		"getSectionName":           views.GetSectionName,
		"sectionSubtypeForProblem": views.SectionSubtypeForProblem,
		"examIdFromTest":           views.ExamIDFromTest,
		"toJson":                   utils.ToJson,
		"getParentId":              getParentSubjectId,
		"currentYear":              utils.GetCurrentYearLast2Digits,
		"defaultInstructionsMap":   defaultInstructionsMap,
		"currentInstructionsMap":   currentInstructionsMap,
	}, baseTemplate, addTestTemplate, problemTypeOptionsTemplate, testTypeOptionsTemplate, testChipEditorTemplate,
		addTestDestSubjectRowTemplate, addTestDestSubtypeRowTemplate, addTestDestProblemRowTemplate, chipBoxCellTemplate,
		testInstructionsModalTemplate, editorTemplate)
}

func (h *TestsHandler) ValidateTest(responseWriter http.ResponseWriter, request *http.Request) {
	data, err := h.buildTestData(request)
	if err != nil {
		http.Error(responseWriter, err.Error(), http.StatusBadRequest)
		return
	}

	responseWriter.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(responseWriter).Encode(data); err != nil {
		http.Error(responseWriter, err.Error(), http.StatusInternalServerError)
	}
}

func getProblemChapterName(p models.Problem, lang string) string {
	return p.GetChapterNameByLang(lang)
}

const chapterTestSubtype = "chapter_test"

// chapterLinkMisfits returns the pairs a chapter does not allow: the chapter belongs to one grade and to
// some curriculums, and its Tests tab lists tests by exactly those, so a test outside them would vanish from it.
func chapterLinkMisfits(chapter *models.Chapter, pairs []models.CurriculumGrade) []models.CurriculumGrade {
	linked := make(map[int16]bool, len(chapter.Curriculums))
	for _, chapterCurriculum := range chapter.Curriculums {
		linked[chapterCurriculum.CurriculumID] = true
	}

	var misfits []models.CurriculumGrade
	for _, pair := range pairs {
		if !linked[pair.CurriculumID] || pair.GradeID != chapter.GradeID {
			misfits = append(misfits, pair)
		}
	}
	return misfits
}

// chapterLinkMessage explains why the pairs don't fit the chapter, or returns "" when they do.
func (h *TestsHandler) chapterLinkMessage(chapterID int16, pairs []models.CurriculumGrade) (string, error) {
	chapterPtr, _, err := handlerutils.GetChapterByID(strconv.Itoa(int(chapterID)), h.chaptersService)
	if err != nil {
		return "", err
	}
	misfits := chapterLinkMisfits(chapterPtr, pairs)
	if len(misfits) == 0 {
		return "", nil
	}

	curriculums, err := h.curriculumsService.GetList(getCurriculumsEndPoint, curriculumsKey, false, false)
	if err != nil {
		return "", err
	}
	grades, err := h.gradesService.GetList(getGradesEndPoint, gradesKey, false, false)
	if err != nil {
		return "", err
	}
	curriculumName := func(id int16) string {
		for _, curriculum := range *curriculums {
			if curriculum.ID == id {
				return curriculum.Name
			}
		}
		return strconv.Itoa(int(id))
	}
	gradeNumber := func(id int8) string {
		for _, grade := range *grades {
			if grade.ID == id {
				return strconv.Itoa(int(grade.Number))
			}
		}
		return strconv.Itoa(int(id))
	}

	var allowed, notAllowed []string
	for _, chapterCurriculum := range chapterPtr.Curriculums {
		allowed = append(allowed, curriculumName(chapterCurriculum.CurriculumID))
	}
	for _, misfit := range misfits {
		notAllowed = append(notAllowed, fmt.Sprintf("%s - Grade %s", curriculumName(misfit.CurriculumID), gradeNumber(misfit.GradeID)))
	}
	return fmt.Sprintf("This chapter test belongs to chapter %s, which is linked to %s for Grade %s. Not allowed: %s.",
		chapterPtr.Code, strings.Join(allowed, ", "), gradeNumber(chapterPtr.GradeID), strings.Join(notAllowed, "; ")), nil
}

// CheckChapterLink tells the Test Configuration dialog whether its curriculum-grade choice fits the chapter of a
// chapter test. It answers 200 when it fits (or nothing is restricted) and 422 with the reason when it does not.
func (h *TestsHandler) CheckChapterLink(responseWriter http.ResponseWriter, request *http.Request) {
	if err := request.ParseForm(); err != nil {
		http.Error(responseWriter, "Invalid form", http.StatusBadRequest)
		return
	}
	chapterID, _ := utils.StringToIntType[int16](request.FormValue(QueryParamChapterID))
	if request.FormValue("modal-testType") != chapterTestSubtype || chapterID == 0 {
		return
	}

	curriculumIDs, gradeIDs := request.Form["curriculum[]"], request.Form["grade[]"]
	var pairs []models.CurriculumGrade
	for i := 0; i < len(curriculumIDs) && i < len(gradeIDs); i++ {
		curriculumID, _ := utils.StringToIntType[int16](curriculumIDs[i])
		gradeID, _ := utils.StringToIntType[int8](gradeIDs[i])
		pairs = append(pairs, models.CurriculumGrade{CurriculumID: curriculumID, GradeID: gradeID})
	}

	message, err := h.chapterLinkMessage(chapterID, pairs)
	if err != nil {
		http.Error(responseWriter, fmt.Sprintf("Error checking the chapter: %v", err), http.StatusInternalServerError)
		return
	}
	if message != "" {
		http.Error(responseWriter, message, http.StatusUnprocessableEntity)
	}
}

// updateChapterLinkMessage checks an update of a chapter test against its chapter, or returns "" when nothing
// needs checking. It looks at the pairs only when they are sent, or when the test is becoming a chapter test.
func (h *TestsHandler) updateChapterLinkMessage(testIDStr string, testID int, incoming *models.Test) (string, error) {
	if incoming.Subtype != chapterTestSubtype || incoming.TypeParams.ChapterID == nil {
		return "", nil
	}

	pairs := incoming.CurriculumGrades
	if len(pairs) == 0 {
		existing, err := h.testsService.GetObject(testIDStr,
			func(test *models.Test) bool { return test.ID == testID }, testsKey, resourcesEndPoint, false)
		if err != nil {
			return "", err
		}
		if existing.Subtype == chapterTestSubtype {
			return "", nil
		}
		pairs = existing.CurriculumGrades
	}
	return h.chapterLinkMessage(*incoming.TypeParams.ChapterID, pairs)
}
