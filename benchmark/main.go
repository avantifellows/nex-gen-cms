// Command benchmark compares models on reading PDFs of problems with the real extraction pipeline. It never saves
// anything to the database. Run it from the repository root:
//
//	go run ./benchmark check  -pdf "<one pdf>"            one cheap call per model, to see which can read a PDF
//	go run ./benchmark run    -pdf "<a.pdf>" -pdf "<b.pdf>" -runs 2
//	go run ./benchmark report                             builds benchmark-results/report.html
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/avantifellows/nex-gen-cms/internal/extraction"
)

// ModelConfig is one model to compare. Prices are per million tokens, and 0 means unknown.
type ModelConfig struct {
	Name       string `json:"name"`
	ID         string `json:"id"`
	MaxTokens  int    `json:"maxTokens"`
	Citations  bool   `json:"citations"`
	AsImages   bool   `json:"asImages"`
	ImageDPI   int    `json:"imageDPI"`
	Structured bool   `json:"structured"`
	// Incompatible says why the model cannot be used with the pipeline; the report then shows this instead of scores.
	Incompatible string  `json:"incompatible"`
	InputPer1M   float64 `json:"inputPer1M"`
	OutputPer1M  float64 `json:"outputPer1M"`
}

// ProblemOut is a problem as a model read it.
type ProblemOut struct {
	Number     int
	Pages      string
	Subtype    string
	Difficulty string
	Question   string // HTML, as the editor would save it
	Options    []string
	Answers    []string
	Solution   string
	HasFigure  bool
	Solved     bool
}

type RejectedOut struct {
	Number  int
	Pages   string
	Reason  string
	Preview string
}

type ChunkOut struct {
	Pages  string
	Failed bool
	Err    string
}

// RunResult is one model reading one PDF once.
type RunResult struct {
	Model        string
	ModelID      string
	PDF          string
	Run          int
	Problems     []ProblemOut
	Rejected     []RejectedOut
	Chunks       []ChunkOut
	JobErr       string
	Seconds      float64
	Calls        int
	InputTokens  int
	OutputTokens int
}

// usageLog adds up the token usage that the extractor logs for each call, since it reports it nowhere else.
type usageLog struct {
	mu             sync.Mutex
	calls, in, out int
	partial        string
	pattern        *regexp.Regexp
}

func newUsageLog() *usageLog {
	return &usageLog{pattern: regexp.MustCompile(`input_tokens=(\d+) output_tokens=(\d+)`)}
}

func (u *usageLog) Write(p []byte) (int, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, found := range u.pattern.FindAllStringSubmatch(string(p), -1) {
		in, _ := strconv.Atoi(found[1])
		out, _ := strconv.Atoi(found[2])
		u.calls++
		u.in += in
		u.out += out
	}
	return len(p), nil
}

func (u *usageLog) reset() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls, u.in, u.out = 0, 0, 0
}

func (u *usageLog) get() (calls, in, out int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls, u.in, u.out
}

type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

func main() {
	if len(os.Args) < 2 {
		fmt.Println("usage: benchmark check|run|report [flags]")
		os.Exit(2)
	}
	command := os.Args[1]
	flags := flag.NewFlagSet(command, flag.ExitOnError)
	var pdfs listFlag
	flags.Var(&pdfs, "pdf", "a PDF to read (repeat for more)")
	modelsPath := flags.String("models", "benchmark/models.json", "the models to compare")
	goldPath := flags.String("gold", "benchmark/gold.json", "the expected problems")
	out := flags.String("out", "benchmark-results", "where results go (keep it out of git)")
	runs := flags.Int("runs", 2, "how many times each model reads each PDF")
	only := flags.String("only", "", "only the models whose name contains this")
	_ = flags.Parse(os.Args[2:])

	models, err := loadModels(*modelsPath, *only)
	if err != nil {
		log.Fatal(err)
	}

	switch command {
	case "check":
		if len(pdfs) == 0 {
			log.Fatal("give one -pdf")
		}
		check(models, pdfs[0])
	case "run":
		if len(pdfs) == 0 {
			log.Fatal("give at least one -pdf")
		}
		run(models, pdfs, *out, *runs)
	case "probe":
		if len(pdfs) == 0 {
			log.Fatal("give one -pdf")
		}
		probe(pdfs[0])
	case "report":
		if err := report(*out, *goldPath, loadAllModels(*modelsPath)); err != nil {
			log.Fatal(err)
		}
	default:
		log.Fatalf("unknown command %q", command)
	}
}

