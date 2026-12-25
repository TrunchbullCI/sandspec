package sim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// Model is an agent backed by an OpenAI-compatible chat completions API. It
// runs in the calling program, so no sandbox ever holds the API key.
type Model struct {
	// BaseURL ends before "/chat/completions", such as
	// "https://api.openai.com/v1".
	BaseURL string
	Name    string
	// KeyEnv names the environment variable that holds the API key. Leave
	// it empty for servers that need none.
	KeyEnv string
	// History is how many earlier turns stay in the conversation. The
	// default is 20.
	History int
	// Extra fields are added to every request, such as "temperature".
	Extra map[string]any
	// Client defaults to http.DefaultClient.
	Client *http.Client
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type modelPlayer struct {
	Model
	key    string
	system chatMessage
	turns  [][2]chatMessage
	usage  Usage
}

// Join starts a new conversation.
func (m Model) Join(_ context.Context, seat Seat) (Player, error) {
	if m.BaseURL == "" || m.Name == "" {
		return nil, errors.New("Model needs BaseURL and Name")
	}
	p := &modelPlayer{Model: m}
	if m.KeyEnv != "" {
		if p.key = os.Getenv(m.KeyEnv); p.key == "" {
			return nil, fmt.Errorf("environment variable %s is not set", m.KeyEnv)
		}
	}
	if p.Client == nil {
		p.Client = http.DefaultClient
	}
	if p.History == 0 {
		p.History = 20
	}
	var b strings.Builder
	fmt.Fprintf(&b, "You are the player %q in a simulation with %d player(s).\n", seat.Player, len(seat.Players))
	if seat.Instructions != "" {
		fmt.Fprintf(&b, "%s\n", seat.Instructions)
	}
	fmt.Fprintf(&b, "Each message is an observation as JSON. Reply with your action as one JSON value and nothing else. It must match this JSON Schema:\n%s", seat.ActionSchema)
	p.system = chatMessage{"system", b.String()}
	return p, nil
}

func (p *modelPlayer) Usage() Usage { return p.usage }
func (p *modelPlayer) Close() error { return nil }

func (p *modelPlayer) Act(ctx context.Context, t Turn) (json.RawMessage, error) {
	content := string(t.Observation)
	if t.Rejected != "" {
		content = "Your last action was refused: " + t.Rejected + "\n" + content
	}
	ask := chatMessage{"user", content}
	messages := []chatMessage{p.system}
	for _, turn := range p.turns {
		messages = append(messages, turn[0], turn[1])
	}
	reply, err := p.complete(ctx, append(messages, ask))
	if err != nil {
		return nil, err
	}
	p.turns = append(p.turns, [2]chatMessage{ask, {"assistant", reply}})
	if len(p.turns) > p.History {
		p.turns = p.turns[len(p.turns)-p.History:]
	}
	action, ok := findJSON(reply)
	if !ok {
		return nil, &InvalidAction{"the reply contains no JSON value"}
	}
	return action, nil
}

// complete retries failures of the service until ctx ends. A service failure
// is never reported as the player's miss.
func (p *modelPlayer) complete(ctx context.Context, messages []chatMessage) (string, error) {
	body := map[string]any{}
	maps.Copy(body, p.Extra)
	body["model"], body["messages"] = p.Name, messages
	data, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	delay := 500 * time.Millisecond
	for {
		reply, wait, err := p.request(ctx, data)
		if err == nil {
			return reply, nil
		}
		if ctx.Err() != nil && wait == 0 {
			return "", ctx.Err()
		}
		if wait < 0 {
			return "", fmt.Errorf("model %s: %w", p.Name, err)
		}
		if wait == 0 {
			wait = delay
			delay *= 2
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("model %s kept failing until the deadline: %v", p.Name, err)
		case <-time.After(wait):
		}
	}
}

// request makes one call. After an error, a negative wait means retrying is
// useless and zero means the caller picks the delay.
func (p *modelPlayer) request(ctx context.Context, body []byte) (reply string, wait time.Duration, err error) {
	url := strings.TrimSuffix(p.BaseURL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", -1, err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.key != "" {
		req.Header.Set("Authorization", "Bearer "+p.key)
	}
	p.usage.Requests++
	resp, err := p.Client.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return "", 0, err
	}
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("HTTP %d: %.300s", resp.StatusCode, bytes.TrimSpace(data))
		if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
			return "", -1, err
		}
		if s, convErr := strconv.Atoi(resp.Header.Get("Retry-After")); convErr == nil && s > 0 {
			return "", time.Duration(s) * time.Second, err
		}
		return "", 0, err
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			Prompt     int `json:"prompt_tokens"`
			Completion int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", -1, fmt.Errorf("invalid response: %w", err)
	}
	if len(out.Choices) == 0 {
		return "", -1, errors.New("response has no choices")
	}
	p.usage.InputTokens += out.Usage.Prompt
	p.usage.OutputTokens += out.Usage.Completion
	return out.Choices[0].Message.Content, 0, nil
}

// findJSON returns the reply itself if it is JSON, or the first object or
// array inside it.
func findJSON(s string) (json.RawMessage, bool) {
	s = strings.TrimSpace(s)
	if json.Valid([]byte(s)) {
		return json.RawMessage(s), true
	}
	for i, c := range s {
		if c != '{' && c != '[' {
			continue
		}
		var raw json.RawMessage
		if json.NewDecoder(strings.NewReader(s[i:])).Decode(&raw) == nil {
			return raw, true
		}
	}
	return nil, false
}
