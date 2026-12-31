package render

import (
	"strings"
	"testing"
)

func TestJSONIsWrittenAgain(t *testing.T) {
	for _, tt := range []struct{ name, in, want string }{
		{"sorted keys", `{"b": 1, "a": {"d": 1, "c": 2}}`, `{"a":{"c":2,"d":1},"b":1}`},
		{"number text", `[1.0, 1e400, -0, 12345678901234567890123, 0.10]`, `[1.0,1e400,-0,12345678901234567890123,0.10]`},
		{"no HTML escapes", `{"a": "<b> & </b>"}`, `{"a":"<b> & </b>"}`},
		{"empty things", ` {"a": {}, "b": [], "c": null, "d": ""} `, `{"a":{},"b":[],"c":null,"d":""}`},
		{"a value alone", `"text"`, `"text"`},
		{"not Latin", `{"име": "стойност"}`, `{"име":"стойност"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			value, err := parseJSON([]byte(tt.in))
			if err != nil {
				t.Fatal(err)
			}
			got, err := writeJSON(value)
			if err != nil || string(got) != tt.want {
				t.Errorf("got %s, error %v, want %s", got, err, tt.want)
			}
		})
	}
}

func TestJSONRefuses(t *testing.T) {
	deep := strings.Repeat("[", 65) + strings.Repeat("]", 65)
	deepObject := strings.Repeat(`{"a":`, 65) + "1" + strings.Repeat("}", 65)
	for _, tt := range []struct{ name, in, want string }{
		{"same key", `{"a": 1, "a": 2}`, `"a" is there twice`},
		{"same key deep", `{"x": [{"y": {"a": 1, "b": 1, "a": 2}}]}`, `"a" is there twice`},
		{"same key with an escape", `{"a": 1, "\u0061": 2}`, `"a" is there twice`},
		{"data after the end", `{"a": 1} {"b": 2}`, "after top-level value"},
		{"text after the end", `{} x`, "after top-level value"},
		{"empty", ``, "unexpected end"},
		{"cut", `{"a": 1`, "unexpected end"},
		{"last comma", `{"a": 1,}`, "invalid character"},
		{"missing comma", `[1 2]`, "invalid character"},
		{"comment", "{} // x", "invalid character"},
		{"NaN", `{"a": NaN}`, "invalid character"},
		{"byte order mark", "\ufeff{}", "invalid character"},
		{"wrong bytes", "{\"a\": \"\xff\"}", "UTF-8"},
		{"deep list", deep, "nesting over 64"},
		{"deep object", deepObject, "nesting over 64"},
		{"very deep", strings.Repeat("[", 500000), ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseJSON([]byte(tt.in))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %v, want one with %q", err, tt.want)
			}
		})
	}
	if _, err := parseJSON([]byte(strings.Repeat("[", 64) + strings.Repeat("]", 64))); err != nil {
		t.Errorf("64 levels are allowed: %v", err)
	}
}

func TestMergeJSON(t *testing.T) {
	for _, tt := range []struct{ name, base, over, want string }{
		{"every depth", `{"a":{"b":1,"c":{"d":1}},"e":1}`, `{"a":{"c":{"d":2,"f":3}}}`, `{"a":{"b":1,"c":{"d":2,"f":3}},"e":1}`},
		{"a list is replaced", `{"a":[1,2,3]}`, `{"a":[4]}`, `{"a":[4]}`},
		{"null is a value", `{"a":{"b":1}}`, `{"a":null}`, `{"a":null}`},
		{"object over null", `{"a":null}`, `{"a":{"b":1}}`, `{"a":{"b":1}}`},
		{"text over object", `{"a":{"b":1}}`, `{"a":"x"}`, `{"a":"x"}`},
		{"empty object changes nothing", `{"a":{"b":1}}`, `{"a":{}}`, `{"a":{"b":1}}`},
		{"list over object", `{"a":1}`, `[1]`, `[1]`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base, _ := parseJSON([]byte(tt.base))
			over, _ := parseJSON([]byte(tt.over))
			got, err := writeJSON(mergeJSON(base, over))
			if err != nil || string(got) != tt.want {
				t.Errorf("got %s, error %v, want %s", got, err, tt.want)
			}
			if before, _ := writeJSON(base); string(before) != tt.base {
				t.Errorf("the merge changed its input: %s", before)
			}
		})
	}
}
