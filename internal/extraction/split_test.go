package extraction

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/pdfcpu/pdfcpu/pkg/api"
)

// makePDF builds a PDF of empty pages. Page n is 100+n points wide, so that a test can tell which pages a
// piece of it holds.
func makePDF(pages int) []byte {
	var out bytes.Buffer
	offsets := make([]int, pages+3)
	object := func(number int, body string) {
		offsets[number] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", number, body)
	}

	out.WriteString("%PDF-1.4\n")
	object(1, "<< /Type /Catalog /Pages 2 0 R >>")
	kids := ""
	for page := 1; page <= pages; page++ {
		kids += fmt.Sprintf("%d 0 R ", page+2)
	}
	object(2, fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", kids, pages))
	for page := 1; page <= pages; page++ {
		object(page+2, fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %d 200] >>", 100+page))
	}

	xref := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", pages+3)
	for _, offset := range offsets[1:] {
		fmt.Fprintf(&out, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", pages+3, xref)
	return out.Bytes()
}

// pagesOf says which pages of a made PDF a chunk holds, by their widths.
func pagesOf(t *testing.T, pdf []byte) []int {
	t.Helper()
	dims, err := api.PageDims(bytes.NewReader(pdf), pdfConfig())
	if err != nil {
		t.Fatalf("read the pages: %v", err)
	}
	pages := make([]int, 0, len(dims))
	for _, dim := range dims {
		pages = append(pages, int(dim.Width)-100)
	}
	return pages
}

func TestSplitPDFCutsChunksWithOnePageOfLookahead(t *testing.T) {
	chunks, total, err := SplitPDF(makePDF(7), 2, 80)

	if err != nil || total != 7 {
		t.Fatalf("split: total=%d, err=%v", total, err)
	}
	want := []struct {
		first, last int
		lookahead   bool
		pages       []int
	}{
		{1, 2, true, []int{1, 2, 3}},
		{3, 4, true, []int{3, 4, 5}},
		{5, 6, true, []int{5, 6, 7}},
		{7, 7, false, []int{7}}, // the last chunk has nothing to look ahead to
	}
	if len(chunks) != len(want) {
		t.Fatalf("got %d chunks, want %d", len(chunks), len(want))
	}
	for i, expected := range want {
		chunk := chunks[i]
		if chunk.Index != i || chunk.FirstPage != expected.first || chunk.LastPage != expected.last || chunk.Lookahead != expected.lookahead {
			t.Errorf("chunk %d = %+v, want pages %d-%d lookahead %v", i, chunk, expected.first, expected.last, expected.lookahead)
		}
		if got := pagesOf(t, chunk.PDF); !slices.Equal(got, expected.pages) {
			t.Errorf("chunk %d holds pages %v, want %v", i, got, expected.pages)
		}
	}
	if chunks[0].Pages() != "1-2" || chunks[3].Pages() != "7" {
		t.Errorf("page labels = %q and %q", chunks[0].Pages(), chunks[3].Pages())
	}
	if scope := chunks[1].Scope(); !reflect.DeepEqual(scope, Scope{FirstPage: 3, OwnPages: 2, Lookahead: true}) {
		t.Errorf("scope = %+v", scope)
	}
}

// A PDF that fits in one chunk is sent as it is, not cut and written again.
func TestSplitPDFKeepsASmallPDFWhole(t *testing.T) {
	pdf := makePDF(2)

	chunks, total, err := SplitPDF(pdf, 2, 80)

	if err != nil || total != 2 || len(chunks) != 1 {
		t.Fatalf("got %d chunks, total %d, err %v", len(chunks), total, err)
	}
	if !bytes.Equal(chunks[0].PDF, pdf) || chunks[0].Lookahead || chunks[0].Pages() != "1-2" {
		t.Errorf("the chunk should be the whole PDF without lookahead: %+v", chunks[0])
	}
}

func TestSplitPDFOfOnePage(t *testing.T) {
	chunks, total, err := SplitPDF(makePDF(1), 2, 80)

	if err != nil || total != 1 || len(chunks) != 1 || chunks[0].Pages() != "1" {
		t.Errorf("got %+v, total %d, err %v", chunks, total, err)
	}
}

func TestSplitPDFRefusesWhatCannotBeUsed(t *testing.T) {
	if _, total, err := SplitPDF(makePDF(5), 2, 4); !errors.Is(err, ErrTooManyPages) || total != 5 {
		t.Errorf("too many pages: total %d, err %v", total, err)
	}
	for name, content := range map[string][]byte{
		"text after the signature": []byte("%PDF-1.7 and then nothing a reader could open"),
		"an empty file":            nil,
	} {
		if _, _, err := SplitPDF(content, 2, 80); !errors.Is(err, ErrUnreadablePDF) {
			t.Errorf("%s: err = %v, want ErrUnreadablePDF", name, err)
		}
	}
}
