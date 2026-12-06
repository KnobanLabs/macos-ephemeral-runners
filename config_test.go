package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const testPools = `
[[pool]]
name = "mac"
os = "macos"
image = "ghcr.io/example/macos:latest"
cpu = 4
memory_mb = 8192
max_runners = 2

[[pool]]
name = "ubuntu-arm"
os = "linux"
image = "ghcr.io/example/ubuntu:24.04"
cpu = 4
memory_mb = 4096
max_runners = 8
`

func deploymentTOML(url string) string {
	return `registration_url = "` + url + `"
[github_app]
client_id = "Iv1.test"
installation_id = 1
private_key_path = "~/key.pem"
` + testPools
}

func writeConfigDir(t *testing.T, host string, deployments map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "deployments"), 0o700); err != nil {
		t.Fatal(err)
	}
	if host != "" {
		if err := os.WriteFile(filepath.Join(dir, "host.toml"), []byte(host), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range deployments {
		if err := os.WriteFile(filepath.Join(dir, "deployments", name+".toml"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestLoadConfigMultipleDeployments(t *testing.T) {
	dir := writeConfigDir(t, `vm_prefix = "ci"
memory_budget_mb = 20000
vcpu_budget = 16
`, map[string]string{
		"acme":   deploymentTOML("https://github.com/acme"),
		"globex": deploymentTOML("https://github.com/globex"),
	})
	cfg, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Deployments) != 2 || cfg.Deployments[0].Name != "acme" || cfg.Deployments[1].Name != "globex" {
		t.Fatalf("deployments = %+v", cfg.Deployments)
	}
	if cfg.Host.VMPrefix != "ci" || cfg.Host.MaxMacOSVMs != 2 {
		t.Fatalf("host = %+v", cfg.Host)
	}
	home, _ := os.UserHomeDir()
	if got := cfg.Deployments[0].GitHubApp.PrivateKeyPath; got != filepath.Join(home, "key.pem") {
		t.Fatalf("key path not expanded: %s", got)
	}
	if got := cfg.Deployments[1].Pools[1].RunnerDir; got != "/home/admin/actions-runner" {
		t.Fatalf("runner dir default = %s", got)
	}
	b, err := cfg.ResolveBudget(nil)
	if err != nil || b.MemoryMB != 20000 || b.VCPUs != 16 {
		t.Fatalf("budget = %+v, %v", b, err)
	}
}

func TestLoadConfigRejectsSameScaleSetTwice(t *testing.T) {
	dir := writeConfigDir(t, "", map[string]string{
		"one": deploymentTOML("https://github.com/acme"),
		"two": deploymentTOML("https://github.com/Acme/"),
	})
	_, err := LoadConfig(dir)
	if err == nil || !strings.Contains(err.Error(), "both define pool") {
		t.Fatalf("expected duplicate scale set error, got %v", err)
	}
	// A pool name differing only in case is the same scale set to GitHub,
	// in any runner group.
	other := strings.ReplaceAll(deploymentTOML("https://github.com/acme"), `name = "ubuntu-arm"`, `name = "Ubuntu-ARM"`)
	other = strings.Replace(other, `[github_app]`, "runner_group = \"other\"\n[github_app]", 1)
	dir = writeConfigDir(t, "", map[string]string{"one": deploymentTOML("https://github.com/acme"), "two": other})
	if _, err := LoadConfig(dir); err == nil || !strings.Contains(err.Error(), "both define pool") {
		t.Fatalf("expected a duplicate scale set error for a name differing in case, got %v", err)
	}
}

// Pool names are what a runner name may hold, since a name also goes into
// the scale set lookup's query unescaped.
func TestPoolNames(t *testing.T) {
	for name, ok := range map[string]bool{
		"tart-ubuntu-arm64":                true,
		"acme-macos-arm64-cpu4-ram16-7c1e": true,
		"acme_ubuntu.arm64":                true,
		"Acme-Ubuntu":                      true,
		"-starts-with-dash":                false,
		".starts-with-dot":                 false,
		"build#2":                          false,
		"a&b":                              false,
		"with space":                       false,
		"slash/name":                       false,
	} {
		body := deploymentTOML("https://github.com/acme") + "\n[[pool]]\nname = \"" + name + "\"\nos = \"linux\"\nimage = \"ghcr.io/example/ubuntu:24.04\"\ncpu = 2\nmemory_mb = 4096\n"
		_, err := LoadConfig(writeConfigDir(t, "", map[string]string{"acme": body}))
		if got := err == nil; got != ok {
			t.Errorf("pool name %q: accepted %v, want %v (%v)", name, got, ok, err)
		}
	}
}

// Two pools of one deployment whose names differ only in case are the same
// scale set.
func TestPoolNamesDifferingInCase(t *testing.T) {
	body := deploymentTOML("https://github.com/acme") + "\n[[pool]]\nname = \"UBUNTU-ARM\"\nos = \"linux\"\nimage = \"ghcr.io/example/ubuntu:24.04\"\ncpu = 2\nmemory_mb = 4096\n"
	if _, err := LoadConfig(writeConfigDir(t, "", map[string]string{"acme": body})); err == nil || !strings.Contains(err.Error(), "duplicate name") {
		t.Fatalf("got %v", err)
	}
}

func TestLoadConfigRejectsBadDeploymentName(t *testing.T) {
	dir := writeConfigDir(t, "", map[string]string{"acme-corp": deploymentTOML("https://github.com/acme")})
	if _, err := LoadConfig(dir); err == nil || !strings.Contains(err.Error(), "lowercase letters and digits") {
		t.Fatalf("expected name error, got %v", err)
	}
}

func TestBudgetMustFitEveryPool(t *testing.T) {
	dir := writeConfigDir(t, "memory_budget_mb = 6000\nvcpu_budget = 16\n", map[string]string{
		"acme": deploymentTOML("https://github.com/acme"),
	})
	cfg, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.ResolveBudget(nil); err == nil || !strings.Contains(err.Error(), "acme/mac") {
		t.Fatalf("expected the 8 GB macOS pool not to fit, got %v", err)
	}
}

func TestRepoConfigs(t *testing.T) {
	if _, err := LoadDeployment("config.example.toml"); err == nil || !strings.Contains(err.Error(), "YOUR-") {
		t.Fatalf("example config should be rejected until filled in, got %v", err)
	}
	if _, err := LoadConfig(writeHostExample(t)); err != nil {
		t.Errorf("host.example.toml: %v", err)
	}
}

func TestValidateConfig(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "acme", "config.toml")
	b := filepath.Join(dir, "globex.toml")
	os.MkdirAll(filepath.Dir(a), 0o700)
	os.WriteFile(a, []byte(deploymentTOML("https://github.com/acme")), 0o600)
	os.WriteFile(b, []byte(deploymentTOML("https://github.com/globex")), 0o600)
	if err := validateConfig([]string{a, b}); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(b, []byte(deploymentTOML("https://github.com/acme")), 0o600)
	if err := validateConfig([]string{a, b}); err == nil || !strings.Contains(err.Error(), "both define pool") {
		t.Fatalf("expected duplicate scale set error, got %v", err)
	}
	if err := validateConfig([]string{"config.example.toml"}); err == nil {
		t.Fatal("placeholders should fail validation")
	}
}

// writeHostExample builds a config dir from host.example.toml plus one
// valid deployment, so the example's settings are checked too.
func writeHostExample(t *testing.T) string {
	t.Helper()
	host, err := os.ReadFile("host.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	return writeConfigDir(t, string(host), map[string]string{"acme": deploymentTOML("https://github.com/acme")})
}

func TestDeploymentName(t *testing.T) {
	for path, want := range map[string]string{
		"deployments/acme/config.toml":                            "acme",
		"/home/x/.config/ephemeral-runners/deployments/acme.toml": "acme",
	} {
		if got := DeploymentName(path); got != want {
			t.Errorf("DeploymentName(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestVMNameRoundTrip(t *testing.T) {
	runner := runnerName("ubuntu-arm", "1a2b3c4d")
	if runner != "ubuntu-arm-1a2b3c4d" {
		t.Fatalf("runnerName = %s", runner)
	}
	name := vmName("eph", "acme", runner)
	if name != "eph-acme-ubuntu-arm-1a2b3c4d" {
		t.Fatalf("vmName = %s", name)
	}
	// Reading a VM's name gives back what made it.
	if d, r, ok := vmDeployment("eph", name); !ok || d != "acme" || r != runner {
		t.Fatalf("vmDeployment = %q, %q, %v", d, r, ok)
	}
	for _, other := range []string{"ephx-acme-mac-1", "my-vm", "ghcr.io/cirruslabs/macos-tahoe-xcode:latest"} {
		if _, _, ok := vmDeployment("eph", other); ok {
			t.Errorf("%q should not belong to this controller", other)
		}
	}
}

// A runner registers under <pool>-<random>, well short of its VM's name for
// a long pool name; a leftover VM's runner is looked for under that name and
// then under the whole VM name, which earlier versions registered.
func TestRunnerNames(t *testing.T) {
	pool := "acme-macos-arm64-cpu4-ram16-disk90-xcode-tahoe-7c1e"
	runner := runnerName(pool, "1a2b3c4d")
	vm := vmName("eph", "acmecorp", runner)
	if len(runner) != runnerNameLen(pool) || len(runner) != len(pool)+9 || len(runner) > maxRunnerName {
		t.Fatalf("runner name %q is %d characters", runner, len(runner))
	}
	if len(vm) <= maxRunnerName {
		t.Fatalf("the test's VM name %q should be past the limit", vm)
	}
	if got := leftoverRunnerNames("eph", vm); !slices.Equal(got, []string{runner, vm}) {
		t.Fatalf("leftoverRunnerNames = %v", got)
	}
	// An old VM, whose runner took the VM's name, is found by its second name.
	old := "eph-acmecorp-tart-ubuntu-arm64-1a2b3c4d"
	if got := leftoverRunnerNames("eph", old); !slices.Equal(got, []string{"tart-ubuntu-arm64-1a2b3c4d", old}) {
		t.Fatalf("leftoverRunnerNames(old) = %v", got)
	}
}

// A pool whose runners' names would pass maxRunnerName is refused.
func TestPoolNameFitsRunnerNameLimit(t *testing.T) {
	pool := func(name string) string {
		return deploymentTOML("https://github.com/acme") + "\n[[pool]]\nname = \"" + name + "\"\nos = \"linux\"\nimage = \"ghcr.io/example/ubuntu:24.04\"\ncpu = 2\nmemory_mb = 4096\nlabels = [\"x\"]\n"
	}
	longest := strings.Repeat("p", maxRunnerName-9) // 55 + "-" + 8 hex = 64
	if _, err := LoadConfig(writeConfigDir(t, "", map[string]string{"acme": pool(longest)})); err != nil {
		t.Fatalf("a %d-character pool name was refused: %v", len(longest), err)
	}
	if _, err := LoadConfig(writeConfigDir(t, "", map[string]string{"acme": pool(longest + "p")})); err == nil || !strings.Contains(err.Error(), "runner") {
		t.Fatalf("a %d-character pool name was accepted: %v", len(longest)+1, err)
	}
	if err := validateConfig([]string{filepath.Join(writeConfigDir(t, "", map[string]string{"acme": pool(longest + "p")}), "deployments", "acme.toml")}); err == nil {
		t.Fatal("validate-config accepted it")
	}
}

func TestPoolNetwork(t *testing.T) {
	dir := writeConfigDir(t, "", map[string]string{"acme": deploymentTOML("https://github.com/acme")})
	cfg, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Deployments[0].Pools[0]
	if p.Network != "isolated" || !cfg.usesIsolatedNetwork() {
		t.Fatalf("pools should default to isolated networking, got %q", p.Network)
	}
	if got := strings.Join(p.tartRunArgs(), " "); got != "--net-softnet --net-softnet-block=@host" {
		t.Fatalf("tartRunArgs = %q", got)
	}
	if got := strings.Join(cfg.Deployments[0].Pools[1].tartRunArgs(), " "); got != "--net-softnet --net-softnet-block=@host" {
		t.Fatalf("isolated Linux pool tartRunArgs = %q", got)
	}
	p.NetworkAllow = []string{"192.168.1.50/32"}
	p.RunArgs = []string{"--rosetta", "rosetta"}
	if got := strings.Join(p.tartRunArgs(), " "); got != "--net-softnet --net-softnet-block=@host --net-softnet-allow=192.168.1.50/32 --rosetta rosetta" {
		t.Fatalf("tartRunArgs = %q", got)
	}
	for _, p := range cfg.Deployments[0].Pools {
		if got := strings.Join(p.DNS, ","); got != "1.1.1.1,1.0.0.1,8.8.8.8,8.8.4.4" {
			t.Fatalf("isolated %s pool DNS = %q", p.OS, got)
		}
	}
	p = Pool{Network: "shared", RunArgs: []string{"--rosetta", "rosetta"}}
	if got := strings.Join(p.tartRunArgs(), " "); got != "--rosetta rosetta" {
		t.Fatalf("shared tartRunArgs = %q", got)
	}

	for snippet, want := range map[string]string{
		"network = \"bridged\"\n":                                  `network must be "isolated" or "shared"`,
		"network_allow = [\"192.168.1.0/33\"]\n":                   "must be an IPv4 CIDR",
		"network = \"shared\"\nnetwork_allow = [\"10.0.0.0/8\"]\n": "only applies to isolated pools",
		"run_args = [\"--net-bridged\", \"en0\"]\n":                "not --net-bridged in run_args",
	} {
		body := strings.Replace(deploymentTOML("https://github.com/acme"), "max_runners = 2\n", "max_runners = 2\n"+snippet, 1)
		dir := writeConfigDir(t, "", map[string]string{"acme": body})
		if _, err := LoadConfig(dir); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: expected %q, got %v", snippet, want, err)
		}
	}
}

func TestPoolDNS(t *testing.T) {
	body := strings.Replace(deploymentTOML("https://github.com/acme"), `os = "linux"`, "os = \"linux\"\ndns = [\"9.9.9.9\"]", 1)
	cfg, err := LoadConfig(writeConfigDir(t, "", map[string]string{"acme": body}))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.Deployments[0].Pools[1].DNS, ","); got != "9.9.9.9" {
		t.Fatalf("isolated Linux pool DNS = %q", got)
	}

	for snippet, want := range map[string]string{
		"network = \"shared\"\ndns = [\"1.1.1.1\"]\n": "dns only applies to isolated pools",
		"dns = []\n":        "dns must list at least one server",
		"dns = [\"::1\"]\n": "must be an IPv4 address",
	} {
		body := strings.Replace(deploymentTOML("https://github.com/acme"), "max_runners = 8\n", "max_runners = 8\n"+snippet, 1)
		if _, err := LoadConfig(writeConfigDir(t, "", map[string]string{"acme": body})); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: expected %q, got %v", snippet, want, err)
		}
	}
	cfg, err = LoadConfig(writeConfigDir(t, "", map[string]string{"acme": strings.Replace(deploymentTOML("https://github.com/acme"), "max_runners = 8\n", "max_runners = 8\nnetwork = \"shared\"\n", 1)}))
	if err != nil {
		t.Fatal(err)
	}
	if dns := cfg.Deployments[0].Pools[1].DNS; dns != nil {
		t.Fatalf("a shared pool should get no DNS override, got %v", dns)
	}
}

func TestGuestSetDNSPerOS(t *testing.T) {
	if s := (Pool{OS: "macos"}).guestSetDNS(); !strings.Contains(s, "networksetup -setdnsservers") {
		t.Errorf("macOS guests should set DNS with networksetup, got %q", s)
	}
	s := (Pool{OS: "linux"}).guestSetDNS()
	for _, want := range []string{"/etc/systemd/resolved.conf.d", "Domains=~.", "systemctl restart systemd-resolved"} {
		if !strings.Contains(s, want) {
			t.Errorf("Linux guest DNS script lacks %q: %q", want, s)
		}
	}
}

func TestPoolFreeDiskAndSwap(t *testing.T) {
	cfg, err := LoadConfig(writeConfigDir(t, "", map[string]string{"acme": deploymentTOML("https://github.com/acme")}))
	if err != nil {
		t.Fatal(err)
	}
	mac, linux := cfg.Deployments[0].Pools[0], cfg.Deployments[0].Pools[1]
	if mac.freeDiskGB() != 14 || mac.swapMB() != 0 {
		t.Errorf("macOS pool defaults: free_disk_gb %d, swap_mb %d; want 14 and none", mac.freeDiskGB(), mac.swapMB())
	}
	if linux.freeDiskGB() != 14 || linux.swapMB() != 3072 {
		t.Errorf("Linux pool defaults: free_disk_gb %d, swap_mb %d; want 14 and 3072", linux.freeDiskGB(), linux.swapMB())
	}

	body := strings.Replace(deploymentTOML("https://github.com/acme"), "max_runners = 8\n", "max_runners = 8\nfree_disk_gb = 0\nswap_mb = 0\n", 1)
	cfg, err = LoadConfig(writeConfigDir(t, "", map[string]string{"acme": body}))
	if err != nil {
		t.Fatal(err)
	}
	if p := cfg.Deployments[0].Pools[1]; p.freeDiskGB() != 0 || p.swapMB() != 0 || p.guestReserve() != nil {
		t.Errorf("0 should turn both off, got free_disk_gb %d, swap_mb %d, step %q", p.freeDiskGB(), p.swapMB(), p.guestReserve())
	}

	for snippet, want := range map[string]string{
		"free_disk_gb = -1\n":               "must not be negative",
		"swap_mb = -1\n":                    "must not be negative",
		"disk_gb = 14\n":                    "free_disk_gb (14) must be smaller than disk_gb (14)",
		"disk_gb = 30\nfree_disk_gb = 30\n": "free_disk_gb (30) must be smaller than disk_gb (30)",
	} {
		body := strings.Replace(deploymentTOML("https://github.com/acme"), "max_runners = 8\n", "max_runners = 8\n"+snippet, 1)
		if _, err := LoadConfig(writeConfigDir(t, "", map[string]string{"acme": body})); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: expected %q, got %v", snippet, want, err)
		}
	}
}
