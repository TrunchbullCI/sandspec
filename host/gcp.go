package host

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/netip"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// GCP runs each sandbox on its own Compute Engine VM, through the gcloud
// command and its sign-in. Google Cloud deletes the VM and its disk when its
// time is up. It has no service account, and only SSH from this computer's
// address gets in.
//
// The project needs its default network, unless there is a Template.
type GCP struct {
	Project string // that of the gcloud command by default
	Zone    string // that of the gcloud command, or "us-central1-a"
	Size    string // "e2-medium" by default
	// Template is the name or URL of an instance template for the VMs. It
	// decides the image, disk, network, tags and service account, and must let
	// SSH in from here. Its labels are kept, and its metadata is replaced. SSH
	// then goes to the internal address, and nothing but VMs is created or
	// changed.
	Template string
}

var (
	_ Provider = GCP{}
	_ Cleaner  = GCP{}
	_ cloud    = GCP{}
)

func (GCP) Name() string { return "gcp" }

func (g GCP) template() string { return g.Template }

func (g GCP) size() string { return cmp.Or(g.Size, "e2-medium") }

var googleArm = regexp.MustCompile(`^(t2a|c4a|n4a)-`)

func (g GCP) arch() string {
	if googleArm.MatchString(g.size()) {
		return "arm64"
	}
	return "amd64"
}

func (g GCP) compute(ctx context.Context, into any, args ...string) error {
	args = append([]string{"compute"}, args...)
	if g.Project != "" {
		args = append(args, "--project", g.Project)
	}
	out, err := tool(ctx, "https://cloud.google.com/sdk/docs/install", "gcloud", append(args, "--format", "json", "--quiet")...)
	if err != nil || into == nil {
		return err
	}
	if err := json.Unmarshal(out, into); err != nil {
		return fmt.Errorf("gcloud compute %s: %w", args[1], err)
	}
	return nil
}

func (g GCP) zone(ctx context.Context) string {
	if g.Zone != "" {
		return g.Zone
	}
	out, _ := tool(ctx, "", "gcloud", "config", "get-value", "compute/zone", "--quiet")
	return cmp.Or(strings.TrimSpace(string(out)), "us-central1-a")
}

type gcpRule struct {
	Name         string   `json:"name"`
	SourceRanges []string `json:"sourceRanges"`
}

// rules returns the two firewall rules of this computer that exist.
func (g GCP) rules(ctx context.Context, owner string) (ssh, deny *gcpRule, err error) {
	var all []gcpRule
	err = g.compute(ctx, &all, "firewall-rules", "list", "--filter", "name=(simbox-"+owner+"-ssh simbox-"+owner+"-deny)")
	for _, r := range all {
		switch r.Name {
		case "simbox-" + owner + "-ssh":
			ssh = &r
		case "simbox-" + owner + "-deny":
			deny = &r
		}
	}
	return ssh, deny, err
}

// allow keeps two firewall rules for this computer. A default network lets the
// whole internet use SSH, so everything else has to be denied to our VMs.
func (g GCP) allow(ctx context.Context, owner string, from netip.Addr) (string, error) {
	ssh, deny, err := g.rules(ctx, owner)
	if err != nil {
		return "", err
	}
	tag := "simbox-" + owner
	create := func(name, action, what, source, priority string) error {
		return g.compute(ctx, nil, "firewall-rules", "create", name, "--network", "default", "--direction", "INGRESS",
			"--action", action, "--rules", what, "--source-ranges", source, "--target-tags", tag, "--priority", priority,
			"--description", "Made by simbox for its own VMs")
	}
	if deny == nil {
		if err := create(tag+"-deny", "DENY", "all", "0.0.0.0/0", "11"); err != nil {
			return "", err
		}
	}
	cidr := netip.PrefixFrom(from, 32).String()
	if ssh == nil {
		return tag, create(tag+"-ssh", "ALLOW", "tcp:22", cidr, "10")
	}
	if !slices.Equal(ssh.SourceRanges, []string{cidr}) {
		return tag, g.compute(ctx, nil, "firewall-rules", "update", ssh.Name, "--source-ranges", cidr)
	}
	return tag, nil
}

