package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"unicode"

	"github.com/kkdai/linebot-namecard-go/internal/config"
	"github.com/kkdai/linebot-namecard-go/internal/gemini"
	"github.com/kkdai/linebot-namecard-go/internal/models"
)

// Fields lists the evaluated namecard fields in display order.
var Fields = []string{"name", "title", "company", "phone", "email", "address"}

// ExpectedCard holds the ground-truth OCR fields for a test card.
type ExpectedCard struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	Company string `json:"company"`
	Phone   string `json:"phone"`
	Email   string `json:"email"`
	Address string `json:"address"`
}

// FieldValue returns the value of the named field.
func (c ExpectedCard) FieldValue(field string) string {
	switch field {
	case "name":
		return c.Name
	case "title":
		return c.Title
	case "company":
		return c.Company
	case "phone":
		return c.Phone
	case "email":
		return c.Email
	case "address":
		return c.Address
	default:
		return ""
	}
}

// FromNamecard converts a parsed models.Namecard into an ExpectedCard.
func FromNamecard(n models.Namecard) ExpectedCard {
	return ExpectedCard{
		Name:    n.Name,
		Title:   n.Title,
		Company: n.Company,
		Phone:   n.Phone,
		Email:   n.Email,
		Address: n.Address,
	}
}

// TestCase represents one card directory containing 1 or 2 images and expected.json.
type TestCase struct {
	Name       string
	ImagePaths []string
	Expected   ExpectedCard
}

// FieldResult stores the comparison result for a single field.
type FieldResult struct {
	Field        string
	Expected     string
	Actual       string
	NormExpected string
	NormActual   string
	Match        bool
}

// CaseResult stores the evaluation outcome for one TestCase.
type CaseResult struct {
	Name    string
	Fields  []FieldResult
	Matched int
	Total   int
	Error   error
}

// FieldStats aggregates accuracy for one field across all cases.
type FieldStats struct {
	Field   string
	Matched int
	Total   int
}

// Accuracy returns the match percentage in [0, 100].
func (s FieldStats) Accuracy() float64 {
	if s.Total == 0 {
		return 0
	}
	return float64(s.Matched) * 100 / float64(s.Total)
}

// Report aggregates evaluation results across all test cases.
type Report struct {
	Cases        []CaseResult
	FieldStats   []FieldStats
	TotalMatched int
	TotalFields  int
}

// OverallAccuracy returns the overall match percentage in [0, 100].
func (r *Report) OverallAccuracy() float64 {
	if r.TotalFields == 0 {
		return 0
	}
	return float64(r.TotalMatched) * 100 / float64(r.TotalFields)
}

// LoadTestCases scans dir for subdirectories containing expected.json and 1-2 card images (.jpg/.jpeg/.png).
func LoadTestCases(dir string) ([]TestCase, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read eval directory %q: %w", dir, err)
	}

	var cases []TestCase
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		caseDir := filepath.Join(dir, entry.Name())
		expectedPath := filepath.Join(caseDir, "expected.json")
		raw, err := os.ReadFile(expectedPath)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("read %s: %w", expectedPath, err)
		}

		var expected ExpectedCard
		if err := json.Unmarshal(raw, &expected); err != nil {
			return nil, fmt.Errorf("parse %s: %w", expectedPath, err)
		}

		images, err := findCardImages(caseDir)
		if err != nil {
			return nil, fmt.Errorf("load images in %s: %w", caseDir, err)
		}
		if len(images) == 0 {
			return nil, fmt.Errorf("case %q has expected.json but no image files (.jpg/.jpeg/.png)", entry.Name())
		}
		if len(images) > 2 {
			return nil, fmt.Errorf("case %q has %d images; at most 2 (front/back) are supported", entry.Name(), len(images))
		}

		cases = append(cases, TestCase{
			Name:       entry.Name(),
			ImagePaths: images,
			Expected:   expected,
		})
	}

	sort.Slice(cases, func(i, j int) bool {
		return cases[i].Name < cases[j].Name
	})

	if len(cases) == 0 {
		return nil, fmt.Errorf("no valid test cases found in %q", dir)
	}
	return cases, nil
}

