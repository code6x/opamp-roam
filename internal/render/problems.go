package render

import (
	"errors"
	"fmt"
)

const (
	// maxProblems is how many errors are shown.
	maxProblems = 20
	// maxShownText is how many characters of a key, a value or a name are in an error.
	maxShownText = 300
)

// problems keeps the first errors and counts the others. A small file can have very many of them, so
// the text of an error is made only when it is shown.
type problems struct {
	first []error
	more  int
}

func (p *problems) add(text func() error) {
	if len(p.first) == maxProblems {
		p.more++
		return
	}
	p.first = append(p.first, text())
}

func (p *problems) err() error {
	if p.more == 0 {
		return errors.Join(p.first...)
	}
	return errors.Join(append(p.first[:maxProblems:maxProblems], fmt.Errorf("and %d more", p.more))...)
}
