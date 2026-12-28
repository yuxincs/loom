package main

import (
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

func lowerText(s string) string { return cases.Lower(language.Und).String(s) }

// Unicode's Alphabetic property includes letter numbers and marks such as
// the vowel signs in किताब. Splitting at those marks would turn a single
// search word into unrelated OR terms and change OCR fingerprints.
func isAlphabetic(r rune) bool {
	return unicode.IsLetter(r) || unicode.Is(unicode.Nl, r) || unicode.Is(unicode.Other_Alphabetic, r)
}

func isAlphanumeric(r rune) bool { return isAlphabetic(r) || unicode.IsNumber(r) }

func runeOffset(text string, n int) int {
	for i := range text {
		if n <= 0 {
			return i
		}
		n--
	}
	return len(text)
}

func firstChars(text string, n int) string { return text[:runeOffset(text, n)] }
func skipRunes(text string, n int) string  { return text[runeOffset(text, n):] }
