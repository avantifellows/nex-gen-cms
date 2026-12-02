package models

import "testing"

func TestMarksCents(t *testing.T) {
	valid := map[float64]int64{0: 0, 1: 100, 1.5: 150, 1.25: 125, 1.1: 110, 0.07: 7, 2.67: 267}
	for in, want := range valid {
		if got, ok := marksCents(in); !ok || got != want {
			t.Errorf("marksCents(%v) = %d, %v; want %d, true", in, got, ok, want)
		}
	}
	for _, in := range []float64{1.255, 0.001, -1, -0.5} {
		if _, ok := marksCents(in); ok {
			t.Errorf("marksCents(%v) accepted, want rejected", in)
		}
	}
}

func problems(pos ...[]float64) []ResProblem {
	out := make([]ResProblem, len(pos))
	for i, p := range pos {
		out[i] = ResProblem{ID: i + 1, PosMarks: p, NegMarks: []float64{0.25}}
	}
	return out
}

func subjectWith(compulsory []ResProblem, optional *ResOptional) ResSubject {
	return ResSubject{SubjectID: 1, Sections: []ResSection{{
		Name: "Section A", Compulsory: ResCompulsory{Problems: compulsory}, Optional: optional,
	}}}
}

func TestValidateMarks(t *testing.T) {
	cases := []struct {
		name    string
		subject ResSubject
		wantErr bool
	}{
		{"integers", subjectWith(problems([]float64{4}, []float64{4}), nil), false},
		{"fractions summing to whole number", subjectWith(problems([]float64{1.5}, []float64{2.5}), nil), false},
		{"1.25 x 4 = 5", subjectWith(problems([]float64{1.25}, []float64{1.25}, []float64{1.25}, []float64{1.25}), nil), false},
		{"max of several pos marks is used", subjectWith(problems([]float64{0.5, 2}, []float64{1, 3}), nil), false},
		{"fractional total rejected", subjectWith(problems([]float64{1.25}, []float64{1.25}), nil), true},
		{"fractional total across optional problems", subjectWith(problems([]float64{1}), &ResOptional{Problems: problems([]float64{0.5})}), true},
		{"3 decimals rejected", subjectWith(problems([]float64{1.255}, []float64{0.745}), nil), true},
		{"negative pos mark rejected", subjectWith(problems([]float64{-1}), nil), true},
		{"problem without marks", subjectWith(problems(nil), nil), false},
	}
	for _, c := range cases {
		err := c.subject.ValidateMarks()
		if (err != nil) != c.wantErr {
			t.Errorf("%s: err = %v, wantErr %v", c.name, err, c.wantErr)
		}
	}
}

func TestValidateMarksNegAndSchemeLevels(t *testing.T) {
	bad := ResProblem{ID: 9, PosMarks: []float64{4}, NegMarks: []float64{0.333}}
	if err := subjectWith([]ResProblem{bad}, nil).ValidateMarks(); err == nil {
		t.Error("3-decimal neg_marks accepted")
	}

	tp := ResTypeParams{PosMarks: []float64{1.25}, NegMarks: []float64{-1}}
	if err := tp.ValidateMarks(); err == nil {
		t.Error("negative test-level neg_marks accepted")
	}
	tp.NegMarks = []float64{0.33}
	if err := tp.ValidateMarks(); err != nil {
		t.Errorf("valid fractional test-level scheme rejected: %v", err)
	}

	sub := ResSubject{SubjectID: 2, NegMarks: []float64{1.005}}
	if err := (ResTypeParams{Subjects: []ResSubject{sub}}).ValidateMarks(); err == nil {
		t.Error("3-decimal subject-level neg_marks accepted")
	}
}
