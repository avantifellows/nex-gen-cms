package models

import (
	"fmt"
	"math"
)

// marksCents converts a marks value to hundredths. ok is false if the value is not finite,
// is negative, or has more than 2 decimal places (neg_marks are stored as positive deductions).
func marksCents(marks float64) (cents int64, ok bool) {
	if math.IsNaN(marks) || math.IsInf(marks, 0) || marks < 0 {
		return 0, false
	}
	scaled := marks * 100
	rounded := math.Round(scaled)
	// 1.1*100 = 110.00000000000001, so allow float noise but nothing like 1.255 (125.5).
	if math.Abs(scaled-rounded) > 1e-6 {
		return 0, false
	}
	return int64(rounded), true
}

func validateMarksList(where, field string, list []float64) error {
	for _, marks := range list {
		if _, ok := marksCents(marks); !ok {
			return fmt.Errorf("%s: invalid %s %v: must be a non-negative number with at most 2 decimal places", where, field, marks)
		}
	}
	return nil
}

func validateMarkingScheme(where string, pos, neg []float64) error {
	if err := validateMarksList(where, "pos_marks", pos); err != nil {
		return err
	}
	return validateMarksList(where, "neg_marks", neg)
}

// maxPosCents returns the highest +ve mark of a problem in hundredths, 0 if it has none.
func (p ResProblem) maxPosCents() int64 {
	var highest int64
	for _, marks := range p.PosMarks {
		if cents, _ := marksCents(marks); cents > highest {
			highest = cents
		}
	}
	return highest
}

// ValidateMarks checks every +ve/-ve mark in the section and its problems, and that the section
// total (sum of each problem's highest +ve mark; problems in a section can have different marks)
// is a whole number: totals are integers, so a fractional total is rejected rather than rounded.
func (s ResSection) ValidateMarks(where string) error {
	where = fmt.Sprintf("%s section %q", where, s.Name)
	if err := validateMarkingScheme(where, s.PosMarks, s.NegMarks); err != nil {
		return err
	}

	totalCents, err := validateProblemsMarks(where, s.Compulsory.Problems)
	if err != nil {
		return err
	}
	if s.Optional != nil {
		optionalCents, err := validateProblemsMarks(where, s.Optional.Problems)
		if err != nil {
			return err
		}
		totalCents += optionalCents
	}
	if totalCents%100 != 0 {
		return fmt.Errorf("%s: total marks %.2f is not a whole number", where, float64(totalCents)/100)
	}
	return nil
}

// validateProblemsMarks validates each problem's marks and returns the sum of their highest +ve
// marks in hundredths.
func validateProblemsMarks(where string, problems []ResProblem) (int64, error) {
	var totalCents int64
	for _, problem := range problems {
		problemWhere := fmt.Sprintf("%s problem %d", where, problem.ID)
		if err := validateMarkingScheme(problemWhere, problem.PosMarks, problem.NegMarks); err != nil {
			return 0, err
		}
		totalCents += problem.maxPosCents()
	}
	return totalCents, nil
}

// ValidateMarks validates the subject's marking scheme and all its sections (see ResSection.ValidateMarks).
// The subject total is the sum of whole-number section totals, so it is a whole number too.
func (s ResSubject) ValidateMarks() error {
	where := fmt.Sprintf("subject %d", s.SubjectID)
	if err := validateMarkingScheme(where, s.PosMarks, s.NegMarks); err != nil {
		return err
	}
	for _, section := range s.Sections {
		if err := section.ValidateMarks(where); err != nil {
			return err
		}
	}
	return nil
}

// ValidateMarks validates the test-level marking scheme and every subject under it.
func (p ResTypeParams) ValidateMarks() error {
	if err := validateMarkingScheme("test", p.PosMarks, p.NegMarks); err != nil {
		return err
	}
	for _, subject := range p.Subjects {
		if err := subject.ValidateMarks(); err != nil {
			return err
		}
	}
	return nil
}