func findCardImages(caseDir string) ([]string, error) {
	entries, err := os.ReadDir(caseDir)
	if err != nil {
		return nil, err
	}

	var frontPath, backPath string
	var others []string

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(entry.Name()))
		if ext != ".jpg" && ext != ".jpeg" && ext != ".png" {
			continue
		}
		fullPath := filepath.Join(caseDir, entry.Name())
		stem := strings.ToLower(strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name())))
		switch stem {
		case "front":
			frontPath = fullPath
		case "back":
			backPath = fullPath
		default:
			others = append(others, fullPath)
		}
	}

	sort.Strings(others)
	var ordered []string
	if frontPath != "" {
		ordered = append(ordered, frontPath)
	}
	if backPath != "" {
		ordered = append(ordered, backPath)
	}
	ordered = append(ordered, others...)
	return ordered, nil
}

// NormalizeField normalizes an OCR field value prior to comparison.
func NormalizeField(field, value string) string {
	s := toHalfWidth(value)
	s = collapseSpaces(s)
	lower := strings.ToLower(s)
	if lower == "" || lower == "n/a" || lower == "na" || lower == "none" || lower == "-" {
		return "n/a"
	}

	switch field {
	case "email":
		return strings.ReplaceAll(lower, " ", "")
	case "phone":
		return normalizePhone(lower)
	default:
		return strings.Trim(lower, ",.")
	}
}

