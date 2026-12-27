package proxy

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/TrunchbullCI/sandspec/internal/wire"
)

// Split reads a path in the one plain way there is. Servers disagree about
// dots, empty parts, and encoded slashes, so a path with those could pass a
// rule here and mean something else there.
func Split(escaped string) ([]string, error) {
	unclear := errors.New("the path has to be plain: no empty parts, dots, or encoded separators")
	rest, ok := strings.CutPrefix(escaped, "/")
	if !ok || strings.Contains(escaped, "//") {
		return nil, unclear
	}
	if rest = strings.TrimSuffix(rest, "/"); rest == "" {
		return nil, nil
	}
	var parts []string
	for raw := range strings.SplitSeq(rest, "/") {
		p, err := url.PathUnescape(raw)
		if err != nil || p == "." || p == ".." || strings.ContainsAny(p, "/\\%;") || !utf8.ValidString(p) || strings.ContainsFunc(p, unicode.IsControl) {
			return nil, unclear
		}
		parts = append(parts, p)
	}
	return parts, nil
}

// Matches reports whether a rule is about a request. Deny also matches another
// case, which some servers take for the same path.
func Matches(r wire.Rule, method string, parts []string) bool {
	same := func(a, b string) bool { return a == b || r.Deny && strings.EqualFold(a, b) }
	if r.Method != "" && !same(r.Method, method) && !(r.Method == "GET" && same("HEAD", method)) {
		return false
	}
	if r.Path == "/*" {
		return true
	}
	path := strings.Trim(r.Path, "/")
	if path == "" {
		return len(parts) == 0
	}
	want := strings.Split(path, "/")
	for i, w := range want {
		switch {
		case i >= len(parts):
			return false
		case w == "*" && i == len(want)-1:
			return true
		case w != "*" && !same(w, parts[i]):
			return false
		}
	}
	return len(parts) == len(want)
}

var methodRE = regexp.MustCompile("^[A-Z]+$")

// Parse reads a rule such as "GET /repos/*".
func Parse(pattern string) (r wire.Rule, err error) {
	method, path, ok := strings.Cut(pattern, " ")
	if !ok {
		method, path = "", pattern
	}
	r = wire.Rule{Method: method, Path: path}
	if _, bad := Split(path); bad != nil || method != "" && !methodRE.MatchString(method) || ok && method == "" || strings.ContainsAny(path, " ?#%") {
		return r, fmt.Errorf("%q is not a rule such as \"GET /repos/*\"", pattern)
	}
	for part := range strings.SplitSeq(path, "/") {
		if part != "*" && strings.Contains(part, "*") {
			return r, fmt.Errorf("%q: a * stands for a whole part of the path", pattern)
		}
	}
	return r, nil
}
