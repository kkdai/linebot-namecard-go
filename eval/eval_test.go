package eval

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeField(t *testing.T) {
	tests := []struct {
		name  string
		field string
		in    string
		want  string
	}{
		{name: "empty becomes n/a", field: "name", in: "   ", want: "n/a"},
		{name: "NA variant", field: "title", in: "N/A", want: "n/a"},
		{name: "none variant", field: "address", in: "None", want: "n/a"},
		{name: "email lowercase and no spaces", field: "email", in: " Alex.Chen @Example.COM ", want: "alex.chen@example.com"},
		{name: "phone with hash and trunk zero", field: "phone", in: "#886-02-2345-6789,123", want: "886223456789,123"},
		{name: "phone with plus and ext", field: "phone", in: "+886 (2) 2345-6789 ext. 123", want: "886223456789,123"},
		{name: "phone with Chinese ext", field: "phone", in: "02-2345-6789 分機 123", want: "0223456789,123"},
		{name: "fullwidth ASCII normalized", field: "company", in: "Ｅｘａｍｐｌｅ　Ｔｅｃｈ　Ｉｎｃ．", want: "example tech inc"},
		{name: "collapse whitespace", field: "name", in: "Alex   \t  Chen\n", want: "alex chen"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := NormalizeField(tc.field, tc.in)
			if got != tc.want {
				t.Errorf("NormalizeField(%q, %q) = %q, want %q", tc.field, tc.in, got, tc.want)
			}
		})
	}
}

func TestCompareCards(t *testing.T) {
	expected := ExpectedCard{
		Name:    "Alex Chen",
		Title:   "Senior Software Engineer",
		Company: "Example Tech Inc.",
		Phone:   "#886-02-2345-6789,123",
		Email:   "alex.chen@example.com",
		Address: "10F, No. 100, Example Rd., Taipei",
	}
	actual := ExpectedCard{
		Name:    "alex  chen",
		Title:   "Software Engineer",
		Company: "Example Tech Inc",
		Phone:   "+886-2-2345-6789 ext. 123",
		Email:   "ALEX.CHEN@example.com",
		Address: "10F, No. 100, Example Rd., Taipei.",
	}

	results := CompareCards(expected, actual)
	if len(results) != len(Fields) {
		t.Fatalf("got %d results, want %d", len(results), len(Fields))
	}

	matched := 0
	for _, r := range results {
		if r.Match {
			matched++
		}
		if r.Field == "title" && r.Match {
			t.Errorf("expected title mismatch")
		}
		if r.Field != "title" && !r.Match {
			t.Errorf("expected %s to match: normExp=%q normAct=%q", r.Field, r.NormExpected, r.NormActual)
		}
	}
	if matched != 5 {
		t.Errorf("matched = %d, want 5", matched)
	}
}

type mockVisionClient struct {
	singleResp string
	singleErr  error
	twoResp    string
	twoErr     error
	singleHits int
	twoHits    int
}

func (m *mockVisionClient) GenerateJSONFromImage(_ context.Context, _ []byte, _ string) (string, error) {
	m.singleHits++
	return m.singleResp, m.singleErr
}

func (m *mockVisionClient) GenerateJSONFromTwoImages(_ context.Context, _, _ []byte, _ string) (string, error) {
	m.twoHits++
	return m.twoResp, m.twoErr
}

func (m *mockVisionClient) EnrichJSONWithBackside(_ context.Context, _ string, _ []byte, _ string) (string, error) {
	return "", errors.New("not used")
}

func TestLoadTestCasesAndEvaluate(t *testing.T) {
	tmp := t.TempDir()

	// Single-sided case
	c1 := filepath.Join(tmp, "01_single")
	if err := os.MkdirAll(c1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c1, "front.png"), []byte("fake-png"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c1, "expected.json"), []byte(`{
		"name": "Alex Chen",
		"title": "Engineer",
		"company": "Example Inc.",
		"phone": "#886-02-2345-6789",
		"email": "alex@example.com",
		"address": "Taipei"
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Double-sided case
	c2 := filepath.Join(tmp, "02_double")
	if err := os.MkdirAll(c2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c2, "back.jpg"), []byte("fake-back"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c2, "front.jpg"), []byte("fake-front"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c2, "expected.json"), []byte(`{
		"name": "Jamie Lin",
		"title": "PM",
		"company": "Demo Corp",
		"phone": "N/A",
		"email": "jamie@example.com",
		"address": "N/A"
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	cases, err := LoadTestCases(tmp)
	if err != nil {
		t.Fatalf("LoadTestCases failed: %v", err)
	}
	if len(cases) != 2 {
		t.Fatalf("got %d cases, want 2", len(cases))
	}
	if !strings.HasSuffix(cases[1].ImagePaths[0], "front.jpg") || !strings.HasSuffix(cases[1].ImagePaths[1], "back.jpg") {
		t.Errorf("double-sided images not ordered front then back: %v", cases[1].ImagePaths)
	}

	client := &mockVisionClient{
		singleResp: `{"name":"Alex Chen","title":"Engineer","company":"Example Inc","phone":"+886-2-2345-6789","email":"alex@example.com","address":"Taipei"}`,
		twoResp:    `[{"name":"Jamie Lin","title":"Product Manager","company":"Demo Corp","phone":"N/A","email":"jamie@example.com","address":""}]`,
	}

	report, err := EvaluateCases(context.Background(), client, cases)
	if err != nil {
		t.Fatalf("EvaluateCases failed: %v", err)
	}
	if client.singleHits != 1 || client.twoHits != 1 {
		t.Errorf("expected 1 single and 1 two-image call, got single=%d two=%d", client.singleHits, client.twoHits)
	}
	if report.TotalFields != 12 || report.TotalMatched != 11 {
		t.Errorf("got %d/%d matched, want 11/12", report.TotalMatched, report.TotalFields)
	}

	var buf bytes.Buffer
	FormatReport(&buf, report)
	out := buf.String()
	for _, want := range []string{"01_single", "02_double", "Per-Field Accuracy:", "TOTAL", "11", "12"} {
		if !strings.Contains(out, want) {
			t.Errorf("report missing %q:\n%s", want, out)
		}
	}
}

func TestLoadSampleCardsDirectory(t *testing.T) {
	cases, err := LoadTestCases("cards")
	if err != nil {
		t.Fatalf("LoadTestCases(cards) failed: %v", err)
	}
	if len(cases) == 0 {
		t.Fatalf("expected at least 1 synthetic sample case in eval/cards")
	}
}