func toHalfWidth(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\u3000':
			b.WriteByte(' ')
		case r >= '\uFF01' && r <= '\uFF5E':
			b.WriteRune(r - 0xFEE0)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func normalizePhone(s string) string {
	// Normalize common extension markers to comma.
	replacer := strings.NewReplacer(
		"ext.", ",",
		"ext", ",",
		"分機", ",",
		"x", ",",
	)
	s = replacer.Replace(s)

	var b strings.Builder
	b.Grow(len(s))
	prevComma := false
	for _, r := range s {
		switch {
		case unicode.IsDigit(r):
			b.WriteRune(r)
			prevComma = false
		case r == ',':
			if b.Len() > 0 && !prevComma {
				b.WriteByte(',')
				prevComma = true
			}
		}
	}
	out := strings.TrimRight(b.String(), ",")
	// Normalize Taiwan country code trunk zero (e.g. 88602... -> 8862...).
	if strings.HasPrefix(out, "8860") && len(out) > 4 {
		out = "886" + out[4:]
	}
	if out == "" {
		return "n/a"
	}
	return out
}

// CompareCards compares expected and actual namecard fields after normalization.
func CompareCards(expected, actual ExpectedCard) []FieldResult {
	results := make([]FieldResult, 0, len(Fields))
	for _, field := range Fields {
		expVal := expected.FieldValue(field)
		actVal := actual.FieldValue(field)
		normExp := NormalizeField(field, expVal)
		normAct := NormalizeField(field, actVal)
		results = append(results, FieldResult{
			Field:        field,
			Expected:     expVal,
			Actual:       actVal,
			NormExpected: normExp,
			NormActual:   normAct,
			Match:        normExp == normAct,
		})
	}
	return results
}

// EvaluateCases runs OCR via client on every TestCase and produces an aggregated Report.
func EvaluateCases(ctx context.Context, client gemini.VisionClient, cases []TestCase) (*Report, error) {
	if client == nil {
		return nil, fmt.Errorf("vision client is nil")
	}

	fieldMatched := make(map[string]int, len(Fields))
	fieldTotal := make(map[string]int, len(Fields))
	report := &Report{
		Cases: make([]CaseResult, 0, len(cases)),
	}

	for _, tc := range cases {
		cr := CaseResult{
			Name:  tc.Name,
			Total: len(Fields),
		}

		actual, err := extractCase(ctx, client, tc)
		if err != nil {
			cr.Error = err
			for _, f := range Fields {
				fieldTotal[f]++
				report.TotalFields++
			}
			report.Cases = append(report.Cases, cr)
			continue
		}

		cr.Fields = CompareCards(tc.Expected, actual)
		for _, fr := range cr.Fields {
			fieldTotal[fr.Field]++
			report.TotalFields++
			if fr.Match {
				cr.Matched++
				fieldMatched[fr.Field]++
				report.TotalMatched++
			}
		}
		report.Cases = append(report.Cases, cr)
	}

	report.FieldStats = make([]FieldStats, 0, len(Fields))
	for _, f := range Fields {
		report.FieldStats = append(report.FieldStats, FieldStats{
			Field:   f,
			Matched: fieldMatched[f],
			Total:   fieldTotal[f],
		})
	}

	return report, nil
}

func extractCase(ctx context.Context, client gemini.VisionClient, tc TestCase) (ExpectedCard, error) {
	switch len(tc.ImagePaths) {
	case 1:
		imgBytes, err := os.ReadFile(tc.ImagePaths[0])
		if err != nil {
			return ExpectedCard{}, fmt.Errorf("read image %s: %w", tc.ImagePaths[0], err)
		}
		rawJSON, err := client.GenerateJSONFromImage(ctx, imgBytes, config.ImagePrompt)
		if err != nil {
			return ExpectedCard{}, fmt.Errorf("gemini single-image OCR failed: %w", err)
		}
		card, err := models.ParseGeminiResultToNamecard(rawJSON)
		if err != nil {
			return ExpectedCard{}, fmt.Errorf("parse OCR JSON: %w (raw: %s)", err, rawJSON)
		}
		return FromNamecard(*card), nil

	case 2:
		frontBytes, err := os.ReadFile(tc.ImagePaths[0])
		if err != nil {
			return ExpectedCard{}, fmt.Errorf("read front image %s: %w", tc.ImagePaths[0], err)
		}
		backBytes, err := os.ReadFile(tc.ImagePaths[1])
		if err != nil {
			return ExpectedCard{}, fmt.Errorf("read back image %s: %w", tc.ImagePaths[1], err)
		}
		rawJSON, err := client.GenerateJSONFromTwoImages(ctx, frontBytes, backBytes, config.DoubleSidedImagePrompt)
		if err != nil {
			return ExpectedCard{}, fmt.Errorf("gemini two-image OCR failed: %w", err)
		}
		cards, err := models.ParseGeminiResultToNamecards(rawJSON)
		if err != nil {
			return ExpectedCard{}, fmt.Errorf("parse OCR JSON: %w (raw: %s)", err, rawJSON)
		}
		return FromNamecard(cards[0]), nil

	default:
		return ExpectedCard{}, fmt.Errorf("unsupported image count %d", len(tc.ImagePaths))
	}
}

// FormatReport writes a human-readable per-case and per-field accuracy summary to w.
func FormatReport(w io.Writer, report *Report) {
	fmt.Fprintln(w, "=== OCR Regression Evaluation ===")
	fmt.Fprintln(w)

	for _, cr := range report.Cases {
		if cr.Error != nil {
			fmt.Fprintf(w, "[ERROR] %s: %v\n", cr.Name, cr.Error)
			continue
		}
		pct := 0.0
		if cr.Total > 0 {
			pct = float64(cr.Matched) * 100 / float64(cr.Total)
		}
		fmt.Fprintf(w, "[%d/%d %.1f%%] %s\n", cr.Matched, cr.Total, pct, cr.Name)
		for _, fr := range cr.Fields {
			if !fr.Match {
				fmt.Fprintf(w, "  - %-8s expected=%q (norm=%q) | actual=%q (norm=%q)\n",
					fr.Field, fr.Expected, fr.NormExpected, fr.Actual, fr.NormActual)
			}
		}
	}

	fmt.Fprintln(w)
	fmt.Fprintln(w, "Per-Field Accuracy:")
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "FIELD\tMATCHED\tTOTAL\tACCURACY")
	for _, fs := range report.FieldStats {
		fmt.Fprintf(tw, "%s\t%d\t%d\t%.1f%%\n", fs.Field, fs.Matched, fs.Total, fs.Accuracy())
	}
	fmt.Fprintf(tw, "TOTAL\t%d\t%d\t%.1f%%\n", report.TotalMatched, report.TotalFields, report.OverallAccuracy())
	_ = tw.Flush()
}
