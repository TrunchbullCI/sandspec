package host

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
	"time"
)

// AWS runs each sandbox on its own EC2 instance, through the aws command and
// its credentials. The instance turns itself off when its time is up, which
// terminates it and deletes its disk. It has no role, and only SSH from this
// computer's address gets in.
//
// The account needs a default VPC in the region, unless there is a Template.
type AWS struct {
	Region string // that of the aws command by default
	Size   string // "t3.medium" by default
	// Template is a launch template for the VMs, as "lt-0123:4" with its
	// version, or as "lt-0123" for its default version. It decides the
	// image, disk, network and metadata options, and must let SSH in from here
	// and terminate a VM that turns itself off. SSH then goes to the private
	// address, and nothing but VMs is created or changed.
	Template string
}

var (
	_ Provider = AWS{}
	_ Cleaner  = AWS{}
	_ cloud    = AWS{}
)

func (AWS) Name() string { return "aws" }

func (a AWS) template() string { return a.Template }

func (a AWS) size() string { return cmp.Or(a.Size, "t3.medium") }

// graviton matches types such as t4g.medium and c7gn.large, and not g5.xlarge.
var graviton = regexp.MustCompile(`^([a-z]+[0-9]+g[a-z]*|a1)\.`)

func (a AWS) arch() string {
	if graviton.MatchString(a.size()) {
		return "arm64"
	}
	return "amd64"
}

func (a AWS) ec2(ctx context.Context, into any, args ...string) error {
	args = append([]string{"ec2"}, args...)
	if a.Region != "" {
		args = append(args, "--region", a.Region)
	}
	out, err := tool(ctx, "https://docs.aws.amazon.com/cli/latest/userguide/getting-started-install.html", "aws",
		append(args, "--output", "json", "--no-cli-pager")...)
	if err != nil || into == nil {
		return err
	}
	if err := json.Unmarshal(out, into); err != nil {
		return fmt.Errorf("aws %s: %w", args[1], err)
	}
	return nil
}

type awsTag struct{ Key, Value string }

func awsTags(kind string, tags map[string]string) map[string]any {
	list := []awsTag{{"Name", "simbox " + tags[cloudName]}}
	for _, k := range []string{cloudName, cloudOwner, cloudExpires} {
		if tags[k] != "" {
			list = append(list, awsTag{k, tags[k]})
		}
	}
	return map[string]any{"ResourceType": kind, "Tags": list}
}

func asJSON(v any) string {
	data, _ := json.Marshal(v) // only plain values
	return string(data)
}

type awsGroup struct {
	ID    string            `json:"GroupId"`
	Rules []json.RawMessage `json:"IpPermissions"`
}

func (a AWS) group(ctx context.Context, owner string) (*awsGroup, error) {
	var got struct{ SecurityGroups []awsGroup }
	err := a.ec2(ctx, &got, "describe-security-groups", "--filters", "Name=tag:"+cloudOwner+",Values="+owner)
	if err != nil || len(got.SecurityGroups) == 0 {
		return nil, err
	}
	return &got.SecurityGroups[0], nil
}

// allow keeps one security group for this computer.
func (a AWS) allow(ctx context.Context, owner string, from netip.Addr) (string, error) {
	g, err := a.group(ctx, owner)
	if err != nil {
		return "", err
	}
	if g == nil {
		g = &awsGroup{}
		if err := a.ec2(ctx, g, "create-security-group", "--group-name", "simbox-"+owner, "--description", "SSH from the computer that runs simbox",
			"--tag-specifications", asJSON([]any{awsTags("security-group", map[string]string{cloudOwner: owner})})); err != nil {
			return "", err
		}
	}
	cidr := netip.PrefixFrom(from, 32).String()
	open := false
	var old []json.RawMessage
	for _, rule := range g.Rules {
		var r struct {
			FromPort, ToPort int
			IpProtocol       string
			IpRanges         []struct{ CidrIp string }
			Ipv6Ranges       []any
		}
		if err := json.Unmarshal(rule, &r); err != nil {
			return "", err
		}
		if r.IpProtocol == "tcp" && r.FromPort == 22 && r.ToPort == 22 && len(r.IpRanges) == 1 && r.IpRanges[0].CidrIp == cidr && len(r.Ipv6Ranges) == 0 {
			open = true
			continue
		}
		old = append(old, rule)
	}
	if len(old) > 0 {
		if err := a.ec2(ctx, nil, "revoke-security-group-ingress", "--group-id", g.ID, "--ip-permissions", asJSON(old)); err != nil {
			return "", err
		}
	}
	if !open {
		if err := a.ec2(ctx, nil, "authorize-security-group-ingress", "--group-id", g.ID, "--protocol", "tcp", "--port", "22", "--cidr", cidr); err != nil {
			return "", err
		}
	}
	return g.ID, nil
}

