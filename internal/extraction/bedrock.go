package extraction

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
)

const (
	// DefaultModel reads the PDFs unless BEDROCK_MODEL_ID names another. It is Claude Haiku 5.5 through its India
	// inference profile, which runs in ap-south-1 and ap-south-2, so that the PDFs stay in India. It reads PDFs
	// page by page as images, writes up to 128K tokens and can be held to a schema.
	DefaultModel = "in.anthropic.claude-haiku-5-5"

	modelEnvVar      = "BEDROCK_MODEL_ID"
	maxTokensEnvVar  = "BEDROCK_MAX_OUTPUT_TOKENS"
	citationsEnvVar  = "BEDROCK_PDF_CITATIONS"
	structuredEnvVar = "BEDROCK_STRUCTURED_OUTPUT"
	regionEnvVar     = "AWS_REGION"
	defaultRegion    = "ap-south-1"

	// defaultMaxOutputTokens leaves room for many problems in one reading (a problem takes a few hundred tokens). A
	// model that writes less, such as Qwen3 VL with 8K, needs BEDROCK_MAX_OUTPUT_TOKENS.
	defaultMaxOutputTokens = 32000
	// locateMaxTokens is plenty for the few boxes of one page.
	locateMaxTokens = 2000

	// credentialsTimeout is how long the start of the server waits to find out whether there are AWS credentials.
	credentialsTimeout = 5 * time.Second

	// documentName is the name Bedrock is given for the PDF. It only allows letters, digits, spaces, hyphens and
	// brackets, and the PDF's own name could hold anything, so it is not used.
	documentName = "problems"
)

// converser is the part of the Bedrock client that is used, so that a test can stand in for Bedrock.
type converser interface {
	Converse(ctx context.Context, params *bedrockruntime.ConverseInput, optFns ...func(*bedrockruntime.Options)) (*bedrockruntime.ConverseOutput, error)
}

// BedrockExtractor reads PDFs with a model served by Amazon Bedrock.
type BedrockExtractor struct {
	client    converser
	modelID   string
	maxTokens int32
	// citations turns on citations for the PDF. For Claude that is what makes Bedrock show the model the pages as
	// images, formulas and figures included, and not only the text that can be extracted from them.
	citations bool
	// structured holds the answer to the schema in the request itself. Claude takes either this or citations, not
	// both, so it is off unless asked for, and the schema is then given in the instructions and checked afterwards.
	structured bool
}

// NewBedrockExtractor returns an extractor that calls Bedrock with the credentials of the server (its instance role
// on AWS), or nil when there are none, so that a server without them still runs and only says that PDF reading is
// not set up. It returns the interface, so that the nil can be compared with a plain nil.
func NewBedrockExtractor() Extractor {
	region := os.Getenv(regionEnvVar)
	if region == "" {
		region = defaultRegion
	}

	ctx, cancel := context.WithTimeout(context.Background(), credentialsTimeout)
	defer cancel()
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err == nil {
		_, err = cfg.Credentials.Retrieve(ctx)
	}
	if err != nil {
		log.Printf("bulk upload: PDF reading is off, no AWS credentials for Amazon Bedrock: %v", err)
		return nil
	}
	return newBedrockExtractor(bedrockruntime.NewFromConfig(cfg))
}

func newBedrockExtractor(client converser) *BedrockExtractor {
	model := os.Getenv(modelEnvVar)
	if model == "" {
		model = DefaultModel
	}
	maxTokens := int32(defaultMaxOutputTokens)
	if configured, err := strconv.Atoi(os.Getenv(maxTokensEnvVar)); err == nil && configured > 0 {
		maxTokens = int32(configured)
	}
	return &BedrockExtractor{
		client: client, modelID: model, maxTokens: maxTokens,
		citations:  switchedOn(citationsEnvVar, true),
		structured: switchedOn(structuredEnvVar, false),
	}
}

// switchedOn reads an on/off setting from the environment: "on", "true" or "1" is on, "off", "false" or "0" is off,
// and anything else, or nothing, is the default.
func switchedOn(name string, byDefault bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "on", "true", "1":
		return true
	case "off", "false", "0":
		return false
	}
	return byDefault
}