func loadAllModels(path string) []ModelConfig {
	models, _ := loadModels(path, "")
	return models
}

func loadModels(path, only string) ([]ModelConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var all []ModelConfig
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var models []ModelConfig
	for _, model := range all {
		if only == "" || strings.Contains(strings.ToLower(model.Name), strings.ToLower(only)) {
			models = append(models, model)
		}
	}
	return models, nil
}

// use points the extractor at a model, since it reads its settings from the environment.
func use(model ModelConfig) {
	os.Setenv("BEDROCK_MODEL_ID", model.ID)
	os.Setenv("BEDROCK_MAX_OUTPUT_TOKENS", strconv.Itoa(model.MaxTokens))
	if model.Citations {
		os.Setenv("BEDROCK_PDF_CITATIONS", "on")
	} else {
		os.Setenv("BEDROCK_PDF_CITATIONS", "off")
	}
	if model.Structured {
		os.Setenv("BEDROCK_STRUCTURED_OUTPUT", "on")
	} else {
		os.Setenv("BEDROCK_STRUCTURED_OUTPUT", "off")
	}
	os.Setenv("BEDROCK_PDF_IMAGE_DPI", strconv.Itoa(model.ImageDPI))
	if model.AsImages {
		os.Setenv("BEDROCK_PDF_AS_IMAGES", "on")
	} else {
		os.Setenv("BEDROCK_PDF_AS_IMAGES", "off")
	}
}

// check makes one call per model, on the first chunk of the PDF, to see that the model takes the PDF at all.
func check(models []ModelConfig, pdfPath string) {
	pdf, err := os.ReadFile(pdfPath)
	if err != nil {
		log.Fatal(err)
	}
	chunks, _, err := extraction.SplitPDF(pdf, extraction.PagesPerChunk, extraction.MaxPages)
	if err != nil {
		log.Fatal(err)
	}
	usage := newUsageLog()
	log.SetOutput(io.MultiWriter(os.Stderr, usage))

	for _, model := range models {
		fmt.Printf("\n== %s (%s)\n", model.Name, model.ID)
		use(model)
		extractor := extraction.NewBedrockExtractor()
		if extractor == nil {
			log.Fatal("no AWS credentials")
		}
		usage.reset()
		started := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		result, err := extractor.Extract(ctx, chunks[0].PDF, extraction.Taxonomy{}, chunks[0].Scope())
		cancel()
		_, in, outTokens := usage.get()
		fmt.Printf("   time %.1fs, tokens in=%d out=%d\n", time.Since(started).Seconds(), in, outTokens)
		if err != nil {
			fmt.Printf("   FAILED: %v\n", err)
			continue
		}
		fmt.Printf("   OK: %d problems, %d rejected\n", len(result.Problems), len(result.Rejected))
		for _, problem := range result.Problems {
			fmt.Printf("     Q%d %s answers=%v figure=%v\n", problem.Number, problem.Problem.Subtype,
				problem.Problem.LangVersions[0].MetaData.Answers, problem.HasFigure)
		}
		for _, rejected := range result.Rejected {
			fmt.Printf("     rejected Q%d: %s\n", rejected.Number, rejected.Reason)
		}
	}
}

func run(models []ModelConfig, pdfPaths []string, out string, runs int) {
	if err := os.MkdirAll(filepath.Join(out, "runs"), 0o755); err != nil {
		log.Fatal(err)
	}
	usage := newUsageLog()
	log.SetOutput(io.MultiWriter(os.Stderr, usage))

	for _, path := range pdfPaths {
		renderPages(path, out)
	}
	for _, model := range models {
		for _, path := range pdfPaths {
			pdf, err := os.ReadFile(path)
			if err != nil {
				log.Fatal(err)
			}
			for n := 1; n <= runs; n++ {
				name := fmt.Sprintf("%s__%s__run%d.json", slug(model.Name), slug(filepath.Base(path)), n)
				if _, err := os.Stat(filepath.Join(out, "runs", name)); err == nil {
					fmt.Printf("\n== %s reads %s (run %d): already done, skipped\n", model.Name, filepath.Base(path), n)
					continue
				}
				fmt.Printf("\n== %s reads %s (run %d)\n", model.Name, filepath.Base(path), n)
				result := readOnce(model, filepath.Base(path), pdf, usage)
				result.Run = n
				fmt.Printf("   %d problems, %d rejected, %d calls, in=%d out=%d, %.0fs %s\n", len(result.Problems),
					len(result.Rejected), result.Calls, result.InputTokens, result.OutputTokens, result.Seconds, result.JobErr)
				data, _ := json.MarshalIndent(result, "", "  ")
				if err := os.WriteFile(filepath.Join(out, "runs", name), data, 0o644); err != nil {
					log.Fatal(err)
				}
			}
		}
	}
}

