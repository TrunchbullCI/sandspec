// Package redact removes secrets from what is written down.
package redact

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"
)

// Mark takes the place of a secret.
const Mark = "[secret removed]"

// MinLength is the shortest secret that can be told from ordinary text.
const MinLength = 6

// Remover replaces secrets, as they are and as JSON writes them, also when
// that JSON is in a string of other JSON.
type Remover struct {
	Count int // of replacements

	find  *regexp.Regexp
	forms []string // longest first
}

// New returns a Remover for some secrets. It leaves out those that are too
// short.
func New(secrets []string) *Remover {
	r := &Remover{}
	for _, s := range secrets {
		if len(s) < MinLength {
			continue
		}
		level := []string{s}
		for range 4 {
			r.forms = append(r.forms, level...)
			var next []string
			for _, form := range level {
				next = append(next, written(form)...)
			}
			slices.Sort(next)
			level = slices.Compact(next)
		}
	}
	slices.SortFunc(r.forms, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	r.forms = slices.Compact(r.forms)
	if len(r.forms) > 0 {
		var quoted []string
		for _, form := range r.forms {
			quoted = append(quoted, regexp.QuoteMeta(form))
		}
		r.find = regexp.MustCompile(strings.Join(quoted, "|"))
	}
	return r
}

// written returns the ways in which common programs write a string in JSON.
func written(s string) []string {
	var forms []string
	for _, html := range []bool{true, false} {
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(html)
		_ = enc.Encode(s)
		text := strings.TrimSuffix(b.String(), "\n")
		forms = append(forms, text[1:len(text)-1])
	}
	var ascii strings.Builder
	for _, c := range forms[1] {
		switch {
		case c < 0x80:
			ascii.WriteRune(c)
		case c > 0xffff:
			a, b := utf16.EncodeRune(c)
			fmt.Fprintf(&ascii, "\\u%04x\\u%04x", a, b)
		default:
			fmt.Fprintf(&ascii, "\\u%04x", c)
		}
	}
	return append(forms, ascii.String())
}

// Text returns s without secrets.
func (r *Remover) Text(s string) string {
	r.Pieces([]*string{&s})
	return s
}

// Bytes returns data without secrets. JSON stays valid.
func (r *Remover) Bytes(data []byte) []byte {
	if r.find == nil || len(data) == 0 {
		return data
	}
	return []byte(r.Text(string(data)))
}

// Pieces removes secrets from a text that was cut into pieces anywhere, also
// in the middle of a secret.
func (r *Remover) Pieces(pieces []*string) {
	if r.find == nil {
		return
	}
	var all strings.Builder
	for _, p := range pieces {
		all.WriteString(*p)
	}
	text := all.String()
	found := r.find.FindAllStringIndex(text, -1)
	rest := 0
	if len(found) > 0 {
		rest = found[len(found)-1][1]
	}
	if n := r.begun(text[rest:]); n > 0 {
		found = append(found, []int{len(text) - n, len(text)})
	}
	if len(found) == 0 {
		return
	}
	r.Count += len(found)
	at := 0
	for _, p := range pieces {
		from, to := at, at+len(*p)
		at = to
		var b strings.Builder
		for len(found) > 0 && found[0][0] < to {
			start, end := found[0][0], found[0][1]
			if start >= from {
				b.WriteString(text[from:start])
				b.WriteString(Mark)
			}
			from = min(end, to)
			if end > to {
				break // the next piece begins inside this secret
			}
			found = found[1:]
		}
		b.WriteString(text[from:to])
		*p = b.String()
	}
}

// begun returns how much of a secret is at the end of a text that was cut off
// there. A few letters could be anything and are left.
func (r *Remover) begun(text string) int {
	longest := 0
	for _, form := range r.forms {
		for n := min(len(form)-1, len(text)); n >= max(MinLength, len(form)/2) && n > longest; n-- {
			if strings.HasSuffix(text, form[:n]) {
				longest = n
			}
		}
	}
	return longest
}
