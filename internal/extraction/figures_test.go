package extraction

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
)

func picture(page int, box [4]float64) layoutElement {
	return layoutElement{Kind: "picture", Page: page, Box: box}
}

func prose(page int, top float64, text string) layoutElement {
	return layoutElement{Kind: "paragraph", Page: page, Box: [4]float64{50, top - 10, 300, top}, Content: text}
}

func TestFiguresJoinTouchingPiecesAndDropSmallOnes(t *testing.T) {
	elements := []layoutElement{
		prose(1, 700, "Q1. Find the circuit below."),
		// a diagram drawn as three pieces that touch, and one that is far away
		picture(1, [4]float64{100, 500, 200, 600}),
		picture(1, [4]float64{195, 500, 300, 600}),
		picture(1, [4]float64{150, 595, 250, 650}),
		picture(1, [4]float64{100, 300, 300, 400}),
		// a bullet
		picture(1, [4]float64{60, 450, 66, 456}),
		prose(1, 250, "Q2. Next question."),
	}

	figures := figuresOf(elements)

	if len(figures) != 2 {
		t.Fatalf("found %d figures, want 2: %+v", len(figures), figures)
	}
	if figures[0].Number != 1 || figures[0].box != [4]float64{100, 500, 300, 650} {
		t.Errorf("the pieces should be one figure, the first from the top: %+v", figures[0])
	}
	if figures[1].Number != 2 || figures[1].box != [4]float64{100, 300, 300, 400} {
		t.Errorf("figure 2 = %+v", figures[1])
	}
	if !strings.Contains(figures[0].Before, "Q1. Find the circuit") || !strings.Contains(figures[0].After, "Q2") {
		t.Errorf("the text around figure 1 = %q and %q", figures[0].Before, figures[0].After)
	}
}

func TestFiguresNumberRunsOverPages(t *testing.T) {
	figures := figuresOf([]layoutElement{
		picture(2, [4]float64{100, 100, 200, 200}),
		picture(1, [4]float64{100, 100, 200, 200}),
		picture(2, [4]float64{100, 400, 200, 500}),
	})
	got := make([]int, 0, len(figures))
	for _, figure := range figures {
		got = append(got, figure.Page*10+figure.Number)
	}
	if len(figures) != 3 || got[0] != 11 || got[1] != 22 || got[2] != 23 {
		t.Errorf("page*10+number = %v, want [11 22 23]", got)
	}
}

// A watermark or a banner is the same picture at the same place on page after page, and is not a figure.
func TestFiguresDropWhatRepeatsAtTheSamePlaceOnPages(t *testing.T) {
	var elements []layoutElement
	for page := 1; page <= 3; page++ {
		elements = append(elements, picture(page, [4]float64{30, 700, 560, 720}))
	}
	elements = append(elements, picture(2, [4]float64{100, 300, 300, 400}))

	figures := figuresOf(elements)

	if len(figures) != 1 || figures[0].Page != 2 {
		t.Errorf("only the figure on page 2 should be left: %+v", figures)
	}

	two := []layoutElement{picture(1, [4]float64{30, 700, 560, 720}), picture(2, [4]float64{30, 700, 560, 720})}
	if got := figuresOf(two); len(got) != 2 {
		t.Errorf("the same picture on only two pages is kept: %+v", got)
	}
}

func TestDescribePlace(t *testing.T) {
	for name, test := range map[string]struct {
		box  [4]float64
		want string
	}{
		"top left":      {[4]float64{0, 800, 200, 950}, "at the top, on the left"},
		"bottom right":  {[4]float64{400, 0, 600, 100}, "at the bottom, on the right"},
		"middle center": {[4]float64{250, 450, 350, 550}, "in the middle, in the center"},
		"across":        {[4]float64{0, 450, 600, 550}, "in the middle, across the page"},
	} {
		if got := describePlace(test.box, 0, 600, 0, 1000); got != test.want {
			t.Errorf("%s: %q, want %q", name, got, test.want)
		}
	}
}

