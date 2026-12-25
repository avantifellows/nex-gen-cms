package extraction

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"image"
	"image/png"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pdfcpu/pdfcpu/pkg/api"

	"github.com/avantifellows/nex-gen-cms/internal/models"
)

// A Figure is a picture, graph or diagram of the PDF, cropped out of its page. Pictures that the PDF holds as
// drawings and not as images are found too, because they are cropped from the page as it looks, not extracted.
type Figure struct {
	// Number is how the model refers to it, [[figure 3]], counted from 1 over the whole PDF.
	Number int
	Page   int // of the whole PDF, from 1
	// Where, Before and After tell the model which figure this is: where it sits on the page and the text around it.
	Where  string
	Before string
	After  string
	// Label says what the model found it to be, for a figure on a scanned page, where there is no text around it.
	Label string
	PNG   []byte

	box [4]float64 // left, bottom, right, top, in PDF points with 0 at the bottom of the page
}

// FigureFinder finds the figures of a PDF.
type FigureFinder interface {
	Find(ctx context.Context, pdf []byte) ([]Figure, error)
}

// figureMarker is how a figure is written in the text of a problem, until it is turned into the picture.
var figureMarker = regexp.MustCompile(`\[\[\s*figure\s+(\d+)\s*\]\]`)

func marker(number int) string { return fmt.Sprintf("[[figure %d]]", number) }

const (
	// figureDPI is the resolution the pages are drawn at before a figure is cropped out of them.
	figureDPI = 150
	// figureGap is how far apart, in points, two pieces of a picture can be and still be one figure. It is small,
	// since the pieces of one drawing touch, while pictures that are options of one problem lie a few points apart.
	figureGap = 3.0
	// gridBucket is how close, in points, two pictures must be to count as in the same row or column.
	gridBucket = 10.0
	// smallestFigure is the side, in points, below which a piece is a line or a bullet and not a figure.
	smallestFigure = 12.0
	// cropPadding is added around a figure, as a fraction of its size, so that labels at its edge are kept.
	cropPadding = 0.02
	// hintTextRunes is how much of the text before and after a figure the model is told.
	hintTextRunes = 90
	findTimeout   = 6 * time.Minute
	// repeatedOnPages is how many pages the same picture at the same place must be on to count as a watermark.
	repeatedOnPages = 3
	// tilingPieces is how many pictures of one height on a page, laid out as a grid, make a tiled watermark.
	tilingPieces = 8
	// A page is a scan when one picture covers most of it. Scans leave a margin (about 91% to 97% of the page in
	// practice), so the share is not 100%. A page with text is only taken for a scan when the picture covers
	// nearly all of it, since a big diagram next to its question can cover more than half; a page with no text at
	// all, which is what a scan without text recognition is, is a scan from a smaller share, for a cropped scan.
	scannedShare         = 0.85
	scannedTextlessShare = 0.6
	// regionPadding is added around a figure that the model located, as a fraction of the page, since a model
	// places a box a little tight or a little off; smallestRegion and largestRegion bound its share of the page.
	regionPadding  = 0.012
	smallestRegion = 0.003
	largestRegion  = 0.85
	// locateParallel is how many scanned pages are looked at by the model at once.
	locateParallel = 4
)

// layoutElement is one piece of the page as the layout tool reports it.
type layoutElement struct {
	Kind    string     // "paragraph", "picture", ...
	Page    int        // from 1
	Box     [4]float64 // left, bottom, right, top, in points
	Content string
}

// ODLFigureFinder finds figures with OpenDataLoader, which says where the pictures and the text are on each page,
// and draws the pages with Poppler's pdftoppm to crop the pictures out of them. Both are programs on the server:
// Python with opendataloader-pdf and Java, and poppler-utils. Without them nothing is found.
type ODLFigureFinder struct {
	script  string
	python  string
	ppm     string
	locator FigureLocator
}

// NewODLFigureFinder returns the finder, or nil, logging why, when a program it needs is missing, so that PDFs
// are still read, with their figures described in words.
func NewODLFigureFinder() *ODLFigureFinder {
	script, err := findScript()
	if err != nil {
		log.Printf("bulk upload: figures are not cropped from PDFs: %v", err)
		return nil
	}
	python := pythonWithODL()
	ppm, ppmErr := exec.LookPath("pdftoppm")
	if python == "" || ppmErr != nil {
		log.Printf("bulk upload: figures are not cropped from PDFs: python3 with opendataloader-pdf, and pdftoppm (poppler-utils), are needed")
		return nil
	}
	return &ODLFigureFinder{script: script, python: python, ppm: ppm}
}

