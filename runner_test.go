package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// A Softnet that `brew upgrade` replaced while the controller runs has no
// setuid bit, so an isolated VM can't get a network: serve says so, with the
// command that fixes it, before it touches Tart.
func TestServeChecksSoftnetBeforeEachIsolatedVM(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "softnet"), []byte("#!/bin/sh\necho softnet 0.26.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	called := filepath.Join(dir, "tart-called")
	tart := filepath.Join(dir, "tart")
	if err := os.WriteFile(tart, []byte("#!/bin/sh\n: >"+called+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	c := &poolController{
		pool: Pool{Network: "isolated", MemoryMB: 1024, CPU: 1},
		host: NewHost(HostBudget{MemoryMB: 8192, VCPUs: 4, MacOSVMs: 2}, 0, slog.New(slog.DiscardHandler)),
		tart: &Tart{Bin: tart},
		log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	r := &runner{name: "test-1a2b3c4d", vm: "eph-acme-test-1a2b3c4d", request: c.host.Request("acme/test", Demand{MemoryMB: 1024, CPU: 1})}
	err := c.serve(context.Background(), c.log, r)
	if err == nil || !strings.Contains(err.Error(), "setuid") || !strings.Contains(err.Error(), "sudo chmod u+s") {
		t.Fatalf("serve = %v, want the setuid error with its fix", err)
	}
	if _, err := os.Stat(called); err == nil {
		t.Error("serve ran tart before checking Softnet")
	}
}

func TestGuestReserveArgs(t *testing.T) {
	for _, tc := range []struct {
		name string
		pool Pool
		want []string // the script's arguments, nil for no step
	}{
		{"macOS", Pool{OS: "macos", FreeDiskGB: new(14), SwapMB: new(3072)}, []string{"eph", "14"}},
		{"macOS off", Pool{OS: "macos", FreeDiskGB: new(0), SwapMB: new(3072)}, nil},
		{"Linux", Pool{OS: "linux", FreeDiskGB: new(14), SwapMB: new(3072)}, []string{"eph", "14", "3072"}},
		{"Linux swap only", Pool{OS: "linux", FreeDiskGB: new(0), SwapMB: new(3072)}, []string{"eph", "0", "3072"}},
		{"Linux disk only", Pool{OS: "linux", FreeDiskGB: new(14), SwapMB: new(0)}, []string{"eph", "14", "0"}},
		{"Linux off", Pool{OS: "linux", FreeDiskGB: new(0), SwapMB: new(0)}, nil},
	} {
		argv := tc.pool.guestReserve()
		if tc.want == nil {
			if argv != nil {
				t.Errorf("%s: guestReserve = %q, want no step", tc.name, argv)
			}
			continue
		}
		script := guestReserveLinux
		if tc.pool.isMacOS() {
			script = guestReserveMacOS
		}
		if len(argv) < 3 || argv[0] != "/bin/sh" || argv[1] != "-c" || argv[2] != script || !slices.Equal(argv[3:], tc.want) {
			t.Errorf("%s: guestReserve = %q, want /bin/sh -c <script> %q", tc.name, argv, tc.want)
		}
	}
}

// guestDisk is the guest runReserve simulates: avail bytes free, maybe swap
// already on, and a tool that fails.
type guestDisk struct {
	avail  int64
	swapOn bool
	fail   string
}

// runReserve runs a guest reserve script with stand-ins for the tools it
// calls, and returns what it printed and each command it ran, with "sudo "
// before those run through sudo. df is the body of the df stand-in, which
// reads the free bytes from $STATE.
func runReserve(t *testing.T, script, df string, disk guestDisk, args ...string) (string, []string) {
	t.Helper()
	dir := t.TempDir()
	state, calls := filepath.Join(dir, "avail"), filepath.Join(dir, "calls")
	if err := os.WriteFile(state, []byte(strconv.FormatInt(disk.avail, 10)), 0o600); err != nil {
		t.Fatal(err)
	}
	stubs := map[string]string{
		"df":        df,
		"fallocate": `case $2 in *MiB) n=$((${2%MiB} * 1048576)) ;; *) n=$2 ;; esac; echo $(($(cat "$STATE") - n)) > "$STATE"`,
		"diskutil":  `if [ "$1" = apfs ]; then echo $(($(cat "$STATE") - $7)) > "$STATE"; else echo '<plist/>'; fi`,
		"plutil":    `cat > /dev/null; echo disk3`,
		"swapon":    `[ "$1" != --noheadings ] || [ -z "$SWAP_ON" ] || echo /swap.img`,
		// Only the swap file is ever removed.
		"rm": `echo $(($(cat "$STATE") + 3221225472)) > "$STATE"`,
	}
	for _, name := range []string{"chmod", "mkswap", "install", "chattr"} {
		stubs[name] = ""
	}
	// Each stand-in records itself when done, so the two ends of a pipe are
	// recorded in order: plutil reads until diskutil has exited.
	for name, body := range stubs {
		stub := "#!/bin/sh\n" + body + "\necho \"${SUDO:-}" + name + " $*\" >> \"$CALLS\"\n[ \"$FAIL\" != " + name + " ]\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "sudo"), []byte("#!/bin/sh\n[ \"$1\" = -n ] || exit 1\nshift\nexport SUDO='sudo '\nexec \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The scripts name some tools by absolute path.
	script = strings.NewReplacer("/usr/bin/sudo", "sudo", "/usr/sbin/diskutil", "diskutil", "/usr/bin/plutil", "plutil",
		"/usr/sbin/swapon", "swapon").Replace(script)
	swapOn := ""
	if disk.swapOn {
		swapOn = "yes"
	}
	cmd := exec.Command("/bin/sh", append([]string{"-c", script, "eph"}, args...)...)
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "STATE="+state, "CALLS="+calls, "FAIL="+disk.fail, "SWAP_ON="+swapOn)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("script failed: %v\n%s", err, out)
	}
	ran, err := os.ReadFile(calls)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var lines []string
	if s := strings.TrimSpace(strings.ReplaceAll(string(ran), dir, "")); s != "" {
		lines = strings.Split(s, "\n")
	}
	return string(out), lines
}

func TestGuestReserveMacOS(t *testing.T) {
	df := `echo 'Filesystem 1024-blocks Used Available Capacity iused ifree %iused Mounted on'
echo "/dev/disk3s5 1 1 $(($(cat "$STATE") / 1024)) 1% 1 1 1% /System/Volumes/Data"`
	out, ran := runReserve(t, guestReserveMacOS, df, guestDisk{avail: 60_000_000_000}, "14")
	if out != "EPH-RESERVE free=14000000000 reserved=46000000000\n" {
		t.Errorf("output = %q", out)
	}
	want := []string{
		"df -kP /System/Volumes/Data",
		"diskutil info -plist /System/Volumes/Data",
		"plutil -extract APFSContainerReference raw -o - -",
		"sudo diskutil apfs addVolume disk3 APFS EphReserve -reserve 46000000000 -nomount",
		"df -kP /System/Volumes/Data",
	}
	if !slices.Equal(ran, want) {
		t.Errorf("ran %q, want %q", ran, want)
	}

	out, ran = runReserve(t, guestReserveMacOS, df, guestDisk{avail: 10_000_000_000}, "14")
	if out != "EPH-RESERVE short=4000000000\n" || !slices.Equal(ran, want[:1]) {
		t.Errorf("short disk: output %q, ran %q", out, ran)
	}
}

func TestGuestReserveLinux(t *testing.T) {
	df := `echo '        Avail'; echo " $(cat "$STATE")"`
	swap := []string{
		"swapon --noheadings --show=NAME",
		"sudo fallocate -l 3072MiB /swapfile",
		"sudo chmod 0600 /swapfile",
		"sudo mkswap /swapfile",
		"sudo swapon /swapfile",
	}
	reserve := func(n string) []string {
		return []string{
			"df -B1 --output=avail /",
			"sudo install -d -m 0700 /var/lib/eph-reserve",
			"sudo fallocate -l " + n + " /var/lib/eph-reserve/reserve",
			"sudo chmod 0000 /var/lib/eph-reserve/reserve",
			"sudo chattr +i /var/lib/eph-reserve/reserve",
			"df -B1 --output=avail /",
		}
	}
	for _, tc := range []struct {
		name string
		disk guestDisk
		args []string
		out  string
		ran  []string
	}{
		// The swap file comes out of the disk first, as it does on GitHub's
		// runners: 61 GB less 3 GiB, less 14 GB.
		{"both", guestDisk{avail: 61_000_000_000}, []string{"14", "3072"},
			"EPH-RESERVE free=14000000000 reserved=43778774528\n", append(slices.Clone(swap), reserve("43778774528")...)},
		{"swap already on", guestDisk{avail: 61_000_000_000, swapOn: true}, []string{"14", "3072"},
			"EPH-RESERVE swap kept\nEPH-RESERVE free=14000000000 reserved=47000000000\n",
			append([]string{"swapon --noheadings --show=NAME"}, reserve("47000000000")...)},
		{"no swap file to be had", guestDisk{avail: 61_000_000_000, fail: "swapon"}, []string{"14", "3072"},
			"EPH-RESERVE swap failed\nEPH-RESERVE free=14000000000 reserved=47000000000\n",
			append(append(slices.Clone(swap), "sudo rm -f /swapfile"), reserve("47000000000")...)},
		{"short", guestDisk{avail: 10_000_000_000}, []string{"14", "3072"},
			"EPH-RESERVE short=7221225472\n", append(slices.Clone(swap), "df -B1 --output=avail /")},
		{"swap only", guestDisk{avail: 61_000_000_000}, []string{"0", "3072"}, "", swap},
		{"disk only", guestDisk{avail: 61_000_000_000}, []string{"14", "0"},
			"EPH-RESERVE free=14000000000 reserved=47000000000\n", reserve("47000000000")},
	} {
		out, ran := runReserve(t, guestReserveLinux, df, tc.disk, tc.args...)
		if out != tc.out || !slices.Equal(ran, tc.ran) {
			t.Errorf("%s: output %q, ran %q; want %q, %q", tc.name, out, ran, tc.out, tc.ran)
		}
	}
}
