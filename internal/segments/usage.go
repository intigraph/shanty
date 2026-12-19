package segments

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/intigraph/shanty/internal/stread"
)

// Usage renders one harness's seven-day usage budget and the throttle tier in
// force on that harness's governor lane.
//
// ONE TYPE, ONE LANE PER SEGMENT. st's governor carries a lane per harness:
// `base` is the Claude account, `codex` and `agy` are the others. The zero value
// (`usage`) is the Claude lane so existing layouts keep working; `usage-codex`
// and `usage-agy` read the other lanes from the SAME cached `st` answer, so the
// three segments cost one st read per refresh between them.
//
// SEVEN-DAY ONLY. The five-hour window is no longer shown: the plan in use does
// not offer it, so the bar spent a slot on a permanent `?5h`. The seven-day
// window is the budget that takes days to refill, and it is what the bar shows.
//
// WHY IT EXISTS. The number moves fast and nothing an operator watches said so:
// five_hour went 11% -> 41% -> 49% -> 53% in a single evening, crossing its first
// tier, and the only ways to see it were a full `st tend -n` supervise pass or a
// hand-rolled authenticated PromQL query. By the time anyone thought to check,
// the crew could already be shedding work.
//
// FLEET-WIDE, not per-agent: the budget belongs to the account, not the pane, so
// this segment takes no #{session_name} and must NOT be added to perAgentSegments.
// Same class as `crew`.
//
// It holds NO CREDENTIAL. Prometheus requires basic auth, but st already reads it
// and `st crew --governor` prints the verdict, so the bar shells out exactly like
// every other st-backed segment here. A status segment holding a credential is a
// status segment that leaks one — into a tmux config, a process list, and every
// screenshot of the bar.
type Usage struct {
	// Lane is the st governor lane this segment reads. Empty means the base
	// (Claude) lane.
	Lane string
}

// baseLane is st's name for the Claude account's governor lane.
const baseLane = "base"

func (u Usage) lane() string {
	if u.Lane == "" {
		return baseLane
	}
	return u.Lane
}

func (u Usage) Name() string {
	if u.lane() == baseLane {
		return "usage"
	}
	return "usage-" + u.lane()
}

// laneLabel is what the bar calls a lane: the harness, not st's internal name.
func laneLabel(lane string) string {
	if lane == baseLane {
		return "claude"
	}
	return lane
}

func (u Usage) Render() string {
	if !stread.Installed() {
		return hidden
	}
	lane := u.lane()
	// The VERSIONED JSON is the contract. The prose form changed shape under
	// this segment once and blinded it; the JSON is pinned instead.
	if js, err := stread.Run("crew", "--governor", "--json"); err == nil {
		if out, ok := renderLaneJSON(js, lane); ok {
			return out
		}
	}
	// Fallback: an st older than the JSON fields (hosts update at different
	// times). The prose parser still reads the per-lane form.
	out, err := stread.Run("crew", "--governor")
	if err != nil {
		// A governor we cannot ask about is not a governor reading zero.
		// stread.Run caches only SUCCESSFUL answers, so this stays live rather
		// than pinning a transient failure in place for the whole TTL.
		return loud(laneLabel(lane) + " ?")
	}
	return renderLaneProse(out, lane)
}

// governorSchema is the `st crew --governor --json` version this bar understands.
const governorSchema = 1

type govWindowJSON struct {
	Published bool `json:"published"`
	Pct       *int `json:"pct"`
	Next      *int `json:"next"`
}

type govLaneJSON struct {
	SignalLost bool                     `json:"signal_lost"`
	Windows    map[string]govWindowJSON `json:"windows"`
	Effect     *string                  `json:"effect"`
}

type govJSON struct {
	Version   *int                   `json:"version"`
	Governors map[string]govLaneJSON `json:"governors"`
}

// renderGovernorJSON renders the base (Claude) lane from the pinned JSON.
func renderGovernorJSON(js string) (string, bool) {
	return renderLaneJSON(js, baseLane)
}

