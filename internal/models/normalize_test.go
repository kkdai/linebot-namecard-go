package models

import "testing"

func TestNormalizeEmail(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"mixed case and spaces", "  David@Foo.com  ", "david@foo.com"},
		{"already normalized", "david@foo.com", "david@foo.com"},
		{"fullwidth email", "Ｄａｖｉｄ＠Ｆｏｏ．ｃｏｍ", "david@foo.com"},
		{"NA uppercase", "N/A", ""},
		{"NA lowercase with spaces", "  n/a  ", ""},
		{"NA fullwidth", "Ｎ／Ａ", ""},
		{"empty", "", ""},
		{"whitespace only", "   \t\n ", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NormalizeEmail(tt.in); got != tt.want {
				t.Errorf("NormalizeEmail(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestNormalizePhone(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		wantNum string
		wantExt string
	}{
		{"hash prefix and dashes", "#886-02-1234-5678", "8860212345678", ""},
		{"plus prefix and spaces", "+886 02 1234 5678", "8860212345678", ""},
		{"with extension", "#886-02-1234-5678,1234", "8860212345678", "1234"},
		{"with spaces and fullwidth comma ext", "+886 (02) 1234-5678， ext 1234", "8860212345678", "1234"},
		{"fullwidth digits", "０９１２－３４５－６７８", "0912345678", ""},
		{"short number", "123-4567", "1234567", ""},
		{"NA", "N/A", "", ""},
		{"empty", "   ", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotNum, gotExt := NormalizePhone(tt.in)
			if gotNum != tt.wantNum || gotExt != tt.wantExt {
				t.Errorf("NormalizePhone(%q) = (%q, %q), want (%q, %q)", tt.in, gotNum, gotExt, tt.wantNum, tt.wantExt)
			}
		})
	}
}

func TestNormalizeText(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"chinese with spaces", " 王 大 明 ", "王大明"},
		{"english mixed case and spaces", " David  Wang ", "davidwang"},
		{"fullwidth ascii and ideographic space", "Ｇｏｏｇｌｅ　Ｔａｉｗａｎ", "googletaiwan"},
		{"NA", "N/A", ""},
		{"NA with spaces", " N / A ", ""},
		{"empty", "  ", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NormalizeText(tt.in); got != tt.want {
				t.Errorf("NormalizeText(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestIsDuplicateCard(t *testing.T) {
	tests := []struct {
		name string
		a    Namecard
		b    Namecard
		want bool
	}{
		{
			name: "email case and whitespace difference",
			a:    Namecard{Name: "David", Email: "David@Foo.com"},
			b:    Namecard{Name: "Dave", Email: "  david@foo.com  "},
			want: true,
		},
		{
			name: "no email but same phone with different formatting and same name",
			a:    Namecard{Name: "王大明", Company: "A公司", Email: "N/A", Phone: "#886-02-1234-5678"},
			b:    Namecard{Name: "王 大 明", Company: "B公司", Email: "", Phone: "+886 02 1234 5678"},
			want: true,
		},
		{
			name: "same company switchboard phone without ext but different names is not duplicate",
			a:    Namecard{Name: "Alice", Company: "Acme", Email: "N/A", Phone: "#886-02-1234-5678"},
			b:    Namecard{Name: "Bob", Company: "Acme", Email: "N/A", Phone: "+886 02 1234-5678"},
			want: false,
		},
		{
			name: "same phone and one side name is NA is duplicate",
			a:    Namecard{Name: "王大明", Company: "A公司", Email: "N/A", Phone: "#886-02-1234-5678"},
			b:    Namecard{Name: "N/A", Company: "N/A", Email: "N/A", Phone: "+886 02 1234 5678"},
			want: true,
		},
		{
			name: "same phone with same extension",
			a:    Namecard{Email: "N/A", Phone: "#886-02-1234-5678,1234"},
			b:    Namecard{Email: "N/A", Phone: "+886 02 1234-5678, 1234"},
			want: true,
		},
		{
			name: "same switchboard phone with different extension",
			a:    Namecard{Name: "Alice", Company: "Acme", Email: "N/A", Phone: "#886-02-1234-5678,101"},
			b:    Namecard{Name: "Bob", Company: "Acme", Email: "N/A", Phone: "#886-02-1234-5678,202"},
			want: false,
		},
		{
			name: "same switchboard phone one with extension one without",
			a:    Namecard{Name: "Alice", Company: "Acme", Email: "N/A", Phone: "#886-02-1234-5678,101"},
			b:    Namecard{Name: "Bob", Company: "Acme", Email: "N/A", Phone: "#886-02-1234-5678"},
			want: false,
		},
		{
			name: "short phone under 8 digits does not match",
			a:    Namecard{Name: "Alice", Company: "A", Email: "N/A", Phone: "123-4567"},
			b:    Namecard{Name: "Bob", Company: "B", Email: "N/A", Phone: "1234567"},
			want: false,
		},
		{
			name: "same name and same company normalized",
			a:    Namecard{Name: "王 大 明", Company: "Ｇｏｏｇｌｅ　Ｔａｉｗａｎ", Email: "N/A", Phone: "N/A"},
			b:    Namecard{Name: "王大明", Company: "google taiwan", Email: "", Phone: ""},
			want: true,
		},
		{
			name: "same name but different company is not duplicate",
			a:    Namecard{Name: "王大明", Company: "Google", Email: "N/A", Phone: "N/A"},
			b:    Namecard{Name: "王大明", Company: "Meta", Email: "N/A", Phone: "N/A"},
			want: false,
		},
		{
			name: "same name but company is NA is not duplicate",
			a:    Namecard{Name: "王大明", Company: "N/A", Email: "N/A", Phone: "N/A"},
			b:    Namecard{Name: "王大明", Company: "n/a", Email: "N/A", Phone: "N/A"},
			want: false,
		},
		{
			name: "all NA fields do not match each other",
			a:    Namecard{Name: "N/A", Company: "N/A", Email: "N/A", Phone: "N/A"},
			b:    Namecard{Name: "n/a", Company: "n/a", Email: "n/a", Phone: "n/a"},
			want: false,
		},
		{
			name: "all empty fields do not match each other",
			a:    Namecard{},
			b:    Namecard{},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsDuplicateCard(tt.a, tt.b); got != tt.want {
				t.Errorf("IsDuplicateCard(%+v, %+v) = %v, want %v", tt.a, tt.b, got, tt.want)
			}
		})
	}
}