// pythonWithODL finds a Python that has OpenDataLoader installed, since a machine can have several, some of
// them only stubs.
func pythonWithODL() string {
	for _, name := range []string{"python3", "python"} {
		path, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		err = exec.CommandContext(ctx, path, "-c", "import opendataloader_pdf").Run()
		cancel()
		if err == nil {
			return path
		}
	}
	return ""
}

// findScript locates scripts/odl_extract.py, in the working directory or the one above it.
func findScript() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for _, base := range []string{dir, filepath.Dir(dir)} {
		path := filepath.Join(base, "scripts", "odl_extract.py")
		if _, err := os.Stat(path); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("scripts/odl_extract.py is not there")
}

// Find returns the figures of the PDF, in the order of the pages.
func (f *ODLFigureFinder) Find(ctx context.Context, pdf []byte) ([]Figure, error) {
	ctx, cancel := context.WithTimeout(ctx, findTimeout)
	defer cancel()

	dir, err := os.MkdirTemp("", "figures-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "input.pdf")
	if err := os.WriteFile(path, pdf, 0o600); err != nil {
		return nil, err
	}

	elements, err := f.layout(ctx, path)
	if err != nil {
		return nil, err
	}
	// a scanned page is one picture the size of the page, which tells nothing about the figures on it
	elements, scanned := withoutScannedPages(elements, pageSizes(pdf))
	figures := figuresOf(elements)

	// draw each page that has a figure, or is scanned, once
	needed := map[int]bool{}
	for _, figure := range figures {
		needed[figure.Page] = true
	}
	if f.locator != nil {
		for _, page := range scanned {
			needed[page] = true
		}
	}
	drawn := map[int]drawnPage{}
	for page := range needed {
		pageImage, err := f.drawPage(ctx, path, dir, page)
		if err != nil {
			// the figures of this page are described in words, and those of the other pages are still cropped
			log.Printf("bulk upload: %v", err)
			continue
		}
		drawn[page] = pageImage
	}

	found := figures[:0]
	for _, figure := range figures {
		if _, ok := drawn[figure.Page]; !ok {
			continue
		}
		crop, err := cropFigure(drawn[figure.Page].image, figure.box)
		if err != nil {
			log.Printf("bulk upload: cropping figure %d on page %d: %v", figure.Number, figure.Page, err)
			continue
		}
		figure.PNG = crop
		found = append(found, figure)
	}
	if f.locator != nil {
		found = append(found, f.locateOnScanned(ctx, scanned, drawn)...)
	}

	// the numbers run over the whole PDF, in the order of the pages
	sort.SliceStable(found, func(a, b int) bool { return found[a].Page < found[b].Page })
	for i := range found {
		found[i].Number = i + 1
	}
	return found, nil
}

// drawnPage is a page of the PDF as a picture, kept as it was written and as it was read.
type drawnPage struct {
	png   []byte
	image image.Image
}

// A FigureLocator finds the figures on a picture of a page, which is the only way to find them on a scanned page.
type FigureLocator interface {
	Locate(ctx context.Context, page []byte) ([]Region, error)
}

// Region is a figure the model located on a page: where it is, as fractions of the page measured from its top left
// corner, and what it is, in a few words.
type Region struct {
	Label  string
	Left   float64
	Top    float64
	Right  float64
	Bottom float64
}

// WithLocator makes the finder find the figures of scanned pages with the model. Without it they are not found.
func (f *ODLFigureFinder) WithLocator(locator FigureLocator) *ODLFigureFinder {
	f.locator = locator
	return f
}

// locateOnScanned asks the model for the figures of each scanned page, a few pages at a time. A page that fails is
// left without figures, so its figures are described in words, as they are when nothing is found.
func (f *ODLFigureFinder) locateOnScanned(ctx context.Context, pages []int, drawn map[int]drawnPage) []Figure {
	results := make([][]Figure, len(pages))
	var wait sync.WaitGroup
	slots := make(chan struct{}, locateParallel)
	for index, page := range pages {
		wait.Add(1)
		slots <- struct{}{}
		go func() {
			defer wait.Done()
			defer func() { <-slots }()
			defer func() {
				if recovered := recover(); recovered != nil {
					log.Printf("bulk upload: finding the figures of scanned page %d panicked: %v", page, recovered)
				}
			}()
			if _, ok := drawn[page]; !ok {
				return // the page could not be drawn
			}
			regions, err := f.locator.Locate(ctx, drawn[page].png)
			if err != nil {
				log.Printf("bulk upload: finding the figures of scanned page %d: %v", page, err)
				return
			}
			results[index] = figuresOfRegions(page, drawn[page].image, regions)
		}()
	}
	wait.Wait()

	var located []Figure
	for _, figures := range results {
		located = append(located, figures...)
	}
	return located
}

// figuresOfRegions cuts the figures that the model located out of the page. A region that is not a box inside the
// page, that is tiny, or that is nearly the whole page, which is a sign that the model gave up, is left out.
func figuresOfRegions(page int, drawn image.Image, regions []Region) []Figure {
	scale := figureDPI / 72.0
	width, height := float64(drawn.Bounds().Dx())/scale, float64(drawn.Bounds().Dy())/scale

	var figures []Figure
	for _, region := range regions {
		left, top := math.Max(0, region.Left-regionPadding), math.Max(0, region.Top-regionPadding)
		right, bottom := math.Min(1, region.Right+regionPadding), math.Min(1, region.Bottom+regionPadding)
		area := (right - left) * (bottom - top)
		if right <= left || bottom <= top || area < smallestRegion || area > largestRegion {
			continue
		}
		box := [4]float64{left * width, (1 - bottom) * height, right * width, (1 - top) * height}
		crop, err := cropFigure(drawn, box)
		if err != nil {
			continue
		}
		figures = append(figures, Figure{
			Page: page, PNG: crop, box: box, Label: strings.TrimSpace(region.Label),
			Where: describePlace(box, 0, width, 0, height),
		})
	}
	return figures
}

// pageSizes is the width and height in points of each page of the PDF, by page number from 1. A page whose size
// cannot be read is missing.
func pageSizes(pdf []byte) map[int][2]float64 {
	dims, err := api.PageDims(bytes.NewReader(pdf), pdfConfig())
	if err != nil {
		return nil
	}
	sizes := make(map[int][2]float64, len(dims))
	for index, dim := range dims {
		sizes[index+1] = [2]float64{dim.Width, dim.Height}
	}
	return sizes
}

// withoutScannedPages takes the pictures out of the pages that are a scan: a picture that covers most of the page
// means that the page is one picture, and anything else the layout calls a picture there, such as the stamp of the
// scanning app, is not a figure either. It returns the scanned pages as well.
func withoutScannedPages(elements []layoutElement, sizes map[int][2]float64) ([]layoutElement, []int) {
	hasText := map[int]bool{}
	for _, element := range elements {
		if proseOf(element) != "" {
			hasText[element.Page] = true
		}
	}

	scannedPage := map[int]bool{}
	for _, element := range elements {
		size, known := sizes[element.Page]
		if !known || !isPicture(element.Kind) {
			continue
		}
		share := (element.Box[2] - element.Box[0]) * (element.Box[3] - element.Box[1]) / (size[0] * size[1])
		if share >= scannedShare || (share >= scannedTextlessShare && !hasText[element.Page]) {
			scannedPage[element.Page] = true
		}
	}
	var kept []layoutElement
	for _, element := range elements {
		if !scannedPage[element.Page] || !isPicture(element.Kind) {
			kept = append(kept, element)
		}
	}
	pages := make([]int, 0, len(scannedPage))
	for page := range scannedPage {
		pages = append(pages, page)
	}
	sort.Ints(pages)
	return kept, pages
}

// layout runs OpenDataLoader over the PDF.
func (f *ODLFigureFinder) layout(ctx context.Context, path string) ([]layoutElement, error) {
	var stdout, stderr bytes.Buffer
	command := exec.CommandContext(ctx, f.python, f.script, path)
	command.Stdout, command.Stderr = &stdout, &stderr
	command.Env = append(os.Environ(), "PYTHONIOENCODING=utf-8", "PYTHONUTF8=1")
	if err := command.Run(); err != nil {
		if message := scriptError(stdout.Bytes()); message != "" {
			return nil, fmt.Errorf("finding the layout: %s", message)
		}
		return nil, fmt.Errorf("finding the layout: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	elements, err := parseLayout(stdout.Bytes())
	if err != nil {
		return nil, fmt.Errorf("reading the layout: %w", err)
	}
	return elements, nil
}

func scriptError(output []byte) string {
	var failure struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(bytes.TrimSpace(output), &failure) == nil {
		return failure.Error
	}
	return ""
}

// drawPage draws one page of the PDF as a PNG.
func (f *ODLFigureFinder) drawPage(ctx context.Context, pdfPath, dir string, page int) (drawnPage, error) {
	prefix := filepath.Join(dir, fmt.Sprintf("page-%d", page))
	var stderr bytes.Buffer
	command := exec.CommandContext(ctx, f.ppm, "-r", strconv.Itoa(figureDPI), "-png", "-singlefile",
		"-f", strconv.Itoa(page), "-l", strconv.Itoa(page), pdfPath, prefix)
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		return drawnPage{}, fmt.Errorf("drawing page %d: %v: %s", page, err, strings.TrimSpace(stderr.String()))
	}
	written, err := os.ReadFile(prefix + ".png")
	if err != nil {
		return drawnPage{}, err
	}
	decoded, err := png.Decode(bytes.NewReader(written))
	if err != nil {
		return drawnPage{}, fmt.Errorf("reading page %d: %w", page, err)
	}
	return drawnPage{png: written, image: decoded}, nil
}

// parseLayout reads OpenDataLoader's JSON, which nests its elements under "kids" and "list items".
func parseLayout(output []byte) ([]layoutElement, error) {
	output = bytes.TrimSpace(output)
	// logs of the Java side can come before the JSON
	if start := bytes.IndexAny(output, "{["); start > 0 {
		output = output[start:]
	}
	var root any
	if err := json.NewDecoder(bytes.NewReader(output)).Decode(&root); err != nil {
		return nil, err
	}
	var elements []layoutElement
	flattenLayout(root, &elements)
	if len(elements) == 0 {
		return nil, fmt.Errorf("it holds no elements")
	}
	return elements, nil
}

func flattenLayout(node any, out *[]layoutElement) {
	switch value := node.(type) {
	case []any:
		for _, child := range value {
			flattenLayout(child, out)
		}
	case map[string]any:
		if element, ok := layoutElementOf(value); ok {
			*out = append(*out, element)
		}
		for _, child := range value {
			switch child.(type) {
			case []any, map[string]any:
				flattenLayout(child, out)
			}
		}
	}
}

func layoutElementOf(fields map[string]any) (layoutElement, bool) {
	kind, _ := fields["type"].(string)
	box, _ := fields["bounding box"].([]any)
	if kind == "" || len(box) != 4 {
		return layoutElement{}, false
	}
	element := layoutElement{Kind: strings.ToLower(kind)}
	if page, ok := fields["page number"].(float64); ok {
		element.Page = int(page)
	}
	if element.Page < 1 {
		return layoutElement{}, false
	}
	for i, value := range box {
		number, ok := value.(float64)
		if !ok {
			return layoutElement{}, false
		}
		element.Box[i] = number
	}
	element.Content, _ = fields["content"].(string)
	return element, true
}

// figuresOf turns the layout into figures. The pieces of a picture that touch each other are one figure, which is
// how a diagram drawn as many shapes becomes a single picture, and pieces too small to be a figure are left out.
func figuresOf(elements []layoutElement) []Figure {
	byPage, pages := groupByPage(elements)
	mergedOn, seenOn := mergedPictures(pages, byPage)

	var figures []Figure
	for _, page := range pages {
		ordered := readingOrder(byPage[page])
		left, right, bottom, top := extent(ordered)
		for _, box := range mergedOn[page] {
			if len(seenOn[placeKey(box)]) >= repeatedOnPages {
				continue
			}
			before, after := textAround(ordered, box)
			figures = append(figures, Figure{
				Number: len(figures) + 1, Page: page, box: box, Before: before, After: after,
				Where: describePlace(box, left, right, bottom, top),
			})
		}
	}
	return figures
}

// groupByPage lists the elements of each page, and the pages in order.
func groupByPage(elements []layoutElement) (map[int][]layoutElement, []int) {
	byPage := map[int][]layoutElement{}
	var pages []int
	for _, element := range elements {
		if _, seen := byPage[element.Page]; !seen {
			pages = append(pages, element.Page)
		}
		byPage[element.Page] = append(byPage[element.Page], element)
	}
	sort.Ints(pages)
	return byPage, pages
}

// mergedPictures joins the touching pictures of each page, and notes on which pages each place holds one, since a
// picture at the same place on several pages is a watermark, a logo or a banner, not a figure.
func mergedPictures(pages []int, byPage map[int][]layoutElement) (mergedOn map[int][][4]float64, seenOn map[[4]int]map[int]bool) {
	seenOn = map[[4]int]map[int]bool{}
	mergedOn = map[int][][4]float64{}
	for _, page := range pages {
		var pieces [][4]float64
		for _, element := range byPage[page] {
			if isPicture(element.Kind) && element.Box[2]-element.Box[0] >= smallestFigure && element.Box[3]-element.Box[1] >= smallestFigure {
				pieces = append(pieces, element.Box)
			}
		}
		mergedOn[page] = mergeTouching(withoutTiling(pieces))
		for _, box := range mergedOn[page] {
			key := placeKey(box)
			if seenOn[key] == nil {
				seenOn[key] = map[int]bool{}
			}
			seenOn[key][page] = true
		}
	}
	return mergedOn, seenOn
}

// withoutTiling leaves out the pieces of a watermark that is tiled over the page: many pictures of the same height that
// make a grid of several rows and columns. They would otherwise join the real figures that lie under them, and be
// cropped together with the text printed there. A few pictures of one height, such as four pictures as options, are
// not a tiling.
func withoutTiling(boxes [][4]float64) [][4]float64 {
	// the tiles of the last column are cut narrower, so only their height is the same
	type size int
	sizeOf := func(box [4]float64) size { return size(math.Round((box[3] - box[1]) / 2)) }
	same := map[size][][4]float64{}
	for _, box := range boxes {
		same[sizeOf(box)] = append(same[sizeOf(box)], box)
	}
	var kept [][4]float64
	for _, box := range boxes {
		group := same[sizeOf(box)]
		if len(group) >= tilingPieces && distinctRows(group) >= 3 && distinctColumns(group) >= 3 {
			continue
		}
		kept = append(kept, box)
	}
	return kept
}

func distinctRows(boxes [][4]float64) int {
	rows := map[int]bool{}
	for _, box := range boxes {
		rows[int(math.Round(box[1]/gridBucket))] = true
	}
	return len(rows)
}

func distinctColumns(boxes [][4]float64) int {
	columns := map[int]bool{}
	for _, box := range boxes {
		columns[int(math.Round(box[0]/gridBucket))] = true
	}
	return len(columns)
}

// placeKey is where a box is, to the nearest point, so that the same picture on two pages gives the same key.
func placeKey(box [4]float64) [4]int {
	return [4]int{int(math.Round(box[0])), int(math.Round(box[1])), int(math.Round(box[2])), int(math.Round(box[3]))}
}

func isPicture(kind string) bool { return kind == "picture" || kind == "image" || kind == "figure" }

// mergeTouching joins the boxes that overlap or are within figureGap of each other, until none are left to join.
func mergeTouching(boxes [][4]float64) [][4]float64 {
	merged := append([][4]float64(nil), boxes...)
	for joined := true; joined; {
		joined = false
		for i := 0; i < len(merged) && !joined; i++ {
			for j := i + 1; j < len(merged) && !joined; j++ {
				if near(merged[i], merged[j]) {
					merged[i] = union(merged[i], merged[j])
					merged = append(merged[:j], merged[j+1:]...)
					joined = true
				}
			}
		}
	}
	// top to bottom, then left to right
	sort.SliceStable(merged, func(a, b int) bool {
		if math.Abs(merged[a][3]-merged[b][3]) > 2 {
			return merged[a][3] > merged[b][3]
		}
		return merged[a][0] < merged[b][0]
	})
	return merged
}

func near(a, b [4]float64) bool {
	return a[0] <= b[2]+figureGap && b[0] <= a[2]+figureGap && a[1] <= b[3]+figureGap && b[1] <= a[3]+figureGap
}

func union(a, b [4]float64) [4]float64 {
	return [4]float64{math.Min(a[0], b[0]), math.Min(a[1], b[1]), math.Max(a[2], b[2]), math.Max(a[3], b[3])}
}

// extent is the area of the page that the elements cover.
func extent(elements []layoutElement) (left, right, bottom, top float64) {
	left, bottom = math.MaxFloat64, math.MaxFloat64
	for _, element := range elements {
		left, bottom = math.Min(left, element.Box[0]), math.Min(bottom, element.Box[1])
		right, top = math.Max(right, element.Box[2]), math.Max(top, element.Box[3])
	}
	return left, right, bottom, top
}

// readingOrder puts the elements of a page in the order they are read: the left column from top to bottom, then
// the right one.
func readingOrder(elements []layoutElement) []layoutElement {
	left, right, _, _ := extent(elements)
	middle := (left + right) / 2
	var first, second []layoutElement
	for _, element := range elements {
		if (element.Box[0]+element.Box[2])/2 <= middle {
			first = append(first, element)
		} else {
			second = append(second, element)
		}
	}
	// a wide element, such as a heading or a figure across the page, belongs to neither column: read it first
	// when it is above the columns' text and last otherwise, which a plain sort by top edge does as well
	sorter := func(column []layoutElement) {
		sort.SliceStable(column, func(a, b int) bool {
			if math.Abs(column[a].Box[3]-column[b].Box[3]) > 2 {
				return column[a].Box[3] > column[b].Box[3]
			}
			return column[a].Box[0] < column[b].Box[0]
		})
	}
	sorter(first)
	sorter(second)
	return append(first, second...)
}

// textAround finds the text that comes just before and just after a figure in reading order.
func textAround(ordered []layoutElement, box [4]float64) (before, after string) {
	inside := func(element layoutElement) bool {
		return element.Box[0] >= box[0]-1 && element.Box[2] <= box[2]+1 && element.Box[1] >= box[1]-1 && element.Box[3] <= box[3]+1
	}
	position := positionOf(ordered, box, inside)
	if position < 0 {
		return "", ""
	}
	for i := position - 1; i >= 0; i-- {
		if text := proseOf(ordered[i]); text != "" && !inside(ordered[i]) {
			before = lastRunes(text, hintTextRunes)
			break
		}
	}
	for i := position + 1; i < len(ordered); i++ {
		if text := proseOf(ordered[i]); text != "" && !inside(ordered[i]) {
			after = firstRunes(text, hintTextRunes)
			break
		}
	}
	return before, after
}

// positionOf is where a figure is in reading order: its own picture, or for a merged figure the first element that
// lies inside it. It is -1 when there is none.
func positionOf(ordered []layoutElement, box [4]float64, inside func(layoutElement) bool) int {
	for index, element := range ordered {
		if isPicture(element.Kind) && element.Box == box {
			return index
		}
	}
	for index, element := range ordered {
		if inside(element) {
			return index
		}
	}
	return -1
}

// proseOf is the text of an element that is a line or a paragraph of text.
func proseOf(element layoutElement) string {
	switch element.Kind {
	case "paragraph", "heading", "caption", "list item", "formula":
		return strings.Join(strings.Fields(element.Content), " ")
	}
	return ""
}

func firstRunes(text string, count int) string {
	runes := []rune(text)
	if len(runes) <= count {
		return text
	}
	return string(runes[:count]) + "…"
}

func lastRunes(text string, count int) string {
	runes := []rune(text)
	if len(runes) <= count {
		return text
	}
	return "…" + string(runes[len(runes)-count:])
}

// describePlace says where a box is on the page, such as "upper left" or "across the middle".
func describePlace(box [4]float64, left, right, bottom, top float64) string {
	width, height := right-left, top-bottom
	if width <= 0 || height <= 0 {
		return ""
	}
	centerX := ((box[0]+box[2])/2 - left) / width
	centerY := (top - (box[1]+box[3])/2) / height // 0 at the top
	across := box[2]-box[0] > 0.6*width

	vertical := "in the middle"
	switch {
	case centerY < 0.33:
		vertical = "at the top"
	case centerY > 0.66:
		vertical = "at the bottom"
	}
	switch {
	case across:
		return vertical + ", across the page"
	case centerX < 0.4:
		return vertical + ", on the left"
	case centerX > 0.6:
		return vertical + ", on the right"
	}
	return vertical + ", in the center"
}

// cropFigure cuts a figure out of its page, with a little room around it.
func cropFigure(page image.Image, box [4]float64) ([]byte, error) {
	scale := figureDPI / 72.0
	bounds := page.Bounds()
	pageHeight := float64(bounds.Dy()) / scale

	left, right := box[0]*scale, box[2]*scale
	top, bottom := (pageHeight-box[3])*scale, (pageHeight-box[1])*scale
	padX, padY := (right-left)*cropPadding, (bottom-top)*cropPadding

	area := image.Rect(
		bounds.Min.X+int(math.Max(0, left-padX)), bounds.Min.Y+int(math.Max(0, top-padY)),
		bounds.Min.X+int(math.Min(float64(bounds.Dx()), right+padX)), bounds.Min.Y+int(math.Min(float64(bounds.Dy()), bottom+padY)),
	)
	if area.Dx() < 4 || area.Dy() < 4 {
		return nil, fmt.Errorf("the figure lies outside the page")
	}
	sub, ok := page.(interface {
		SubImage(image.Rectangle) image.Image
	})
	if !ok {
		return nil, fmt.Errorf("a page of type %T cannot be cropped", page)
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, sub.SubImage(area)); err != nil {
		return nil, err
	}
	return encoded.Bytes(), nil
}

// figureNumbers lists the figures that texts refer to, once each, in the order they are first mentioned.
func figureNumbers(first string, more ...string) []int {
	var numbers []int
	for _, text := range append([]string{first}, more...) {
		for _, match := range figureMarker.FindAllStringSubmatch(text, -1) {
			number, err := strconv.Atoi(match[1])
			if err != nil {
				continue
			}
			seen := false
			for _, known := range numbers {
				seen = seen || known == number
			}
			if !seen {
				numbers = append(numbers, number)
			}
		}
	}
	return numbers
}

// figuresOnPages are the figures that lie on pages first to last.
func figuresOnPages(figures []Figure, first, last int) []Figure {
	var found []Figure
	for _, figure := range figures {
		if figure.Page >= first && figure.Page <= last {
			found = append(found, figure)
		}
	}
	return found
}

// imageTag is the picture as the editor keeps it: an image with its data in the page, as the editor does for a
// picture that a person adds. Its width is the figure's width in the PDF, so a figure keeps the size it has there.
func (f Figure) imageTag() string {
	return fmt.Sprintf(`<img src="data:image/png;base64,%s" alt="Figure" style="width:%.0fpt;max-width:100%%;height:auto">`,
		base64.StdEncoding.EncodeToString(f.PNG), f.widthPoints())
}

func (f Figure) widthPoints() float64 { return (f.box[2] - f.box[0]) * (1 + 2*cropPadding) }

// attachFigures turns the markers in the problems into pictures. A marker for a figure that was not found, and
// that the model made up, is dropped, so only pictures cut from the PDF itself ever reach a problem. A problem
// that now shows all its figures no longer carries the "figure missing" flag.
func attachFigures(problems []Extracted, figures map[int]Figure) {
	for index := range problems {
		problem := &problems[index]
		shown, dropped := 0, 0
		replace := func(html string) string {
			return figureMarker.ReplaceAllStringFunc(html, func(found string) string {
				number, _ := strconv.Atoi(figureMarker.FindStringSubmatch(found)[1])
				figure, ok := figures[number]
				if !ok {
					dropped++
					return ""
				}
				shown++
				return figure.imageTag()
			})
		}

		content := &problem.Problem.LangVersions[0].MetaData
		content.Question = template.HTML(replace(string(content.Question)))
		options := make([]template.HTML, len(content.Options))
		for i, option := range content.Options {
			options[i] = template.HTML(replace(string(option)))
		}
		content.Options = options
		solutions := make([]models.Solution, len(content.Solutions))
		for i, solution := range content.Solutions {
			solution.Value = template.HTML(replace(string(solution.Value)))
			solutions[i] = solution
		}
		content.Solutions = solutions
		if shown > 0 && dropped == 0 {
			problem.HasFigure = false
		}
	}
}
