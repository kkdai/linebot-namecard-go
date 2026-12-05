package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/kkdai/linebot-namecard-go/eval"
	"github.com/kkdai/linebot-namecard-go/internal/config"
	"github.com/kkdai/linebot-namecard-go/internal/gemini"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "ocr-eval error: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("ocr-eval", flag.ContinueOnError)
	dir := fs.String("dir", "eval/cards", "directory containing card test cases")
	projectID := fs.String("project", firstNonEmpty(os.Getenv("PROJECT_ID"), os.Getenv("GOOGLE_CLOUD_PROJECT")), "GCP Project ID (defaults to PROJECT_ID or GOOGLE_CLOUD_PROJECT)")
	location := fs.String("location", firstNonEmpty(os.Getenv("LOCATION"), "global"), "Vertex AI location (defaults to LOCATION or global)")
	modelName := fs.String("model", config.GeminiModelName, "Gemini model name")
	minScore := fs.Float64("min-score", 0, "minimum overall accuracy percentage (0-100); 0 disables threshold check")
	timeout := fs.Duration("timeout", 2*time.Minute, "overall evaluation timeout")

	if err := fs.Parse(args); err != nil {
		return err
	}

	if strings.TrimSpace(*projectID) == "" {
		return errors.New("missing GCP project ID: set PROJECT_ID (or GOOGLE_CLOUD_PROJECT) or pass -project; also ensure ADC is configured via `gcloud auth application-default login` or GOOGLE_APPLICATION_CREDENTIALS")
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	// Validate explicit credential file path early if provided.
	if err := checkCredentialPath(); err != nil {
		return err
	}

	client, err := gemini.NewGenAIClient(ctx, *projectID, *location)
	if err != nil {
		return fmt.Errorf("failed to initialize Gemini Vertex AI client (check GCP credentials / ADC): %w\nRun `gcloud auth application-default login` or set GOOGLE_APPLICATION_CREDENTIALS=/path/to/service-account.json", err)
	}
	client.ModelName = *modelName

	cases, err := eval.LoadTestCases(*dir)
	if err != nil {
		return err
	}

	report, err := eval.EvaluateCases(ctx, client, cases)
	if err != nil {
		return err
	}

	eval.FormatReport(os.Stdout, report)

	if *minScore > 0 && report.OverallAccuracy() < *minScore {
		return fmt.Errorf("overall accuracy %.1f%% is below required threshold %.1f%%", report.OverallAccuracy(), *minScore)
	}
	return nil
}

func checkCredentialPath() error {
	if credPath := os.Getenv("GOOGLE_APPLICATION_CREDENTIALS"); credPath != "" {
		if _, err := os.Stat(credPath); err != nil {
			return fmt.Errorf("GOOGLE_APPLICATION_CREDENTIALS=%q is not readable: %w\nRun `gcloud auth application-default login` or set GOOGLE_APPLICATION_CREDENTIALS to a valid service account JSON file", credPath, err)
		}
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
