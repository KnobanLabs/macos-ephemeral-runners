package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

// testGuard is a re-create guard in a temporary directory, on the real clock.
func testGuard(t *testing.T) recreateGuard {
	return recreateGuard{dir: t.TempDir(), deployment: "acme", now: time.Now}
}

// The guard's records live per user, outside the config directory, so the
// staged copy install.sh checks still sees them.
func TestRecreateDir(t *testing.T) {
	t.Setenv("HOME", "/Users/someone")
	if got, want := recreateDir(), filepath.Join("/Users/someone", "Library", "Application Support", "ephemeral-runners", "recreated"); got != want {
		t.Fatalf("recreateDir = %s, want %s", got, want)
	}
	if g := newRecreateGuard("acme"); g.dir != recreateDir() || g.deployment != "acme" {
		t.Fatalf("newRecreateGuard = %+v", g)
	}
}

// With no home directory there is nowhere to keep the records, so a
// re-create is refused outright, before any delete, rather than read as "no
// record".
func TestRecreateWithoutHome(t *testing.T) {
	t.Setenv("HOME", "")
	if dir := recreateDir(); dir != "" {
		t.Fatalf("recreateDir with no home = %q, want \"\"", dir)
	}
	guard := newRecreateGuard("acme")
	f := &fakeScaleSets{sets: map[string]*scaleset.RunnerScaleSet{
		"p": {ID: 7, Name: "p", RunnerGroupID: 1, Labels: labelsOf("a")},
	}, nextID: 10}
	_, err := ensureScaleSet(context.Background(), f, slog.New(slog.DiscardHandler), guard, 1, Pool{Name: "p", Labels: []string{"b"}})
	if !errors.Is(err, errNoRecreateDir) || !strings.Contains(err.Error(), "not deleting") || slices.Contains(f.calls, "delete") {
		t.Fatalf("err %v, calls %v; want a refusal and no delete", err, f.calls)
	}
	var out bytes.Buffer
	slog.New(slog.NewTextHandler(&out, nil)).Info("Scale set", guard.state("p")...)
	if !strings.Contains(out.String(), "recreateRecordError") {
		t.Fatalf("check doesn't say: %s", out.String())
	}
}

