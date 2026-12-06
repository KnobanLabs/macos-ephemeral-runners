package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// recreateHold is how long after re-creating a pool's scale set the
// controller refuses to re-create it again.
const recreateHold = time.Hour

// errRecreateHeld means a re-create was refused by the guard in
// recreateDir. Starting again changes nothing until the operator acts or the
// hold runs out, so it exits like errLabelsNotKept.
var errRecreateHeld = errors.New("re-create held")

// recreateDir holds the re-create guard's records: per user, outside the
// config directory (which install.sh checks a staged copy of), and kept
// across restarts and reboots. It is "" with no home directory, which
// check refuses.
func recreateDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, "Library", "Application Support", "ephemeral-runners", "recreated")
}

// errNoRecreateDir means there is no home directory to keep the re-create
// records in, so no record could hold the next start.
var errNoRecreateDir = errors.New("no home directory for the re-create records")

// recreateGuard keeps a record of each pool's last re-create in dir, so the
// controller itself, whatever restarts it, deletes a scale set at most once
// an hour, and not at all after GitHub failed to keep its labels:
//
//	<deployment>-<pool>.record   the last re-create, written before its delete
//	<deployment>-<pool>.blocked  a create whose labels GitHub didn't keep
//
// The pool's name is lower-cased, as GitHub compares scale set names, and
// each file ends in exactly one of .record, .blocked and .tmp after it, so
// no two pools' files can be the same.
type recreateGuard struct {
	dir        string
	deployment string
	now        func() time.Time
}

// newRecreateGuard is deployment's guard in recreateDir.
func newRecreateGuard(deployment string) recreateGuard {
	return recreateGuard{dir: recreateDir(), deployment: deployment, now: time.Now}
}

type recreateRecord struct {
	Time   time.Time `json:"time"`
	ID     int       `json:"id"`
	Labels []string  `json:"labels"`
}

func (g recreateGuard) base(pool string) string {
	return filepath.Join(g.dir, g.deployment+"-"+strings.ToLower(pool))
}

func (g recreateGuard) recordPath(pool string) string  { return g.base(pool) + ".record" }
func (g recreateGuard) blockedPath(pool string) string { return g.base(pool) + ".blocked" }

// read returns the record at path, nil if there is none. A record that
// can't be read, or has no time, holds: what it held is unknown.
func (g recreateGuard) read(pool, path string) (*recreateRecord, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var r recreateRecord
	if err == nil {
		err = json.Unmarshal(data, &r)
	}
	if err == nil && r.Time.IsZero() {
		err = errors.New("no time in it")
	}
	if err != nil {
		return nil, fmt.Errorf("%w: can't read %s (%v), the record of scale set %q's last re-create; remove it to allow another re-create",
			errRecreateHeld, path, err, pool)
	}
	return &r, nil
}

// check returns an errRecreateHeld error if pool's set may not be re-created
// for labels want now. A block for other labels than want is a label
// change, which clears it; only the hour, or removing the record, clears a
// re-create's hold.
func (g recreateGuard) check(pool string, want []string) error {
	if g.dir == "" {
		return fmt.Errorf("%w; not deleting scale set %q", errNoRecreateDir, pool)
	}
	blocked, err := g.read(pool, g.blockedPath(pool))
	if err != nil {
		return err
	}
	if blocked != nil {
		if sameLabelNames(blocked.Labels, want) {
			return g.held(pool, blocked.Time, g.blockedPath(pool))
		}
		if err := os.Remove(g.blockedPath(pool)); err != nil {
			return err
		}
	}
	last, err := g.read(pool, g.recordPath(pool))
	if err != nil {
		return err
	}
	if last != nil && g.now().Sub(last.Time) < recreateHold {
		return g.held(pool, last.Time, g.recordPath(pool))
	}
	return nil
}

func (g recreateGuard) held(pool string, at time.Time, path string) error {
	return fmt.Errorf("%w: scale set %q was re-created, or a re-create was attempted, at %s (or its labels weren't kept); remove %s to allow another re-create",
		errRecreateHeld, pool, at.UTC().Format(time.RFC3339), path)
}

// recreating records a re-create about to start, before its delete. If the
// record can't be written, nothing may be deleted, since no later start
// would know to hold.
func (g recreateGuard) recreating(pool string, oldID int, labels []string) error {
	return g.write(g.recordPath(pool), oldID, labels)
}

// recreated records the new id once the re-create has worked, and clears
// any block.
func (g recreateGuard) recreated(pool string, id int, labels []string) error {
	if err := g.write(g.recordPath(pool), id, labels); err != nil {
		return err
	}
	err := os.Remove(g.blockedPath(pool))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// block records that GitHub didn't keep labels on a set it created.
func (g recreateGuard) block(pool string, id int, labels []string) error {
	return g.write(g.blockedPath(pool), id, labels)
}

// write writes a record whole or not at all.
func (g recreateGuard) write(path string, id int, labels []string) error {
	if err := os.MkdirAll(g.dir, 0o750); err != nil {
		return err
	}
	data, err := json.Marshal(recreateRecord{Time: g.now().UTC(), ID: id, Labels: labels})
	if err != nil {
		return err
	}
	err = os.WriteFile(path+".tmp", append(data, '\n'), 0o640)
	if err == nil {
		err = os.Rename(path+".tmp", path)
	}
	if err != nil {
		_ = os.Remove(path + ".tmp")
	}
	return err
}

// state is what check says of pool's records.
func (g recreateGuard) state(pool string) []any {
	if g.dir == "" {
		return []any{slog.Any("recreateRecordError", errNoRecreateDir)}
	}
	var attrs []any
	if r, err := g.read(pool, g.blockedPath(pool)); err != nil {
		attrs = append(attrs, slog.Any("recreateRecordError", err))
	} else if r != nil {
		attrs = append(attrs, slog.String("recreateBlocked", g.blockedPath(pool)))
	}
	if r, err := g.read(pool, g.recordPath(pool)); err != nil {
		attrs = append(attrs, slog.Any("recreateRecordError", err))
	} else if r != nil {
		attrs = append(attrs, slog.Time("recreatedAt", r.Time))
		if left := recreateHold - g.now().Sub(r.Time); left > 0 {
			attrs = append(attrs, slog.Duration("recreateHeldFor", left.Round(time.Second)))
		}
	}
	return attrs
}

// sameLabelNames compares label names ignoring case and order, as runs-on
// matches them.
func sameLabelNames(a, b []string) bool {
	return slices.Equal(sortedLower(a), sortedLower(b))
}

func sortedLower(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = strings.ToLower(n)
	}
	slices.Sort(out)
	return out
}