// answerFormat gives the call its schema: in the request when enforce is set, otherwise at the end of the
// instructions. It returns the instructions to use.
func (e *BedrockExtractor) answerFormat(input *bedrockruntime.ConverseInput, schema map[string]any, instructions string, enforce bool) (string, error) {
	if !enforce {
		instruction, err := schemaInstruction(schema)
		return instructions + instruction, err
	}
	encoded, err := json.Marshal(schema)
	if err != nil {
		return "", err
	}
	input.OutputConfig = &types.OutputConfig{TextFormat: &types.OutputFormat{
		Type: types.OutputFormatTypeJsonSchema,
		Structure: &types.OutputFormatStructureMemberJsonSchema{Value: types.JsonSchemaDefinition{
			Name: aws.String("problems"), Schema: aws.String(string(encoded)),
		}},
	}}
	return instructions, nil
}

// enforcesWithoutPDF is whether a call that sends no PDF holds the answer to its schema. Citations are what keeps the
// schema out of the PDF call, and without a PDF there are none, so a model that reads with citations can be held to it.
func (e *BedrockExtractor) enforcesWithoutPDF() bool { return e.structured || e.citations }

// Extract sends the PDF to the model and checks what comes back against the taxonomy.
func (e *BedrockExtractor) Extract(ctx context.Context, pdf []byte, taxonomy Taxonomy, scope Scope) (*Result, error) {
	input, err := e.extractInput(pdf, taxonomy, scope)
	if err != nil {
		return nil, err
	}
	text, err := e.send(ctx, input)
	if err != nil {
		return nil, err
	}

	out, err := parseOutput(text)
	if err != nil {
		return nil, fmt.Errorf("reading the model's answer: %w", err)
	}
	return buildResult(*out, taxonomy), nil
}

// extractInput builds the call: the instructions, then the PDF and what to do with it. The topic and skill ids can
// only be ones of this chapter, and they are checked again afterwards.
func (e *BedrockExtractor) extractInput(pdf []byte, taxonomy Taxonomy, scope Scope) (*bedrockruntime.ConverseInput, error) {
	document := types.DocumentBlock{
		Format: types.DocumentFormatPdf,
		Name:   aws.String(documentName),
		Source: &types.DocumentSourceMemberBytes{Value: pdf},
	}
	if e.citations {
		document.Citations = &types.CitationsConfig{Enabled: aws.Bool(true)}
	}
	input := &bedrockruntime.ConverseInput{
		ModelId: aws.String(e.modelID),
		Messages: []types.Message{{
			Role: types.ConversationRoleUser,
			Content: []types.ContentBlock{
				&types.ContentBlockMemberDocument{Value: document},
				&types.ContentBlockMemberText{Value: userPrompt(taxonomy, scope)},
			},
		}},
		InferenceConfig: &types.InferenceConfiguration{MaxTokens: aws.Int32(e.maxTokens)},
	}
	instructions, err := e.answerFormat(input, outputSchema(taxonomy), systemPrompt, e.structured)
	if err != nil {
		return nil, fmt.Errorf("building the request: %w", err)
	}
	input.System = []types.SystemContentBlock{&types.SystemContentBlockMemberText{Value: instructions}}
	return input, nil
}

// send makes one call and returns the model's text, once it is known that the model finished and was not stopped.
func (e *BedrockExtractor) send(ctx context.Context, input *bedrockruntime.ConverseInput) (string, error) {
	output, err := e.client.Converse(ctx, input)
	if err != nil {
		return "", fmt.Errorf("asking Amazon Bedrock to read the PDF: %w", err)
	}

	// logged first: a call that was stopped is billed too
	if output.Usage != nil {
		log.Printf("bulk upload: model=%s input_tokens=%d output_tokens=%d", e.modelID,
			aws.ToInt32(output.Usage.InputTokens), aws.ToInt32(output.Usage.OutputTokens))
	}

	switch output.StopReason {
	case types.StopReasonContentFiltered, types.StopReasonGuardrailIntervened:
		return "", fmt.Errorf("%w: the model declined", ErrRefused)
	case types.StopReasonMaxTokens:
		return "", ErrTooLong
	}

	message, ok := output.Output.(*types.ConverseOutputMemberMessage)
	if !ok {
		return "", errors.New("the answer from Amazon Bedrock has no message")
	}
	var text strings.Builder
	for _, block := range message.Value.Content {
		switch part := block.(type) {
		case *types.ContentBlockMemberText:
			text.WriteString(part.Value)
		case *types.ContentBlockMemberCitationsContent:
			// with citations on, the model's text comes in pieces that each point to a place in the PDF
			for _, piece := range part.Value.Content {
				if generated, ok := piece.(*types.CitationGeneratedContentMemberText); ok {
					text.WriteString(generated.Value)
				}
			}
		}
		// anything else, such as the model's reasoning, is not part of the answer
	}
	return text.String(), nil
}

