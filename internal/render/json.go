package render

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"unicode/utf8"
)

// maxDepth is how deep objects and lists may be nested.
const maxDepth = 64

var (
	errDepth = fmt.Errorf("nesting over %d", maxDepth)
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
	return readJSON(dec, 0)
}

func readJSON(dec *json.Decoder, depth int) (any, error) {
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
		return readJSONList(dec, depth+1)
	}
	return readJSONObject(dec, depth+1)
}

func readJSONList(dec *json.Decoder, depth int) (any, error) {
	list := []any{}
	for dec.More() {
		value, err := readJSON(dec, depth)
		if err != nil {
			return nil, err
		}
		list = append(list, value)
	}
	_, err := dec.Token()
	return list, err
}

func readJSONObject(dec *json.Decoder, depth int) (any, error) {
	object := map[string]any{}
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key := token.(string)
		if _, twice := object[key]; twice {
			return nil, fmt.Errorf("the key %q is there twice in one object", key)
		}
		if object[key], err = readJSON(dec, depth); err != nil {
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
