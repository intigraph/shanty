package stread

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func snapshotPath(t *testing.T, args []string) string {
	t.Helper()
	key, err := inboxKey(Bin(), workDir(), append(append([]string{}, args...), os.Getenv("SHANTY_AGENT")))
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(cacheDir(), key+".snapshot")
}
func putSnapshot(t *testing.T, path string, v displaySnapshot) {
	t.Helper()
	b, _ := json.Marshal(v)
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
}
func TestDisplaySnapshotFreshStaleUnknownAndBackoff(t *testing.T) {
	_, calls := inboxFixture(t)
	restore := BeginDisplaySnapshots()
	defer restore()
	args := []string{"inbox", "--count", "fixture"}
	for i := 0; i < 10; i++ {
		if got, err := RunInboxCount("fixture"); got != "7" || err != nil {
			t.Fatal(got, err)
		}
	}
	if callCount(t, calls) != 1 {
		t.Fatal("fresh snapshot refreshed")
	}
	path := snapshotPath(t, args)
	v := readDisplaySnapshot(path)
	if strings.Contains(MarkDisplaySnapshot(""), "STALE") {
		t.Fatal("fresh marked stale")
	}
	// Expired observation plus recent failed attempt must retain an explicitly
	// stale value, including zero/empty renderings, without another command.
	v.Observed = time.Now().Add(-DisplaySnapshotTTL - time.Second)
	v.Attempted = time.Now()
	v.Failed = true
	putSnapshot(t, path, v)
	if got, err := RunInboxCount("fixture"); got != "7" || err != nil {
		t.Fatal(got, err)
	}
	if !strings.Contains(MarkDisplaySnapshot(""), "STALE") {
		t.Fatal("stale empty rendering looked fresh")
	}
	if callCount(t, calls) != 1 {
		t.Fatal("failure backoff refreshed")
	}
	displayStale = false
	v.Observed = time.Now().Add(-displayMaxAge - time.Second)
	putSnapshot(t, path, v)
	if _, err := RunInboxCount("fixture"); err == nil {
		t.Fatal("over-age became fresh")
	}
	if !strings.Contains(MarkDisplaySnapshot(""), "UNKNOWN") {
		t.Fatal("over-age was hidden")
	}
	displayUnknown = false
	v.Observed = time.Now().Add(-DisplaySnapshotTTL - time.Second)
	v.Attempted = time.Now().Add(-DisplaySnapshotTTL - time.Second)
	putSnapshot(t, path, v)
	os.Setenv("SHANTY_TEST_EXIT", "2")
	for i := 0; i < 10; i++ {
		RunInboxCount("fixture")
	}
	if callCount(t, calls) != 2 {
		t.Fatal("failed attempt did not back off for 300s")
	}
	v = readDisplaySnapshot(path)
	if !v.Failed || v.Output != "7" {
		t.Fatal("failure discarded last snapshot")
	}
}
func TestDisplaySnapshotScopeAndInteractive(t *testing.T) {
	_, calls := inboxFixture(t)
	restore := BeginDisplaySnapshots()
	for _, args := range [][]string{{"crew", "--count"}, {"anchor", "fixture", "--json"}, {"crew", "--governor", "--json"}, {"agent", "stats", "fixture"}} {
		for i := 0; i < 3; i++ {
			if _, err := RunTTL(CacheTTL, args...); err != nil {
				t.Fatal(err)
			}
		}
	}
	if callCount(t, calls) != 4 {
		t.Fatal("expensive routes did not share snapshot")
	}
	os.Setenv("SHANTY_SD_PREFIX", "other")
	RunTTL(CacheTTL, "crew", "--count")
	if callCount(t, calls) != 5 {
		t.Fatal("route leaked snapshot")
	}
	restore()
	RunTTL(CacheTTL, "crew", "--count")
	if callCount(t, calls) != 6 {
		t.Fatal("interactive reader inherited display snapshot")
	}
}
func TestDisplaySnapshotHelperProcess(t *testing.T) {
	if os.Getenv("SHANTY_SNAPSHOT_HELPER") != "1" {
		return
	}
	restore := BeginDisplaySnapshots()
	defer restore()
	_, _ = RunTTL(CacheTTL, "crew", "--count")
}
func TestDisplaySnapshotConcurrentProcesses(t *testing.T) {
	d, calls := inboxFixture(t)
	t.Setenv("SHANTY_TEST_SLEEP", "0.3")
	var children []*exec.Cmd
	for i := 0; i < 12; i++ {
		cmd := exec.Command(os.Args[0], "-test.run=^TestDisplaySnapshotHelperProcess$")
		cmd.Env = append(os.Environ(), "SHANTY_SNAPSHOT_HELPER=1")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		children = append(children, cmd)
	}
	for _, cmd := range children {
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	if callCount(t, calls) != 1 {
		t.Fatalf("single-flight calls=%d cache=%s", callCount(t, calls), d)
	}
	// The parent reuses the cross-process snapshot too.
	restore := BeginDisplaySnapshots()
	defer restore()
	if got, err := RunTTL(CacheTTL, "crew", "--count"); got != "7" || err != nil {
		t.Fatal(got, err)
	}
	if callCount(t, calls) != 1 {
		t.Fatal("parent did not reuse snapshot")
	}
}

func TestDisplaySnapshotBusyAndUnavailableNeverBypassCap(t *testing.T) {
	_, calls := inboxFixture(t)
	restore := BeginDisplaySnapshots()
	defer restore()
	args := []string{"crew", "--count"}
	if _, err := RunTTL(CacheTTL, args...); err != nil {
		t.Fatal(err)
	}
	p := snapshotPath(t, args)
	v := readDisplaySnapshot(p)
	v.Observed = time.Now().Add(-FleetDisplaySnapshotTTL - time.Second)
	v.Attempted = v.Observed
	putSnapshot(t, p, v)
	release, err := inboxLock(p + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := RunTTL(CacheTTL, args...); got != "7" || err != nil {
		t.Fatal(got, err)
	}
	release()
	if !strings.Contains(MarkDisplaySnapshot(""), "STALE") || callCount(t, calls) != 1 {
		t.Fatal("busy stale snapshot bypassed lock")
	}
	v.Attempted = time.Now().Add(time.Hour)
	putSnapshot(t, p, v)
	if _, err := RunTTL(CacheTTL, args...); err == nil {
		t.Fatal("future timestamp not UNKNOWN")
	}
	if callCount(t, calls) != 1 {
		t.Fatal("future stamp allowed refresh")
	}
	// Explicit cache disabling cannot accidentally turn the display cap off.
	os.Remove(p)
	t.Setenv("SHANTY_SEG_NOCACHE", "1")
	if _, err := RunTTL(CacheTTL, args...); err == nil {
		t.Fatal("disabled cache bypassed cap")
	}
	if callCount(t, calls) != 1 {
		t.Fatal("uncached display command ran")
	}
}

func TestDisplayFleetRefreshRetainsFiveMinuteStaleMarker(t *testing.T) {
	for _, args := range [][]string{{"crew"}, {"crew", "--count"}} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			_, calls := inboxFixture(t)
			restore := BeginDisplaySnapshots()
			defer restore()
			if _, err := RunTTL(CacheTTL, args...); err != nil {
				t.Fatal(err)
			}
			p := snapshotPath(t, args)
			v := readDisplaySnapshot(p)
			v.Observed = time.Now().Add(-10 * time.Minute)
			v.Attempted = v.Observed
			putSnapshot(t, p, v)
			if _, err := RunTTL(CacheTTL, args...); err != nil {
				t.Fatal(err)
			}
			if callCount(t, calls) != 1 || !strings.Contains(MarkDisplaySnapshot(""), "STALE") {
				t.Fatal("fleet observation refreshed early or looked fresh after five minutes")
			}
			v.Attempted = time.Now().Add(-FleetDisplaySnapshotTTL - time.Second)
			putSnapshot(t, p, v)
			t.Setenv("SHANTY_TEST_EXIT", "2")
			for i := 0; i < 10; i++ {
				_, _ = RunTTL(CacheTTL, args...)
			}
			if callCount(t, calls) != 2 {
				t.Fatal("fleet failure did not back off for fifteen minutes")
			}
			v = readDisplaySnapshot(p)
			v.Observed = time.Now().Add(-displayMaxAge - time.Second)
			putSnapshot(t, p, v)
			if _, err := RunTTL(CacheTTL, args...); err == nil || !strings.Contains(MarkDisplaySnapshot(""), "UNKNOWN") {
				t.Fatal("fleet observation beyond thirty minutes was not UNKNOWN")
			}
		})
	}
}

