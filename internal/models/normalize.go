package models

import (
	"strings"
	"unicode"
)

// MinNormalizedPhoneLength is the minimum number of digits required in the main
// phone number for two cards to be considered duplicates by phone.
const MinNormalizedPhoneLength = 8

// toHalfWidth converts full-width ASCII characters (U+FF01..U+FF5E) and
// ideographic spaces (U+3000) to their half-width ASCII equivalents.
func toHalfWidth(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == 0x3000:
			b.WriteByte(' ')
		case r >= 0xFF01 && r <= 0xFF5E:
			b.WriteRune(r - 0xFEE0)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// NormalizeEmail normalizes an email address by converting full-width ASCII to
// half-width, trimming whitespace, and lowercasing. Empty or "N/A" values return "".
func NormalizeEmail(email string) string {
	s := strings.ToLower(strings.TrimSpace(toHalfWidth(email)))
	if s == "" || s == "n/a" {
		return ""
	}
	return s
}

// NormalizePhone extracts digits from a phone number, ignoring formatting symbols
// such as '+', '#', '-', and whitespace. Any extension after ',' is returned
// separately as digits-only so callers can compare extensions independently.
// Empty or "N/A" values return "", "".
func NormalizePhone(phone string) (number string, ext string) {
	s := strings.TrimSpace(toHalfWidth(phone))
	if s == "" || strings.EqualFold(s, "n/a") {
		return "", ""
	}
	mainPart, extPart, hasExt := strings.Cut(s, ",")
	number = extractDigits(mainPart)
	if hasExt {
		ext = extractDigits(extPart)
	}
	return number, ext
}

func extractDigits(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// NormalizeText normalizes name or company text by converting full-width ASCII to
// half-width, removing all whitespace, and lowercasing. Empty or "N/A" values return "".
func NormalizeText(s string) string {
	hw := toHalfWidth(s)
	var b strings.Builder
	b.Grow(len(hw))
	for _, r := range hw {
		if !unicode.IsSpace(r) {
			b.WriteRune(r)
		}
	}
	res := strings.ToLower(b.String())
	if res == "" || res == "n/a" {
		return ""
	}
	return res
}

// IsDuplicateCard reports whether two namecards represent the same contact.
// Two cards are considered duplicates if any of the following holds:
//   - Normalized email matches (and is non-empty / non-N/A)
//   - Normalized phone main number matches with length >= MinNormalizedPhoneLength,
//     matching extension, and either normalized names match or at least one name is empty/N/A
//   - Both normalized name and normalized company match (and both are non-empty / non-N/A)
func IsDuplicateCard(a, b Namecard) bool {
	if emailA, emailB := NormalizeEmail(a.Email), NormalizeEmail(b.Email); emailA != "" && emailA == emailB {
		return true
	}

	nameA, nameB := NormalizeText(a.Name), NormalizeText(b.Name)

	phoneA, extA := NormalizePhone(a.Phone)
	phoneB, extB := NormalizePhone(b.Phone)
	if len(phoneA) >= MinNormalizedPhoneLength && phoneA == phoneB && extA == extB {
		if nameA == "" || nameB == "" || nameA == nameB {
			return true
		}
	}

	compA, compB := NormalizeText(a.Company), NormalizeText(b.Company)
	if nameA != "" && compA != "" && nameA == nameB && compA == compB {
		return true
	}

	return false
}
