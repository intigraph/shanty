package segments

// Registry maps segment names to their implementations.
var Registry = map[string]Segment{
	// Core segments
	"session": Session{},
	// System segments
	"clock": Clock{},
	"host":  Host{},
	"cpu":   CPU{},
	"mem":   Mem{},
	"load":  Load{},
	"disk":  Disk{},
	// shantytown segments (https://github.com/scbrown/shantytown) — empty without the st CLI
	"crewid":      CrewID{}, // who this pane is: mark, name, role, state
	"task":        Task{},   // what they hold: item id + title
	"stats":       Stats{},  // what they did: activity, files, tokens
	"anchor":      Anchor{}, // just the item id (superseded by task)
	"crew":        Crew{},
	"usage":       Usage{},              // fleet capacity: Claude seven-day budget + the tier in force
	"usage-codex": Usage{Lane: "codex"}, // the same for the Codex lane
	"usage-agy":   Usage{Lane: "agy"},   // the same for the agy lane
	"events":      Events{},
	"inbox":       Inbox{},
	"harness":     Harness{},
}

// AllNames returns all registered segment names in display order.
func AllNames() []string {
	return []string{
		"session", "clock", "host", "cpu", "mem", "load", "disk",
		"crewid", "task", "stats", "anchor", "crew", "usage", "usage-codex", "usage-agy", "events", "inbox", "harness",
	}
}
