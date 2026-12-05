package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAdmissionSettings(t *testing.T) {
	deployments := map[string]string{"acme": deploymentTOML("https://github.com/acme")}
	cfg, err := LoadConfig(writeConfigDir(t, "", deployments))
	if err != nil || cfg.Host.VMOverheadMB != 512 || cfg.Host.HoldAfter.Duration != 10*time.Minute || cfg.Host.DiskBudgetGB != 0 {
		t.Fatalf("defaults = %+v, %v", cfg, err)
	}
	cfg, err = LoadConfig(writeConfigDir(t, "vm_overhead_mb = 0\nhold_after = \"0s\"\ndisk_budget_gb = 1300\n", deployments))
	if err != nil || cfg.Host.VMOverheadMB != 0 || cfg.Host.HoldAfter.Duration != 0 || cfg.Host.DiskBudgetGB != 1300 {
		t.Fatalf("set = %+v, %v", cfg, err)
	}
	for _, bad := range []string{"vm_overhead_mb = -1\n", "disk_budget_gb = -1\n", "hold_after = \"-1m\"\n"} {
		if _, err := LoadConfig(writeConfigDir(t, bad, deployments)); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestMaxRunnersOptional(t *testing.T) {
	pool := func(extra string) string {
		return `registration_url = "https://github.com/acme"
token_command = "echo x"

[[pool]]
name = "x"
os = "linux"
image = "ghcr.io/example/ubuntu:24.04"
cpu = 2
memory_mb = 4096
` + extra
	}
	for extra, wantErr := range map[string]string{
		"":                                "",
		"min_idle = 2\n":                  "",
		"max_runners = 0\n":               "",
		"max_runners = -1\n":              "max_runners must not be negative",
		"max_runners = 1\nmin_idle = 2\n": "min_idle must be between 0 and max_runners",
	} {
		_, err := LoadConfig(writeConfigDir(t, "", map[string]string{"acme": pool(extra)}))
		if (wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), wantErr)) {
			t.Errorf("%q: got %v, want %q", extra, err, wantErr)
		}
	}
}

// With labels, they are all a workflow can reach a pool by, so a blank,
// padded or repeated one is refused.
func TestPoolLabelsMustBeUsable(t *testing.T) {
	pool := func(labels string) string {
		return deploymentTOML("https://github.com/acme") + "\n[[pool]]\nname = \"x-7c1e\"\nos = \"linux\"\nimage = \"ghcr.io/example/ubuntu:24.04\"\ncpu = 2\nmemory_mb = 4096\nlabels = " + labels + "\n"
	}
	for labels, wantErr := range map[string]string{
		`["x"]`:           "",
		`["x", "y"]`:      "",
		`[]`:              "",
		`[""]`:            "must be non-empty",
		`["  "]`:          "must be non-empty",
		`[" x"]`:          "no leading or trailing spaces",
		`["x", "x"]`:      "duplicate label",
		`["x", "X"]`:      "duplicate label",
		`["x", "y", "x"]`: "duplicate label",
	} {
		_, err := LoadConfig(writeConfigDir(t, "", map[string]string{"acme": pool(labels)}))
		if (wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), wantErr)) {
			t.Errorf("labels = %s: got %v, want %q", labels, err, wantErr)
		}
	}
}

