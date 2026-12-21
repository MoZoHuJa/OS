package voice

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
)

//go:embed testdata/slovak-test-set.json
var slovakTestSetJSON []byte

// SlovakCase is one agreed Slovak ASR/TTS test item. The fixture
// carries reference text only — no recordings, no model names and
// no hashes are invented here. Real recordings are collected with
// profile consent during the hardware test in a later slice.
type SlovakCase struct {
	ID        string `json:"id"`
	Category  string `json:"category"` // command|question|number|diacritics|long
	Reference string `json:"reference"`
	Notes     string `json:"notes,omitempty"`
}

// SlovakTestSet is the versioned Slovak evaluation fixture.
type SlovakTestSet struct {
	Schema   string       `json:"schema"`
	Language string       `json:"language"`
	Cases    []SlovakCase `json:"cases"`
}

var slovakCategories = map[string]bool{
	"command": true, "question": true, "number": true,
	"diacritics": true, "long": true,
}

// LoadSlovakTestSet returns the embedded fixture after validation.
func LoadSlovakTestSet() (SlovakTestSet, error) {
	var set SlovakTestSet
	if err := json.Unmarshal(slovakTestSetJSON, &set); err != nil {
		return set, fmt.Errorf("%w: slovak test set: %v", ErrVoice, err)
	}
	return set, set.Validate()
}

// Validate checks the fixture shape fail-closed: known schema and
// language, unique IDs, known categories, non-empty references,
// and at least one diacritics case (Slovak quality cannot be
// judged on ASCII-only text).
func (s SlovakTestSet) Validate() error {
	if s.Schema != "scarlix.voice-test/v1" || s.Language != "sk" {
		return fmt.Errorf("%w: slovak test set schema/language %q/%q", ErrVoice, s.Schema, s.Language)
	}
	if len(s.Cases) == 0 {
		return fmt.Errorf("%w: slovak test set is empty", ErrVoice)
	}
	seen := map[string]bool{}
	diacritics := 0
	for _, c := range s.Cases {
		if c.ID == "" || seen[c.ID] || !slovakCategories[c.Category] ||
			strings.TrimSpace(c.Reference) == "" {
			return fmt.Errorf("%w: bad slovak test case %+v", ErrVoice, c)
		}
		seen[c.ID] = true
		if c.Category == "diacritics" {
			diacritics++
		}
	}
	if diacritics == 0 {
		return fmt.Errorf("%w: slovak test set needs a diacritics case", ErrVoice)
	}
	return nil
}

// NormalizeSlovak lowercases, drops punctuation and collapses
// whitespace for scoring. Diacritics are preserved on purpose:
// "zltý" and "žltý" are different Slovak words and an engine that
// strips accents must not score as perfect.
func NormalizeSlovak(s string) string {
	var b strings.Builder
	space := false
	for _, r := range strings.ToLower(s) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = false
			b.WriteRune(r)
		default:
			space = true
		}
	}
	return b.String()
}

// WordErrorRate is the Levenshtein word error rate of hypothesis
// against reference after NormalizeSlovak. An empty reference is
// refused (reported as 1) instead of dividing by zero.
func WordErrorRate(reference, hypothesis string) float64 {
	ref := strings.Fields(NormalizeSlovak(reference))
	hyp := strings.Fields(NormalizeSlovak(hypothesis))
	if len(ref) == 0 {
		return 1
	}
	prev := make([]int, len(hyp)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ref); i++ {
		cur := make([]int, len(hyp)+1)
		cur[0] = i
		for j := 1; j <= len(hyp); j++ {
			cost := 1
			if ref[i-1] == hyp[j-1] {
				cost = 0
			}
			cur[j] = min3(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return float64(prev[len(hyp)]) / float64(len(ref))
}

func min3(a, b, c int) int {
	if b < a {
		a = b
	}
	if c < a {
		a = c
	}
	return a
}
