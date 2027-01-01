package sim

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/TrunchbullCI/sandspec/harness"
	"github.com/TrunchbullCI/sandspec/host"
	"github.com/TrunchbullCI/sandspec/internal/redact"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

// The types below are the format in RESULTS.md. A pointer that is nil is
// written as null, which means "not known" or "does not apply".

type document struct {
	Format        string        `json:"format"`
	FormatVersion int           `json:"format_version"`
	ID            string        `json:"id"`
	CreatedBy     string        `json:"created_by"`
	StartedAt     time.Time     `json:"started_at"`
	FinishedAt    *time.Time    `json:"finished_at"`
	Simulation    docSimulation `json:"simulation"`
	Version       docVersion    `json:"version"`
	Host          docHost       `json:"host"`
	Limits        docLimits     `json:"limits"`
	Plan          docPlan       `json:"plan"`
	Agents        []docAgent    `json:"agents"`
	Attempts      []docAttempt  `json:"attempts"`
}

type docSimulation struct {
	Name        string     `json:"name"`
	Module      *string    `json:"module"`
	Package     *string    `json:"package"`
	Mode        docMode    `json:"mode"`
	Participant string     `json:"participant"`
	Goal        string     `json:"goal"`
	Events      []docEvent `json:"events"`
	Checks      []string   `json:"checks"`
	Views       []docView  `json:"views"`
}

type docView struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
}

type docMode struct {
	Kind       string `json:"kind"`
	MaxSteps   int    `json:"max_steps,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
	TickMS     int64  `json:"tick_ms,omitempty"`
	Clock      string `json:"clock,omitempty"`
}

type docEvent struct {
	Name string `json:"name"`
	AtMS *int64 `json:"at_ms"`
	Turn *int   `json:"turn"`
}

type docVersion struct {
	Fingerprint *string `json:"fingerprint"`
	Label       *string `json:"label"`
	Commit      *string `json:"commit"`
	Modified    *bool   `json:"modified"`
	Locked      bool    `json:"locked"`
}

type docHost struct {
	Provider string  `json:"provider"`
	Region   *string `json:"region"`
	Size     *string `json:"size"`
	Arch     *string `json:"arch"`
	NewVM    bool    `json:"new_vm_per_attempt"`
}

type docLimits struct {
	Memory    int64   `json:"memory_bytes"`
	CPUs      float64 `json:"cpus"`
	Processes int     `json:"processes"`
	Disk      int64   `json:"disk_bytes"`
}

type docPlan struct {
	Attempts int `json:"attempts_per_agent"`
	Parallel int `json:"parallel"`
}

type docAgent struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Kind        string   `json:"kind"`
	Program     *string  `json:"program"`
	Version     *string  `json:"program_version"`
	Model       *string  `json:"model"`
	OtherModels []string `json:"other_models"`
	Tools       []string `json:"tools"` // null means all
	MaxRequests *int     `json:"max_requests"`
	MaxTurns    *int     `json:"max_turns"`
	TimeoutMS   *int64   `json:"timeout_ms"`
}

type docAttempt struct {
	Agent          string              `json:"agent"`
	Number         int                 `json:"number"`
	Seed           uint64              `json:"seed"`
	Status         string              `json:"status"`
	Grade          *docGrade           `json:"grade"`
	Error          *docError           `json:"error"`
	StartedAt      time.Time           `json:"started_at"`
	SetupMS        *int64              `json:"setup_ms"`
	PlayMS         *int64              `json:"play_ms"`
	End            *string             `json:"end"`
	Steps          int                 `json:"steps"`
	BaseImage      *string             `json:"base_image"`
	AgentFinished  *bool               `json:"agent_finished"`
	AgentError     *string             `json:"agent_error"`
	Checks         map[string]docCheck `json:"checks"`
	Usage          *docUsage           `json:"usage"`
	SecretsRemoved int                 `json:"secrets_removed"`
	Recording      *docRecording       `json:"recording"`
	Files          docFiles            `json:"files"`
}

type docGrade struct {
	Pass  bool    `json:"pass"`
	Score float64 `json:"score"`
	Notes string  `json:"notes"`
}

type docError struct {
	Stage   string `json:"stage"`
	Message string `json:"message"`
}

type docCheck struct {
	Passed  int     `json:"passed"`
	Total   int     `json:"total"`
	Failure *string `json:"failure"`
	LeftOut int     `json:"left_out"`
}

type docRecording struct {
	Status   string  `json:"status"`
	Error    *string `json:"error"`
	Pictures int     `json:"pictures"`
	Bytes    int     `json:"bytes"`
}

type docUsage struct {
	Requests     *int     `json:"requests"`
	InputTokens  *int     `json:"input_tokens"`
	OutputTokens *int     `json:"output_tokens"`
	Turns        *int     `json:"turns"`
	CostUSD      *float64 `json:"cost_usd"`
	CostSource   *string  `json:"cost_source"`
}

type docFiles struct {
	Events      *docFile `json:"events"`
	Transcript  *docFile `json:"transcript"`
	Connections *docFile `json:"connections"`
	Output      *docFile `json:"output"`
	View        *docFile `json:"view"`
}

type docFile struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	Bytes     int    `json:"bytes"`
	Truncated bool   `json:"truncated"`
}

// docPicture is a line of view.jsonl.
type docPicture struct {
	Time   time.Time `json:"time"`
	AtMS   int64     `json:"at_ms"`
	View   string    `json:"view"`
	State  string    `json:"state"`
	Status *int      `json:"status"`
	Detail *string   `json:"detail"`
	Image  *docImage `json:"image"`
}

type docImage struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	Bytes     int    `json:"bytes"`
	MediaType string `json:"media_type"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
}

