package stread

import (
	"os"
	"strings"
	"testing"
	"time"
)

// The test binary doubles as the detached refresher, exactly as shanty does.
func TestMain(m *testing.M) {
	if RunDisplayRefresher() {
		os.Exit(0)
	}
	EnableDisplayRefresher()
	os.Exit(m.Run())
}

func waitRefreshed(t *testing.T, path string, within time.Duration) displaySnapshot {
	t.Helper()
	end := time.Now().Add(within)
	for time.Now().Before(end) {
		if v := readDisplaySnapshot(path); !v.Observed.IsZero() && !v.Failed {
			return v
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("background refresh never landed: %+v", readDisplaySnapshot(path))
	return displaySnapshot{}
}

// A read slower than the render deadline must still complete exactly once and
// be reused: killing it at the render deadline wastes the server time it
// queued for and leaves the segment permanently UNKNOWN.
func TestDisplaySlowReadCompletesInBackground(t *testing.T) {
	for _, args := range [][]string{{"anchor", "fixture", "--json"}, {"inbox", "--count", "fixture"}} {
		t.Run(args[0], func(t *testing.T) {
			_, calls := inboxFixture(t)
			t.Setenv("SHANTY_TEST_SLEEP", "1")
			path := snapshotPath(t, args)
			for render := 0; render < 3; render++ {
				restore := BeginDisplaySnapshots()
				start := time.Now()
				displayDeadline = start.Add(300 * time.Millisecond)
				_, err := RunTTL(CacheTTL, args...)
				marker := MarkDisplaySnapshot("")
				elapsed := time.Since(start)
				restore()
				if err == nil || !strings.Contains(marker, "UNKNOWN") || elapsed > 800*time.Millisecond {
					t.Fatalf("render %d: in-flight read returned err=%v marker=%q after %s", render, err, marker, elapsed)
				}
			}
			waitRefreshed(t, path, 5*time.Second)
			restore := BeginDisplaySnapshots()
			defer restore()
			got, err := RunTTL(CacheTTL, args...)
			if err != nil || got != "7" || MarkDisplaySnapshot("") != "" {
				t.Fatalf("refreshed answer %q %v %q", got, err, MarkDisplaySnapshot(""))
			}
			if n := callCount(t, calls); n != 1 {
				t.Fatalf("slow read issued %d st calls, want 1", n)
			}
		})
	}
}
