package e2e

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	sim "github.com/TrunchbullCI/sandspec"
	"github.com/TrunchbullCI/sandspec/internal/camera"
	"github.com/TrunchbullCI/sandspec/sandbox"
)

// A page goes away and comes back while it is filmed. Without a browser the
// same scenario has the same grade and no film.
func TestViews(t *testing.T) {
	machine := vm(t)
	if _, err := camera.Find(); err != nil && os.Getenv("CI") != "" {
		t.Fatal(err)
	} else if err != nil {
		t.Skip(err)
	}
	scenario := sim.Scenario{
		Name: "comes-back", Sandbox: shop(sandbox.Network{Open: []int{8000}}),
		Mode:         sim.Dynamic{TickRate: 4, Duration: 12 * time.Second},
		Participants: []sim.Participant{{Name: "operator", User: "ops", Agent: script("true")}},
		Events: []sim.Happening{
			{Name: "gone", At: 4 * time.Second, Do: sim.StopService("shop")},
			{Name: "back", At: 8 * time.Second, Do: sim.Exec("systemctl start shop")},
		},
		Views: []sim.View{{Name: "shop", Address: "http://localhost:8000/", Width: 640, Height: 400}},
		Grader: func(ctx context.Context, l *sandbox.Live, _ sim.Record) (sim.Grade, error) {
			_, err := l.Get(ctx, 8000, "/")
			return sim.Grade{Pass: err == nil, Score: 1}, nil
		},
	}
	play := func() sim.Attempt {
		t.Helper()
		r, err := scenario.Run(t.Context(), machine, sim.Options{}, sandbox.Options{})
		if err != nil {
			t.Fatal(err)
		}
		return r.Attempts[0]
	}
	filmed := play()
	r := filmed.Recording
	if r == nil || r.Status != "complete" || r.Error != "" {
		t.Fatalf("%+v", r)
	}
	var looks []string
	for _, p := range r.Pictures {
		t.Logf("%s %d, %d bytes, %q", p.Time.Format("15:04:05.000"), p.Status, len(p.Image), p.Detail)
		look := "page"
		if len(p.Image) == 0 {
			look = "nothing"
		}
		if len(looks) == 0 || looks[len(looks)-1] != look {
			looks = append(looks, look)
		}
	}
	if first, last := r.Pictures[0], r.Pictures[len(r.Pictures)-1]; !slices.Equal(looks, []string{"page", "nothing", "page"}) || first.Status != 200 || !slices.Equal(first.Image, last.Image) {
		t.Errorf("it saw %q", looks)
	}

	t.Setenv(camera.Variable, "/nowhere/chrome")
	without := play()
	if r := without.Recording; r == nil || r.Status != "failed" || r.Error == "" || len(r.Pictures) > 0 {
		t.Errorf("without a browser: %+v", r)
	}
	if !filmed.Grade.Pass || !without.Grade.Pass || filmed.Grade.Score != without.Grade.Score {
		t.Errorf("the camera changed the grade: %+v, %+v", filmed.Grade, without.Grade)
	}
}
