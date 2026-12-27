package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"sync"
)

const removed = "[secret removed]"

// redactor replaces keys in a log. It passes whole lines on, so that a key
// cannot slip through in two pieces.
type redactor struct {
	to io.Writer

	mu      sync.Mutex
	secrets []string
	line    []byte
}

func basicAuth(user, password string) string {
	return base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
}

func (r *redactor) hide(secret string) {
	if secret == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	quoted, _ := json.Marshal(secret) // a string always works
	forms := []string{secret, strings.Trim(string(quoted), "\""), basicAuth("x-access-token", secret)}
	if strings.Contains(secret, "\n") {
		// Such as a private key, which can be printed line by line.
		forms = append(forms, strings.Split(secret, "\n")...)
	}
	for _, s := range forms {
		if s = strings.TrimSpace(s); s != "" && !slices.Contains(r.secrets, s) {
			r.secrets = append(r.secrets, s)
		}
	}
	// The longest goes first, in case one is a part of another.
	slices.SortFunc(r.secrets, func(a, b string) int { return len(b) - len(a) })
}

func (r *redactor) clean(text string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.replace(text)
}

func (r *redactor) replace(text string) string {
	for _, s := range r.secrets {
		text = strings.ReplaceAll(text, s, removed)
	}
	return text
}

func (r *redactor) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.line = append(r.line, p...)
	end := bytes.LastIndexByte(r.line, '\n') + 1
	if end == 0 {
		return len(p), nil
	}
	_, err := io.WriteString(r.to, r.replace(string(r.line[:end])))
	r.line = slices.Clone(r.line[end:])
	return len(p), err
}

// Flush passes on a last line that has no end.
func (r *redactor) Flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.line) > 0 {
		_, _ = io.WriteString(r.to, r.replace(string(r.line))+"\n")
		r.line = nil
	}
}