// renderLaneJSON renders one lane from the pinned JSON. ok=false means "this st
// does not carry the bar's fields yet" (no windows): the caller falls back to
// prose. An UNKNOWN VERSION is the opposite case and must be loud: a new schema
// read with old assumptions is exactly how this bar went blind before.
//
// A lane st does not report at all is hidden for a non-base lane (that harness
// has no governor here: the same judgement as `off`). The base lane falls back
// to prose instead, because an older st reported it only there.
func renderLaneJSON(js, lane string) (string, bool) {
	var d govJSON
	if err := json.Unmarshal([]byte(js), &d); err != nil || d.Version == nil {
		return "", false
	}
	if *d.Version != governorSchema {
		return loud(fmt.Sprintf("usage schema v%d unsupported", *d.Version)), true
	}
	if len(d.Governors) == 0 {
		return hidden, true // no governor configured: same judgement as `off`
	}
	gov, found := d.Governors[lane]
	if !found && lane != baseLane {
		return hidden, true
	}
	if !found || gov.Windows == nil || gov.Effect == nil {
		return "", false
	}
	if gov.SignalLost {
		return loud(laneLabel(lane) + " ?"), true
	}
	g := governorLine{ok: true, label: laneLabel(lane)}
	g.fiveNow, g.fiveNext, g.fiveOK = windowOf(gov.Windows["five_hour"])
	g.sevenNow, g.sevenNext, g.sevenOK = windowOf(gov.Windows["seven_day"])
	if *gov.Effect != "no restriction declared" {
		g.tier = *gov.Effect
	}
	return renderLine(g), true
}

func windowOf(w govWindowJSON) (now, next int, ok bool) {
	if !w.Published || w.Pct == nil {
		return 0, -1, false
	}
	next = -1
	if w.Next != nil {
		next = *w.Next
	}
	return *w.Pct, next, true
}

// governorLine is one parsed `st crew --governor` answer.
type governorLine struct {
	ok        bool // false => blind (lost/off/unparseable); the pcts are meaningless
	off       bool // no governor configured at all
	fiveNow   int
	fiveNext  int // -1 = no higher tier
	sevenNow  int
	sevenNext int
	fiveOK    bool // the window reported a real number (st prints ?/? when not)
	sevenOK   bool
	tier      string // the engaged tier's label, "" when none
	label     string // the harness this lane belongs to, as the bar names it
}

// parseGovernor reads st's contract:
//
//	ok 45/50 24/45                                       no tier engaged
//	ok 70/80 24/45 dispatch only P0 and above [...]      a tier is in force
//	lost                                                 the signal is unreadable
//	off                                                  no governor configured
//
// The blind answers carry NO DIGITS by construction on st's side, so there is no
// path here that turns one into a percentage — which is the point. A bar showing
// a stale number while the governor is blind would silently undo the governor's
// whole fail-safe, which is that blindness ALARMS every pass.
func parseGovernor(s string) governorLine {
	g, _ := parseLane(s, baseLane)
	return g
}

// parseLane reads one lane's line. found=false means st printed no line for a
// non-base lane, which the caller hides rather than alarms on.
func parseLane(s, lane string) (g governorLine, found bool) {
	line, found := laneLine(s, lane)
	if !found {
		return governorLine{}, false
	}
	g = parseLaneLine(line)
	g.label = laneLabel(lane)
	return g, true
}

func parseLaneLine(line string) governorLine {
	f := strings.Fields(line)
	if len(f) == 0 {
		return governorLine{}
	}
	switch f[0] {
	case "off":
		return governorLine{off: true}
	case "ok":
		// fall through
	default: // "lost", or anything we do not recognise
		return governorLine{}
	}
	if len(f) < 3 {
		return governorLine{}
	}
	five, fiveNext, fiveOK := splitBudget(f[1])
	seven, sevenNext, sevenOK := splitBudget(f[2])
	return governorLine{
		ok:      true,
		fiveNow: five, fiveNext: fiveNext, fiveOK: fiveOK,
		sevenNow: seven, sevenNext: sevenNext, sevenOK: sevenOK,
		tier: tierOf(f[3:]),
	}
}

// laneLine picks the line the bar is about. st used to print
// ONE line, `ok 45/50 24/45 [tier]`. It now prints one line PER LANE, then a
// balance line and a roster:
//
//	base ok 34/70/1644 36/70/535644 live 9/9 policy=vati freshest[...] no restriction declared
//	codex ok ?/?/? 100/-/256011 live 0/9 policy=vati freshest[...] dispatch only P0 and above
//	balance 1.82x — prefer codex (...)
//
// It returns the named lane's line with the lane name stripped, so the rest
// reads in the old shape. Only the base lane falls back to the legacy single
// line, which predates lanes and always described the Claude budget; the legacy
// line and `off` still parse unchanged for it.
func laneLine(s, lane string) (string, bool) {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) > 1 && f[0] == lane {
			return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), lane)), true
		}
	}
	if lane != baseLane {
		return "", false
	}
	return strings.TrimSpace(lines[0]), true
}

