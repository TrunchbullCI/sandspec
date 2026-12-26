package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

// models lists every model that a request to a model provider names: the one
// that answers, others to fall back to, and those of tools that the provider
// runs. A repeated field counts each time.
func models(body []byte) ([]string, error) {
	var asked []string
	found := false
	err := fields(body, func(name string, value json.RawMessage) error {
		found = found || name == "model"
		name = strings.ToLower(name)
		names := strings.Contains(name, "model") || strings.Contains(name, "fallback")
		if !names && name != "tools" && name != "plugins" {
			return nil
		}
		return walk(value, names, 0, func(m string) { asked = append(asked, m) })
	})
	if err != nil {
		return nil, errors.New("the request is not a JSON object that names a model")
	}
	if !found {
		return nil, errors.New("the request does not name its model")
	}
	return asked, nil
}

// walk finds strings under names that have to do with a model. In a tool's
// schema such a name holds an object, which describes a parameter.
func walk(v json.RawMessage, named bool, depth int, add func(string)) error {
	if depth > 100 {
		return errors.New("nested too deeply")
	}
	switch v[0] {
	case '"':
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return err
		}
		if named {
			add(s)
		}
	case '[':
		var items []json.RawMessage
		if err := json.Unmarshal(v, &items); err != nil {
			return err
		}
		for _, item := range items {
			if err := walk(item, named, depth+1, add); err != nil {
				return err
			}
		}
	case '{':
		return fields(v, func(name string, value json.RawMessage) error {
			return walk(value, strings.Contains(strings.ToLower(name), "model"), depth+1, add)
		})
	}
	return nil
}

// fields calls f for every field of an object, repeated ones included.
func fields(object []byte, f func(string, json.RawMessage) error) error {
	dec := json.NewDecoder(bytes.NewReader(object))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return errors.New("not an object")
	}
	for dec.More() {
		name, err := dec.Token()
		if err != nil {
			return err
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return err
		}
		if err := f(name.(string), value); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("more than one value")
	}
	return nil
}
