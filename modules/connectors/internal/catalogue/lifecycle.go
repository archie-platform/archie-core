package catalogue

import (
	"errors"
	"fmt"
)

// Update policies. Manual is the default. An auto package moves its default
// version to the newest the catalogue offers when that version asks for no
// more than the current default was granted; one that asks for more waits for
// an operator to accept it.
const (
	PolicyManual = "manual"
	PolicyAuto   = "auto"
)

var (
	// ErrBeyondDeclared means an operator accepted grants the version never
	// declared.
	ErrBeyondDeclared = errors.New("the extension doesn't declare those grants")
	// ErrInvalidPolicy means the update policy is neither manual nor auto.
	ErrInvalidPolicy = errors.New("the update policy is manual or auto")
)

// Accept returns the grants an operator accepts from a version's declared
// set. They may be fewer than declared and never more.
func Accept(declared, grants Grants) (Grants, error) {
	grants = grants.Normalised()
	if !declared.Normalised().Covers(grants) {
		return Grants{}, ErrBeyondDeclared
	}
	return grants, nil
}

// CheckPolicy refuses an update policy that is neither manual nor auto.
func CheckPolicy(policy string) error {
	if policy != PolicyManual && policy != PolicyAuto {
		return fmt.Errorf("%w, not %q", ErrInvalidPolicy, policy)
	}
	return nil
}