// A host whose start re-creates a pool's set, then starts again with yet
// other labels (or finds another host has changed them back), deletes
// nothing for an hour: the record holds it, whatever restarts the
// controller.
func TestRecreateHeldForAnHour(t *testing.T) {
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	guard := recreateGuard{dir: t.TempDir(), deployment: "acme", now: func() time.Time { return now }}
	f := &fakeScaleSets{sets: map[string]*scaleset.RunnerScaleSet{
		"p": {ID: 7, Name: "p", RunnerGroupID: 1, Labels: labelsOf("a")},
	}, nextID: 10}
	start := func(labels ...string) error {
		f.calls = nil
		_, err := ensureScaleSet(context.Background(), f, slog.New(slog.DiscardHandler), guard, 1, Pool{Name: "p", Labels: labels})
		return err
	}
	if err := start("b"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(30 * time.Minute)
	err := start("c")
	if !errors.Is(err, errRecreateHeld) || !strings.Contains(err.Error(), "was re-created, or a re-create was attempted, at 2026-01-05T12:00:00Z") {
		t.Fatalf("err = %v, want a hold", err)
	}
	if slices.Contains(f.calls, "delete") {
		t.Fatalf("deleted within the hour: %v", f.calls)
	}
	now = now.Add(31 * time.Minute)
	if err := start("c"); err != nil || !slices.Contains(f.calls, "delete") {
		t.Fatalf("after the hour: %v, calls %v", err, f.calls)
	}
}

// After GitHub didn't keep a set's labels, a second start, by whatever
// supervisor and however late, deletes nothing; a change of labels, or the
// operator removing the record, lets the next one go ahead. launchd's
// KeepAlive restarts the controller after every exit, so this is what stops
// a delete loop.
func TestRecreateBlockedAfterLabelsNotKept(t *testing.T) {
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	guard := recreateGuard{dir: t.TempDir(), deployment: "acme", now: func() time.Time { return now }}
	f := &fakeScaleSets{sets: map[string]*scaleset.RunnerScaleSet{
		"p": {ID: 7, Name: "p", RunnerGroupID: 1, Labels: labelsOf("a")},
	}, nextID: 10, nameOnly: true}
	start := func(labels ...string) error {
		f.calls = nil
		_, err := ensureScaleSet(context.Background(), f, slog.New(slog.DiscardHandler), guard, 1, Pool{Name: "p", Labels: labels})
		return err
	}
	if err := start("b"); !errors.Is(err, errLabelsNotKept) {
		t.Fatalf("first start: %v", err)
	}
	if _, err := os.Stat(guard.blockedPath("p")); err != nil {
		t.Fatalf("no block recorded: %v", err)
	}
	// The second start, 30 seconds later as launchd restarts it: held, no
	// delete.
	now = now.Add(30 * time.Second)
	err := start("b")
	if !errors.Is(err, errRecreateHeld) || !strings.Contains(err.Error(), "weren't kept") {
		t.Fatalf("second start: %v, want a hold", err)
	}
	if !slices.Equal(f.calls, []string{"get"}) {
		t.Fatalf("second start called %v, want only the lookup", f.calls)
	}
	// And a day later, past the hour: still held, still no delete.
	now = now.Add(24 * time.Hour)
	if err := start("b"); !errors.Is(err, errRecreateHeld) || !slices.Equal(f.calls, []string{"get"}) {
		t.Fatalf("a day later: %v, calls %v; want a hold and only the lookup", err, f.calls)
	}
	// Other labels: the block no longer applies, and the set is re-created.
	f.nameOnly = false
	if err := start("c"); err != nil || !slices.Contains(f.calls, "delete") {
		t.Fatalf("after a label change: %v, calls %v", err, f.calls)
	}
	if _, err := os.Stat(guard.blockedPath("p")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the block is still there: %v", err)
	}
}

// launchd restarts the controller after every exit, at most every 30
// seconds, so a stop for a held re-create (exit 3) comes back and is held
// again. The guard, not launchd, is what stops a delete loop; launchd only
// slows the restarts, and a KeepAlive that stops on some exits would leave
// every pool down until someone noticed.
func TestLaunchdKeepsRestarting(t *testing.T) {
	data, err := os.ReadFile("launchd/ephemeral-runners.plist")
	if err != nil {
		t.Fatal(err)
	}
	plist := string(data)
	if !regexp.MustCompile(`<key>KeepAlive</key>\s*<true/>`).MatchString(plist) {
		t.Error("KeepAlive must be true")
	}
	if strings.Contains(plist, "SuccessfulExit") {
		t.Error("KeepAlive must not depend on SuccessfulExit")
	}
	m := regexp.MustCompile(`<key>ThrottleInterval</key>\s*<integer>(\d+)</integer>`).FindStringSubmatch(plist)
	if m == nil {
		t.Fatal("no ThrottleInterval")
	}
	if n, _ := strconv.Atoi(m[1]); n < 30 {
		t.Errorf("ThrottleInterval %d, want at least 30 seconds", n)
	}
}

// Removing the record is how the operator allows another re-create.
func TestRecreateRecordRemoved(t *testing.T) {
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	guard := recreateGuard{dir: t.TempDir(), deployment: "acme", now: func() time.Time { return now }}
	if err := guard.block("p", 11, []string{"b"}); err != nil {
		t.Fatal(err)
	}
	if err := guard.check("p", []string{"b"}); !errors.Is(err, errRecreateHeld) {
		t.Fatalf("check = %v, want a hold", err)
	}
	if err := os.Remove(guard.blockedPath("p")); err != nil {
		t.Fatal(err)
	}
	if err := guard.check("p", []string{"b"}); err != nil {
		t.Fatalf("check after removing the record = %v", err)
	}
}

// check shows each record and how long a re-create is still held.
func TestRecreateGuardState(t *testing.T) {
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	guard := recreateGuard{dir: t.TempDir(), deployment: "acme", now: func() time.Time { return now }}
	state := func() string {
		var out bytes.Buffer
		slog.New(slog.NewTextHandler(&out, nil)).Info("Scale set", guard.state("p")...)
		return out.String()
	}
	if s := state(); strings.Contains(s, "recreate") {
		t.Fatalf("state with no records: %s", s)
	}
	if err := guard.recreated("p", 11, []string{"b"}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(20 * time.Minute)
	if s := state(); !strings.Contains(s, "recreatedAt=2026-01-05T12:00:00.000Z") || !strings.Contains(s, "recreateHeldFor=40m0s") {
		t.Fatalf("state after a re-create: %s", s)
	}
	if err := guard.block("p", 12, []string{"c"}); err != nil {
		t.Fatal(err)
	}
	if s := state(); !strings.Contains(s, "recreateBlocked="+guard.blockedPath("p")) {
		t.Fatalf("state when blocked: %s", s)
	}
	fi, err := os.Stat(guard.recordPath("p"))
	if err != nil || fi.Mode().Perm() != 0o640 {
		t.Fatalf("record mode %v, %v; want 0640", fi.Mode().Perm(), err)
	}
}

// readBackFails fails every read-back by id, as a lookup can after a create.
type readBackFails struct{ *fakeScaleSets }

func (r *readBackFails) GetRunnerScaleSetByID(context.Context, int) (*scaleset.RunnerScaleSet, error) {
	r.calls = append(r.calls, "getByID")
	return nil, errors.New("unavailable")
}

// The record is written before the delete, so a start that fails after it
// still holds the next one for the hour.
func TestRecreateRecordedBeforeDelete(t *testing.T) {
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	guard := recreateGuard{dir: t.TempDir(), deployment: "acme", now: func() time.Time { return now }}
	f := &readBackFails{&fakeScaleSets{sets: map[string]*scaleset.RunnerScaleSet{
		"p": {ID: 7, Name: "p", RunnerGroupID: 1, Labels: labelsOf("a")},
	}, nextID: 10, nameOnly: true}}
	pool := Pool{Name: "p", Labels: []string{"b"}}
	if _, err := ensureScaleSet(context.Background(), f, slog.New(slog.DiscardHandler), guard, 1, pool); err == nil || errors.Is(err, errLabelsNotKept) {
		t.Fatalf("first start: %v, want the read-back's error", err)
	}
	now = now.Add(10 * time.Minute)
	f.calls = nil
	if _, err := ensureScaleSet(context.Background(), f, slog.New(slog.DiscardHandler), guard, 1, pool); !errors.Is(err, errRecreateHeld) {
		t.Fatalf("second start: %v, want a hold", err)
	}
	if slices.Contains(f.calls, "delete") {
		t.Fatalf("deleted again after a failed read-back: %v", f.calls)
	}
}

// A record that can't be written means no delete: nothing would hold the
// next start.
func TestRecreateRecordUnwritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to a read-only directory")
	}
	guard := testGuard(t)
	if err := os.Chmod(guard.dir, 0o500); err != nil { // readable, not writable
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(guard.dir, 0o700) })
	f := &fakeScaleSets{sets: map[string]*scaleset.RunnerScaleSet{
		"p": {ID: 7, Name: "p", RunnerGroupID: 1, Labels: labelsOf("a")},
	}, nextID: 10}
	_, err := ensureScaleSet(context.Background(), f, slog.New(slog.DiscardHandler), guard, 1, Pool{Name: "p", Labels: []string{"b"}})
	if err == nil || !strings.Contains(err.Error(), "not deleting it") || slices.Contains(f.calls, "delete") {
		t.Fatalf("err %v, calls %v; want no delete", err, f.calls)
	}
}

// A record that can't be read, or has no time, holds: what it held is
// unknown.
func TestRecreateRecordUnreadable(t *testing.T) {
	for name, content := range map[string]string{"empty": "", "not JSON": "{", "no time": "{}"} {
		guard := testGuard(t)
		if err := os.MkdirAll(guard.dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(guard.recordPath("p"), []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := guard.check("p", []string{"b"}); !errors.Is(err, errRecreateHeld) || !strings.Contains(err.Error(), "can't read") {
			t.Errorf("%s: check = %v, want a hold", name, err)
		}
	}
}

// Each pool's records are its own, whatever its name, and a name differing
// only in case is the same pool.
func TestRecreateRecordNames(t *testing.T) {
	guard := testGuard(t)
	if err := guard.block("p", 11, []string{"b"}); err != nil {
		t.Fatal(err)
	}
	for _, other := range []string{"p.blocked", "p.record", "p.tmp", "p.blocked.tmp"} {
		if err := guard.check(other, []string{"b"}); err != nil {
			t.Errorf("pool %q held by pool p's block: %v", other, err)
		}
	}
	if err := guard.check("P", []string{"b"}); !errors.Is(err, errRecreateHeld) {
		t.Errorf("pool P not held by pool p's block: %v", err)
	}
}
