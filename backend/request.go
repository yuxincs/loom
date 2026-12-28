package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"unicode/utf8"
)

// Conditional writes, deletion flags and provider results require exact keys.
// Decoding directly into a struct also accepts case-insensitive keys and
// silently keeps the last occurrence of a repeated field.
type jsonFields map[string]json.RawMessage

func (fields *jsonFields) UnmarshalJSON(raw []byte) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	if token, err := d.Token(); err != nil || token != json.Delim('{') || !utf8.Valid(raw) {
		return errors.New("expected an object")
	}
	obj := jsonFields{}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return err
		}
		name, ok := key.(string)
		if !ok || obj[name] != nil {
			return errors.New("ambiguous JSON field")
		}
		var value json.RawMessage
		if err = d.Decode(&value); err != nil {
			return err
		}
		obj[name] = value
	}
	if _, err := d.Token(); err != nil {
		return err
	}
	*fields = obj
	return nil
}

func (f jsonFields) read(name string, out any) bool {
	raw := f[name]
	return raw != nil && !bytes.Equal(raw, []byte("null")) && json.Unmarshal(raw, out) == nil
}

// URL.Query drops malformed pairs. A malformed revision must never turn a
// conditional access into an unconditional one.
func documentQuery(r *http.Request, keys ...string) (url.Values, error) {
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, bad("Invalid document parameters")
	}
	for _, k := range keys {
		if len(params[k]) > 1 {
			return nil, bad("Invalid document parameters")
		}
	}
	return params, nil
}