// Solve asks the model to work out the answers of questions whose PDF gives none. The questions are sent as text,
// a few at a time, and each answer comes back in the order asked.
func (e *BedrockExtractor) Solve(ctx context.Context, questions []Question) ([]Worked, error) {
	worked := make([]Worked, 0, len(questions))
	for start := 0; start < len(questions); start += maxQuestionsPerSolve {
		batch := questions[start:min(start+maxQuestionsPerSolve, len(questions))]
		answers, err := e.solveBatch(ctx, batch)
		if err != nil {
			return nil, err
		}
		worked = append(worked, answers...)
	}
	return worked, nil
}

func (e *BedrockExtractor) solveBatch(ctx context.Context, questions []Question) ([]Worked, error) {
	input := &bedrockruntime.ConverseInput{
		ModelId: aws.String(e.modelID),
		Messages: []types.Message{{
			Role:    types.ConversationRoleUser,
			Content: solveContent(questions),
		}},
		InferenceConfig: &types.InferenceConfiguration{MaxTokens: aws.Int32(e.maxTokens)},
	}
	instructions, err := e.answerFormat(input, solveSchema(), solveSystemPrompt, e.enforcesWithoutPDF())
	if err != nil {
		return nil, fmt.Errorf("building the request: %w", err)
	}
	input.System = []types.SystemContentBlock{&types.SystemContentBlockMemberText{Value: instructions}}

	text, err := e.send(ctx, input)
	if err != nil {
		return nil, err
	}
	return parseSolved(text, len(questions))
}

// solveContent is what the model is asked to answer: the questions as text, then the pictures of the questions
// that have figures, each named by its number.
func solveContent(questions []Question) []types.ContentBlock {
	content := []types.ContentBlock{&types.ContentBlockMemberText{Value: solvePrompt(questions)}}
	for index, question := range questions {
		for _, figure := range question.Figures {
			content = append(content,
				&types.ContentBlockMemberText{Value: fmt.Sprintf("Question %d, figure %d:", index+1, figure.Number)},
				&types.ContentBlockMemberImage{Value: types.ImageBlock{
					Format: types.ImageFormatPng,
					Source: &types.ImageSourceMemberBytes{Value: figure.PNG},
				}})
		}
	}
	return content
}

// Locate asks the model where the figures are on the picture of a page, which is how the figures of a scanned page
// are found, since the PDF itself holds nothing but a picture of the whole page.
func (e *BedrockExtractor) Locate(ctx context.Context, page []byte) ([]Region, error) {
	input := &bedrockruntime.ConverseInput{
		ModelId: aws.String(e.modelID),
		Messages: []types.Message{{
			Role: types.ConversationRoleUser,
			Content: []types.ContentBlock{
				&types.ContentBlockMemberImage{Value: types.ImageBlock{
					Format: types.ImageFormatPng,
					Source: &types.ImageSourceMemberBytes{Value: page},
				}},
				&types.ContentBlockMemberText{Value: "Find the figures on this page."},
			},
		}},
		InferenceConfig: &types.InferenceConfiguration{MaxTokens: aws.Int32(locateMaxTokens)},
	}
	instructions, err := e.answerFormat(input, locateSchema(), locateSystemPrompt, e.enforcesWithoutPDF())
	if err != nil {
		return nil, fmt.Errorf("building the request: %w", err)
	}
	input.System = []types.SystemContentBlock{&types.SystemContentBlockMemberText{Value: instructions}}

	text, err := e.send(ctx, input)
	if err != nil {
		return nil, err
	}
	return parseRegions(text)
}