func (g GCP) launch(ctx context.Context, vm cloudVM, tag, userData string) (string, error) {
	// A VM's name is shorter than a sandbox's may be, so that is a label.
	sum := sha256.Sum256([]byte(vm.Owner + " " + vm.Name))
	name, zone := "simbox-"+hex.EncodeToString(sum[:8]), g.zone(ctx)
	all := map[string]string{}
	if g.Template != "" {
		// Labels given for a VM replace all those of its template.
		var t struct {
			Properties struct{ Labels map[string]string }
		}
		if err := g.compute(ctx, &t, "instance-templates", "describe", g.Template); err != nil {
			return "", err
		}
		maps.Copy(all, t.Properties.Labels)
	}
	maps.Copy(all, vm.tags())
	var labels []string
	for k, v := range all {
		labels = append(labels, k+"="+v)
	}
	slices.Sort(labels)
	life := strconv.Itoa(max(int(time.Until(vm.Expires).Round(time.Second).Seconds()), 60)) + "s"
	args := []string{"instances", "create", name, "--zone", zone, "--machine-type", g.size(),
		"--max-run-duration", life, "--instance-termination-action", "DELETE", "--labels", strings.Join(labels, ","),
		"--metadata", "block-project-ssh-keys=TRUE,enable-oslogin=FALSE,serial-port-enable=FALSE",
		"--metadata-from-file", "user-data=" + userData}
	if g.Template != "" {
		args = append(args, "--source-instance-template", g.Template)
	} else {
		args = append(args, "--image-project", "ubuntu-os-cloud", "--image-family", "ubuntu-2604-lts-"+g.arch(),
			"--boot-disk-size", "20GB", "--boot-disk-type", "pd-balanced", "--boot-disk-auto-delete",
			"--no-service-account", "--no-scopes", "--network", "default", "--tags", tag)
	}
	if err := g.compute(ctx, nil, args...); err != nil {
		return "", err
	}
	return zone + "/" + name, nil
}

func (GCP) ready() string { return "true" }

func (g GCP) list(ctx context.Context, owner string) ([]cloudVM, error) {
	var got []struct {
		Name, Zone, Status string
		Labels             map[string]string
		NetworkInterfaces  []struct {
			NetworkIP     string
			AccessConfigs []struct{ NatIP string }
		}
	}
	if err := g.compute(ctx, &got, "instances", "list", "--filter", "labels."+cloudOwner+"="+owner); err != nil {
		return nil, err
	}
	var all []cloudVM
	for _, i := range got {
		vm := cloudVM{ID: path.Base(i.Zone) + "/" + i.Name, State: strings.ToLower(i.Status), Running: i.Status == "RUNNING"}
		for _, n := range i.NetworkInterfaces {
			if g.Template != "" {
				vm.Address = cmp.Or(vm.Address, n.NetworkIP)
				continue
			}
			for _, a := range n.AccessConfigs {
				vm.Address = cmp.Or(vm.Address, a.NatIP)
			}
		}
		if tagged(&vm, i.Labels, owner) {
			all = append(all, vm)
		}
	}
	return all, nil
}

func (g GCP) remove(ctx context.Context, id string) error {
	zone, name, _ := strings.Cut(id, "/")
	return g.compute(ctx, nil, "instances", "delete", name, "--zone", zone, "--delete-disks", "all")
}

func (g GCP) clean(ctx context.Context, owner string) error {
	ssh, deny, err := g.rules(ctx, owner)
	if err != nil {
		return err
	}
	for _, r := range []*gcpRule{ssh, deny} { // the denial goes last
		if r != nil {
			if err := g.compute(ctx, nil, "firewall-rules", "delete", r.Name); err != nil {
				return err
			}
		}
	}
	return nil
}

// Create starts a VM, or returns the one that has the name already.
func (g GCP) Create(ctx context.Context, name string, ttl time.Duration, progress func(string)) (VM, error) {
	return cloudCreate(ctx, g, name, ttl, progress)
}

func (g GCP) Find(ctx context.Context, name string) (VM, error) { return cloudFind(ctx, g, name) }

// List returns what this computer created in the project.
func (g GCP) List(ctx context.Context) ([]Entry, error) { return cloudList(ctx, g) }

func (g GCP) Destroy(ctx context.Context, name string) error { return cloudDestroy(ctx, g, name) }

// Clean removes the firewall rules, unless there is a Template. They cost
// nothing to keep.
func (g GCP) Clean(ctx context.Context) error { return cloudClean(ctx, g) }
