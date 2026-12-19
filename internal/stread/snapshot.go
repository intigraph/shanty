package stread

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// DisplaySnapshotTTL bounds per-agent display refreshes and observation freshness.
// This is an observation cache, never an authorization or admission cache.
const DisplaySnapshotTTL = 300 * time.Second

// FleetDisplaySnapshotTTL bounds fleet display refreshes, including failures.
// Observations still become visibly STALE after DisplaySnapshotTTL.
const FleetDisplaySnapshotTTL = 900 * time.Second

// GovernorDisplaySnapshotTTL bounds governor display refreshes, including
// failures. The usage segments show the same utilization `st crew --governor`
// prints, and an operator compares the two side by side, so the bar must not
// lag the governor by the fifteen minutes the roster reads tolerate. A single
// lock per key still admits at most one read per minute for each key.
const GovernorDisplaySnapshotTTL = 60 * time.Second
const displayMaxAge = 30 * time.Minute

// One budget for all refreshes in this render, including the crew lookup
// that can follow an empty task. Allow a short interval to close inherited
// pipes if a descendant has left the command's process group.
const displayBudget = 2 * time.Second
const displayPipeGrace = 100 * time.Millisecond

// The governor read is the only st call the usage segments make, and st needs
// two to three seconds to answer it because it reads every harness's usage.
// Under the shared render budget it was killed on every refresh, so the usage
// segments could only ever read UNKNOWN. It gets its own bound instead. The
// bar renders asynchronously and the governor refresh TTL still caps how often
// this runs, so the longer bound does not make the read more frequent.
const governorDisplayBudget = 8 * time.Second

// readDeadline is the deadline for one display read.
func isGovernorRead(args []string) bool {
	return len(args) >= 2 && args[0] == "crew" && args[1] == "--governor"
}

func readDeadline(args []string) time.Time {
	if isGovernorRead(args) {
		if own := time.Now().Add(governorDisplayBudget); own.After(displayDeadline) {
			return own
		}
	}
	return displayDeadline
}

var displayDeadline time.Time
var displaySnapshots bool
var displayStale, displayUnknown bool

// BeginDisplaySnapshots scopes the policy to one status render. Interactive
// pickers continue to use the ordinary readers and their shorter TTLs.
func BeginDisplaySnapshots() func() {
	old, stale, unknown := displaySnapshots, displayStale, displayUnknown
	previous := displayDeadline
	displayDeadline = time.Now().Add(displayBudget)
	displaySnapshots, displayStale, displayUnknown = true, false, false
	return func() {
		displayDeadline = previous
		displaySnapshots, displayStale, displayUnknown = old, stale, unknown
	}
}

// MarkDisplaySnapshot marks even an empty/zero rendering: stale emptiness must
// never look like a current empty inbox or an idle crew.
func MarkDisplaySnapshot(rendered string) string {
	if displayUnknown {
		return "#[fg=#ff5555]UNKNOWN#[default] " + rendered
	}
	if displayStale {
		return "#[fg=#ffb86c]STALE#[default] " + rendered
	}
	return rendered
}

func expensiveDisplayRead(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "crew", "inbox", "agent":
		return true
	case "anchor":
		return len(args) == 3 && args[2] == "--json"
	}
	return false
}

func displayRefreshTTL(args []string) time.Duration {
	if isGovernorRead(args) {
		return GovernorDisplaySnapshotTTL
	}
	if len(args) > 0 && args[0] == "crew" {
		return FleetDisplaySnapshotTTL
	}
	return DisplaySnapshotTTL
}

type displaySnapshot struct {
	Output    string    `json:"output"`
	Observed  time.Time `json:"observed"`
	Attempted time.Time `json:"attempted"`
	Failed    bool      `json:"failed"`
}

func readDisplaySnapshot(path string) displaySnapshot {
	var value displaySnapshot
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > 1024*1024 {
		return value
	}
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &value) != nil {
		return displaySnapshot{}
	}
	return value
}

func displayAnswer(value displaySnapshot) (string, error) {
	age := time.Since(value.Observed)
	if value.Observed.IsZero() || age < 0 || age >= displayMaxAge {
		displayUnknown = true
		return "", errors.New("display snapshot UNKNOWN")
	}
	if age >= DisplaySnapshotTTL || value.Failed {
		displayStale = true
	}
	return value.Output, nil
}