// lineHead starts every line of events.jsonl.
type lineHead struct {
	Time time.Time `json:"time"`
	AtMS int64     `json:"at_ms"`
	Type string    `json:"type"`
}

// known returns nil for a zero value.
func known[T comparable](v T) *T {
	var zero T
	if v == zero {
		return nil
	}
	return &v
}

func orEmpty[T any](list []T) []T {
	if list == nil {
		return []T{}
	}
	return list
}

// folder writes the results of a comparison while it goes on.
type folder struct {
	dir     string
	doc     document
	seat    string
	kinds   []Agent // who has the seat, in the order of the agents
	locked  map[string]bool
	planned int
}

func newFolder(ctx context.Context, s Scenario, on host.Provider, contenders []Contender, scenarios []Scenario, c *Comparison, o CompareOptions) (*folder, error) {
	at := s.seat(o.Participant)
	bare := s.Sandbox.Without(s.Sandbox.Harnesses()...)
	limits := bare.Limits()
	f := &folder{
		dir: o.Out, seat: s.Participants[at].Name, planned: max(o.Attempts, 1) * len(scenarios),
		locked: map[string]bool{"amd64": bare.LockedFor("amd64"), "arm64": bare.LockedFor("arm64")},
	}
	src := readSource(ctx, bare, func(text string) {
		if o.Progress != nil {
			o.Progress(text)
		}
	})
	f.doc = document{
		Format: "sandspec/results", FormatVersion: 1, ID: strings.ToLower(rand.Text()), CreatedBy: src.library, StartedAt: time.Now().UTC(),
		Simulation: s.describe(at),
		Version:    docVersion{Fingerprint: known(src.fingerprint), Label: known(s.Version), Commit: known(src.commit), Modified: src.modified},
		Host:       docHost{Provider: on.Name(), NewVM: true},
		Limits:     docLimits{Memory: limits.Memory, CPUs: limits.CPUs, Processes: limits.Processes, Disk: limits.Disk},
		Plan:       docPlan{Attempts: max(o.Attempts, 1), Parallel: max(o.Parallel, 1)},
		Attempts:   []docAttempt{},
	}
	f.doc.Simulation.Module, f.doc.Simulation.Package = known(src.module), known(src.pkg)
	region, size := host.Describe(on)
	f.doc.Host.Region, f.doc.Host.Size = known(region), known(size)
	for i, one := range scenarios {
		agent := one.Participants[at].Agent
		f.kinds = append(f.kinds, agent)
		f.doc.Agents = append(f.doc.Agents, one.describeAgent(agent, c.Standings[i].Name, contenders[i].Name))
	}
	if err := os.MkdirAll(f.dir, 0o755); err != nil {
		return nil, err
	}
	if entries, err := os.ReadDir(f.dir); err != nil || len(entries) > 0 {
		return nil, cmp.Or(err, fmt.Errorf("the results need a new folder, and %s has files in it", f.dir))
	}
	return f, f.write()
}

