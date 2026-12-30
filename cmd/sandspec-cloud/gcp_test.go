package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TrunchbullCI/sandspec/internal/cloudjob"
)

// fakeGoogle keeps VMs, objects and versions of the secret as files.
func fakeGoogle(dir string, args []string) (string, error) {
	log, err := os.OpenFile(filepath.Join(dir, "log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	fmt.Fprintln(log, strings.Join(args, " "))
	log.Close()
	value := func(name string) string { return args[slices.Index(args, name)+1] }
	object := func(url string) string {
		return filepath.Join(dir, "bucket", strings.TrimPrefix(url, "gs://"+value("--project")+"-sandspec/"))
	}
	put := func(name string) error {
		data, err := io.ReadAll(os.Stdin)
		return errors.Join(err, os.MkdirAll(filepath.Dir(name), 0o755), os.WriteFile(name, data, 0o600))
	}
	versions, _ := filepath.Glob(dir + "/versions/*")
	switch strings.Join(args[:3], " ") {
	case "config get-value project":
		return "acme\n", nil
	case "storage cp -":
		return "", put(object(args[3]))
	case "storage objects list":
		found, _ := filepath.Glob(object(args[3]))
		for i := range found {
			found[i], _ = filepath.Rel(dir+"/bucket", found[i])
		}
		return strings.Join(found, "\n") + "\n", nil
	case "storage rsync --recursive":
		return "", os.CopyFS(args[4], os.DirFS(object(args[3])))
	case "secrets versions list":
		slices.Reverse(versions)
		out := ""
		for _, v := range versions {
			out += "projects/1/secrets/s/versions/" + filepath.Base(v) + "\n"
		}
		return out, nil
	case "secrets versions add":
		n := 1
		if len(versions) > 0 {
			last, _ := strconv.Atoi(filepath.Base(versions[len(versions)-1]))
			n = last + 1
		}
		return "", put(dir + "/versions/" + strconv.Itoa(n))
	case "secrets versions access":
		data, err := os.ReadFile(dir + "/versions/" + args[3])
		return string(data), err
	case "secrets versions destroy":
		return "", os.Remove(dir + "/versions/" + args[3])
	case "compute instances create":
		return "[]", put(dir + "/vms/" + args[3])
	case "compute instances list":
		found, _ := filepath.Glob(dir + "/vms/*")
		vms := []map[string]any{{"name": "someone-elses", "status": "RUNNING", "networkInterfaces": []any{map[string]string{"subnetwork": "https://x/subnetworks/default"}}}}
		for _, f := range found {
			vms = append(vms, map[string]any{"name": filepath.Base(f), "status": "RUNNING", "networkInterfaces": []any{map[string]string{"subnetwork": "https://x/subnetworks/sandspec"}}})
		}
		data, err := json.Marshal(vms)
		return string(data), err
	case "compute instances delete":
		for _, name := range args[3:slices.Index(args, "--zone")] {
			if os.Remove(dir+"/vms/"+name) != nil {
				return "", fmt.Errorf("The resource '%s' was not found", name)
			}
		}
		return "", nil
	case "infra-manager deployments describe", "infra-manager deployments delete", "iam service-accounts delete", "storage rm --recursive":
		return "", nil
	}
	if args[0] == "storage" && args[1] == "cat" {
		data, err := os.ReadFile(object(args[2]))
		return string(data), err
	}
	return "", fmt.Errorf("unknown command %q", args)
}

func standGoogle(t *testing.T) (dir string, ran func() string) {
	t.Helper()
	dir = stand(t)
	t.Setenv("SANDSPEC_CLOUD", "gcp")
	put(t, dir+"/bucket/install.json", `{"name":"sandspec","zone":"us-central1-a","runner":"sandspec-runner-1","secret":"sandspec-keys","subnet":"sandspec","repositories":["Acme/sims"],"max_parallel":3,"max_hours":12}`)
	return dir, func() string { data, _ := os.ReadFile(dir + "/log"); return string(data) }
}

func TestGoogleKeys(t *testing.T) {
	dir, ran := standGoogle(t)
	if _, _, errs := call(t, "", "keys"); !strings.Contains(errs, "no keys yet") {
		t.Errorf("no keys: %q", errs)
	}
	must(t, "sk-first\n", "keys", "set", "ANTHROPIC_API_KEY")
	must(t, "sk-second\n", "keys", "set", "ANTHROPIC_API_KEY")
	left, _ := filepath.Glob(dir + "/versions/*")
	if data, _ := os.ReadFile(dir + "/versions/2"); string(data) != `{"ANTHROPIC_API_KEY":"sk-second"}` || len(left) != 1 {
		t.Errorf("stored %s; versions: %v", data, left)
	}
	if strings.Contains(ran(), "sk-") {
		t.Error("the key was an argument, which every process can see")
	}
}

func TestGoogleRun(t *testing.T) {
	dir, ran := standGoogle(t)
	_, git := repository(t)
	git("update-ref", "refs/remotes/origin/main", "HEAD")
	out := must(t, "", "start", "fix-the-shop", "--try", "nothing=true", "--project", "other")
	id := strings.TrimPrefix(strings.SplitN(out, "\n", 2)[0], "started ")
	if !strings.Contains(out, "sandspec-cloud fetch "+id+" --project other\n") {
		t.Errorf("the next command would look in the wrong project: %s", out)
	}
	data, _ := os.ReadFile(dir + "/bucket/runs/" + id + "/job.json")
	if job, err := cloudjob.Parse(data); err != nil || job.ID != id || job.Repository != "acme/sims" {
		t.Errorf("job: %+v, %v", job, err)
	}
	if !strings.Contains(ran(), "compute instances create sandspec-run-"+id+" --zone us-central1-a --source-instance-template sandspec-runner-1 ") {
		t.Error(ran())
	}
	if out := must(t, "", "status"); !strings.Contains(out, id+"  starting") || strings.Contains(out, "someone") {
		t.Error(out)
	}

	now := time.Now().UTC()
	save(t, dir, id, cloudjob.Status{State: cloudjob.Running, Started: now, Planned: 1})
	must(t, "", "stop", id)
	if _, err := os.Stat(dir + "/bucket/runs/" + id + "/stop"); err != nil {
		t.Error("nothing tells the runner to stop")
	}
	if err := os.Remove(dir + "/vms/sandspec-run-" + id); err != nil {
		t.Error("stop has to leave the VM alone, so that it can save its results")
	}
	if out := must(t, "", "status"); !strings.Contains(out, id+"  ended early") {
		t.Errorf("the runner is gone: %s", out)
	}
	put(t, dir+"/bucket/runs/"+id+"/results/result.json", "{}")
	to := t.TempDir() + "/here"
	must(t, "", "fetch", id, "--out", to)
	if _, err := os.Stat(to + "/result.json"); err != nil {
		t.Error(err)
	}

	if code, _, errs := call(t, "", "start", "fix-the-shop", "--try", "nothing=true", "--parallel", "4", "--attempts", "4"); code != 1 || !strings.Contains(errs, "3 attempts at a time") {
		t.Errorf("exit %d, %s", code, errs)
	}
	git("remote", "set-url", "origin", "git@github.com:evil/sims.git")
	if code, _, errs := call(t, "", "start", "fix-the-shop", "--try", "nothing=true"); code != 1 || !strings.Contains(errs, "does not allow evil/sims") {
		t.Errorf("exit %d, %s", code, errs)
	}
}

func TestGoogleRemove(t *testing.T) {
	dir, ran := standGoogle(t)
	for _, name := range []string{"sandspec-run-shop-1", "simbox-1", "simbox-2"} {
		put(t, dir+"/vms/"+name, "")
	}
	if code, _, errs := call(t, "sandspec\n", "remove"); code != 1 || !strings.Contains(errs, "--results") {
		t.Errorf("it did not say that the results go too: exit %d, %s", code, errs)
	}
	if code, _, _ := call(t, "yes\n", "remove", "--results"); code != 1 || strings.Contains(ran(), "delete") {
		t.Error("it deleted something without the name")
	}
	must(t, "sandspec\n", "remove", "--results")
	at := 0
	for _, want := range []string{
		"compute instances delete sandspec-run-shop-1 --zone",
		"compute instances delete simbox-1 simbox-2 --zone",
		"infra-manager deployments delete projects/acme/locations/us-central1/deployments/sandspec ",
		"storage rm --recursive gs://acme-sandspec-setup ",
		"iam service-accounts delete sandspec-installer@acme.iam.gserviceaccount.com ",
	} {
		i := strings.Index(ran()[at:], want)
		if i < 0 {
			t.Fatalf("no %q, or too early, in:\n%s", want, ran())
		}
		at += i
	}
	if strings.Contains(ran(), "someone-elses") {
		t.Error("it touched another VM")
	}
}