func TestDisplayPerAgentStillRefreshesAfterFiveMinutes(t *testing.T) {
	for _, args := range [][]string{{"inbox", "--count", "fixture"}, {"anchor", "fixture", "--json"}, {"agent", "stats", "fixture"}} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			_, calls := inboxFixture(t)
			restore := BeginDisplaySnapshots()
			defer restore()
			if _, err := RunTTL(CacheTTL, args...); err != nil {
				t.Fatal(err)
			}
			p := snapshotPath(t, args)
			v := readDisplaySnapshot(p)
			v.Observed = time.Now().Add(-DisplaySnapshotTTL - time.Second)
			v.Attempted = v.Observed
			putSnapshot(t, p, v)
			if _, err := RunTTL(CacheTTL, args...); err != nil {
				t.Fatal(err)
			}
			if callCount(t, calls) != 2 {
				t.Fatal("per-agent refresh was delayed beyond five minutes")
			}
		})
	}
}

func TestProducerObservationAgeSurvivesSuccessfulBarReceipt(t *testing.T) {
	restore := BeginDisplaySnapshots()
	defer restore()
	now := time.Now()
	for _, age := range []time.Duration{time.Second, 301 * time.Second, 1799 * time.Second} {
		sampled := now.Add(-age)
		out := fmt.Sprintf("1/2 (DISPLAY age=%ds sampled_at=%.6f)", int(age.Seconds()), float64(sampled.UnixMicro())/1e6)
		observed, err := displayObserved([]string{"crew", "--count"}, out, now)
		if err != nil || observed.Sub(sampled).Abs() > time.Millisecond {
			t.Fatal(observed, sampled, err)
		}
		displayStale = false
		if _, err := displayAnswer(displaySnapshot{Output: out, Observed: observed}); err != nil {
			t.Fatal(err)
		}
		if displayStale != (age >= DisplaySnapshotTTL) {
			t.Fatal("producer stale age was reset")
		}
		// A later successful receipt of the SAME producer sample cannot renew it.
		again, err := displayObserved([]string{"crew", "--count"}, out, now.Add(10*time.Second))
		if age < 1790*time.Second && (err != nil || !again.Equal(observed)) {
			t.Fatal("sample renewed", again, observed, err)
		}
	}
}