func TestParseLayoutFindsNestedElementsAndIgnoresLogs(t *testing.T) {
	output := `INFO starting
{"kids":[
  {"type":"paragraph","page number":1,"bounding box":[1,2,3,4],"content":"Hello"},
  {"type":"list","page number":2,"bounding box":[1,2,3,4],"list items":[
     {"type":"list item","page number":2,"bounding box":[1,2,3,4],"content":"One"}]},
  {"type":"picture","page number":2,"bounding box":[10,20,30,40]},
  {"type":"header","bounding box":[1,2,3,4]}
]}`

	elements, err := parseLayout([]byte(output))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	kinds := make([]string, 0, len(elements))
	for _, element := range elements {
		kinds = append(kinds, element.Kind)
	}
	if strings.Join(kinds, ",") != "paragraph,list,list item,picture" {
		t.Errorf("elements = %v (one without a page is left out)", kinds)
	}
	if _, err := parseLayout([]byte(`{"nothing":1}`)); err == nil {
		t.Errorf("a layout without elements is an error")
	}
	if scriptError([]byte(`{"error":"no java"}`)) != "no java" {
		t.Errorf("the script's error is not read")
	}
}

// the page is 200 x 100 points; a figure at 10..60 across and 70..90 up from the bottom
func TestCropFigureCutsTheBoxOutOfThePage(t *testing.T) {
	scale := figureDPI / 72.0
	page := image.NewRGBA(image.Rect(0, 0, int(200*scale), int(100*scale)))
	draw.Draw(page, page.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	// paint the figure's area red: from the top of the image, the figure starts 10 points down
	red := image.Rect(int(10*scale), int(10*scale), int(60*scale), int(30*scale))
	draw.Draw(page, red, image.NewUniform(color.RGBA{R: 255, A: 255}), image.Point{}, draw.Src)

	cropped, err := cropFigure(page, [4]float64{10, 70, 60, 90})
	if err != nil {
		t.Fatalf("crop: %v", err)
	}
	decoded, err := png.Decode(bytes.NewReader(cropped))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	wantWidth := int(50 * scale * 1.04)
	if width := decoded.Bounds().Dx(); width < wantWidth-3 || width > wantWidth+3 {
		t.Errorf("width = %d, want about %d", width, wantWidth)
	}
	center := decoded.At(decoded.Bounds().Min.X+decoded.Bounds().Dx()/2, decoded.Bounds().Min.Y+decoded.Bounds().Dy()/2)
	if r, g, _, _ := center.RGBA(); r>>8 != 255 || g>>8 != 0 {
		t.Errorf("the center of the crop should be red, got %v", center)
	}

	if _, err := cropFigure(page, [4]float64{500, 500, 600, 600}); err == nil {
		t.Errorf("a box outside the page cannot be cropped")
	}
}

func TestAttachFiguresReplacesKnownMarkersOnly(t *testing.T) {
	figure := Figure{Number: 3, Page: 1, PNG: []byte("png"), box: [4]float64{0, 0, 100, 50}}
	built, reason := buildProblem(problemOutput{
		Number: "1", Question: "See [[figure 3]] and [[figure 9]] and <script>x</script>", Subtype: SubtypeMCQSingleAnswer,
		Options: []string{"[[figure 3]]", "plain"}, Answers: []string{"A"}, Solution: "Because [[figure 3]].",
		Difficulty: "easy", HasFigure: true, AnswerSource: "pdf",
	}, idSet(testTaxonomy.Topics), idSet(testTaxonomy.Skills))
	if reason != "" {
		t.Fatalf("build: %s", reason)
	}
	problems := []Extracted{*built}

	attachFigures(problems, map[int]Figure{3: figure})

	got := problems[0]
	question := string(meta(got).Question)
	if strings.Contains(question, "[[") || strings.Contains(question, "<script>") {
		t.Errorf("markers or markup left in the question: %s", question)
	}
	if strings.Count(question, "<img src=\"data:image/png;base64,cG5n\"") != 1 || !strings.Contains(question, "width:104pt") {
		t.Errorf("the question should hold figure 3 once, at its width in the PDF: %s", question)
	}
	if options := optionsOf(got); !strings.HasPrefix(options[0], "<img ") || options[1] != "plain" {
		t.Errorf("options = %v", options)
	}
	if !strings.Contains(solutionOf(got), "<img ") {
		t.Errorf("solution = %s", solutionOf(got))
	}
	if !got.HasFigure {
		t.Errorf("a problem with a dropped marker is still missing a figure")
	}

	whole, reason := buildProblem(problemOutput{
		Number: "1", Question: "See [[figure 3]] and [[figure 9]]", Subtype: SubtypeMCQSingleAnswer,
		Options: []string{"a", "b"}, Answers: []string{"A"}, Difficulty: "easy", HasFigure: true, AnswerSource: "pdf",
	}, idSet(testTaxonomy.Topics), idSet(testTaxonomy.Skills))
	if reason != "" {
		t.Fatalf("build: %s", reason)
	}
	complete := []Extracted{*whole}
	attachFigures(complete, map[int]Figure{3: figure, 9: figure})
	if complete[0].HasFigure {
		t.Errorf("a problem that shows all its figures is no longer missing one")
	}

	// with nothing found, the flag stays
	again := []Extracted{*built}
	attachFigures(again, nil)
	if !again[0].HasFigure || strings.Contains(string(meta(again[0]).Question), "[[") {
		t.Errorf("markers of unknown figures should be dropped and the flag kept: %s", meta(again[0]).Question)
	}
}

func TestPromptListsTheFiguresOfTheChunk(t *testing.T) {
	prompt := userPrompt(testTaxonomy, Scope{FirstPage: 3, OwnPages: 2, Figures: []Figure{
		{Number: 7, Page: 3, Where: "at the top, on the left", Before: "Q4. A block", After: "(1) 2 N"},
	}})
	for _, want := range []string{"[[figure 7]]: page 3, at the top, on the left", `ends with "Q4. A block"`, `begins with "(1) 2 N"`} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the prompt lacks %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(userPrompt(testTaxonomy, Scope{}), "figures were found") {
		t.Errorf("no figures, nothing about them")
	}
}

func TestPreviewDoesNotShowMarkers(t *testing.T) {
	if got := preview("Look at [[figure 12]] now"); got != "Look at [figure] now" {
		t.Errorf("preview = %q", got)
	}
}

func TestSolveContentAttachesTheFiguresOfAQuestion(t *testing.T) {
	questions := []Question{
		{Subtype: SubtypeIntegerType, Text: "no figure"},
		{Subtype: SubtypeIntegerType, Text: "Find x in [[figure 5]].", Figures: []Figure{{Number: 5, PNG: []byte("img")}}},
	}

	content := solveContent(questions)

	if len(content) != 3 {
		t.Fatalf("blocks = %d, want the text, a label and the picture", len(content))
	}
	text := content[0].(*types.ContentBlockMemberText).Value
	if !strings.Contains(text, "Find x in [figure 5].") || !strings.Contains(text, "attached as pictures") {
		t.Errorf("text = %s", text)
	}
	if label := content[1].(*types.ContentBlockMemberText).Value; label != "Question 2, figure 5:" {
		t.Errorf("label = %q", label)
	}
	imageBlock := content[2].(*types.ContentBlockMemberImage).Value
	if imageBlock.Format != types.ImageFormatPng || string(imageBlock.Source.(*types.ImageSourceMemberBytes).Value) != "img" {
		t.Errorf("image = %+v", imageBlock)
	}
}

type fakeFinder struct {
	figures []Figure
	err     error
}

func (f fakeFinder) Find(context.Context, []byte) ([]Figure, error) { return f.figures, f.err }

// figureProblem is a problem read from the pages that writes figure 2 into its question and asks for no answer.
func figureProblem(t *testing.T) Extracted {
	t.Helper()
	built, reason := buildProblem(problemOutput{
		Number: "1", Question: "Find x in [[figure 2]].", Subtype: SubtypeIntegerType,
		Difficulty: "easy", HasFigure: true, AnswerSource: "none",
	}, idSet(testTaxonomy.Topics), idSet(testTaxonomy.Skills))
	if reason != "" {
		t.Fatalf("build: %s", reason)
	}
	return *built
}

func TestJobGivesEachChunkItsFiguresAndSolvesWithThem(t *testing.T) {
	extractor := &scriptedExtractor{answer: func(scope Scope) (*Result, error) {
		if scope.FirstPage == 1 {
			return &Result{Problems: []Extracted{figureProblem(t)}}, nil
		}
		return &Result{}, nil
	}}
	extractor.solve = func(_ []Question) ([]Worked, error) {
		return []Worked{{Answers: []string{"7"}, Solution: "See [[figure 2]]."}}, nil
	}
	finder := fakeFinder{figures: []Figure{
		{Number: 1, Page: 1, PNG: []byte("one"), box: [4]float64{0, 0, 10, 10}},
		{Number: 2, Page: 2, PNG: []byte("two"), box: [4]float64{0, 0, 100, 50}},
		{Number: 3, Page: 3, PNG: []byte("three"), box: [4]float64{0, 0, 10, 10}}, // the lookahead page of the first chunk
		{Number: 4, Page: 5, PNG: []byte("four"), box: [4]float64{0, 0, 10, 10}},
	}}
	jobs := NewJobs(extractor).WithFigureFinder(finder)
	id, err := jobs.Start("a@x.org", JobInfo{FileName: "p.pdf"}, makePDF(5), testTaxonomy)
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	snapshot := waitUntilFinished(t, jobs, id, "a@x.org")

	byFirst := map[int][]int{}
	for _, scope := range extractor.scopes {
		for _, figure := range scope.Figures {
			byFirst[scope.FirstPage] = append(byFirst[scope.FirstPage], figure.Number)
		}
	}
	if len(byFirst[1]) != 3 || byFirst[1][2] != 3 || len(byFirst[3]) != 2 || byFirst[3][1] != 4 || len(byFirst[5]) != 1 {
		t.Errorf("figures of each chunk = %v (own pages and the page after them)", byFirst)
	}
	if len(snapshot.Problems) != 1 || len(snapshot.Rejected) != 0 {
		t.Fatalf("problems %d, rejected %+v", len(snapshot.Problems), snapshot.Rejected)
	}
	problem := snapshot.Problems[0]
	if !strings.Contains(string(meta(problem).Question), "<img src=\"data:image/png;base64,") || !strings.Contains(solutionOf(problem), "<img ") {
		t.Errorf("the problem should show its figure: %s / %s", meta(problem).Question, solutionOf(problem))
	}
	if problem.HasFigure || !problem.AnswerSolved {
		t.Errorf("figure shown and answer solved: %+v", problem)
	}

	// the model solving it was shown the figure
	if len(extractor.solved) != 1 || len(extractor.solved[0][0].Figures) != 1 || string(extractor.solved[0][0].Figures[0].PNG) != "two" {
		t.Errorf("solve was asked %+v", extractor.solved)
	}
}

// When the figures cannot be cropped, the PDF is read as it was before and a figure problem without an answer is
// reported, not guessed.
func TestJobWithoutFiguresStillReads(t *testing.T) {
	extractor := &scriptedExtractor{answer: func(Scope) (*Result, error) {
		return &Result{Problems: []Extracted{figureProblem(t)}}, nil
	}}
	jobs := NewJobs(extractor).WithFigureFinder(fakeFinder{err: errors.New("no java")})
	id, err := jobs.Start("a@x.org", JobInfo{FileName: "p.pdf"}, makePDF(1), testTaxonomy)
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	snapshot := waitUntilFinished(t, jobs, id, "a@x.org")

	if snapshot.Err != nil || len(snapshot.Problems) != 0 || len(snapshot.Rejected) != 1 ||
		!strings.Contains(snapshot.Rejected[0].Reason, "depends on a figure") {
		t.Errorf("snapshot = %+v", snapshot)
	}
	if len(extractor.scopes) != 1 || len(extractor.scopes[0].Figures) != 0 {
		t.Errorf("scopes = %+v", extractor.scopes)
	}
}

// A watermark tiled over a page is a grid of pictures of one height. It must not hide, or join, the real figure
// under it, but four pictures of one height, as options can be, are figures.
func TestFiguresDropATiledWatermarkButKeepSameSizedOptions(t *testing.T) {
	elements := []layoutElement{picture(1, [4]float64{36, 600, 268, 680})} // the real figure, under the tiles
	for row := 0; row < 4; row++ {
		for column := 0; column < 4; column++ {
			left := 27 + float64(column)*82
			bottom := 580 + float64(row)*35
			width := 76.0
			if column == 3 {
				width = 63 // the last column is cut narrower
			}
			elements = append(elements, picture(1, [4]float64{left, bottom, left + width, bottom + 19}))
		}
	}

	figures := figuresOf(elements)

	if len(figures) != 1 || figures[0].box != [4]float64{36, 600, 268, 680} {
		t.Errorf("only the real figure should be left, as it was drawn: %+v", figures)
	}

	var options []layoutElement
	for column := 0; column < 4; column++ {
		left := 50 + float64(column)*120
		options = append(options, picture(1, [4]float64{left, 300, left + 100, 380}))
	}
	if got := figuresOf(options); len(got) != 4 {
		t.Errorf("four same-sized options are four figures: %+v", got)
	}
}

// The four pictures that are the options of a problem lie a few points apart in a grid of two by two. They are four
// figures, not one picture, even though the ones in a column are close.
func TestFiguresKeepOptionsApartThatLieAFewPointsApart(t *testing.T) {
	figures := figuresOf([]layoutElement{
		picture(1, [4]float64{52, 666, 158, 699}), picture(1, [4]float64{303, 656, 413, 699}),
		picture(1, [4]float64{52, 617, 163, 651}), picture(1, [4]float64{303, 607, 413, 651}),
	})
	if len(figures) != 4 {
		t.Errorf("found %d figures, want the 4 options: %+v", len(figures), figures)
	}
}

// A scanned page is one picture the size of the page. It is not a figure, and neither is the scanning app's stamp
// on it, but the page is remembered as scanned so that the model can look for the figures on it.
func TestScannedPagesAreFoundAndTheirPicturesLeftOut(t *testing.T) {
	elements := []layoutElement{
		picture(1, [4]float64{0, 25, 595, 842}),    // the scan
		picture(1, [4]float64{385, 10, 538, 27}),   // its stamp
		picture(2, [4]float64{100, 300, 300, 400}), // a real figure on a page of text
		prose(2, 700, "Q1."),
	}
	sizes := map[int][2]float64{1: {595, 842}, 2: {595, 842}}

	kept, scanned := withoutScannedPages(elements, sizes)

	if len(scanned) != 1 || scanned[0] != 1 {
		t.Errorf("scanned pages = %v, want [1]", scanned)
	}
	if figures := figuresOf(kept); len(figures) != 1 || figures[0].Page != 2 {
		t.Errorf("only the figure of page 2 should be left: %+v", figures)
	}
	// with no page sizes nothing is taken for a scan
	if _, scanned := withoutScannedPages(elements, nil); len(scanned) != 0 {
		t.Errorf("scanned pages without sizes = %v", scanned)
	}
}

func TestFiguresOfRegionsCutsWhatTheModelLocated(t *testing.T) {
	scale := figureDPI / 72.0
	page := image.NewRGBA(image.Rect(0, 0, int(200*scale), int(100*scale)))
	draw.Draw(page, page.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)

	figures := figuresOfRegions(4, page, []Region{
		{Label: "question 2: a circuit", Left: 0.1, Top: 0.2, Right: 0.5, Bottom: 0.6},
		{Label: "the whole page", Left: 0, Top: 0, Right: 1, Bottom: 1},
		{Label: "a speck", Left: 0.5, Top: 0.5, Right: 0.51, Bottom: 0.51},
		{Label: "upside down", Left: 0.6, Top: 0.6, Right: 0.5, Bottom: 0.5},
	})

	if len(figures) != 1 {
		t.Fatalf("only the first region is a figure: %+v", figures)
	}
	figure := figures[0]
	if figure.Page != 4 || figure.Label != "question 2: a circuit" || len(figure.PNG) == 0 {
		t.Errorf("figure = %+v", figure)
	}
	// 0.1..0.5 of 200 points across, with the padding on each side
	if figure.box[0] > 20 || figure.box[2] < 100 || figure.box[2] > 105 {
		t.Errorf("box = %v", figure.box)
	}
	// measured from the top in the page, from the bottom in points: 0.2..0.6 down is 40..80 up of 100
	if figure.box[1] > 40 || figure.box[3] < 80 || figure.box[3] > 85 {
		t.Errorf("box = %v", figure.box)
	}
}

func TestParseRegionsKeepsOnlyBoxesThatMakeSense(t *testing.T) {
	regions, err := parseRegions("```json\n" + `{"figures":[
		{"label":"ok","box":[100,200,500,600]},
		{"label":"three numbers","box":[1,2,3]},
		{"label":"outside","box":[0,0,1200,500]},
		{"label":"backwards","box":[500,200,100,600]}]}` + "\n```")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(regions) != 1 || regions[0].Label != "ok" || regions[0].Left != 0.1 || regions[0].Bottom != 0.6 {
		t.Errorf("regions = %+v", regions)
	}
	if _, err := parseRegions("not json"); err == nil {
		t.Errorf("an answer that is not JSON is an error")
	}
}

func TestLocateSendsThePageAndReadsTheBoxes(t *testing.T) {
	extractor, sent := extractorReturning(t, replyWith(t, "stop", `{"figures":[{"label":"question 1","box":[10,20,300,400]}]}`))

	regions, err := extractor.Locate(context.Background(), []byte("page"))
	if err != nil {
		t.Fatalf("locate: %v", err)
	}

	if len(regions) != 1 || regions[0].Label != "question 1" || regions[0].Right != 0.3 {
		t.Errorf("regions = %+v", regions)
	}
	if !strings.Contains(sent.body, "find its figures") {
		t.Errorf("the instructions were not sent: %s", sent.body)
	}
	content := sent.input.Messages[0].Content
	imageBlock, ok := content[0].(*types.ContentBlockMemberImage)
	if !ok || string(imageBlock.Value.Source.(*types.ImageSourceMemberBytes).Value) != "page" {
		t.Errorf("the page picture was not sent: %+v", content)
	}
}

func TestPromptSaysWhatAFigureOnAScannedPageIs(t *testing.T) {
	prompt := userPrompt(testTaxonomy, Scope{FirstPage: 1, OwnPages: 1, Figures: []Figure{
		{Number: 2, Page: 1, Where: "in the middle, on the left", Label: "question 2: a square and a circle"},
	}})
	if !strings.Contains(prompt, "[[figure 2]]: page 1, in the middle, on the left; question 2: a square and a circle") {
		t.Errorf("prompt = %s", prompt)
	}
}

// A page with text is a scan only when one picture covers nearly all of it; a page without any text is one from a
// smaller share, for a scan that is cropped. A diagram that covers more than half of a page of text, but not nearly all of it, is not a scan.
func TestAPageIsScannedByHowMuchOfItIsOnePictureAndWhetherItHasText(t *testing.T) {
	size := map[int][2]float64{1: {600, 800}}
	text := prose(1, 700, "A question.")
	for name, test := range map[string]struct {
		picture layoutElement
		text    bool
		want    bool
	}{
		"nearly the whole page, with recognized text":                    {picture(1, [4]float64{0, 20, 600, 790}), true, true},
		"nearly the whole page, no text":                                 {picture(1, [4]float64{0, 20, 600, 790}), false, true},
		"cropped scan, no text":                                          {picture(1, [4]float64{50, 100, 550, 700}), false, true},
		"diagram covering 60% or more of a page that has text":           {picture(1, [4]float64{50, 100, 550, 700}), true, false},
		"diagram covering 90% of a page that has text, taken for a scan": {picture(1, [4]float64{10, 20, 590, 780}), true, true},
		"a figure of a third of the page":                                {picture(1, [4]float64{100, 300, 500, 500}), false, false},
	} {
		elements := []layoutElement{test.picture}
		if test.text {
			elements = append(elements, text)
		}
		if _, scanned := withoutScannedPages(elements, size); (len(scanned) == 1) != test.want {
			t.Errorf("%s: scanned pages = %v, want scanned %v", name, scanned, test.want)
		}
	}
}

// A solutions section can give a problem's working only as a picture. The entry of the key then carries the figure's
// marker as its solution, and the problem that gets the answer shows the picture as its solution.
func TestASolutionThatIsOnlyAFigureReachesTheProblem(t *testing.T) {
	problems := []Extracted{problemRead(t, "6")}
	key := []KeyEntry{{Number: 6, Answers: []string{"(2)"}, Solution: "[[figure 7]]"}}

	got, rejected := applyKey(problems, nil, key, testTaxonomy, false)
	if len(got) != 1 || len(rejected) != 0 || !slices.Equal(answersOf(got[0]), []string{"2"}) {
		t.Fatalf("the problem should get the answer: %+v %+v", got, rejected)
	}
	if !strings.Contains(solutionOf(got[0]), "[[figure 7]]") {
		t.Fatalf("the solution should hold the marker until the figures are attached: %q", solutionOf(got[0]))
	}

	attachFigures(got, map[int]Figure{7: {Number: 7, Page: 7, PNG: []byte("png"), box: [4]float64{0, 0, 100, 50}}})
	if solution := solutionOf(got[0]); !strings.Contains(solution, "<img ") || strings.Contains(solution, "[[") {
		t.Errorf("the solution should be the picture: %q", solution)
	}
}

// TestMain lets the test binary stand in for Python and pdftoppm, which Find runs as programs.
func TestMain(m *testing.M) {
	if os.Getenv("FIGURE_HELPER") == "1" {
		runFigureHelper()
		return
	}
	os.Exit(m.Run())
}

// runFigureHelper answers like pdftoppm when it is asked to draw a page (page 2 cannot be drawn), and like the layout
// script otherwise: one figure on each of pages 1 to 3.
func runFigureHelper() {
	args := os.Args[1:]
	if !slices.Contains(args, "-singlefile") {
		_, _ = os.Stdout.WriteString(`{"kids":[
			{"type":"picture","page number":1,"bounding box":[100,300,300,400]},
			{"type":"picture","page number":2,"bounding box":[150,500,350,600]},
			{"type":"picture","page number":3,"bounding box":[50,100,250,200]}]}`)
		return
	}
	page, _ := strconv.Atoi(args[slices.Index(args, "-f")+1])
	if page == 2 {
		_, _ = os.Stderr.WriteString("cannot draw this page")
		os.Exit(1)
	}
	blank := image.NewRGBA(image.Rect(0, 0, 1300, 1800))
	var written bytes.Buffer
	_ = png.Encode(&written, blank)
	_ = os.WriteFile(args[len(args)-1]+".png", written.Bytes(), 0o600)
}

// One page that cannot be drawn costs only the figures of that page.
func TestFindKeepsTheFiguresOfOtherPagesWhenOnePageCannotBeDrawn(t *testing.T) {
	t.Setenv("FIGURE_HELPER", "1")
	finder := &ODLFigureFinder{script: "layout", python: os.Args[0], ppm: os.Args[0]}

	figures, err := finder.Find(context.Background(), []byte("%PDF-"))

	if err != nil {
		t.Fatalf("find: %v", err)
	}
	if len(figures) != 2 || figures[0].Page != 1 || figures[1].Page != 3 || figures[0].Number != 1 || figures[1].Number != 2 {
		t.Errorf("want the figures of pages 1 and 3, numbered 1 and 2: %+v", figures)
	}
}

type countingLocator struct{ calls atomic.Int32 }

func (l *countingLocator) Locate(context.Context, []byte) ([]Region, error) {
	l.calls.Add(1)
	return nil, nil
}

// A scanned page that could not be drawn has no picture to look at, so the model is not asked about it.
func TestLocateOnScannedSkipsAPageThatWasNotDrawn(t *testing.T) {
	locator := &countingLocator{}
	finder := &ODLFigureFinder{locator: locator}
	drawn := map[int]drawnPage{2: {png: []byte("page"), image: image.NewRGBA(image.Rect(0, 0, 10, 10))}}

	finder.locateOnScanned(context.Background(), []int{1, 2}, drawn)

	if calls := locator.calls.Load(); calls != 1 {
		t.Errorf("the model was asked %d times, want once, for the page that was drawn", calls)
	}
}
