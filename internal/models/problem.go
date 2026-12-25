package models

import (
	"html/template"
	"slices"
	"time"

	"github.com/avantifellows/nex-gen-cms/internal/constants"
)

type Problem struct {
	ID               int               `json:"id,omitempty"`
	Code             string            `json:"code,omitempty"`
	Type             string            `json:"type"`
	Subtype          string            `json:"subtype"`
	Paragraph        *ProblemParagraph `json:"paragraph,omitempty"`
	TypeParams       ProbTypeParams    `json:"type_params"`
	MetaData         ProbMetaData      `json:"meta_data"`
	LangVersions     []LangVersion     `json:"lang_versions"`
	SkillIDs         []int16           `json:"skill_ids"`
	Skills           []Skill
	CurriculumID     int16             `json:"curriculum_id"`               // used with only get call
	CurriculumGrades []CurriculumGrade `json:"curriculum_grades,omitempty"` // used with only create/update call
	GradeID          int8              `json:"grade_id"`                    // used with only get call
	SubjectID        int8              `json:"subject_id"`
	Subject          Subject
	TopicIDs         []int16       `json:"topic_ids"` // optional; may include topics of other chapters
	ChapterID        int16         `json:"chapter_id"`
	ChapterName      []ChapterLang `json:"chapter_name"` // used with only get call
	Concepts         []Concept     `json:"concepts"`     // used with only get call
	DifficultyLevel  string        `json:"difficulty_level"`
	TagIDs           []int         `json:"tag_ids"`
	TagNames         []string
	StatusID         int8         `json:"cms_status_id"`
	Tests            []LinkedTest `json:"tests,omitempty"`       // only in the by-id get call
	InsertedAt       string       `json:"inserted_at,omitempty"` // creation time, as db-service sends it (read only)
}

type LinkedTest struct {
	TestID   int    `json:"test_id"`
	TestCode string `json:"test_code"`
}

type LangVersion struct {
	LangCode string       `json:"lang_code"`
	MetaData ProbMetaData `json:"meta_data"`
}

type ProbTypeParams struct {
	TestIds []int `json:"test_ids"`
	// ReviewComments is what a reviewer wrote on the edit screen about what is wrong with the problem.
	ReviewComments string `json:"review_comments,omitempty"`
}

type ProbMetaData struct {
	Question  template.HTML   `json:"text"`
	Options   []template.HTML `json:"options"`
	Answers   []string        `json:"answer"`
	Solutions []Solution      `json:"solutions"`
}

type Solution struct {
	Type  string        `json:"type"`
	Value template.HTML `json:"value"`
}

type ProblemParagraph struct {
	ID   int           `json:"id"`
	Body template.HTML `json:"body"`
}

// HasLinkedTestsInfo is true only when db-service sent a tests array (possibly empty).
func (p *Problem) HasLinkedTestsInfo() bool {
	return p.Tests != nil
}

// ResolvedCurriculumID returns the curriculum a problem belongs to, regardless of which shape
// carried it: CurriculumID is what a GET response sets, while CurriculumGrades is what a
// create/update request body sets (via the editor's curriculum_grades payload).
func (p *Problem) ResolvedCurriculumID() int16 {
	if p.CurriculumID != 0 {
		return p.CurriculumID
	}
	if len(p.CurriculumGrades) > 0 {
		return p.CurriculumGrades[0].CurriculumID
	}
	return 0
}

func (p *Problem) GetLangVersion(langCode string) *LangVersion {
	for i := range p.LangVersions {
		if p.LangVersions[i].LangCode == langCode {
			return &p.LangVersions[i]
		}
	}
	return nil
}

// NeedsVerification reports whether the problem carries the "needs verification" tag.
// TagNames must already be filled in by the handler.
func (p *Problem) NeedsVerification() bool {
	return slices.Contains(p.TagNames, constants.TagNeedsVerification)
}

// NeedsProductionIntervention reports whether the problem carries the "needs production intervention" tag, which the
// Review Comments box on the edit screen sets. TagNames must already be filled in by the handler.
func (p *Problem) NeedsProductionIntervention() bool {
	return slices.Contains(p.TagNames, constants.TagNeedsProductionIntervention)
}

func (p Problem) DisplayDifficulty() int8 {
	switch p.DifficultyLevel {
	case "hard":
		return 3
	case "medium":
		return 2
	default:
		return 1
	}
}

// istZone is where the CMS users are, so a problem's created day is the day on their calendar.
var istZone = time.FixedZone("IST", 5*60*60+30*60)

// naiveUTCLayout is how db-service sends inserted_at: a UTC time with no zone, e.g. 2026-10-28T09:30:00
const naiveUTCLayout = "2006-01-02T15:04:05"

// CreatedDate returns the IST day the problem was created as YYYY-MM-DD, or "" when InsertedAt is empty or unreadable.
// A zone-less InsertedAt is read as UTC.
func (p Problem) CreatedDate() string {
	t, err := time.Parse(time.RFC3339, p.InsertedAt)
	if err != nil {
		t, err = time.Parse(naiveUTCLayout, p.InsertedAt)
	}
	if err != nil {
		return ""
	}
	return t.In(istZone).Format(time.DateOnly)
}

func (p *Problem) GetChapterNameByLang(langCode string) string {
	for _, chapterLang := range p.ChapterName {
		if chapterLang.LangCode == langCode {
			return chapterLang.ChapterName
		}
	}
	return ""
}

// CopyTo returns a clone of p cleared for create in the destination chapter. Its topics are kept, because a
// problem's topics need not belong to its chapter.
func (p *Problem) CopyTo(chapter *Chapter, curriculumID int16, gradeID int8, subjectID int8) Problem {
	copied := *p
	copied.ID = 0
	copied.Code = ""
	copied.ChapterID = chapter.ID
	copied.TopicIDs = slices.Clone(p.TopicIDs)
	copied.CurriculumID = curriculumID
	copied.GradeID = gradeID
	copied.SubjectID = subjectID

	if copied.Paragraph != nil {
		paragraph := *copied.Paragraph
		paragraph.ID = 0
		copied.Paragraph = &paragraph
	}

	return copied
}