// tierOf reads the engaged tier from what follows the two budgets. The lane
// form carries `live N/M policy=H freshest[...]` before st's effect() sentence,
// and says "no restriction declared" when nothing is engaged; the legacy form
// carried the tier label directly.
func tierOf(rest []string) string {
	s := strings.Join(rest, " ")
	if i := strings.Index(s, "freshest["); i >= 0 {
		if j := strings.Index(s[i:], "]"); j >= 0 {
			s = strings.TrimSpace(s[i+j+1:])
		}
	}
	if s == "no restriction declared" {
		return ""
	}
	return s
}

// splitBudget reads `now/next` or `now/next/reset`; next is -1 when st printed `-`
// (no higher tier), and ok is false for `?` (the producer does not publish that
// window). The reset field is not shown by the bar.
func splitBudget(s string) (now, next int, ok bool) {
	parts := strings.Split(s, "/")
	if len(parts) < 2 {
		return 0, -1, false
	}
	n, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, -1, false
	}
	nx := -1
	if parts[1] != "-" {
		if v, err := strconv.Atoi(parts[1]); err == nil {
			nx = v
		}
	}
	return n, nx, true
}

// approachingBy is how many points below its next tier a budget starts reading as
// amber. Small on purpose: budgets have moved 30+ points in an evening, so a wide
// band would sit amber permanently and stop meaning anything.
const approachingBy = 8

// renderGovernor is the pure display half for the base lane, so every state is
// testable without st.
func renderGovernor(out string) string {
	return renderLaneProse(out, baseLane)
}

// renderLaneProse draws one lane from st's prose answer.
func renderLaneProse(out, lane string) string {
	g, found := parseLane(out, lane)
	if !found {
		return hidden
	}
	return renderLine(g)
}

// renderLine draws one parsed governor answer, whichever form it came from.
func renderLine(g governorLine) string {
	switch {
	case g.off:
		// shanty is usable without a governor; do not nag about a feature the
		// operator never turned on. This is the same judgement as `hidden`.
		return hidden
	case !g.ok:
		return loud(labelOf(g) + " ?")
	}

	// Only the seven-day window is shown, so only it votes on the colour: an
	// amber number whose cause is not on the bar would teach nothing. An
	// ENGAGED tier still turns it red whichever window engaged it, and names
	// itself, so a restriction in force is never hidden.
	colour := colGreen
	if !g.sevenOK {
		colour = colDim // unknown is not "fine": green would claim a reading
	}
	if nearTier(g.sevenNow, g.sevenNext, g.sevenOK) {
		colour = colOrange
	}
	if g.tier != "" {
		colour = colRed
	}

	body := paint(colour, budgetBare(g.sevenNow, g.sevenOK, "7d"))
	if g.tier != "" {
		body += " " + paint(colRed, shortTier(g.tier))
	}
	return paint(colDim, labelOf(g)+" ") + body
}

func labelOf(g governorLine) string {
	if g.label == "" {
		return laneLabel(baseLane)
	}
	return g.label
}

// nearTier: is this budget within approachingBy of engaging its next tier? A
// window with no next tier cannot approach one, and a window we could not read
// is not "fine" — it simply does not vote.
func nearTier(now, next int, ok bool) bool {
	return ok && next >= 0 && next-now <= approachingBy
}

// budgetBare renders one window. A window st could not read shows `?7d`, never a
// number — the absent case must not be able to look like a low one.
func budgetBare(pct int, ok bool, label string) string {
	if !ok {
		return "?" + label
	}
	return fmt.Sprintf("%d%%%s", pct, label)
}

var (
	reDispatchFloor = regexp.MustCompile(`dispatch only P(\d+) and above`)
	reTraitsOnly    = regexp.MustCompile(`only ([\w/]+) crew runs`)
)

// shortTier compresses st's full refusal sentence to something that fits a bar
// while still TEACHING — "P1+ ONLY" says what is in force; "53%" says nothing
// about what changed.
//
// It degrades to a truncation rather than to silence or to a guess: an unmatched
// label still shows its leading clause, so a tier shape nobody anticipated is
// visible and obviously unabbreviated instead of vanishing.
func shortTier(label string) string {
	if strings.Contains(label, "FULL STOP") {
		return "DRAIN"
	}
	if m := reDispatchFloor.FindStringSubmatch(label); m != nil {
		return "P" + m[1] + "+ ONLY"
	}
	if m := reTraitsOnly.FindStringSubmatch(label); m != nil {
		return strings.ToUpper(m[1]) + " ONLY"
	}
	head, _, _ := strings.Cut(label, " [")
	if len(head) > 16 {
		head = head[:15] + "…"
	}
	return strings.ToUpper(head)
}
