package sim

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type chatRequest struct {
	Model       string
	Temperature float64
	Messages    []chatMessage
}

// stubModel serves chat completions. reply returns a status and either the
// model's text or an error body.
func stubModel(t *testing.T, reply func(n int, r chatRequest) (int, string)) Model {
	t.Helper()
	t.Setenv("STUB_KEY", "secret-key")
	n := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer secret-key" {
			t.Errorf("request to %s with authorization %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		var req chatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		n++
		status, text := reply(n, req)
		w.WriteHeader(status)
		if status != http.StatusOK {
			fmt.Fprint(w, text)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": text}}},
			"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 2},
		})
	}))
	t.Cleanup(server.Close)
	return Model{BaseURL: server.URL + "/v1", Name: "stub", KeyEnv: "STUB_KEY", Extra: map[string]any{"temperature": 0.5}}
}

func TestModelPlays(t *testing.T) {
	m := stubModel(t, func(n int, r chatRequest) (int, string) {
		if r.Model != "stub" || r.Temperature != 0.5 || !strings.Contains(r.Messages[0].Content, "Get there first.") ||
			!strings.Contains(r.Messages[0].Content, `"by"`) {
			t.Errorf("request %d: %+v", n, r)
		}
		last := r.Messages[len(r.Messages)-1].Content
		switch n {
		case 1:
			return 200, `{"by":7}`
		case 2:
			if !strings.Contains(last, "refused: by must be 1 to 3, not 7") {
				t.Errorf("the model was not told about the rejection: %q", last)
			}
			return 503, "busy"
		}
		return 200, "I will move.\n```json\n{\"by\": 3}\n```"
	})
	s := raceIn(TurnBased{Retries: 1}, m)
	s.Participants[0].Instructions = "Get there first."
	a := mustRun(t, s, Options{})
	st := a.Players["a"]
	if a.End != EndDone || st.Rejected != 1 || st.Usage.Requests != a.Steps+2 || st.Usage.InputTokens != 10*(a.Steps+1) {
		t.Fatalf("end %s after %d steps, stats %+v, usage %+v", a.End, a.Steps, st, st.Usage)
	}
	if strings.Contains(logText(t, a.Log), "secret-key") {
		t.Fatal("the API key is in the log")
	}
}

func TestModelHistoryIsBounded(t *testing.T) {
	m := stubModel(t, func(n int, r chatRequest) (int, string) {
		if len(r.Messages) > 2*2+2 {
			t.Errorf("request %d has %d messages", n, len(r.Messages))
		}
		return 200, `{"by":1}`
	})
	m.History = 2
	mustRun(t, raceIn(TurnBased{}, m), Options{})
}

// An outage says nothing about the model, so it must not become a forfeit.
func TestModelOutageIsNotGraded(t *testing.T) {
	for name, status := range map[string]int{"refused": 401, "overloaded": 429} {
		t.Run(name, func(t *testing.T) {
			m := stubModel(t, func(int, chatRequest) (int, string) { return status, "no" })
			r, err := raceIn(TurnBased{ActionTimeout: 700 * time.Millisecond}, m).Run(t.Context(), Options{})
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("HTTP %d", status)) || r.Attempts[0].End != EndError {
				t.Fatalf("end %s, err %v", r.Attempts[0].End, err)
			}
		})
	}
}

func TestFindJSON(t *testing.T) {
	for in, want := range map[string]string{
		`{"a":1}`:                         `{"a":1}`,
		"Sure!\n{\"a\":{\"b\":[1]}} done": `{"a":{"b":[1]}}`,
		"use {braces} then {\"a\":2}":     `{"a":2}`,
		"nothing here":                    "",
	} {
		got, ok := findJSON(in)
		if string(got) != want || ok != (want != "") {
			t.Errorf("findJSON(%q) = %q, %t", in, got, ok)
		}
	}
}