func (s Scenario) describe(at int) docSimulation {
	p := s.Participants[at]
	goal := s.Goal
	if name, ok := p.Agent.(Harness); ok && goal == "" {
		h, _ := s.Sandbox.Harness(string(name))
		goal = h.Goal
	}
	hide := redact.New(s.Sandbox.Secrets())
	d := docSimulation{Name: s.Name, Participant: p.Name, Goal: hide.Text(paragraphs(goal, p.Instructions)), Events: []docEvent{}, Checks: []string{}, Views: []docView{}}
	turns, turnBased := s.Mode.(TurnBased)
	if turnBased {
		d.Mode = docMode{Kind: "turn-based", MaxSteps: turns.withDefaults().MaxSteps}
	} else if m, ok := s.Mode.(Dynamic); ok {
		m = m.withDefaults()
		d.Mode = docMode{Kind: "dynamic", DurationMS: m.Duration.Milliseconds(), TickMS: m.interval().Round(time.Millisecond).Milliseconds(), Clock: "stepped"}
		if m.Clock == (WallClock{}) {
			d.Mode.Clock = "wall"
		}
	}
	for _, e := range s.Events {
		one := docEvent{Name: hide.Text(e.Name)}
		if e.At != 0 || e.Turn != 0 || e.When != nil {
			if turnBased {
				one.Turn = &e.Turn
			} else {
				ms := e.At.Milliseconds()
				one.AtMS = &ms
			}
		}
		d.Events = append(d.Events, one)
	}
	for _, c := range s.Checks {
		d.Checks = append(d.Checks, hide.Text(c.Name))
	}
	for _, v := range s.Views {
		w, h := v.size()
		d.Views = append(d.Views, docView{v.Name, hide.Text(v.Address), w, h})
	}
	return d
}

func (s Scenario) describeAgent(agent Agent, id, chosen string) docAgent {
	d := docAgent{ID: id, Name: cmp.Or(chosen, id), Kind: "script", OtherModels: []string{}}
	switch agent := agent.(type) {
	case Harness:
		h, _ := s.Sandbox.Harness(string(agent))
		title, version := harness.Describe(h.Agent)
		d.Kind, d.Name = "harness", cmp.Or(chosen, title+", "+h.Model)
		d.Program, d.Version, d.Model = known(h.Agent.Name()), known(version), known(h.Model)
		d.OtherModels = orEmpty(h.OtherModels)
		if len(h.Tools) > 0 {
			d.Tools = h.Tools
		}
		d.MaxRequests, d.MaxTurns = known(cmp.Or(h.MaxRequests, sandbox.DefaultMaxRequests)), known(h.MaxTurns)
		d.TimeoutMS = known(cmp.Or(h.Timeout, sandbox.DefaultTimeout).Milliseconds())
	case Model:
		d.Kind, d.Name, d.Model = "model", cmp.Or(chosen, agent.Name), known(agent.Name)
	}
	return d
}