// A tend producer's observation age must survive another layer of bar reuse.
// Legacy st output and unrelated segments retain their existing receipt time.
var producerSample = regexp.MustCompile(`sampled_at=([0-9]+(?:\.[0-9]+)?)`)

func displayObserved(args []string, output string, received time.Time) (time.Time, error) {
	if len(args) == 0 || args[0] != "crew" || !strings.Contains(output, "DISPLAY age=") {
		return received, nil
	}
	matches := producerSample.FindAllStringSubmatch(output, -1)
	if len(matches) != 1 {
		return time.Time{}, errors.New("display producer sample UNKNOWN")
	}
	seconds, err := strconv.ParseFloat(matches[0][1], 64)
	if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 || seconds > float64(received.UnixNano())/1e9 {
		return time.Time{}, errors.New("display producer sample invalid")
	}
	sampled := time.Unix(0, int64(seconds*1e9))
	if received.Sub(sampled) >= displayMaxAge {
		return time.Time{}, errors.New("display producer sample expired")
	}
	return sampled, nil
}

// Bound just the display reader. Interactive st invocations keep their own
// timeout policy. Kill the whole group so an st timeout also stops its sd read.
func displayCommand(bin, dir string, args []string, deadline time.Time) (string, error) {
	ctx, cancel := context.WithDeadline(context.Background(), deadline.Add(-displayPipeGrace))
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = childEnv(bin)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = displayPipeGrace
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return strings.TrimSpace(string(out)), err
}

func runDisplaySnapshot(args []string) (string, error) {
	unknown := func() (string, error) { displayUnknown = true; return "", errors.New("display snapshot unavailable") }
	bin := Bin()
	if bin == "" {
		return "", ErrNotInstalled
	}
	dir := workDir()
	if dir == "" {
		var err error
		dir, err = os.Getwd()
		if err != nil {
			return unknown()
		}
	}
	// The route and executable identity are part of the key. Include the
	// effective environment identity too, because crew reads can use it.
	key, err := inboxKey(bin, dir, append(append([]string{}, args...), os.Getenv("SHANTY_AGENT")))
	if err != nil || cacheDir() == "" {
		return unknown()
	}
	path := filepath.Join(cacheDir(), key+".snapshot")
	if os.MkdirAll(cacheDir(), 0700) != nil {
		return unknown()
	}
	refreshTTL := displayRefreshTTL(args)
	value := readDisplaySnapshot(path)
	if value.Attempted.After(time.Now()) {
		return unknown()
	}
	if age := time.Since(value.Attempted); !value.Attempted.IsZero() && age >= 0 && age < refreshTTL {
		return displayAnswer(value)
	}
	unlock, err := inboxLock(path + ".lock")
	if err != nil {
		return displayAnswer(value)
	}
	defer unlock()
	value = readDisplaySnapshot(path)
	if value.Attempted.After(time.Now()) {
		return unknown()
	}
	if age := time.Since(value.Attempted); !value.Attempted.IsZero() && age >= 0 && age < refreshTTL {
		return displayAnswer(value)
	}
	// A previous lookup spent the render budget. Do not record a failed
	// attempt for a command we cannot start or suppress another session's read.
	deadline := readDeadline(args)
	if time.Until(deadline) <= displayPipeGrace {
		return displayAnswer(value)
	}
	// Persist admission BEFORE spawning: crashes and failed refreshes must not
	// create a retry storm. A cache/lock failure never falls back to an uncapped read.
	value.Attempted, value.Failed = time.Now(), true
	write := func() bool {
		raw, e := json.Marshal(value)
		if e != nil {
			return false
		}
		cacheSet(key+".snapshot", string(raw))
		saved := readDisplaySnapshot(path)
		return saved.Attempted.Equal(value.Attempted)
	}
	if cacheDisabled() || !write() {
		return unknown()
	}
	out, runErr := displayCommand(bin, dir, args, deadline)
	if runErr == nil && (args[0] != "inbox" || inboxCount(out)) {
		observed, sampleErr := displayObserved(args, out, time.Now())
		if sampleErr == nil {
			value.Output, value.Observed, value.Failed = out, observed, false
		}
	}
	if !write() {
		return unknown()
	}
	return displayAnswer(value)
}
