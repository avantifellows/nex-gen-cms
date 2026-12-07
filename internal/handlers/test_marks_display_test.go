package handlers

import (
	"bytes"
	"html/template"
	"regexp"
	"testing"
)

var chipRe = regexp.MustCompile(`<span class="chip">([^<]*)</span>`)

func chipValues(t *testing.T, html string) []string {
	t.Helper()
	matches := chipRe.FindAllStringSubmatch(html, -1)
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, m[1])
	}
	return out
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Marks render as chips. Whole numbers must stay "4" (not "4.0" or "4.00") so existing tests look
// unchanged, and fractions must show exactly as stored, without trailing zeros or float noise.
func TestChipBoxCellsRendersFractionalMarks(t *testing.T) {
	tmpl := template.Must(template.New("chip_box_cells").Funcs(template.FuncMap{}).
		ParseFiles("../../web/html/chip_box_cells.html"))

	data := map[string]any{
		"PosMarks":      []float64{4, 1.5, 0.25, 2.67, 1.1},
		"NegMarks":      []float64{1, 0.33},
		"ReadOnlyMarks": false,
	}
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "chip_box_cells", data); err != nil {
		t.Fatal(err)
	}

	pos := regexp.MustCompile(`(?s)id="chip-editor-pos".*?</div>`).FindString(buf.String())
	neg := regexp.MustCompile(`(?s)id="chip-editor-neg".*?</div>`).FindString(buf.String())

	if got, want := chipValues(t, pos), []string{"4", "1.5", "0.25", "2.67", "1.1"}; !sameStrings(got, want) {
		t.Errorf("pos chips = %v, want %v", got, want)
	}
	if got, want := chipValues(t, neg), []string{"1", "0.33"}; !sameStrings(got, want) {
		t.Errorf("neg chips = %v, want %v", got, want)
	}
}

func TestTestChipEditorRendersFractionalMarks(t *testing.T) {
	tmpl := template.Must(template.New("test_chip_editor").Funcs(template.FuncMap{}).
		ParseFiles("../../web/html/test_chip_editor.html"))

	data := map[string]any{
		"Label": "Award", "Id": "chip-editor-pos", "Readonly": true,
		"Marks": []float64{4, 1.25, 0.5},
	}
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "test_chip_editor", data); err != nil {
		t.Fatal(err)
	}
	if got, want := chipValues(t, buf.String()), []string{"4", "1.25", "0.5"}; !sameStrings(got, want) {
		t.Errorf("chips = %v, want %v", got, want)
	}
}
