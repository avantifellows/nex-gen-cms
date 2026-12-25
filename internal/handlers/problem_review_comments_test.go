package handlers

import (
	"os"
	"strings"
	"testing"

	"github.com/avantifellows/nex-gen-cms/internal/dto"
	"github.com/avantifellows/nex-gen-cms/internal/models"
)

func TestEditScreenHasReviewCommentsFilledIn(t *testing.T) {
	problem := &models.Problem{
		ID: 7, Subtype: "mcq_single_answer", ChapterID: 9,
		TypeParams:   models.ProbTypeParams{ReviewComments: `Option B is <wrong> & "unclear"`},
		LangVersions: []models.LangVersion{{LangCode: "en"}},
	}

	edit := renderAddProblem(t, dto.ProblemData{ProblemPtr: problem})

	if !strings.Contains(edit, `id="review-comments"`) || !strings.Contains(edit, "Review Comments") {
		t.Fatalf("the edit screen has no Review Comments box")
	}
	// shown as text, never as markup
	if !strings.Contains(edit, "Option B is &lt;wrong&gt; &amp; &#34;unclear&#34;</textarea>") {
		t.Errorf("the comment should be in the box, escaped")
	}
	if !strings.Contains(edit, "...reviewCommentsParam()") {
		t.Errorf("the save should send the comment with the problem's type_params")
	}
	// the tag follows the box in the page: added with a comment, taken off when it is emptied
	for _, want := range []string{
		"window.setTagForSection(mainTagsRoot, reviewTag, !!reviewCommentsBox && reviewCommentsBox.value.trim() !== '')",
		"window.setTagLockForSection(mainTagsRoot, reviewTag, true)",
		"followComment();",
		"reviewCommentsBox.addEventListener('input'",
	} {
		if !strings.Contains(edit, want) {
			t.Errorf("the edit screen lacks %q", want)
		}
	}
}

// The tags box lets another part of the page put a tag on or take it off, which is what the comment box does.
func TestTagsBoxCanBeChangedFromOutside(t *testing.T) {
	content, err := os.ReadFile("../../web/html/input_tags.html")
	if err != nil {
		t.Fatalf("read input_tags.html: %v", err)
	}
	for _, want := range []string{"state.setTag = function (tag, present)", "state.setLocked = function (tag, locked)", "!state.locked.has(t)) {",
		"window.setTagLockForSection = function (root, tag, locked)", "state.tags = [...state.tags.filter(tag => state.locked.has(tag)), ...state.tags.filter(tag => !state.locked.has(tag))];", "if (!state.locked.has(state.tags[state.tags.length - 1]))", "window.setTagForSection = function (root, tag, present)"} {
		if !strings.Contains(string(content), want) {
			t.Errorf("input_tags.html lacks %q", want)
		}
	}
}

// A tag is typed by people, so its name must reach a chip as text. Put into innerHTML, a tag named
// "<img src=x onerror=...>" would run for everyone who opens a problem that carries it.
func TestTagChipsShowTheTagNameAsText(t *testing.T) {
	content, err := os.ReadFile("../../web/html/input_tags.html")
	if err != nil {
		t.Fatalf("read input_tags.html: %v", err)
	}
	script := string(content)
	if strings.Contains(script, "${tag}") {
		t.Errorf("input_tags.html puts a tag name into markup")
	}
	if strings.Contains(script, "chip.innerHTML") {
		t.Errorf("a chip must not be built from markup")
	}
	for _, want := range []string{"chip.textContent = tag;", "document.createElement('button')", "chip.appendChild(removeButton);"} {
		if !strings.Contains(script, want) {
			t.Errorf("input_tags.html lacks %q", want)
		}
	}
}

func TestAddAndCopyScreensHaveNoReviewCommentsBox(t *testing.T) {
	problem := &models.Problem{
		ID: 7, Subtype: "mcq_single_answer", ChapterID: 9,
		TypeParams:   models.ProbTypeParams{ReviewComments: "old comment"},
		LangVersions: []models.LangVersion{{LangCode: "en"}},
	}

	add := renderAddProblem(t, dto.ProblemData{ChapterPtr: &models.Chapter{ID: 9}})
	cp := renderAddProblem(t, dto.ProblemData{
		HomeData: dto.HomeData{CurriculumID: 1, GradeID: 10, SubjectID: 2}, ProblemPtr: problem, ChapterPtr: &models.Chapter{ID: 9},
	})

	for name, html := range map[string]string{"add": add, "copy": cp} {
		if strings.Contains(html, `id="review-comments"`) || strings.Contains(html, `for="review-comments"`) {
			t.Errorf("%s screen should not show review comments", name)
		}
	}
	// a copy is a new problem, and its save sends a comment only when the box is there, so none is carried over

	// with no comment box the tag is still locked, so nobody types it in, and it is taken off a copied problem
	for name, html := range map[string]string{"add": add, "copy": cp} {
		for _, want := range []string{"window.setTagLockForSection(mainTagsRoot, reviewTag, true)", "followComment();"} {
			if !strings.Contains(html, want) {
				t.Errorf("%s screen lacks %q", name, want)
			}
		}
	}
}