func TestProducerObservationRejectsExpiredFutureMissingOrAmbiguousSample(t *testing.T) {
	now := time.Now()
	for _, out := range []string{
		"DISPLAY age=0s",
		"DISPLAY age=0s sampled_at=NaN",
		fmt.Sprintf("DISPLAY age=1801s sampled_at=%.6f", float64(now.Add(-1801*time.Second).UnixMicro())/1e6),
		fmt.Sprintf("DISPLAY age=0s sampled_at=%.6f", float64(now.Add(time.Minute).UnixMicro())/1e6),
		"DISPLAY age=1s sampled_at=1 sampled_at=2",
	} {
		if _, err := displayObserved([]string{"crew"}, out, now); err == nil {
			t.Fatalf("accepted %q", out)
		}
	}
	for _, args := range [][]string{{"inbox", "--count", "one"}, {"crew", "--count"}} {
		got, err := displayObserved(args, "legacy output", now)
		if err != nil || !got.Equal(now) {
			t.Fatal("legacy receipt changed", got, err)
		}
	}
}

func TestDisplayTimeoutPreservesTaskAndInbox(t *testing.T) {
	for _, segment := range []string{"task", "inbox"} {
		t.Run(segment, func(t *testing.T) {
			_, calls := inboxFixture(t)
			args := []string{"inbox", "--count", "fixture"}
			previous := "0"
			if segment == "task" {
				args = []string{"anchor", "fixture", "--json"}
				previous = `{"schema":"st.task-context/1","item":{"id":"example-1"}}`
			}
			read := func() (string, error) {
				if segment == "task" {
					plate, err := Anchor("fixture")
					return plate.ID, err
				}
				return RunInboxCount("fixture")
			}
			t.Setenv("SHANTY_TEST_COUNT", previous)
			restore := BeginDisplaySnapshots()
			want, err := read()
			restore()
			if err != nil || want == "" {
				t.Fatal(want, err)
			}
			path := snapshotPath(t, args)
			v := readDisplaySnapshot(path)
			v.Observed = time.Now().Add(-DisplaySnapshotTTL - time.Second)
			v.Attempted = v.Observed
			putSnapshot(t, path, v)
			t.Setenv("SHANTY_TEST_SLEEP", "5")
			// The script waits on a subprocess that inherits both output pipes.
			restore = BeginDisplaySnapshots()
			start := time.Now()
			displayDeadline = start.Add(400 * time.Millisecond)
			got, err := read()
			elapsed := time.Since(start)
			marker := MarkDisplaySnapshot("")
			restore()
			if elapsed > 1500*time.Millisecond || err != nil || got != want || !strings.Contains(marker, "STALE") {
				t.Fatalf("timeout returned %q %v %q in %s", got, err, marker, elapsed)
			}
			saved := readDisplaySnapshot(path)
			if !saved.Failed || !saved.Observed.Equal(v.Observed) || saved.Output != previous {
				t.Fatal("timeout replaced observation", saved)
			}
			// A new render gets a new deadline but must respect failure backoff.
			restore = BeginDisplaySnapshots()
			defer restore()
			if got, err = read(); got != want || err != nil || callCount(t, calls) != 2 {
				t.Fatal("timeout retried or lost stale answer", got, err)
			}
		})
	}
}

