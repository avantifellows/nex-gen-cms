package extraction

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
)

const (
	// imagesEnvVar sends the pages of the PDF as pictures and not as a document, for the models that Bedrock does not
	// let read a PDF as a document (Qwen3 VL and the Kimi models, for one). Off by default.
	imagesEnvVar    = "BEDROCK_PDF_AS_IMAGES"
	imageDPIEnvVar  = "BEDROCK_PDF_IMAGE_DPI"
	defaultImageDPI = 150
	drawTimeout     = 2 * time.Minute
)

// pdfBlocks is how the PDF reaches the model: as a document, or as one picture per page.
func (e *BedrockExtractor) pdfBlocks(pdf []byte) ([]types.ContentBlock, error) {
	if e.pagesAsImages {
		return pageImageBlocks(pdf, e.imageDPI)
	}
	document := types.DocumentBlock{
		Format: types.DocumentFormatPdf,
		Name:   aws.String(documentName),
		Source: &types.DocumentSourceMemberBytes{Value: pdf},
	}
	if e.citations {
		document.Citations = &types.CitationsConfig{Enabled: aws.Bool(true)}
	}
	return []types.ContentBlock{&types.ContentBlockMemberDocument{Value: document}}, nil
}

// pageImageBlocks draws every page with pdftoppm and returns them in order, each after a line that names it.
func pageImageBlocks(pdf []byte, dpi int) ([]types.ContentBlock, error) {
	pages, err := drawPDFPages(pdf, dpi)
	if err != nil {
		return nil, err
	}
	blocks := []types.ContentBlock{&types.ContentBlockMemberText{
		Value: fmt.Sprintf("The PDF follows as %d pictures, one per page, in order.", len(pages)),
	}}
	for index, png := range pages {
		blocks = append(blocks,
			&types.ContentBlockMemberText{Value: fmt.Sprintf("Page %d:", index+1)},
			&types.ContentBlockMemberImage{Value: types.ImageBlock{
				Format: types.ImageFormatPng,
				Source: &types.ImageSourceMemberBytes{Value: png},
			}})
	}
	return blocks, nil
}

func drawPDFPages(pdf []byte, dpi int) ([][]byte, error) {
	ppm, err := exec.LookPath("pdftoppm")
	if err != nil {
		return nil, fmt.Errorf("pdftoppm (poppler-utils) is needed to send the pages as pictures: %w", err)
	}
	dir, err := os.MkdirTemp("", "pdf-pages-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	source := filepath.Join(dir, "in.pdf")
	if err := os.WriteFile(source, pdf, 0o600); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), drawTimeout)
	defer cancel()
	if output, err := exec.CommandContext(ctx, ppm, "-r", strconv.Itoa(dpi), "-png", source, filepath.Join(dir, "page")).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("drawing the pages: %w: %s", err, output)
	}
	files, err := filepath.Glob(filepath.Join(dir, "page-*.png"))
	if err != nil || len(files) == 0 {
		return nil, fmt.Errorf("drawing the pages gave no pictures")
	}
	// pdftoppm numbers the files with as many digits as the last page has, so the names sort in page order
	sort.Strings(files)
	pages := make([][]byte, 0, len(files))
	for _, file := range files {
		png, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		pages = append(pages, png)
	}
	return pages, nil
}

// imageDPI is the resolution of the page pictures, from BEDROCK_PDF_IMAGE_DPI.
func imageDPI() int {
	if configured, err := strconv.Atoi(os.Getenv(imageDPIEnvVar)); err == nil && configured >= 50 && configured <= 400 {
		return configured
	}
	return defaultImageDPI
}
