package extraction

import (
	"fmt"
	"slices"
	"strings"
)

// The types that store an answer in the same form: option numbers for the first family, a value for the second. A
// problem read as one type can be changed to another of its family and keep its answer; changing it across families
// would need an answer of another form, which the PDF does not give.
var subtypeFamilies = [][]string{
	{SubtypeMCQSingleAnswer, SubtypeMCQMultipleAnswer, SubtypeMatrixMatch},
	{SubtypeIntegerType, SubtypeNumericalAnswer},
}

// SubtypesLike lists the types a problem of this type can be changed to, itself first, in the order of the editor.
func SubtypesLike(subtype string) []string {
	for _, family := range subtypeFamilies {
		if slices.Contains(family, subtype) {
			return family
		}
	}
	return []string{subtype}
}

// WithSubtype is the problem read as another type of the same family. The answer it has must fit the new type, as
// it would for a problem that was read as that type, and if it does not the reason is returned instead.
func (e Extracted) WithSubtype(subtype string) (*Extracted, string) {
	if subtype == e.Problem.Subtype {
		return &e, ""
	}
	if !slices.Contains(SubtypesLike(e.Problem.Subtype), subtype) {
		return nil, fmt.Sprintf("A problem read as %q cannot be changed to %q: the answer would not fit.", e.Problem.Subtype, subtype)
	}

	var answers []string
	if len(e.Problem.LangVersions) > 0 {
		answers = e.Problem.LangVersions[0].MetaData.Answers
	}
	switch {
	case (subtype == SubtypeMCQSingleAnswer || subtype == SubtypeMatrixMatch) && len(answers) > 1:
		return nil, "A single answer or matrix match problem must have exactly one answer."
	case subtype == SubtypeIntegerType && len(answers) > 0 &&
		(len(answers) != 1 || !integerPattern.MatchString(strings.TrimSpace(answers[0]))):
		return nil, "An integer problem needs exactly one whole number as its answer."
	}

	changed := e
	changed.Problem.Subtype = subtype
	changed.raw.Subtype = subtype
	return &changed, ""
}