// readOnce reads a PDF the way the Bulk Upload screen does: in chunks, with the answer key matched and the
// figures cropped.
func readOnce(model ModelConfig, name string, pdf []byte, usage *usageLog) RunResult {
	result := RunResult{Model: model.Name, ModelID: model.ID, PDF: name}
	use(model)
	extractor := extraction.NewBedrockExtractor()
	if extractor == nil {
		result.JobErr = "no AWS credentials"
		return result
	}
	jobs := extraction.NewJobs(extractor)
	if finder := extraction.NewODLFigureFinder(); finder != nil {
		if locator, ok := extractor.(extraction.FigureLocator); ok {
			finder.WithLocator(locator)
		}
		jobs.WithFigureFinder(finder)
	} else {
		fmt.Println("   (figures are not cropped: OpenDataLoader or pdftoppm is missing)")
	}

	usage.reset()
	started := time.Now()
	id, err := jobs.Start("benchmark", extraction.JobInfo{FileName: name, SizeBytes: int64(len(pdf))}, pdf, extraction.Taxonomy{})
	if err != nil {
		result.JobErr = err.Error()
		return result
	}
	var snapshot *extraction.Snapshot
	for time.Since(started) < 25*time.Minute {
		time.Sleep(2 * time.Second)
		if snapshot, _ = jobs.Get(id, "benchmark"); snapshot != nil && snapshot.Finished {
			break
		}
	}
	result.Seconds = time.Since(started).Seconds()
	result.Calls, result.InputTokens, result.OutputTokens = usage.get()
	if snapshot == nil || !snapshot.Finished {
		result.JobErr = "did not finish in time"
		return result
	}
	if snapshot.Err != nil {
		result.JobErr = snapshot.Err.Error()
	}
	for _, chunk := range snapshot.Chunks {
		c := ChunkOut{Pages: chunk.Pages, Failed: chunk.State == extraction.ChunkFailed}
		if chunk.Err != nil {
			c.Err = chunk.Err.Error()
		}
		result.Chunks = append(result.Chunks, c)
	}
	for _, problem := range snapshot.Problems {
		content := problem.Problem.LangVersions[0].MetaData
		out := ProblemOut{
			Number: problem.Number, Pages: problem.Pages, Subtype: problem.Problem.Subtype,
			Difficulty: problem.Problem.DifficultyLevel, Question: string(content.Question), Answers: content.Answers,
			HasFigure: problem.HasFigure, Solved: problem.AnswerSolved,
		}
		for _, option := range content.Options {
			out.Options = append(out.Options, string(option))
		}
		if len(content.Solutions) > 0 {
			out.Solution = string(content.Solutions[0].Value)
		}
		result.Problems = append(result.Problems, out)
	}
	for _, rejected := range snapshot.Rejected {
		result.Rejected = append(result.Rejected, RejectedOut{rejected.Number, rejected.Pages, rejected.Reason, rejected.Preview})
	}
	return result
}

// renderPages draws each page of the PDF as a picture for the report.
func renderPages(pdfPath, out string) {
	dir := filepath.Join(out, "pages", slug(filepath.Base(pdfPath)))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Fatal(err)
	}
	cmd := exec.Command("pdftoppm", "-r", "80", "-png", pdfPath, filepath.Join(dir, "p"))
	if output, err := cmd.CombinedOutput(); err != nil {
		fmt.Printf("   (page pictures not made: %v %s)\n", err, output)
	}
}

var nonWord = regexp.MustCompile(`[^a-z0-9]+`)

func slug(text string) string {
	return strings.Trim(nonWord.ReplaceAllString(strings.ToLower(text), "-"), "-")
}