// add writes down an attempt that is over.
func (f *folder) add(contender int, a Attempt) error {
	id := f.doc.Agents[contender].ID
	sc := a.scene
	d := docAttempt{
		Agent: id, Number: a.Number, Seed: a.Seed, StartedAt: sc.asked.UTC(), Steps: a.Steps,
		BaseImage: known(sc.base), Checks: map[string]docCheck{}, SecretsRemoved: sc.removed,
	}
	switch {
	case a.Err != nil || a.Grade == nil:
		d.Status, d.Error = "error", &docError{Stage: sc.stage, Message: fmt.Sprint(a.Err)}
	default:
		d.Status, d.Grade, d.End = "failed", &docGrade{a.Grade.Pass, a.Grade.Score, a.Grade.Notes}, known(string(a.End))
		if a.Grade.Pass {
			d.Status = "passed"
		}
	}
	if !sc.began.IsZero() {
		setup, play := sc.began.Sub(sc.asked).Milliseconds(), sc.ended.Sub(sc.began).Milliseconds()
		d.SetupMS, d.PlayMS = &setup, &play
	}
	if sc.arch != "" && f.doc.Host.Arch == nil {
		f.doc.Host.Arch, f.doc.Version.Locked = &sc.arch, f.locked[sc.arch]
	}
	var outcome scenarioOutcome
	_ = json.Unmarshal(a.Outcome, &outcome)
	for name, c := range outcome.Checks {
		d.Checks[name] = docCheck{c.Passed, c.Total, known(c.Failure), c.LeftOut}
	}
	var output []byte
	switch agent := f.kinds[contender].(type) {
	case Harness:
		if h, ok := a.Harnesses[string(agent)]; ok {
			d.AgentFinished, output = &h.Done, h.Output
			if !h.Done {
				d.AgentError = known(cmp.Or(h.Error, "it was cut off"))
			}
			d.Usage = &docUsage{Requests: &h.Requests, InputTokens: known(h.InputTokens), OutputTokens: known(h.OutputTokens), Turns: known(h.Turns), CostUSD: known(h.CostUSD)}
			if h.Requests == 0 && a.Err != nil {
				d.Usage.Requests = nil // the machine may be gone
			}
			if h.CostUSD != 0 {
				d.Usage.CostSource = known("agent")
			}
		}
	case Model:
		if u := a.Players[f.seat].Usage; u != nil {
			d.Usage = &docUsage{Requests: &u.Requests, InputTokens: known(u.InputTokens), OutputTokens: known(u.OutputTokens)}
		}
	}

	var errs []error
	save := func(name string, data []byte, cut bool) *docFile {
		file := path.Join("attempts", id, fmt.Sprint(a.Number), name)
		to := filepath.Join(f.dir, filepath.FromSlash(file))
		if err := errors.Join(os.MkdirAll(filepath.Dir(to), 0o755), os.WriteFile(to, data, 0o600)); err != nil {
			errs = append(errs, err)
			return nil
		}
		sum := sha256.Sum256(data)
		return &docFile{Path: file, SHA256: hex.EncodeToString(sum[:]), Bytes: len(data), Truncated: cut}
	}
	if len(sc.moments) > 0 {
		d.Files.Events = save("events.jsonl", jsonLines(sc.lines()), false)
	}
	if sc.transcript {
		lines, users := []any{}, map[int]string{}
		for _, e := range a.Transcript {
			users[e.Run] = cmp.Or(e.User, users[e.Run]) // only the start of a run says it
			e.User = users[e.Run]
			if e.Time = e.Time.UTC(); e.Start != nil || e.Out != "" || e.Err != "" || e.Exit != nil {
				lines = append(lines, e)
			}
		}
		d.Files.Transcript = save("transcript.jsonl", jsonLines(lines), sc.transcriptCut)
	}
	if sc.connections {
		lines := []any{}
		for _, c := range a.Connections {
			c.Time = c.Time.UTC()
			lines = append(lines, c.Connection)
		}
		d.Files.Connections = save("connections.jsonl", jsonLines(lines), sc.connectionsCut)
	}
	if output != nil {
		d.Files.Output = save("output.jsonl", output, false)
	}
	if r := a.Recording; r != nil {
		d.Recording = &docRecording{Status: r.Status, Error: known(r.Error)}
		lines, saved := []any{}, map[string]*docFile{}
		for _, p := range r.Pictures {
			l := docPicture{Time: p.Time.UTC(), AtMS: p.Time.Sub(sc.began).Milliseconds(), View: p.View, State: "no_answer", Status: known(p.Status), Detail: known(p.Detail)}
			if len(p.Image) > 0 {
				sum := sha256.Sum256(p.Image)
				name := path.Join("frames", hex.EncodeToString(sum[:8])+".webp")
				file, again := saved[name]
				if !again {
					if file = save(name, p.Image, false); file == nil {
						continue
					}
					saved[name] = file
					d.Recording.Pictures++
					d.Recording.Bytes += file.Bytes
				}
				l.State, l.Image = "page", &docImage{file.Path, file.SHA256, file.Bytes, "image/webp", p.Width, p.Height}
			}
			lines = append(lines, l)
		}
		d.Files.View = save("view.jsonl", jsonLines(lines), r.Status == "truncated")
	}

	f.doc.Attempts = append(f.doc.Attempts, d)
	order := func(id string) int {
		return slices.IndexFunc(f.doc.Agents, func(a docAgent) bool { return a.ID == id })
	}
	slices.SortFunc(f.doc.Attempts, func(a, b docAttempt) int {
		return cmp.Or(order(a.Agent)-order(b.Agent), a.Number-b.Number)
	})
	if len(f.doc.Attempts) == f.planned {
		now := time.Now().UTC()
		f.doc.FinishedAt = &now
	}
	if err := errors.Join(append(errs, f.write())...); err != nil {
		return fmt.Errorf("write the results: %w", err)
	}
	return nil
}

