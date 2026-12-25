package extraction

import (
	"bytes"
	"errors"
	"fmt"
	"sync"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
)

var (
	// ErrTooManyPages means the PDF has more pages than one upload may have.
	ErrTooManyPages = errors.New("the PDF has too many pages")
	// ErrUnreadablePDF means the file starts like a PDF but cannot be opened, for example because it is
	// damaged or protected by a password.
	ErrUnreadablePDF = errors.New("the PDF cannot be opened")
)

// Chunk is a few pages of a PDF, read by the model on their own. Its own pages are the ones it is responsible
// for; when a page follows them, it is only there so that a problem that begins on the last own page can be
// finished.
type Chunk struct {
	Index     int // from 0
	FirstPage int // of its own pages, from 1, in the whole PDF
	LastPage  int
	Lookahead bool // the PDF also holds page LastPage+1
	PDF       []byte
}

// Pages says which pages a chunk is responsible for, as a reader would write it: "3" or "3-4".
func (c Chunk) Pages() string { return pageRange(c.FirstPage, c.LastPage) }

// Scope is what the extractor is told about the part of the document it is given.
func (c Chunk) Scope() Scope {
	return Scope{FirstPage: c.FirstPage, OwnPages: c.LastPage - c.FirstPage + 1, Lookahead: c.Lookahead}
}

func pageRange(first, last int) string {
	if first == last {
		return fmt.Sprint(first)
	}
	return fmt.Sprintf("%d-%d", first, last)
}

var configOnce sync.Once

// pdfConfig is pdfcpu's configuration. Its config folder is not used, so nothing is written to the server's disk,
// and a PDF that is slightly off the standard, as many exported ones are, is still read.
func pdfConfig() *model.Configuration {
	configOnce.Do(api.DisableConfigDir)
	conf := model.NewDefaultConfiguration()
	conf.ValidationMode = model.ValidationRelaxed
	return conf
}

// SplitPDF cuts a PDF into chunks of pagesPerChunk pages, each followed by the next page as context. A PDF that
// fits in one chunk is not cut at all. It also returns the number of pages of the PDF.
func SplitPDF(pdf []byte, pagesPerChunk, maxPages int) ([]Chunk, int, error) {
	total, err := api.PageCount(bytes.NewReader(pdf), pdfConfig())
	if err != nil || total < 1 {
		return nil, 0, fmt.Errorf("%w: %v", ErrUnreadablePDF, err)
	}
	if total > maxPages {
		return nil, total, fmt.Errorf("%w: %d pages, the limit is %d", ErrTooManyPages, total, maxPages)
	}
	if total <= pagesPerChunk {
		return []Chunk{{Index: 0, FirstPage: 1, LastPage: total, PDF: pdf}}, total, nil
	}

	var chunks []Chunk
	for first := 1; first <= total; first += pagesPerChunk {
		last := min(first+pagesPerChunk-1, total)
		lookahead := last < total
		through := last
		if lookahead {
			through = last + 1
		}

		var part bytes.Buffer
		if err := api.Trim(bytes.NewReader(pdf), &part, []string{pageRange(first, through)}, pdfConfig()); err != nil {
			return nil, total, fmt.Errorf("%w: pages %s: %v", ErrUnreadablePDF, pageRange(first, through), err)
		}
		chunks = append(chunks, Chunk{
			Index: len(chunks), FirstPage: first, LastPage: last, Lookahead: lookahead, PDF: part.Bytes(),
		})
	}
	return chunks, total, nil
}
