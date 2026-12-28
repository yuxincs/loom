// Package textutil keeps Unicode tokenization and character offsets consistent across Loom.
package textutil

import (
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

func Lower(s string) string { return cases.Lower(language.Und).String(s) }

// Unicode's Alphabetic property includes letter numbers and marks such as
// the vowel signs in किताब. Splitting at those marks would turn a single
// search word into unrelated OR terms and change OCR fingerprints.
func IsAlphabetic(r rune) bool {
	return unicode.IsLetter(r) || unicode.Is(unicode.Nl, r) || unicode.Is(unicode.Other_Alphabetic, r)
}

func IsAlphanumeric(r rune) bool { return IsAlphabetic(r) || unicode.IsNumber(r) }

func runeOffset(text string, n int) int {
	for i := range text {
		if n <= 0 {
			return i
		}
		n--
	}
	return len(text)
}

func First(text string, n int) string { return text[:runeOffset(text, n)] }
func Skip(text string, n int) string  { return text[runeOffset(text, n):] }

// BytePrefix limits text to n bytes without splitting a UTF-8 character.
func BytePrefix(text string, n int) string {
	if len(text) <= n {
		return text
	}
	for n > 0 && !utf8.RuneStart(text[n]) {
		n--
	}
	return text[:n]
}
