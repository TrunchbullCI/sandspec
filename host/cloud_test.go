package host

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// No test here talks to a cloud. This program stands for aws, gcloud and ssh:
// they are links to it, and they share a file with what exists.
func TestMain(m *testing.M) {
	if run, ok := map[string]func([]string, *fake) (string, error){"aws": fakeAWS, "gcloud": fakeGoogle, "ssh": fakeSSH}[filepath.Base(os.Args[0])]; ok {
		f := load()
		f.Log = append(f.Log, append([]string{filepath.Base(os.Args[0])}, os.Args[1:]...))
		out, err := run(os.Args[1:], f)
		f.save()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Print(out)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type fake struct {
	VMs    []fakeVM
	Groups map[string]*fakeGroup // or firewall rules
	Log    [][]string
	Broken string // a command that fails, or "boot"
}

type fakeVM struct {
	ID, State, UserData string
	Tags                map[string]string
	Asked               int
}

type fakeGroup struct {
	Owner string
	From  []string
	Deny  bool
}

func load() *fake {
	f := &fake{Groups: map[string]*fakeGroup{}}
	data, _ := os.ReadFile(os.Getenv("SIMBOX_FAKE"))
	_ = json.Unmarshal(data, f)
	return f
}

func (f *fake) save() {
	data, _ := json.Marshal(f)
	_ = os.WriteFile(os.Getenv("SIMBOX_FAKE"), data, 0o600)
}

func (f *fake) ran(program, command string) (all [][]string) {
	for _, l := range f.Log {
		if l[0] == program && strings.Contains(strings.Join(l, " "), command) {
			all = append(all, l)
		}
	}
	return all
}

func (f *fake) remove(id string) error {
	n := len(f.VMs)
	f.VMs = slices.DeleteFunc(f.VMs, func(v fakeVM) bool { return v.ID == id })
	if len(f.VMs) == n {
		return errors.New("not found: " + id)
	}
	return nil
}

func (f *fake) start(id string, tags map[string]string, userData string) {
	data, _ := os.ReadFile(userData)
	f.VMs = append(f.VMs, fakeVM{ID: id, State: "pending", Tags: tags, UserData: string(data)})
}

// advance starts VMs that were asked about before.
func (f *fake) advance() {
	for i := range f.VMs {
		if v := &f.VMs[i]; v.State == "pending" {
			if v.Asked++; v.Asked > 2 {
				v.State = "running"
			}
		}
	}
}

func flagOf(args []string, name string) string {
	if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

func fakeAWS(args []string, f *fake) (string, error) {
	if args[1] == f.Broken {
		return "", errors.New("UnauthorizedOperation: You are not authorized to perform this operation")
	}
	switch args[1] {
	case "describe-security-groups":
		var groups []any
		for id, g := range f.Groups {
			var rules []any
			for _, from := range g.From {
				rules = append(rules, map[string]any{"IpProtocol": "tcp", "FromPort": 22, "ToPort": 22, "IpRanges": []any{map[string]any{"CidrIp": from}}, "Ipv6Ranges": []any{}})
			}
			groups = append(groups, map[string]any{"GroupId": id, "IpPermissions": rules})
		}
		return asJSON(map[string]any{"SecurityGroups": groups}), nil
	case "create-security-group":
		f.Groups["sg-1"] = &fakeGroup{}
		return `{"GroupId":"sg-1"}`, nil
	case "authorize-security-group-ingress":
		g := f.Groups[flagOf(args, "--group-id")]
		g.From = append(g.From, flagOf(args, "--cidr"))
		return "{}", nil
	case "revoke-security-group-ingress":
		f.Groups[flagOf(args, "--group-id")].From = nil
		return "{}", nil
	case "delete-security-group":
		delete(f.Groups, flagOf(args, "--group-id"))
		return "", nil
	case "run-instances":
		var specs []struct {
			ResourceType string
			Tags         []awsTag
		}
		if err := json.Unmarshal([]byte(flagOf(args, "--tag-specifications")), &specs); err != nil {
			return "", err
		}
		tags := map[string]string{}
		for _, t := range specs[0].Tags {
			tags[t.Key] = t.Value
		}
		f.start("i-1", tags, strings.TrimPrefix(flagOf(args, "--user-data"), "file://"))
		return `{"Instances":[{"InstanceId":"i-1"}]}`, nil
	case "describe-instances":
		// The filter is ignored here, so the caller has to check as well.
		f.advance()
		var all []any
		for _, v := range f.VMs {
			var tags []awsTag
			for k, t := range v.Tags {
				tags = append(tags, awsTag{k, t})
			}
			i := map[string]any{"InstanceId": v.ID, "State": map[string]any{"Name": v.State}, "Tags": tags}
			if v.State == "running" {
				i["PublicIpAddress"], i["PrivateIpAddress"] = "203.0.113.9", private
			}
			all = append(all, map[string]any{"Instances": []any{i}})
		}
		return asJSON(map[string]any{"Reservations": all}), nil
	case "terminate-instances":
		return "{}", f.remove(flagOf(args, "--instance-ids"))
	}
	return "", fmt.Errorf("unexpected aws %q", args)
}

func fakeGoogle(args []string, f *fake) (string, error) {
	if args[0] == "config" {
		return "europe-west4-b\n", nil
	}
	command := args[1] + " " + args[2]
	if command == f.Broken {
		return "", errors.New("PERMISSION_DENIED")
	}
	switch command {
	case "firewall-rules list":
		var all []any
		for name, g := range f.Groups {
			all = append(all, map[string]any{"name": name, "sourceRanges": g.From})
		}
		return asJSON(all), nil
	case "firewall-rules create":
		f.Groups[args[3]] = &fakeGroup{From: []string{flagOf(args, "--source-ranges")}, Deny: flagOf(args, "--action") == "DENY"}
		return "[]", nil
	case "firewall-rules update":
		f.Groups[args[3]].From = []string{flagOf(args, "--source-ranges")}
		return "[]", nil
	case "firewall-rules delete":
		delete(f.Groups, args[3])
		return "[]", nil
	case "instance-templates describe":
		return `{"name":"mine","properties":{"labels":{"team":"shop","simbox":"not-this"}}}`, nil
	case "instances create":
		tags := map[string]string{}
		for l := range strings.SplitSeq(flagOf(args, "--labels"), ",") {
			k, v, _ := strings.Cut(l, "=")
			tags[k] = v
		}
		_, file, _ := strings.Cut(flagOf(args, "--metadata-from-file"), "=")
		f.start(flagOf(args, "--zone")+"/"+args[3], tags, file)
		return "[]", nil
	case "instances list":
		f.advance()
		var all []any
		for _, v := range f.VMs {
			zone, name, _ := strings.Cut(v.ID, "/")
			i := map[string]any{"name": name, "zone": "https://www.googleapis.com/compute/v1/projects/p/zones/" + zone, "status": "STAGING", "labels": v.Tags}
			if v.State == "running" {
				i["status"] = "RUNNING"
				i["networkInterfaces"] = []any{map[string]any{"networkIP": private, "accessConfigs": []any{map[string]any{"natIP": "203.0.113.9"}}}}
			}
			all = append(all, i)
		}
		return asJSON(all), nil
	case "instances delete":
		return "[]", f.remove(flagOf(args, "--zone") + "/" + args[3])
	}
	return "", fmt.Errorf("unexpected gcloud %q", args)
}

func fakeSSH(args []string, f *fake) (string, error) {
	if f.Broken == "boot" {
		return "", errors.New("Connection refused")
	}
	if target := args[len(args)-2]; target != "simbox@"+cmp.Or(os.Getenv("SIMBOX_FAKE_ADDRESS"), "203.0.113.9") || !slices.Contains(args, "StrictHostKeyChecking=yes") {
		return "", fmt.Errorf("unexpected ssh %q", args)
	}
	switch script := args[len(args)-1]; {
	case strings.Contains(script, "uname -sm"):
		return "Linux x86_64\n0\n", nil
	case strings.Contains(script, "cat > "):
		_, _ = io.Copy(io.Discard, os.Stdin)
	case strings.Contains(script, "simbox connect"):
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		return "got " + line, nil
	}
	return "", nil
}

const (
	here    = "198.51.100.7"
	private = "10.1.2.3"
)

func setUp(t *testing.T) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	keygen, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("there is no ssh-keygen")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, to := range map[string]string{"aws": self, "gcloud": self, "ssh": self, "ssh-keygen": keygen} {
		if err := os.Symlink(to, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	tool := filepath.Join(dir, "helper")
	if err := os.WriteFile(tool, []byte("helper"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("SIMBOX_FAKE", filepath.Join(dir, "fake.json"))
	t.Setenv("SIMBOX_CLOUD_STATE", filepath.Join(dir, "a path with spaces"))
	t.Setenv("SIMBOX_HELPER_AMD64", tool)
	t.Setenv("TMPDIR", dir)
	t.Setenv("GORACE", "atexit_sleep_ms=0") // or each of the programs takes a second
	poll, deadline, address, reach := cloudPoll, cloudDeadline, callerAddress, reachable
	t.Cleanup(func() { cloudPoll, cloudDeadline, callerAddress, reachable = poll, deadline, address, reach })
	cloudPoll, cloudDeadline = time.Millisecond, time.Minute
	callerAddress = func(context.Context) (netip.Addr, error) { return netip.MustParseAddr(here), nil }
	reachable = func(string) bool { return true }
}

func clouds(t *testing.T, test func(t *testing.T, c Cleaner)) {
	for _, c := range []Cleaner{AWS{}, GCP{}} {
		t.Run(c.Name(), func(t *testing.T) {
			setUp(t)
			test(t, c)
		})
	}
}

func change(f func(*fake)) {
	s := load()
	f(s)
	s.save()
}

// sshRules says who gets in: the address for SSH, and that nobody else does.
func sshRules(t *testing.T, f *fake, want string) {
	t.Helper()
	for name, g := range f.Groups {
		if g.Deny {
			continue
		}
		if !slices.Equal(g.From, []string{want}) {
			t.Errorf("%s lets %q in, want %s", name, g.From, want)
		}
	}
}

func TestCloudVM(t *testing.T) {
	clouds(t, func(t *testing.T, c Cleaner) {
		ctx := t.Context()
		if _, err := c.Create(ctx, "shop", time.Minute, nil); err == nil {
			t.Error("a TTL of a minute was accepted")
		}
		began := time.Now()
		vm, err := c.Create(ctx, "shop", time.Hour, nil)
		if err != nil {
			t.Fatal(err)
		}
		f := load()
		if len(f.VMs) != 1 {
			t.Fatalf("there are %d VMs", len(f.VMs))
		}
		me, err := loadIdentity(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if tags := f.VMs[0].Tags; tags["simbox"] != "shop" || tags["simbox-owner"] != me.owner || tags["simbox-expires"] == "" {
			t.Errorf("tags %v", tags)
		}
		sshRules(t, f, here+"/32")

		// The VM is told its host key, and ssh is told to accept no other.
		var config struct {
			Users []struct {
				Keys []string `json:"ssh_authorized_keys"`
			}
			Files []struct{ Path, Content, Permissions string } `json:"write_files"`
		}
		text, ok := strings.CutPrefix(f.VMs[0].UserData, "#cloud-config\n")
		if err := json.Unmarshal([]byte(text), &config); err != nil || !ok {
			t.Fatalf("user data: %v", err)
		}
		if len(config.Users) != 1 || !slices.Equal(config.Users[0].Keys, []string{me.public}) {
			t.Errorf("users %+v", config.Users)
		}
		key := filepath.Join(t.TempDir(), "key")
		if err := os.WriteFile(key, []byte(config.Files[0].Content), 0o600); err != nil || config.Files[0].Permissions != "0600" {
			t.Fatal(err)
		}
		public, err := exec.Command("ssh-keygen", "-y", "-f", key).Output()
		if err != nil {
			t.Fatal(err)
		}
		list, err := c.List(ctx)
		if err != nil || len(list) != 1 || list[0].Name != "shop" {
			t.Fatalf("list %+v, %v", list, err)
		}
		if e := list[0].Expires.Sub(began); e < 59*time.Minute || e > 61*time.Minute {
			t.Errorf("it expires after %s", e)
		}
		known, err := os.ReadFile(me.knownHosts(c.Name(), list[0].ID))
		if err != nil || !strings.HasPrefix("simbox "+strings.TrimSpace(string(public)), strings.TrimSpace(string(known))) && string(known) == "" {
			t.Errorf("known hosts %q, want %q, %v", known, public, err)
		}
		if fields := strings.Fields(string(known)); len(fields) < 3 || fields[2] != strings.Fields(string(public))[1] {
			t.Errorf("known hosts %q, want the key %q", known, public)
		}
		if left, _ := filepath.Glob(filepath.Join(os.Getenv("TMPDIR"), "simbox-*")); len(left) != 0 {
			t.Errorf("the host key was left in %q", left)
		}

		// The same name is the same VM.
		if _, err := c.Create(ctx, "shop", time.Hour, nil); err != nil || len(load().VMs) != 1 {
			t.Errorf("a second Create: %d VMs, %v", len(load().VMs), err)
		}
		conn, err := vm.Connect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(conn, "hello")
		if line, err := bufio.NewReader(conn).ReadString('\n'); line != "got hello\n" {
			t.Errorf("got %q, %v", line, err)
		}
		conn.Close()

		// After a move to another network the old address is closed.
		reachable = func(string) bool { return false }
		callerAddress = func(context.Context) (netip.Addr, error) { return netip.MustParseAddr("192.0.2.1"), nil }
		if _, err := c.Find(ctx, "shop"); err != nil {
			t.Fatal(err)
		}
		sshRules(t, load(), "192.0.2.1/32")

		if err := c.Clean(ctx); err == nil {
			t.Error("the rules were removed under a running VM")
		}
		if err := c.Destroy(ctx, "shop"); err != nil {
			t.Fatal(err)
		}
		if err := c.Clean(ctx); err != nil {
			t.Fatal(err)
		}
		if f := load(); len(f.VMs) != 0 || len(f.Groups) != 0 {
			t.Errorf("left: %+v %+v", f.VMs, f.Groups)
		}
		if _, err := c.Find(ctx, "shop"); !errors.Is(err, errNone) {
			t.Errorf("found it after its end: %v", err)
		}
	})
}

func TestCloudTouchesOnlyItsOwn(t *testing.T) {
	clouds(t, func(t *testing.T, c Cleaner) {
		change(func(f *fake) {
			f.VMs = []fakeVM{
				{ID: "z/theirs", State: "running", Tags: map[string]string{"Name": "database"}},
				{ID: "z/colleague", State: "running", Tags: map[string]string{"simbox": "shop", "simbox-owner": "someone"}},
			}
		})
		if all, err := c.List(t.Context()); err != nil || len(all) != 0 {
			t.Errorf("list %+v, %v", all, err)
		}
		if err := c.Destroy(t.Context(), "shop"); !errors.Is(err, errNone) {
			t.Errorf("destroy: %v", err)
		}
		if _, err := c.Create(t.Context(), "shop", time.Hour, nil); err != nil {
			t.Fatal(err)
		}
		if err := c.Destroy(t.Context(), "shop"); err != nil {
			t.Fatal(err)
		}
		if f := load(); len(f.VMs) != 2 {
			t.Errorf("left: %+v", f.VMs)
		}
	})
}

func TestCloudLeavesNothingAfterAFailure(t *testing.T) {
	clouds(t, func(t *testing.T, c Cleaner) {
		launch := map[string]string{"aws": "run-instances", "gcp": "instances create"}[c.Name()]
		for broken, want := range map[string]string{"boot": "Connection refused", launch: "exit status 1"} {
			change(func(f *fake) { f.Broken = broken })
			cloudDeadline = 3 * time.Second
			if _, err := c.Create(t.Context(), "shop", time.Hour, nil); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v", broken, err)
			}
			if f := load(); len(f.VMs) != 0 {
				t.Errorf("%s: left %+v", broken, f.VMs)
			}
		}
		// Ctrl-C while it boots.
		change(func(f *fake) { f.Broken = "boot" })
		cloudDeadline = time.Minute
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		if _, err := c.Create(ctx, "shop", time.Hour, nil); err == nil {
			t.Error("it started")
		}
		if f := load(); len(f.VMs) != 0 {
			t.Errorf("left %+v", f.VMs)
		}
	})
}

func TestAWSInstance(t *testing.T) {
	setUp(t)
	if _, err := (AWS{Region: "eu-west-1"}).Create(t.Context(), "shop", time.Hour, nil); err != nil {
		t.Fatal(err)
	}
	f := load()
	run := f.ran("aws", "run-instances")[0]
	line := strings.Join(run, " ")
	for _, want := range []string{
		"--instance-initiated-shutdown-behavior terminate", `"DeleteOnTermination":true`, "HttpTokens=required", "--security-group-ids sg-1",
		"--instance-type t3.medium", "/amd64/", "--region eu-west-1", `"ResourceType":"volume"`,
	} {
		if !strings.Contains(line, want) {
			t.Errorf("it lacks %s: %s", want, line)
		}
	}
	if strings.Contains(line, "iam") {
		t.Errorf("it has a role: %s", line)
	}
	if data := f.VMs[0].UserData; !strings.Contains(data, "OnCalendar=") || !strings.Contains(data, "poweroff") {
		t.Errorf("it does not turn itself off: %s", data)
	}
	if len(f.ran("ssh", "is-active simbox-expire.timer")) == 0 {
		t.Error("nobody checked that it turns itself off")
	}
	for size, arch := range map[string]string{"t4g.medium": "arm64", "c7gn.large": "arm64", "a1.large": "arm64", "g5.xlarge": "amd64", "g4dn.xlarge": "amd64", "m7i.large": "amd64"} {
		if got := (AWS{Size: size}).arch(); got != arch {
			t.Errorf("%s is %s", size, got)
		}
	}
}

func TestGoogleVM(t *testing.T) {
	setUp(t)
	if _, err := (GCP{Project: "mine"}).Create(t.Context(), "shop", time.Hour, nil); err != nil {
		t.Fatal(err)
	}
	f := load()
	line := strings.Join(f.ran("gcloud", "instances create")[0], " ")
	for _, want := range []string{
		"--instance-termination-action DELETE", "--boot-disk-auto-delete", "--no-service-account", "--no-scopes", "--zone europe-west4-b",
		"--machine-type e2-medium", "--image-family ubuntu-2604-lts-amd64", "--project mine", "block-project-ssh-keys=TRUE",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("it lacks %s: %s", want, line)
		}
	}
	var seconds int
	if _, err := fmt.Sscanf(flagOf(strings.Fields(line), "--max-run-duration"), "%ds", &seconds); err != nil || seconds < 3500 || seconds > 3600 {
		t.Errorf("it lives for %d seconds, %v", seconds, err)
	}
	// The rule that denies has to come after the one that allows.
	deny, allow := f.ran("gcloud", "--action DENY"), f.ran("gcloud", "--action ALLOW")
	if len(deny) != 1 || len(allow) != 1 || flagOf(deny[0], "--priority") != "11" || flagOf(allow[0], "--priority") != "10" ||
		flagOf(deny[0], "--source-ranges") != "0.0.0.0/0" || flagOf(deny[0], "--target-tags") != flagOf(strings.Fields(line), "--tags") {
		t.Errorf("firewall rules: %q %q", deny, allow)
	}
}

// The network belongs to somebody else, who may not let us look at it.
func TestTemplate(t *testing.T) {
	for _, c := range []struct {
		on           Cleaner
		create       string
		want, absent []string
	}{
		{AWS{Template: "lt-1:4"}, "run-instances", []string{
			"--launch-template LaunchTemplateId=lt-1,Version=4 ", "--count 1", "--instance-type t3.medium", "--user-data file://", `"ResourceType":"volume"`,
		}, []string{"--image-id", "--security-group-ids", "--instance-initiated-shutdown-behavior", "--block-device-mappings", "--metadata-options"}},
		{AWS{Template: "lt-1"}, "run-instances", []string{"--launch-template LaunchTemplateId=lt-1 "}, nil},
		{GCP{Template: "mine"}, "instances create", []string{
			"--source-instance-template mine", "--zone europe-west4-b", "--machine-type e2-medium", "--max-run-duration", "--instance-termination-action DELETE",
			"user-data=", "block-project-ssh-keys=TRUE", ",team=shop ", "simbox=shop,",
		}, []string{"--image", "--boot-disk", "--network", "--tags", "service-account", "--no-scopes", "not-this"}},
	} {
		t.Run(c.on.Name(), func(t *testing.T) {
			setUp(t)
			t.Setenv("SIMBOX_FAKE_ADDRESS", private)
			callerAddress = func(context.Context) (netip.Addr, error) {
				t.Error("it asked for this computer's address")
				return netip.Addr{}, errors.New("no")
			}
			reachable = func(string) bool { return false }
			ctx := t.Context()
			if _, err := c.on.Create(ctx, "shop", time.Hour, nil); err != nil {
				t.Fatal(err)
			}
			line := strings.Join(load().ran(map[string]string{"aws": "aws", "gcp": "gcloud"}[c.on.Name()], c.create)[0], " ") + " "
			for _, want := range c.want {
				if !strings.Contains(line, want) {
					t.Errorf("it lacks %s: %s", want, line)
				}
			}
			for _, absent := range c.absent {
				if strings.Contains(line, absent) {
					t.Errorf("it has %s: %s", absent, line)
				}
			}
			if _, err := c.on.Find(ctx, "shop"); err != nil {
				t.Error(err)
			}
			if err := errors.Join(c.on.Destroy(ctx, "shop"), c.on.Clean(ctx)); err != nil {
				t.Error(err)
			}
			f := load()
			if len(f.VMs) != 0 {
				t.Errorf("left %+v", f.VMs)
			}
			for _, l := range f.Log {
				if s := strings.Join(l, " "); strings.Contains(s, "security-group") || strings.Contains(s, "firewall-rules") {
					t.Errorf("it touched the network: %s", s)
				}
			}
		})
	}
}

func TestMissingProgram(t *testing.T) {
	setUp(t)
	t.Setenv("PATH", t.TempDir())
	if err := (AWS{}).ec2(t.Context(), nil, "describe-instances"); err == nil || !strings.Contains(err.Error(), "aws command is not installed") {
		t.Errorf("got %v", err)
	}
}
