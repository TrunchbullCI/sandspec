// Command pi declares a test environment in which Pi, the coding agent from
// pi.dev, has to repair a small Python project.
package main

import (
	"context"
	"strings"

	sim "github.com/TrunchbullCI/sandspec"
	"github.com/TrunchbullCI/sandspec/cli"
	"github.com/TrunchbullCI/sandspec/harness"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

func main() { cli.Main(Project, FixSlug) }

const slug = `def slug(title):
    """Turn a title into a part of a web address: "Hello, World!" is hello-world."""
    return title.lower().replace(" ", "-")
`

const tests = `import unittest
from slug import slug


class Slug(unittest.TestCase):
    def test_words(self):
        self.assertEqual(slug("Hello World"), "hello-world")

    def test_punctuation(self):
        self.assertEqual(slug("Hello, World!"), "hello-world")
`

// Project is a Python project that belongs to the agent.
var Project = sandbox.New("ubuntu:24.04",
	sandbox.Name("pi-project"),
	sandbox.Apt("python3", "git"),
	sandbox.User{Name: "dev", Agent: true},
	sandbox.Dir{Path: "/work", Owner: "dev"},
	sandbox.File{Path: "/work/slug.py", Content: slug, Owner: "dev"},
	sandbox.File{Path: "/work/test_slug.py", Content: tests, Owner: "dev"},

	sandbox.Harness{
		Agent:       harness.Pi{Version: "1.12.0"},
		Model:       "anthropic/claude-sonnet-5-6", // or openai/..., openrouter/...
		User:        "dev",
		Dir:         "/work",
		Context:     "Run the tests with: python3 -m unittest",
		MaxRequests: 30,
		Key:         harness.KeyFromEnv("ANTHROPIC_API_KEY"),
	},
)

// FixSlug grades with titles that the agent has not seen.
var FixSlug = sim.Scenario{
	Name:         "fix-slug",
	Sandbox:      Project,
	Mode:         sim.TurnBased{MaxSteps: 1},
	Goal:         "A test of this project fails. Repair the code, for other titles as well.",
	Participants: []sim.Participant{{Name: "developer", User: "dev", Agent: sim.Harness("pi")}},
	Grader: func(ctx context.Context, l *sandbox.Live, _ sim.Record) (sim.Grade, error) {
		// As the agent's user, because this runs the agent's code.
		r, err := l.Run(ctx, sandbox.Cmd{User: "dev", Dir: "/work", Args: []string{
			"python3", "-c", `from slug import slug; print(slug("Tea & cake?"), slug("  50% off...  today "))`,
		}})
		if err != nil {
			return sim.Grade{}, err
		}
		if got := strings.TrimSpace(string(r.Stdout)); got != "tea-cake 50-off-today" {
			return sim.Grade{Notes: "other titles give " + got}, nil
		}
		return sim.Grade{Pass: true, Score: 1}, nil
	},
}
