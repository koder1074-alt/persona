package relayfold

import (
	"errors"
	"testing"
)

func TestValidateSourcesRejectsEmptyAndDuplicate(t *testing.T) {
	if err := ValidateSources(nil); err == nil {
		t.Fatal("empty source plan was accepted")
	}
	good := []QuoteSource{{Machine: "machine-a", Session: "runtime-a", PublicID: "logical-a"}}
	if err := ValidateSources(good); err != nil {
		t.Fatalf("valid source plan: %v", err)
	}
	if err := ValidateSources([]QuoteSource{good[0], good[0]}); err == nil {
		t.Fatal("duplicate physical source was accepted")
	}
}

func TestQuoteReadErrorRemainsDistinguishable(t *testing.T) {
	cause := ErrIncompletePage
	err := &QuoteReadError{Err: cause}
	var readErr *QuoteReadError
	if !errors.As(err, &readErr) || !errors.Is(err, cause) {
		t.Fatalf("wrapped read error = %v", err)
	}
}
