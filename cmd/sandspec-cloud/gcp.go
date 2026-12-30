package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/TrunchbullCI/sandspec/internal/cloudjob"
)

// googleInstall is an installation of deploy/gcp.
type googleInstall struct {
	project, region, bucket string

	// The rest is in install.json, which Terraform writes.
	Name         string
	Zone         string
	Runner       string // the runner's instance template
	Secret       string
	Subnet       string
	Repositories []string
	MaxParallel  int `json:"max_parallel"`
	MaxHours     int `json:"max_hours"`
}

func (g *googleInstall) gcloud(ctx context.Context, input []byte, args ...string) ([]byte, error) {
	return tool(ctx, input, "gcloud", append(args, "--project", g.project, "--quiet")...)
}

func findGCP(ctx context.Context, name, project, region string) (install, error) {
	if project == "" {
		out, err := tool(ctx, nil, "gcloud", "config", "get-value", "project", "--quiet")
		if err != nil {
			return nil, err
		}
		if project = strings.TrimSpace(string(out)); project == "" || project == "(unset)" {
			return nil, errors.New("name the project with --project")
		}
	}
	g := &googleInstall{project: project, bucket: project + "-" + name}
	out, err := g.gcloud(ctx, nil, "storage", "cat", "gs://"+g.bucket+"/install.json")
	if err != nil {
		return nil, fmt.Errorf("find %s in the project %s; --stack and --project choose another: %w", name, project, err)
	}
	if err := json.Unmarshal(out, g); err != nil {
		return nil, err
	}
	if g.region = region; region == "" && strings.Contains(g.Zone, "-") {
		g.region = g.Zone[:strings.LastIndex(g.Zone, "-")]
	}
	return g, nil
}

func (g *googleInstall) url(id, name string) string {
	return "gs://" + g.bucket + "/" + cloudjob.Folder(id) + "/" + name
}

// machine is the name of a run's runner, which learns the run from it.
func (g *googleInstall) machine(id string) string { return g.Name + "-run-" + id }

func (g *googleInstall) start(ctx context.Context, j cloudjob.Job) error {
	// The runner checks these too. Here they save the wait for a VM.
	if !slices.ContainsFunc(g.Repositories, func(r string) bool { return strings.EqualFold(r, j.Repository) }) {
		return fmt.Errorf("this installation does not allow %s; it allows %s", j.Repository, strings.Join(g.Repositories, ", "))
	}
	if j.Parallel > g.MaxParallel {
		return fmt.Errorf("this installation allows %d attempts at a time", g.MaxParallel)
	}
	if n := len(g.machine(j.ID)); n > 63 {
		return fmt.Errorf("the name of the run is %d characters too long", n-63)
	}
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	if _, err := g.gcloud(ctx, data, "storage", "cp", "-", g.url(j.ID, "job.json"), "--if-generation-match", "0"); err != nil {
		return err
	}
	_, err = g.gcloud(ctx, nil, "compute", "instances", "create", g.machine(j.ID), "--zone", g.Zone, "--source-instance-template", g.Runner, "--format", "json")
	return err
}

func (g *googleInstall) stop(ctx context.Context, id string) (int, error) {
	all, err := g.runners(ctx)
	if r, ok := all[id]; err != nil || !ok || r.State == ended {
		return 0, err
	}
	_, err = g.gcloud(ctx, []byte("stop\n"), "storage", "cp", "-", g.url(id, "stop"))
	return 1, err
}

type googleVM struct{ Name, Status string }

// vms returns every VM in the installation's network. Nothing else is in it.
func (g *googleInstall) vms(ctx context.Context) ([]googleVM, error) {
	out, err := g.gcloud(ctx, nil, "compute", "instances", "list", "--zones", g.Zone, "--format", "json(name,status,networkInterfaces[].subnetwork)")
	if err != nil {
		return nil, err
	}
	var got []struct {
		googleVM
		NetworkInterfaces []struct{ Subnetwork string }
	}
	if err := json.Unmarshal(out, &got); err != nil {
		return nil, err
	}
	var all []googleVM
	for _, vm := range got {
		if len(vm.NetworkInterfaces) > 0 && path.Base(vm.NetworkInterfaces[0].Subnetwork) == g.Subnet {
			all = append(all, vm.googleVM)
		}
	}
	return all, nil
}

func (g *googleInstall) runners(ctx context.Context) (map[string]runnerState, error) {
	vms, err := g.vms(ctx)
	all := map[string]runnerState{}
	for _, vm := range vms {
		id, ok := strings.CutPrefix(vm.Name, g.machine(""))
		if !ok {
			continue
		}
		state := vm.Status
		if slices.Contains([]string{"STOPPING", "TERMINATED", "SUSPENDING", "SUSPENDED"}, state) {
			state = ended
		}
		all[id] = runnerState{Run: id, State: state}
	}
	return all, err
}

