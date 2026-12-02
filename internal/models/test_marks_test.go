package models

import (
	"encoding/json"
	"testing"
)

func TestTypeParamsFractionalMarksRoundTrip(t *testing.T) {
	in := `{"duration":"60","marks":12,"pos_marks":[1.25,4],"neg_marks":[0.5,1],
		"subjects":[{"subject_id":1,"marks":12,"pos_marks":[1.25],"neg_marks":[0.33],
		"sections":[{"type":"single_choice","name":"S","marks":12,"pos_marks":[1.25],"neg_marks":[0.5],
		"compulsory":{"problems":[{"id":7,"pos_marks":[1.25],"neg_marks":[0.25]}]}}]}]}`

	var tp ResTypeParams
	if err := json.Unmarshal([]byte(in), &tp); err != nil {
		t.Fatalf("unmarshal fractional marks: %v", err)
	}
	if tp.Marks != 12 || tp.PosMarks[0] != 1.25 || tp.NegMarks[0] != 0.5 {
		t.Errorf("test level marks wrong: %+v", tp)
	}
	sub := tp.Subjects[0]
	if sub.Marks != 12 || sub.NegMarks[0] != 0.33 {
		t.Errorf("subject level marks wrong: %+v", sub)
	}
	sec := sub.Sections[0]
	prob := sec.Compulsory.Problems[0]
	if sec.Marks != 12 || prob.PosMarks[0] != 1.25 || prob.NegMarks[0] != 0.25 {
		t.Errorf("section/problem marks wrong: %+v %+v", sec, prob)
	}

	out, err := json.Marshal(tp)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back ResTypeParams
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatalf("unmarshal round trip: %v", err)
	}
	if back.Subjects[0].Sections[0].Compulsory.Problems[0].PosMarks[0] != 1.25 {
		t.Errorf("round trip lost fraction: %s", out)
	}
}

func TestIntegerMarksStillSerializeWithoutDecimals(t *testing.T) {
	out, err := json.Marshal(ResProblem{ID: 1, PosMarks: []float64{4}, NegMarks: []float64{1}})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"id":1,"pos_marks":[4],"neg_marks":[1],"difficulty_level":""}`
	if string(out) != want {
		t.Errorf("got %s, want %s", out, want)
	}
}

func TestRecalculateTotalMarksFromSubjects(t *testing.T) {
	test := Test{TypeParams: ResTypeParams{Subjects: []ResSubject{{Marks: 100}, {Marks: 80}, {Marks: 60}}}}
	test.RecalculateTotalMarksFromSubjects()
	if test.TypeParams.Marks != 240 {
		t.Errorf("total = %v, want 240", test.TypeParams.Marks)
	}
}