// write replaces result.json. A reader never sees half of it.
func (f *folder) write() error {
	data, err := json.MarshalIndent(f.doc, "", "  ")
	if err != nil {
		return err
	}
	to := filepath.Join(f.dir, "result.json")
	return errors.Join(os.WriteFile(to+".new", append(data, '\n'), 0o600), os.Rename(to+".new", to))
}

func jsonLines(lines []any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	for _, l := range lines {
		_ = enc.Encode(l) // plain values only
	}
	return b.Bytes()
}

// lines returns the lines of events.jsonl. Times count from the start of play,
// and are negative before it.
func (s *scene) lines() []any {
	from := s.began
	if from.IsZero() {
		from = s.ended
	}
	since := func(t time.Time) int64 { return t.Sub(from).Milliseconds() }
	var all []any
	for _, m := range s.moments {
		head := lineHead{m.at.UTC(), since(m.at), m.kind}
		switch m.kind {
		case "event":
			all = append(all, struct {
				lineHead
				Name string `json:"name"`
			}{head, m.name})
		case "check":
			all = append(all, struct {
				lineHead
				Name   string  `json:"name"`
				Passed bool    `json:"passed"`
				Detail *string `json:"detail"`
			}{head, m.name, m.ok, known(m.detail)})
		case "turn":
			all = append(all, struct {
				lineHead
				Participant string  `json:"participant"`
				Turn        int     `json:"turn"`
				AskedAtMS   int64   `json:"asked_at_ms"`
				Result      string  `json:"result"`
				Detail      *string `json:"detail"`
			}{head, m.name, m.turn, since(m.asked), m.result, known(m.detail)})
		case "end":
			all = append(all, struct {
				lineHead
				Reason string `json:"reason"`
			}{head, m.detail})
		case "grade":
			all = append(all, struct {
				lineHead
				docGrade
			}{head, docGrade{m.grade.Pass, m.grade.Score, m.grade.Notes}})
		case "error":
			all = append(all, struct {
				lineHead
				docError
			}{head, docError{m.name, m.detail}})
		default:
			all = append(all, head)
		}
	}
	return all
}