func (a AWS) launch(ctx context.Context, vm cloudVM, group, userData string) (string, error) {
	var got struct{ Instances []struct{ InstanceId string } }
	args := []string{"run-instances", "--count", "1", "--instance-type", a.size(), "--user-data", "file://" + userData,
		"--tag-specifications", asJSON([]any{awsTags("instance", vm.tags()), awsTags("volume", vm.tags())})}
	if id, version, ok := strings.Cut(a.Template, ":"); ok {
		args = append(args, "--launch-template", "LaunchTemplateId="+id+",Version="+version)
	} else if id != "" {
		args = append(args, "--launch-template", "LaunchTemplateId="+id)
	} else {
		args = append(args, "--security-group-ids", group,
			"--image-id", "resolve:ssm:/aws/service/canonical/ubuntu/server/26.04/stable/current/"+a.arch()+"/hvm/ebs-gp3/ami-id",
			// The timer in userData turns it off, and this makes that final.
			"--instance-initiated-shutdown-behavior", "terminate",
			"--block-device-mappings", `[{"DeviceName":"/dev/sda1","Ebs":{"VolumeSize":16,"VolumeType":"gp3","DeleteOnTermination":true}}]`,
			"--metadata-options", "HttpEndpoint=enabled,HttpTokens=required,HttpPutResponseHopLimit=1")
	}
	err := a.ec2(ctx, &got, args...)
	if err != nil {
		return "", err
	}
	if len(got.Instances) != 1 {
		return "", errors.New("aws run-instances: no instance in the answer")
	}
	return got.Instances[0].InstanceId, nil
}

func (AWS) ready() string { return "systemctl is-active simbox-expire.timer" }

func (a AWS) list(ctx context.Context, owner string) ([]cloudVM, error) {
	var got struct {
		Reservations []struct {
			Instances []struct {
				InstanceId, PublicIpAddress, PrivateIpAddress string
				State                                         struct{ Name string }
				Tags                                          []awsTag
			}
		}
	}
	if err := a.ec2(ctx, &got, "describe-instances", "--filters", "Name=tag:"+cloudOwner+",Values="+owner,
		"Name=instance-state-name,Values=pending,running,stopping,stopped"); err != nil {
		return nil, err
	}
	var all []cloudVM
	for _, r := range got.Reservations {
		for _, i := range r.Instances {
			tags := map[string]string{}
			for _, t := range i.Tags {
				tags[t.Key] = t.Value
			}
			vm := cloudVM{ID: i.InstanceId, Address: i.PublicIpAddress, State: i.State.Name, Running: i.State.Name == "running"}
			if a.Template != "" {
				vm.Address = i.PrivateIpAddress
			}
			if tagged(&vm, tags, owner) {
				all = append(all, vm)
			}
		}
	}
	return all, nil
}

func (a AWS) remove(ctx context.Context, id string) error {
	return a.ec2(ctx, nil, "terminate-instances", "--instance-ids", id)
}

func (a AWS) clean(ctx context.Context, owner string) error {
	g, err := a.group(ctx, owner)
	if err != nil || g == nil {
		return err
	}
	// It is in use until the last instance is gone, which takes a minute.
	for deadline := time.Now().Add(cloudDeadline); ; {
		err := a.ec2(ctx, nil, "delete-security-group", "--group-id", g.ID)
		if err == nil || !strings.Contains(err.Error(), "DependencyViolation") || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(cloudPoll):
		}
	}
}

// Create starts an instance, or returns the one that has the name already.
func (a AWS) Create(ctx context.Context, name string, ttl time.Duration, progress func(string)) (VM, error) {
	return cloudCreate(ctx, a, name, ttl, progress)
}

func (a AWS) Find(ctx context.Context, name string) (VM, error) { return cloudFind(ctx, a, name) }

// List returns what this computer created in the region.
func (a AWS) List(ctx context.Context) ([]Entry, error) { return cloudList(ctx, a) }

func (a AWS) Destroy(ctx context.Context, name string) error { return cloudDestroy(ctx, a, name) }

// Clean removes the security group, unless there is a Template. It costs
// nothing to keep.
func (a AWS) Clean(ctx context.Context) error { return cloudClean(ctx, a) }
