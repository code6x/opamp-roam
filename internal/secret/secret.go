// Package secret reads token files. No error has any part of a token in it.
package secret

import (
	"errors"
	"io"
	"os"
	"strings"
)

const maxSize = 4096

// Read returns the token in a file, without the line end.
func Read(file string) (string, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return "", err
	}
	token := strings.TrimRight(string(data), " \t\r\n")
	switch {
	case token == "":
		return "", errors.New("the token file is empty")
	case len(data) > maxSize:
		return "", errors.New("the token file is too big")
	case strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }):
		return "", errors.New("the token has a space or a character that is not ASCII")
	}
	return token, nil
}