func TestDisplaySpentBudgetDoesNotThrottleOtherSessions(t *testing.T) {
	_, calls := inboxFixture(t)
	restore := BeginDisplaySnapshots()
	displayDeadline = time.Now().Add(-time.Second)
	_, err := DisplayCrew()
	marker := MarkDisplaySnapshot("")
	restore()
	if err == nil || !strings.Contains(marker, "UNKNOWN") || callCount(t, calls) != 0 {
		t.Fatal("secondary lookup exceeded render budget")
	}
	restore = BeginDisplaySnapshots()
	defer restore()
	if _, err := DisplayCrew(); err != nil || callCount(t, calls) != 1 {
		t.Fatal("skipped lookup poisoned fleet cache", err)
	}
}

func TestDisplaySessionRefreshesAtFifteenSecondIntervals(t *testing.T) {
	_, calls := inboxFixture(t)
	for _, agent := range []string{"one", "two"} {
		for _, args := range [][]string{{"anchor", agent, "--json"}, {"inbox", "--count", agent}} {
			path := snapshotPath(t, args)
			answer := "7"
			if args[0] == "anchor" {
				answer = fmt.Sprintf(`{"schema":"st.task-context/1","item":{"id":"%s-1"}}`, agent)
			}
			t.Setenv("SHANTY_TEST_COUNT", answer)
			before := callCount(t, calls)
			for tick := 0; tick < 120; tick++ {
				restore := BeginDisplaySnapshots()
				got, err := RunTTL(CacheTTL, args...)
				restore()
				if err != nil || got != answer {
					t.Fatalf("%v tick %d returned %q, %v", args, tick, got, err)
				}
				v := readDisplaySnapshot(path)
				// Advance observation and admission together, without waiting half an hour.
				v.Attempted = v.Attempted.Add(-15 * time.Second)
				v.Observed = v.Observed.Add(-15 * time.Second)
				putSnapshot(t, path, v)
			}
			if n := callCount(t, calls) - before; n != 6 {
				t.Fatalf("%v refreshed %d times", args, n)
			}
		}
	}
}

