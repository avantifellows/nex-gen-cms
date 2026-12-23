// Package extraction turns a PDF of problems into problems ready to save, by asking a model to read it.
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

// Taxonomy is what the model may tag problems with: the topics of the chapter and the skills. the model can only pick
// from these, and anything else it returns is dropped.
type Taxonomy struct {
	Topics []Option
	Skills []Option
}

// Extracted is one problem read from the PDF. Problem is in the form the editor saves it (English text in
// LangVersions[0]), and the rest are hints for the people checking the upload. The HTML in Problem is built from
// plain text by this package, so it never carries markup that the model (or text in the PDF) put there.
type Extracted struct {
	Problem models.Problem

	// Pages is where it was read, such as "3-4", set when the PDF is read in chunks.
	Pages string

	// HasFigure is true when the problem depends on a diagram or image that the text cannot carry.
	HasFigure bool
	// AnswerSolved is true when the PDF held no answer and the model worked it out.
	AnswerSolved bool

	// Number is the number printed before the problem in the PDF, 0 when it has none. It is how an entry of an
	// answer key is matched to its problem.
	Number int
	// Pending is true while the problem has no answer yet: the PDF has none printed with it, and neither the
	// answer key nor the model has been asked. A Result from an extractor can hold pending problems, but the
	// ones a job returns never do.
	Pending bool

	raw problemOutput // what the model wrote, kept to build the problem again once its answer is known
}

// Rejected is a problem the model read that cannot be saved as it is, so that the people checking the upload
// can see that something was left out and why.
type Rejected struct {
	Number  int    // as printed in the PDF, or its place among the problems read from the pages when it has none
	Pages   string // the pages it was read from, set when the PDF is read in chunks
	Reason  string
	Preview string
}

// KeyEntry is the answer to one numbered question, read from an answer key or a solutions section.
type KeyEntry struct {
	Number   int
	Answers  []string // as the key gives them: option labels such as "4" or "B", or a value
	Solution string
}

// Result is everything read from one PDF.
type Result struct {
	Problems []Extracted
	Rejected []Rejected
	// Key is the entries of the answer key found on the pages read, in the order they appear.
	Key []KeyEntry
}

// Question is a problem whose answer the PDF does not give, as the model is asked to work it out.
type Question struct {
	Subtype string
	Text    string
	Options []string
	// Figures are the pictures that the text refers to as [[figure N]], so that the model sees them.
	Figures []Figure
}

// Worked is the model's own answer to a Question. Answers is empty when it could not give one.
type Worked struct {
	Answers  []string
	Solution string
}

// Scope tells the extractor which part of a longer document it has been given. The zero value means that the PDF
// is the whole document.
type Scope struct {
	FirstPage int // of the pages the extractor is responsible for, in the whole document
	OwnPages  int // how many pages that is
	// Lookahead is true when one more page follows them, only so that a problem that begins on the last own page
	// can be finished.
	Lookahead bool
	// Figures are the figures found on the pages of the chunk, so that the model can say where each belongs.
	Figures []Figure
}

// Extractor reads the problems of a PDF, or of a few pages of one, and works out the answers that the PDF does
// not give.
type Extractor interface {
	Extract(ctx context.Context, pdf []byte, taxonomy Taxonomy, scope Scope) (*Result, error)
	// Solve answers the questions, one Worked for each in the same order.
	Solve(ctx context.Context, questions []Question) ([]Worked, error)
}

var (
	// ErrRefused means the model declined to read the document.
	ErrRefused = errors.New("the PDF could not be read")
	// ErrTooLong means the PDF holds more problems than one reading can return.
	ErrTooLong = errors.New("the PDF has too many problems to read at once")
)
