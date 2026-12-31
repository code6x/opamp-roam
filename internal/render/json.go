package render

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	// maxDepth is how deep objects and lists may be nested.
	maxDepth = 64
	// maxPath is how many characters the keys that lead to a value may have in all.
	maxPath = 1000
)

var (
	errDepth = fmt.Errorf("nesting over %d", maxDepth)
	errPath  = fmt.Errorf("the keys that lead to a value have more than %d characters", maxPath)
	errUTF8  = errors.New("the text is not UTF-8")
)

// parseJSON reads one JSON value. Numbers stay as they are written.
func parseJSON(data []byte) (any, error) {
	if !utf8.Valid(data) {
		return nil, errUTF8 // the decoder would replace the wrong bytes without a word
	}
	// First the strict check of the whole text, then the walk that finds a key that is there twice.
	if err := json.Unmarshal(data, new(json.RawMessage)); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return readJSON(dec, 0, 0)
}

// readJSON reads the next value. path is the number of characters of the keys that lead to it.
func readJSON(dec *json.Decoder, depth, path int) (any, error) {
	token, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return token, nil
	}
	if depth == maxDepth {
		return nil, errDepth
	}
	if delim == '[' {
		return readJSONList(dec, depth+1, path)
	}
	return readJSONObject(dec, depth+1, path)
}

func readJSONList(dec *json.Decoder, depth, path int) (any, error) {
	list := []any{}
	for dec.More() {
		value, err := readJSON(dec, depth, path)
		if err != nil {
			return nil, err
		}
		list = append(list, value)
	}
	_, err := dec.Token()
	return list, err
}

func readJSONObject(dec *json.Decoder, depth, path int) (any, error) {
	object := map[string]any{}
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key := token.(string)
		below := path + utf8.RuneCountInString(key)
		if below > maxPath {
			return nil, errPath
		}
		if _, twice := object[key]; twice {
			return nil, fmt.Errorf("the key %.*q is there twice in one object", maxShownText, key)
		}
		if object[key], err = readJSON(dec, depth, below); err != nil {
			return nil, err
		}
	}
	_, err := dec.Token()
	return object, err
}

// mergeJSON lays over on base. It changes neither of them.
func mergeJSON(base, over any) any {
	old, ok := base.(map[string]any)
	next, ok2 := over.(map[string]any)
	if !ok || !ok2 {
		return over
	}
	merged := maps.Clone(old)
	for key, value := range next {
		if before, ok := merged[key]; ok {
			value = mergeJSON(before, value)
		}
		merged[key] = value
	}
	return merged
}

// writeJSON writes sorted keys, no spaces, and < > & as they are.
func writeJSON(value any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// checkJSONReaders looks at all keys and texts, also in lists.
func checkJSONReaders(value any) error {
	switch v := value.(type) {
	case string:
		return checkText(v)
	case []any:
		for _, child := range v {
			if err := checkJSONReaders(child); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			if err := errors.Join(checkKey(key), checkJSONReaders(v[key])); err != nil {
				return err
			}
		}
	}
	return nil
}

// jsonText writes a value for a person: what cannot be seen, or turns the direction of the line, is
// written as an escape.
func jsonText(value any) string {
	data, _ := writeJSON(value)
	var b strings.Builder
	for _, r := range string(data) {
		switch {
		case unicode.IsPrint(r):
			b.WriteRune(r)
		case r > 0xffff:
			high, low := utf16.EncodeRune(r)
			fmt.Fprintf(&b, `\u%04x\u%04x`, high, low)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	return b.String()
}
