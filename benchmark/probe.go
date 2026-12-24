package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/avantifellows/nex-gen-cms/internal/extraction"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
)

// probeModels are the models of ap-south-1 that take images and need no global inference profile, called by the
// profile that keeps them in the region when there is one.
var probeModels = []string{
	"in.anthropic.claude-haiku-5-5", "in.anthropic.claude-haiku-4-5-20251001-v1:0", "in.anthropic.claude-sonnet-5",
	"in.anthropic.claude-sonnet-5-6", "in.anthropic.claude-opus-5",
	"in.openai.gpt-5.6-terra", "in.openai.gpt-5.6-luna",
	"apac.amazon.nova-lite-v1:0", "apac.amazon.nova-pro-v1:0",
	"qwen.qwen3-vl-235b-a22b", "moonshotai.kimi-k2.5", "in.moonshotai.kimi-k3", "in.moonshotai.kimi-k3.1", "zai.glm-5.4",
	"google.gemma-3-27b-it", "google.gemma-3-12b-it", "google.gemma-3-4b-it",
	"mistral.mistral-large-3-675b-instruct", "mistral.ministral-3-14b-instruct", "mistral.ministral-3-8b-instruct",
	"mistral.ministral-3-3b-instruct", "mistral.magistral-small-2509", "nvidia.nemotron-nano-12b-v2",
}

// probe sends a one-page PDF, asking for one word, to each model, to see which accept a PDF as a document.
func probe(pdfPath string) {
	pdf, err := os.ReadFile(pdfPath)
	if err != nil {
		log.Fatal(err)
	}
	chunks, _, err := extraction.SplitPDF(pdf, 1, extraction.MaxPages)
	if err != nil {
		log.Fatal(err)
	}
	cfg, err := awsconfig.LoadDefaultConfig(context.Background(), awsconfig.WithRegion("ap-south-1"))
	if err != nil {
		log.Fatal(err)
	}
	client := bedrockruntime.NewFromConfig(cfg)

	for _, id := range probeModels {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		output, err := client.Converse(ctx, &bedrockruntime.ConverseInput{
			ModelId: aws.String(id),
			Messages: []types.Message{{Role: types.ConversationRoleUser, Content: []types.ContentBlock{
				&types.ContentBlockMemberDocument{Value: types.DocumentBlock{
					Format: types.DocumentFormatPdf, Name: aws.String("problems"),
					Source: &types.DocumentSourceMemberBytes{Value: chunks[0].PDF},
				}},
				&types.ContentBlockMemberText{Value: "Reply with the single word OK."},
			}}},
			InferenceConfig: &types.InferenceConfiguration{MaxTokens: aws.Int32(200)},
		})
		cancel()
		if err != nil {
			message := err.Error()
			if i := strings.LastIndex(message, "Exception:"); i >= 0 {
				message = message[i:]
			}
			fmt.Printf("%-48s NO   %s\n", id, message)
			continue
		}
		in, out := int32(0), int32(0)
		if output.Usage != nil {
			in, out = aws.ToInt32(output.Usage.InputTokens), aws.ToInt32(output.Usage.OutputTokens)
		}
		fmt.Printf("%-48s YES  tokens in=%d out=%d\n", id, in, out)
	}
}
