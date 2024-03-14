// Package strictjson checks incoming JSON against the exact fields an API accepts.
package strictjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"unicode/utf8"
)

// Decode reads one object into the flat struct pointed to by dst. Each JSON tag
// must appear exactly once with matching case. It rejects nulls, extra keys and
// trailing data. For integers, encoding/json rejects fractions, exponents and overflow.
func Decode(data []byte, dst any) error {
	if !utf8.Valid(data) {
		return errors.New("body is not valid UTF-8")
	}
	want := map[string]bool{}
	t := reflect.TypeOf(dst).Elem()
	for i := range t.NumField() {
		want[t.Field(i).Tag.Get("json")] = true
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return errors.New("body must be one JSON object")
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		key, _ := tok.(string)
		if !want[key] {
			return fmt.Errorf("unknown or repeated field %q", key)
		}
		delete(want, key)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return err
		}
		if string(v) == "null" {
			return fmt.Errorf("field %q is null", key)
		}
	}
	if _, err := dec.Token(); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected data after the JSON object")
	}
	for key := range want {
		return fmt.Errorf("missing field %q", key)
	}
	return json.Unmarshal(data, dst)
}
