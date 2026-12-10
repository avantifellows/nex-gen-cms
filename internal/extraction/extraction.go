// Package extraction turns a PDF of problems into problems ready to save, by asking Claude to read it.
package extraction

import (
	"context"
	"errors"

	"github.com/avantifellows/nex-gen-cms/internal/models"
)

// The problem types a PDF can be turned into. Comprehension is left out: its passage and sub-problems are
// saved together as one unit by the editor, so each problem of a passage is read as a problem of its own,
// with the passage repeated in its question.
const (
	SubtypeMCQSingleAnswer   = "mcq_single_answer"
	SubtypeMCQMultipleAnswer = "mcq_multiple_answer"
	SubtypeIntegerType       = "integer_type"
	SubtypeNumericalAnswer   = "numerical_answer"
	SubtypeMatrixMatch       = "matrix_match"
)

var subtypes = []string{
	SubtypeMCQSingleAnswer,
	SubtypeMCQMultipleAnswer,
	SubtypeIntegerType,
	SubtypeNumericalAnswer,
	SubtypeMatrixMatch,
}

var difficulties = []string{"easy", "medium", "hard"}

// maxOptions is how many options the editor offers (labels A to J).
const maxOptions = 10

// Option is a topic or a skill that a problem can be tagged with.
type Option struct {
	ID   int16
	Name string
}

// Taxonomy is what Claude may tag problems with: the topics of the chapter and the skills. Claude can only pick
// from these, and anything else it returns is dropped.
type Taxonomy struct {
	Topics []Option
	Skills []Option
}

// Extracted is one problem read from the PDF. Problem is in the form the editor saves it (English text in
// LangVersions[0]), and the rest are hints for the people checking the upload. The HTML in Problem is built from
// plain text by this package, so it never carries markup that Claude (or text in the PDF) put there.
type Extracted struct {
	Problem models.Problem

	// Preview is the start of the question as plain text, for the result table.
	Preview string
	// HasFigure is true when the problem depends on a diagram or image that the text cannot carry.
	HasFigure bool
	// AnswerSolved is true when the PDF held no answer and Claude worked it out.
	AnswerSolved bool
}

// Rejected is a problem Claude read that cannot be saved as it is, so that the people checking the upload
// can see that something was left out and why.
type Rejected struct {
	Number  int // its place in the PDF, from 1
	Reason  string
	Preview string
}

// Result is everything read from one PDF.
type Result struct {
	Problems []Extracted
	Rejected []Rejected
}

// Extractor reads the problems of a PDF.
type Extractor interface {
	Extract(ctx context.Context, pdf []byte, taxonomy Taxonomy) (*Result, error)
}

var (
	// ErrRefused means Claude declined to read the document.
	ErrRefused = errors.New("the PDF could not be read")
	// ErrTooLong means the PDF holds more problems than one reading can return.
	ErrTooLong = errors.New("the PDF has too many problems to read at once")
)
