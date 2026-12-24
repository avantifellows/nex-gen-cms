package extraction

import (
	"context"
	"os/exec"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
)

func countBlocks(input []types.ContentBlock) (documents, images int) {
	for _, block := range input {
		switch block.(type) {
		case *types.ContentBlockMemberDocument:
			documents++
		case *types.ContentBlockMemberImage:
			images++
		}
	}
	return documents, images
}

func TestPagesAsImagesSendsOnePicturePerPageAndNoDocument(t *testing.T) {
	if _, err := exec.LookPath("pdftoppm"); err != nil {
		t.Skip("pdftoppm is not installed")
	}
	t.Setenv(imagesEnvVar, "on")
	t.Setenv(imageDPIEnvVar, "72")
	extractor, sent := extractorReturning(t, answerWith(t))

	if _, err := extractor.Extract(context.Background(), makePDF(3), testTaxonomy, Scope{}); err != nil {
		t.Fatalf("extract: %v", err)
	}

	documents, images := countBlocks(sent.input.Messages[0].Content)
	if documents != 0 || images != 3 {
		t.Errorf("sent %d documents and %d pictures, want no document and 3 pictures", documents, images)
	}
}

func TestPDFIsSentAsADocumentUnlessImagesAreAskedFor(t *testing.T) {
	t.Setenv(imagesEnvVar, "")
	extractor, sent := extractorReturning(t, answerWith(t))

	if _, err := extractor.Extract(context.Background(), makePDF(2), testTaxonomy, Scope{}); err != nil {
		t.Fatalf("extract: %v", err)
	}

	documents, images := countBlocks(sent.input.Messages[0].Content)
	if documents != 1 || images != 0 {
		t.Errorf("sent %d documents and %d pictures, want 1 document and no picture", documents, images)
	}
}

func TestImageResolutionTakesAValueInRangeOrTheDefault(t *testing.T) {
	for value, want := range map[string]int{"": defaultImageDPI, "200": 200, "10": defaultImageDPI, "9000": defaultImageDPI, "sharp": defaultImageDPI} {
		t.Setenv(imageDPIEnvVar, value)
		if got := imageDPI(); got != want {
			t.Errorf("BEDROCK_PDF_IMAGE_DPI=%q gives %d, want %d", value, got, want)
		}
	}
}
