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
const displayMaxAge = 30 * time.Minute

// One budget for all refreshes in this render, including the crew lookup
// that can follow an empty task. Allow a short interval to close inherited
// pipes if a descendant has left the command's process group.
const displayBudget = 2 * time.Second
const displayPipeGrace = 100 * time.Millisecond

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
func displayCommand(bin, dir string, args []string) (string, error) {
	ctx, cancel := context.WithDeadline(context.Background(), displayDeadline.Add(-displayPipeGrace))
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
	lock, err := displayLock(path + ".lock")
	if err != nil {
		return displayAnswer(value)
	}
	// Closing never unlocks early: a refresher holding an inherited duplicate
	// keeps the lock until it exits.
	defer lock.Close()
	value = readDisplaySnapshot(path)
	if value.Attempted.After(time.Now()) {
		return unknown()
	}
	if age := time.Since(value.Attempted); !value.Attempted.IsZero() && age >= 0 && age < refreshTTL {
		return displayAnswer(value)
	}
	// A previous lookup spent the render budget. Do not record a failed
	// attempt for a command we cannot start or suppress another session's read.
	if time.Until(displayDeadline) <= displayPipeGrace {
		return displayAnswer(value)
	}
	// Persist admission BEFORE spawning: crashes and failed refreshes must not
	// create a retry storm. A cache/lock failure never falls back to an uncapped read.
	value.Attempted, value.Failed = time.Now(), true
	if cacheDisabled() || !writeDisplaySnapshot(key, path, value) {
		return unknown()
	}
	job := displayRefresh{Key: key, Path: path, Bin: bin, Dir: dir, Args: args, Attempted: value.Attempted}
	if done := startDisplayRefresh(job, lock); done != nil {
		// The read keeps its own budget in the refresher; the render only
		// waits out its own deadline and otherwise shows the older snapshot.
		timer := time.NewTimer(time.Until(displayDeadline))
		defer timer.Stop()
		select {
		case <-done:
			return displayAnswer(readDisplaySnapshot(path))
		case <-timer.C:
			return displayAnswer(value)
		}
	}
	if !completeDisplayRefresh(job) {
		return unknown()
	}
	return displayAnswer(readDisplaySnapshot(path))
}

func writeDisplaySnapshot(key, path string, value displaySnapshot) bool {
	raw, err := json.Marshal(value)
	if err != nil {
		return false
	}
	cacheSet(key+".snapshot", string(raw))
	return readDisplaySnapshot(path).Attempted.Equal(value.Attempted)
}

// completeDisplayRefresh runs one admitted read and records its outcome. The
// caller holds the key's lock, so no other writer can replace the admission.
func completeDisplayRefresh(job displayRefresh) bool {
	value := readDisplaySnapshot(job.Path)
	if !value.Attempted.Equal(job.Attempted) {
		return false
	}
	out, runErr := displayCommand(job.Bin, job.Dir, job.Args)
	if runErr == nil && (job.Args[0] != "inbox" || inboxCount(out)) {
		observed, sampleErr := displayObserved(job.Args, out, time.Now())
		if sampleErr == nil {
			value.Output, value.Observed, value.Failed = out, observed, false
		}
	}
	return writeDisplaySnapshot(job.Key, job.Path, value)
}

// displayRefreshBudget bounds a detached refresh. It is far longer than a
// render so a slow but healthy read completes once instead of being killed
// and retried after its server-side cost is already paid.
const displayRefreshBudget = 60 * time.Second

const displayRefreshEnv = "SHANTY_DISPLAY_REFRESH"

// The refresher inherits the key's locked file as its first extra descriptor.
const displayRefreshLockFD = 3

type displayRefresh struct {
	Key       string    `json:"key"`
	Path      string    `json:"path"`
	Bin       string    `json:"bin"`
	Dir       string    `json:"dir"`
	Args      []string  `json:"args"`
	Attempted time.Time `json:"attempted"`
}

var displayRefresher bool

// EnableDisplayRefresher lets status renders hand slow reads to a detached
// copy of this executable. Only an executable whose entry point calls
// RunDisplayRefresher first may enable it; otherwise reads stay inline.
func EnableDisplayRefresher() { displayRefresher = true }

// RunDisplayRefresher completes a refresh handed over by a status render and
// reports whether this process was such a refresher.
func RunDisplayRefresher() bool {
	raw, ok := os.LookupEnv(displayRefreshEnv)
	if !ok {
		return false
	}
	_ = os.Unsetenv(displayRefreshEnv)
	lock := os.NewFile(displayRefreshLockFD, "display-refresh-lock")
	if lock == nil {
		return true
	}
	defer lock.Close()
	var job displayRefresh
	if json.Unmarshal([]byte(raw), &job) != nil || len(job.Args) == 0 || !expensiveDisplayRead(job.Args) {
		return true
	}
	displayDeadline = time.Now().Add(displayRefreshBudget)
	completeDisplayRefresh(job)
	return true
}

// startDisplayRefresh detaches the admitted read from the render. It returns
// nil when no refresher could start, and then the caller reads inline.
func startDisplayRefresh(job displayRefresh, lock *os.File) <-chan struct{} {
	if !displayRefresher {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	raw, err := json.Marshal(job)
	if err != nil {
		return nil
	}
	// No inherited stdio: tmux waits for the status command's output to close.
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), displayRefreshEnv+"="+string(raw))
	cmd.ExtraFiles = []*os.File{lock}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if cmd.Start() != nil {
		return nil
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	return done
}

// displayLock takes the key's nonblocking refresh lock. The kernel releases it
// when every descriptor for it closes, including a dead refresher's. Never
// unlink the lock file: two refreshers could then lock different inodes.
func displayLock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
