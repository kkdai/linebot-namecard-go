package qrcode

import (
	"strings"
	"testing"
)

func TestGenerateVCardString(t *testing.T) {
	data := map[string]string{
		"name":    "王大明",
		"title":   "工程師",
		"company": "測試公司",
		"phone":   "#886-02-1234-5678",
		"email":   "david@example.com",
		"address": "台北市信義區",
		"memo":    "第一行\n第二行,號;分號",
	}

	vcard := GenerateVCardString(data)

	expectedSubstrings := []string{
		"BEGIN:VCARD",
		"VERSION:3.0",
		"FN:王大明",
		"N:王大明;;;",
		"ORG:測試公司",
		"TITLE:工程師",
		"TEL;TYPE=WORK,VOICE:#8860212345678",
		"EMAIL;TYPE=WORK:david@example.com",
		"ADR;TYPE=WORK:;;台北市信義區;;;;",
		`NOTE:第一行\n第二行\,號\;分號`,
		"END:VCARD",
	}

	for _, exp := range expectedSubstrings {
		if !strings.Contains(vcard, exp) {
			t.Errorf("expected vCard to contain %q, got:\n%s", exp, vcard)
		}
	}
}

func TestGenerateVCardQRCode(t *testing.T) {
	data := map[string]string{
		"name":  "王大明",
		"email": "david@example.com",
	}

	reader, pngBytes, err := GenerateVCardQRCode(data)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(pngBytes) == 0 || reader.Len() == 0 {
		t.Fatalf("expected non-empty PNG bytes")
	}
	// Verify PNG magic header
	if len(pngBytes) < 8 || string(pngBytes[1:4]) != "PNG" {
		t.Errorf("expected valid PNG header")
	}
}

func TestGenerateVCardString_EscapesAllFields(t *testing.T) {
	data := map[string]string{
		"name":    "王;大,明\\A\nBEGIN:VCARD",
		"title":   "VP, Eng;Lead\\1\r\nInject",
		"company": "Acme;Corp,Inc\\TW\nLine2",
		"phone":   "0912-345-678\nNOTE:forged",
		"email":   "a;b,c\\d@example.com\nX-EVIL:1",
		"address": "台北市;信義區,101號\\3F\nTaiwan",
		"memo":    "Line1\\path\r\nLine2,a;b",
	}

	vcard := GenerateVCardString(data)

	expected := []string{
		`FN:王\;大\,明\\A\nBEGIN:VCARD`,
		`N:王\;大\,明\\A\nBEGIN:VCARD;;;`,
		`ORG:Acme\;Corp\,Inc\\TW\nLine2`,
		`TITLE:VP\, Eng\;Lead\\1\nInject`,
		`TEL;TYPE=WORK,VOICE:0912345678\nNOTE:forged`,
		`EMAIL;TYPE=WORK:a\;b\,c\\d@example.com\nX-EVIL:1`,
		`ADR;TYPE=WORK:;;台北市\;信義區\,101號\\3F\nTaiwan;;;;`,
		`NOTE:Line1\\path\nLine2\,a\;b`,
	}
	for _, exp := range expected {
		if !strings.Contains(vcard, exp) {
			t.Errorf("expected vCard to contain %q, got:\n%s", exp, vcard)
		}
	}

	// Ensure no injected property lines exist (only the 11 expected lines)
	lines := strings.Split(vcard, "\n")
	if len(lines) != 11 {
		t.Errorf("expected exactly 11 vCard lines (no newline injection), got %d:\n%s", len(lines), vcard)
	}
}