func (g *googleInstall) objects(ctx context.Context, pattern string) ([]string, error) {
	out, err := g.gcloud(ctx, nil, "storage", "objects", "list", "gs://"+g.bucket+"/"+pattern, "--format", "value(name)")
	return strings.Fields(string(out)), err
}

func (g *googleInstall) runs(ctx context.Context) ([]string, error) {
	found, err := g.objects(ctx, "runs/*/job.json")
	var ids []string
	for _, name := range found {
		if id := path.Base(path.Dir(name)); cloudjob.ValidID(id) {
			ids = append(ids, id)
		}
	}
	return ids, err
}

func (g *googleInstall) read(ctx context.Context, id, name string) ([]byte, error) {
	found, err := g.objects(ctx, cloudjob.Folder(id)+"/"+name)
	if err != nil || len(found) == 0 {
		return nil, err
	}
	return g.gcloud(ctx, nil, "storage", "cat", g.url(id, name))
}

func (g *googleInstall) download(ctx context.Context, id, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil { // gcloud wants it to exist
		return err
	}
	_, err := g.gcloud(ctx, nil, "storage", "rsync", "--recursive", g.url(id, "results"), dir)
	return err
}

func (g *googleInstall) versions(ctx context.Context) ([]string, error) {
	out, err := g.gcloud(ctx, nil, "secrets", "versions", "list", g.Secret, "--filter", "state=ENABLED", "--sort-by", "~createTime", "--format", "value(name)")
	var all []string
	for _, v := range strings.Fields(string(out)) {
		all = append(all, path.Base(v))
	}
	return all, err
}

func (g *googleInstall) keys(ctx context.Context) (map[string]string, error) {
	versions, err := g.versions(ctx)
	if err != nil || len(versions) == 0 {
		return map[string]string{}, err
	}
	out, err := g.gcloud(ctx, nil, "secrets", "versions", "access", versions[0], "--secret", g.Secret)
	if err != nil {
		return nil, err
	}
	return parseKeys(out)
}

// saveKeys also destroys the older versions, so that a key that was replaced is
// gone.
func (g *googleInstall) saveKeys(ctx context.Context, keys map[string]string) error {
	old, err := g.versions(ctx)
	if err != nil {
		return err
	}
	data, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	if _, err := g.gcloud(ctx, data, "secrets", "versions", "add", g.Secret, "--data-file", "-"); err != nil {
		return err
	}
	for _, v := range old {
		if _, err := g.gcloud(ctx, nil, "secrets", "versions", "destroy", v, "--secret", g.Secret); err != nil {
			return fmt.Errorf("the keys are saved, but version %s with the old ones is still there: %w", v, err)
		}
	}
	return nil
}

func (g *googleInstall) removal(results bool) (string, error) {
	if !results {
		return "", errors.New("on Google Cloud the results are deleted too; fetch those you want to keep, then add --results")
	}
	return "its keys and all results", nil
}

func (g *googleInstall) remove(ctx context.Context, _ bool) error {
	// Runners go first, because they start the others. Then a second look finds
	// what one of them had just started.
	for {
		vms, err := g.vms(ctx)
		if err != nil {
			return err
		}
		if len(vms) == 0 {
			break
		}
		var runners, others []string
		for _, vm := range vms {
			if strings.HasPrefix(vm.Name, g.machine("")) {
				runners = append(runners, vm.Name)
			} else {
				others = append(others, vm.Name)
			}
		}
		for _, names := range [][]string{runners, others} {
			if len(names) == 0 {
				continue
			}
			// One that has just deleted itself is no reason to stop.
			_, err = g.gcloud(ctx, nil, append(append([]string{"compute", "instances", "delete"}, names...), "--zone", g.Zone)...)
			if err != nil && !strings.Contains(err.Error(), "was not found") {
				return err
			}
		}
	}
	deployment := "projects/" + g.project + "/locations/" + g.region + "/deployments/" + g.Name
	if _, err := g.gcloud(ctx, nil, "infra-manager", "deployments", "describe", deployment, "--format", "value(name)"); err != nil {
		return fmt.Errorf("its VMs are deleted, but it is not in Infrastructure Manager in %s; if you installed it with terraform, run terraform destroy now: %w", g.region, err)
	}
	if _, err := g.gcloud(ctx, nil, "infra-manager", "deployments", "delete", deployment); err != nil {
		return err
	}
	// install.sh made these two.
	setup := "gs://" + g.bucket + "-setup"
	if _, err := g.gcloud(ctx, nil, "storage", "rm", "--recursive", setup); err != nil {
		return fmt.Errorf("everything is deleted but the bucket %s with the logs of the installation, and the account that installed it: %w", setup, err)
	}
	installer := g.Name + "-installer@" + g.project + ".iam.gserviceaccount.com"
	if _, err := g.gcloud(ctx, nil, "iam", "service-accounts", "delete", installer); err != nil {
		return fmt.Errorf("everything is deleted but the account %s that installed it: %w", installer, err)
	}
	return nil
}