func TestDisplayGovernorReadOutlivesTheRenderBudget(t *testing.T) {
	_, calls := inboxFixture(t)
	t.Setenv("SHANTY_TEST_COUNT", "governor")
	t.Setenv("SHANTY_TEST_SLEEP", "0.6")
	restore := BeginDisplaySnapshots()
	defer restore()
	// A render budget shorter than the read: st's governor answer takes longer
	// than the shared budget, and must still arrive rather than read UNKNOWN.
	displayDeadline = time.Now().Add(300 * time.Millisecond)
	got, err := RunTTL(CacheTTL, "crew", "--governor", "--json")
	if err != nil || got != "governor" || strings.Contains(MarkDisplaySnapshot(""), "UNKNOWN") {
		t.Fatalf("governor read was cut off by the render budget: %q %v", got, err)
	}
	if callCount(t, calls) != 1 {
		t.Fatal("governor read did not run exactly once")
	}
}

func TestDisplayOtherFleetReadsKeepTheRenderBudget(t *testing.T) {
	_, _ = inboxFixture(t)
	t.Setenv("SHANTY_TEST_SLEEP", "0.6")
	restore := BeginDisplaySnapshots()
	defer restore()
	displayDeadline = time.Now().Add(300 * time.Millisecond)
	start := time.Now()
	if _, err := RunTTL(CacheTTL, "crew", "--count"); err == nil {
		t.Fatal("a roster read slower than the render budget must not complete")
	}
	if elapsed := time.Since(start); elapsed > 550*time.Millisecond {
		t.Fatalf("roster read ignored the render budget: %s", elapsed)
	}
}

func TestDisplayGovernorRefreshesEveryMinute(t *testing.T) {
	for _, args := range [][]string{{"crew", "--governor", "--json"}, {"crew", "--governor"}} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			_, calls := inboxFixture(t)
			restore := BeginDisplaySnapshots()
			defer restore()
			if _, err := RunTTL(CacheTTL, args...); err != nil {
				t.Fatal(err)
			}
			p := snapshotPath(t, args)
			v := readDisplaySnapshot(p)
			// Inside the minute: reuse, and the reading is fresh.
			v.Observed = time.Now().Add(-30 * time.Second)
			v.Attempted = v.Observed
			putSnapshot(t, p, v)
			if _, err := RunTTL(CacheTTL, args...); err != nil {
				t.Fatal(err)
			}
			if callCount(t, calls) != 1 || strings.Contains(MarkDisplaySnapshot(""), "STALE") {
				t.Fatal("governor read refreshed inside the minute or looked stale")
			}
			// Past the minute: the bar asks the governor again rather than
			// lagging it by the fifteen-minute roster window.
			v.Observed = time.Now().Add(-GovernorDisplaySnapshotTTL - time.Second)
			v.Attempted = v.Observed
			putSnapshot(t, p, v)
			if _, err := RunTTL(CacheTTL, args...); err != nil {
				t.Fatal(err)
			}
			if callCount(t, calls) != 2 {
				t.Fatal("governor read did not refresh after one minute")
			}
			// A failing governor read still backs off for the minute.
			v = readDisplaySnapshot(p)
			v.Attempted = time.Now().Add(-GovernorDisplaySnapshotTTL - time.Second)
			putSnapshot(t, p, v)
			t.Setenv("SHANTY_TEST_EXIT", "2")
			for i := 0; i < 10; i++ {
				_, _ = RunTTL(CacheTTL, args...)
			}
			if callCount(t, calls) != 3 {
				t.Fatal("governor failure did not back off for one minute")
			}
			// Beyond thirty minutes without a reading it is UNKNOWN, never a number.
			v = readDisplaySnapshot(p)
			v.Observed = time.Now().Add(-displayMaxAge - time.Second)
			putSnapshot(t, p, v)
			if _, err := RunTTL(CacheTTL, args...); err == nil || !strings.Contains(MarkDisplaySnapshot(""), "UNKNOWN") {
				t.Fatal("governor observation beyond thirty minutes was not UNKNOWN")
			}
		})
	}
}