// The startup check refuses a pool whose one VM can't fit an empty host on
// any budget the host counts.
func TestResolveBudgetEveryDimension(t *testing.T) {
	const image = "ghcr.io/example/macos:latest"
	for _, c := range []struct {
		name    string
		host    HostConfig
		pool    Pool
		images  map[string]int64
		refused string
	}{
		{"memory fits", HostConfig{MemoryBudgetMB: 16896, VCPUBudget: 8, VMOverheadMB: 512}, Pool{OS: "linux", CPU: 4, MemoryMB: 16384}, nil, ""},
		{"memory with overhead", HostConfig{MemoryBudgetMB: 16895, VCPUBudget: 8, VMOverheadMB: 512}, Pool{OS: "linux", CPU: 4, MemoryMB: 16384}, nil, "one VM"},
		{"vcpu fits", HostConfig{MemoryBudgetMB: 65536, VCPUBudget: 8, VMOverheadMB: 512}, Pool{OS: "linux", CPU: 8, MemoryMB: 4096}, nil, ""},
		{"vcpu", HostConfig{MemoryBudgetMB: 65536, VCPUBudget: 8, VMOverheadMB: 512}, Pool{OS: "linux", CPU: 9, MemoryMB: 4096}, nil, "one VM"},
		{"disk_gb fits", HostConfig{MemoryBudgetMB: 65536, VCPUBudget: 8, DiskBudgetGB: 80}, Pool{OS: "linux", CPU: 2, MemoryMB: 4096, DiskGB: 80}, nil, ""},
		{"disk_gb", HostConfig{MemoryBudgetMB: 65536, VCPUBudget: 8, DiskBudgetGB: 79}, Pool{OS: "linux", CPU: 2, MemoryMB: 4096, DiskGB: 80}, nil, "one VM"},
		{"image size", HostConfig{MemoryBudgetMB: 65536, VCPUBudget: 8, DiskBudgetGB: 139, MaxMacOSVMs: 2}, Pool{OS: "macos", CPU: 3, MemoryMB: 7168}, map[string]int64{image: 140e9}, "one VM"},
		{"image bigger than disk_gb", HostConfig{MemoryBudgetMB: 65536, VCPUBudget: 8, DiskBudgetGB: 100}, Pool{OS: "linux", CPU: 2, MemoryMB: 4096, DiskGB: 80}, map[string]int64{image: 120e9}, "one VM"},
		{"image size unknown", HostConfig{MemoryBudgetMB: 65536, VCPUBudget: 8, DiskBudgetGB: 1000, MaxMacOSVMs: 2}, Pool{OS: "macos", CPU: 3, MemoryMB: 7168}, nil, "set the pool's disk_gb"},
		{"disk not counted", HostConfig{MemoryBudgetMB: 65536, VCPUBudget: 8, MaxMacOSVMs: 2}, Pool{OS: "macos", CPU: 3, MemoryMB: 7168}, nil, ""},
		{"macOS slot fits", HostConfig{MemoryBudgetMB: 65536, VCPUBudget: 8, MaxMacOSVMs: 1}, Pool{OS: "macos", CPU: 3, MemoryMB: 7168}, nil, ""},
		{"macOS slot", HostConfig{MemoryBudgetMB: 65536, VCPUBudget: 8, MaxMacOSVMs: 0}, Pool{OS: "macos", CPU: 3, MemoryMB: 7168}, nil, "one VM"},
		{"Linux needs no macOS slot", HostConfig{MemoryBudgetMB: 65536, VCPUBudget: 8, MaxMacOSVMs: 0}, Pool{OS: "linux", CPU: 2, MemoryMB: 4096}, nil, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.pool.Name, c.pool.Image = "p", image
			cfg := &Config{Host: c.host, Deployments: []*Deployment{{Name: "acme", Pools: []Pool{c.pool}}}}
			_, err := cfg.ResolveBudget(c.images)
			if refused := err != nil; refused != (c.refused != "") {
				t.Fatalf("err = %v, want refused %v", err, c.refused != "")
			}
			if err != nil && (!strings.Contains(err.Error(), "acme/p: ") || !strings.Contains(err.Error(), c.refused)) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestMinIdleMustFitTogether(t *testing.T) {
	pools := []Pool{{Name: "a", OS: "linux", CPU: 2, MemoryMB: 8192, MinIdle: 2}, {Name: "b", OS: "linux", CPU: 2, MemoryMB: 8192, MinIdle: 2}}
	cfg := &Config{Host: HostConfig{MemoryBudgetMB: 3 * 8704, VCPUBudget: 64, VMOverheadMB: 512, MaxMacOSVMs: 2}, Deployments: []*Deployment{{Name: "acme", Pools: pools}}}
	if _, err := cfg.ResolveBudget(nil); err == nil || !strings.Contains(err.Error(), "min_idle") {
		t.Fatalf("four idle VMs in room for three: %v", err)
	}
	cfg.Host.MemoryBudgetMB = 4 * 8704
	if _, err := cfg.ResolveBudget(nil); err != nil {
		t.Fatal(err)
	}
	// Three idle macOS VMs never fit Apple's two, whatever the memory.
	macs := []Pool{{Name: "m1", OS: "macos", CPU: 3, MemoryMB: 7168, MinIdle: 2}, {Name: "m2", OS: "macos", CPU: 3, MemoryMB: 7168, MinIdle: 1}}
	cfg = &Config{Host: HostConfig{MemoryBudgetMB: 1 << 20, VCPUBudget: 64, MaxMacOSVMs: 2}, Deployments: []*Deployment{{Name: "acme", Pools: macs}}}
	if _, err := cfg.ResolveBudget(nil); err == nil || !strings.Contains(err.Error(), "min_idle") {
		t.Fatalf("three idle macOS VMs under a cap of two: %v", err)
	}
}

// Idle VMs stay through a hold, so one VM of every pool must fit beside the
// other pools' idle VMs, or its hold could never end.
func TestPoolMustFitBesideOthersIdle(t *testing.T) {
	pools := []Pool{{Name: "small", OS: "linux", CPU: 2, MemoryMB: 4096, MinIdle: 2}, {Name: "large", OS: "linux", CPU: 4, MemoryMB: 16384}}
	cfg := &Config{Host: HostConfig{MemoryBudgetMB: 24576, VCPUBudget: 64, VMOverheadMB: 512, MaxMacOSVMs: 2}, Deployments: []*Deployment{{Name: "acme", Pools: pools}}}
	if _, err := cfg.ResolveBudget(nil); err == nil || !strings.Contains(err.Error(), "acme/large: one VM") || !strings.Contains(err.Error(), "beside") {
		t.Fatalf("a large VM that never fits beside 2 idle small ones: %v", err)
	}
	cfg.Host.MemoryBudgetMB = 2*4608 + 16896
	if _, err := cfg.ResolveBudget(nil); err != nil {
		t.Fatal(err)
	}
	// Two idle macOS VMs leave no macOS slot for another macOS pool.
	macs := []Pool{{Name: "m1", OS: "macos", CPU: 3, MemoryMB: 7168, MinIdle: 2}, {Name: "m2", OS: "macos", CPU: 3, MemoryMB: 7168}}
	cfg = &Config{Host: HostConfig{MemoryBudgetMB: 1 << 20, VCPUBudget: 64, MaxMacOSVMs: 2}, Deployments: []*Deployment{{Name: "acme", Pools: macs}}}
	if _, err := cfg.ResolveBudget(nil); err == nil || !strings.Contains(err.Error(), "acme/m2: one VM") || !strings.Contains(err.Error(), "beside") {
		t.Fatalf("a macOS VM beside 2 idle macOS ones: %v", err)
	}
}

func TestCheckHoldBound(t *testing.T) {
	cfg := &Config{
		Host:        HostConfig{HoldAfter: Duration{10 * time.Minute}},
		Deployments: []*Deployment{{Name: "acme", JobTimeout: Duration{6 * time.Hour}}, {Name: "globex"}},
	}
	var out bytes.Buffer
	checkHoldBound(slog.New(slog.NewTextHandler(&out, nil)), cfg)
	if !strings.Contains(out.String(), "has no job_timeout") || !strings.Contains(out.String(), "deployment=globex") || strings.Contains(out.String(), "acme") {
		t.Fatalf("want one warning, for globex:\n%s", out.String())
	}
	out.Reset()
	cfg.Host.HoldAfter = Duration{}
	checkHoldBound(slog.New(slog.NewTextHandler(&out, nil)), cfg)
	if out.Len() != 0 {
		t.Fatalf(`warned with hold_after "0s":\n%s`, out.String())
	}
}

func TestDiskAtWorst(t *testing.T) {
	cfg := &Config{
		Host: HostConfig{VMOverheadMB: 512},
		Deployments: []*Deployment{{Name: "acme", Pools: []Pool{
			{Name: "small", OS: "linux", Image: "ubuntu", CPU: 2, MemoryMB: 4096, DiskGB: 80},
			{Name: "large", OS: "linux", Image: "ubuntu", CPU: 4, MemoryMB: 16384},
		}}},
	}
	b := HostBudget{MemoryMB: 49152, VCPUs: 16, MacOSVMs: 2}
	// Memory allows 10 small VMs, vCPUs 8.
	if got := mostVMs(cfg, b); got != 8 {
		t.Fatalf("mostVMs = %d, want 8", got)
	}
	// The largest disk any pool gives: a 100 GB image beats disk_gb.
	if got, want := diskAtWorst(cfg, b, map[string]int64{"ubuntu": 100e9}, 5e9), int64(8*100e9+5e9); got != want {
		t.Fatalf("diskAtWorst = %d, want %d", got, want)
	}
	// With every pool capped, the caps bound it.
	cfg.Deployments[0].Pools[0].MaxRunners = 2
	cfg.Deployments[0].Pools[1].MaxRunners = 1
	if got := mostVMs(cfg, b); got != 3 {
		t.Fatalf("mostVMs with caps = %d, want 3", got)
	}
	// With macOS pools alone, Apple's cap bounds it.
	cfg.Deployments[0].Pools = []Pool{{Name: "mac", OS: "macos", Image: "macos", CPU: 3, MemoryMB: 7168}}
	if got := mostVMs(cfg, b); got != 2 {
		t.Fatalf("mostVMs for macOS alone = %d, want 2", got)
	}
}

func TestCheckDiskBound(t *testing.T) {
	t.Setenv("TART_HOME", t.TempDir())
	cfg := &Config{
		Host:        HostConfig{VMOverheadMB: 512},
		Deployments: []*Deployment{{Name: "acme", Pools: []Pool{{Name: "small", OS: "linux", Image: "ubuntu", CPU: 1, MemoryMB: 512, DiskGB: 80}}}},
	}
	// 250 VMs, the network slots, of 80 GB each: more than any test
	// machine's disk.
	b := HostBudget{MemoryMB: 1 << 20, VCPUs: 1000, MacOSVMs: 2}
	var out bytes.Buffer
	checkDiskBound(slog.New(slog.NewTextHandler(&out, nil)), cfg, b, nil, 0)
	if !strings.Contains(out.String(), "set disk_budget_gb") || !strings.Contains(out.String(), "vms=250") {
		t.Fatalf("no warning:\n%s", out.String())
	}
	out.Reset()
	cfg.Host.DiskBudgetGB = 1000
	checkDiskBound(slog.New(slog.NewTextHandler(&out, nil)), cfg, b, nil, 0)
	if out.Len() != 0 {
		t.Fatalf("warned with a disk budget set:\n%s", out.String())
	}
}

// fakeTart is a tart that answers `tart list` with list, and a warning on
// stderr.
func fakeTart(t *testing.T, list string) *Tart {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "list.json"), []byte(list), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "tart")
	script := "#!/bin/sh\n[ \"$1\" = list ] || exit 1\necho 'warning: a newer Tart is out' >&2\ncat " + filepath.Join(dir, "list.json") + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &Tart{Bin: bin}
}

// listed is `tart list`'s JSON with one pulled image, name, beside a local
// VM, with fields such as `"Disk":140,"Size":51`.
func listed(name, fields string) string {
	return `[{"Source":"local","Name":"eph-acme-x-1a2b3c4d","Disk":50,"Size":3,"Running":true,"State":"running"},` +
		`{"Source":"OCI","Name":"` + name + `",` + fields + `,"Running":false,"State":"stopped"}]`
}

func TestImageSize(t *testing.T) {
	const image = "ghcr.io/example/macos:latest"
	for list, want := range map[string][2]int64{
		// Disks come in whole GB, so the disk size is exact; the space
		// taken, rounded down, is taken up to the next GB.
		listed(image, `"Disk":140,"Size":51`):         {140e9, 52e9},
		listed(image, `"Disk":80,"Size":"21.500"`):    {80e9, 22e9},
		listed(image, `"Disk":80`):                    {80e9, 80e9},
		listed(image, `"Disk":null,"Size":1`):         {},
		listed("ghcr.io/example/other:1", `"Disk":1`): {},
		`not json`: {},
	} {
		disk, used, err := fakeTart(t, list).ImageSize(context.Background(), image)
		if want == ([2]int64{}) {
			if err == nil {
				t.Errorf("%s: no error", list)
			}
			continue
		}
		if err != nil || disk != want[0] || used != want[1] {
			t.Errorf("%s: %d, %d, %v; want %d, %d", list, disk, used, err, want[0], want[1])
		}
	}
}
