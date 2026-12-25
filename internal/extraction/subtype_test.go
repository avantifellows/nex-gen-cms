package extraction

import (
	"slices"
	"testing"
)

func TestSubtypesLikeAreTheOnesThatKeepTheAnswer(t *testing.T) {
	for subtype, want := range map[string][]string{
		SubtypeMCQSingleAnswer: {SubtypeMCQSingleAnswer, SubtypeMCQMultipleAnswer, SubtypeMatrixMatch},
		SubtypeMatrixMatch:     {SubtypeMCQSingleAnswer, SubtypeMCQMultipleAnswer, SubtypeMatrixMatch},
		SubtypeIntegerType:     {SubtypeIntegerType, SubtypeNumericalAnswer},
		SubtypeNumericalAnswer: {SubtypeIntegerType, SubtypeNumericalAnswer},
		"comprehension":        {"comprehension"},
	} {
		if got := SubtypesLike(subtype); !slices.Equal(got, want) {
			t.Errorf("SubtypesLike(%q) = %v, want %v", subtype, got, want)
		}
	}
}

func TestWithSubtype(t *testing.T) {
	problem := func(subtype string, answers ...string) Extracted {
		e := problemOn("<p>Question</p>")
		e.Problem.Subtype = subtype
		e.Problem.LangVersions[0].MetaData.Answers = answers
		return e
	}
	for name, test := range map[string]struct {
		from   Extracted
		to     string
		reason bool
	}{
		"single to multiple keeps the answer":       {problem(SubtypeMCQSingleAnswer, "2"), SubtypeMCQMultipleAnswer, false},
		"multiple with one answer to matrix match":  {problem(SubtypeMCQMultipleAnswer, "3"), SubtypeMatrixMatch, false},
		"multiple with two answers to matrix match": {problem(SubtypeMCQMultipleAnswer, "1", "3"), SubtypeMatrixMatch, true},
		"multiple with two answers to single":       {problem(SubtypeMCQMultipleAnswer, "1", "3"), SubtypeMCQSingleAnswer, true},
		"multiple with one answer to single":        {problem(SubtypeMCQMultipleAnswer, "4"), SubtypeMCQSingleAnswer, false},
		"integer to numerical":                      {problem(SubtypeIntegerType, "5"), SubtypeNumericalAnswer, false},
		"numerical whole number to integer":         {problem(SubtypeNumericalAnswer, "12"), SubtypeIntegerType, false},
		"numerical with decimals to integer":        {problem(SubtypeNumericalAnswer, "1.5"), SubtypeIntegerType, true},
		"numerical range to integer":                {problem(SubtypeNumericalAnswer, "1", "2"), SubtypeIntegerType, true},
		"a problem with no answer yet to integer":   {problem(SubtypeNumericalAnswer), SubtypeIntegerType, false},
		"choice to value is another kind of answer": {problem(SubtypeMCQSingleAnswer, "2"), SubtypeIntegerType, true},
		"value to choice is another kind of answer": {problem(SubtypeIntegerType, "2"), SubtypeMCQSingleAnswer, true},
		"to a type that does not exist":             {problem(SubtypeIntegerType, "2"), "essay", true},
		"to itself":                                 {problem(SubtypeIntegerType, "2"), SubtypeIntegerType, false},
	} {
		changed, reason := test.from.WithSubtype(test.to)
		if (reason != "") != test.reason {
			t.Errorf("%s: reason = %q", name, reason)
			continue
		}
		if reason == "" && changed.Problem.Subtype != test.to {
			t.Errorf("%s: subtype = %q", name, changed.Problem.Subtype)
		}
	}

	// the problem it was made from is left as it was
	original := problem(SubtypeMCQSingleAnswer, "2")
	if _, reason := original.WithSubtype(SubtypeMCQMultipleAnswer); reason != "" || original.Problem.Subtype != SubtypeMCQSingleAnswer {
		t.Errorf("the original was changed: %q", original.Problem.Subtype)
	}
}

func TestRejectedProblemIsNumberedAsPrintedInThePDF(t *testing.T) {
	out := output{Problems: []problemOutput{
		{Number: "Q41.", Question: "", Subtype: SubtypeIntegerType, Difficulty: "easy"},
		{Number: "", Question: "", Subtype: SubtypeIntegerType, Difficulty: "easy"},
	}}

	rejected := buildResult(out, testTaxonomy).Rejected

	if len(rejected) != 2 || rejected[0].Number != 41 || rejected[1].Number != 2 {
		t.Errorf("rejected = %+v, want the printed number 41, then the place 2 for a problem with none", rejected)
	}
}
