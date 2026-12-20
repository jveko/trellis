package search

import (
	"strings"
	"unicode"

	"github.com/jveko/trellis/internal/provider"
)

const (
	numHashFunctions                  = 64
	hashPrime                  uint64 = 2147483647
	defaultSimilarityThreshold        = 0.7
	shingleSize                       = 3
	maxFuzzyTextLength                = 8000
)

type hashCoefficient struct {
	a uint64
	b uint64
}

var hashCoefficients = makeHashCoefficients()

func makeHashCoefficients() [numHashFunctions]hashCoefficient {
	var coefficients [numHashFunctions]hashCoefficient
	seed := uint64(42657)
	for i := range coefficients {
		seed = (seed*1103515245 + 12345) & 0x7fffffff
		a := seed%(hashPrime-1) + 1
		seed = (seed*1103515245 + 12345) & 0x7fffffff
		b := seed % hashPrime
		coefficients[i] = hashCoefficient{a: a, b: b}
	}
	return coefficients
}

func extractTextContent(item provider.SearchResult) string {
	var b strings.Builder
	if item.Title != "" {
		b.WriteString(item.Title)
	}
	if item.Snippet != "" {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(item.Snippet)
	}
	if item.Content != "" {
		content := item.Content
		if len(content) > maxFuzzyTextLength {
			content = content[:maxFuzzyTextLength]
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(content)
	}
	return b.String()
}

func normalizeShingleText(text string) []string {
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range strings.ToLower(text) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		case unicode.IsSpace(r):
			b.WriteByte(' ')
		default:
			b.WriteByte(' ')
		}
	}
	return strings.Fields(b.String())
}

func createShingles(text string) map[string]struct{} {
	words := normalizeShingleText(text)
	shingles := make(map[string]struct{})
	if len(words) < shingleSize {
		shingles[strings.Join(words, " ")] = struct{}{}
		return shingles
	}
	for i := 0; i <= len(words)-shingleSize; i++ {
		shingles[words[i]+" "+words[i+1]+" "+words[i+2]] = struct{}{}
	}
	return shingles
}

func djb2Hash(text string) uint64 {
	var hash uint64 = 5381
	for i := 0; i < len(text); i++ {
		hash = (hash*33 + uint64(text[i])) & 0xffffffff
	}
	return hash
}

func computeMinHashSignature(shingles map[string]struct{}) [numHashFunctions]uint64 {
	var signature [numHashFunctions]uint64
	for i := range signature {
		signature[i] = ^uint64(0)
	}
	for shingle := range shingles {
		shingleHash := djb2Hash(shingle)
		for i, coeff := range hashCoefficients {
			h := (coeff.a*shingleHash + coeff.b) % hashPrime
			if h < signature[i] {
				signature[i] = h
			}
		}
	}
	return signature
}

func computeItemSignature(item provider.SearchResult) [numHashFunctions]uint64 {
	return computeMinHashSignature(createShingles(extractTextContent(item)))
}

func jaccardFromSignatures(a, b []uint64) float64 {
	matches := 0
	for i := range a {
		if a[i] == b[i] {
			matches++
		}
	}
	return float64(matches) / float64(len(a))
}
