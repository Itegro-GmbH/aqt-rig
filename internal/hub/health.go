package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Aquitano/aqt-rig/internal/names"
	"github.com/Aquitano/aqt-rig/internal/state"
	"github.com/Aquitano/aqt-rig/internal/status"
)

// Health is the one word the list shows for a machine.
type Health string

const (
	// Healthy is a machine whose last report shows nothing to do.
	Healthy Health = "ok"
	// NeedsAttention is a machine that runs, but with something a person should look at.
	NeedsAttention Health = "attention"
	// Failing is a machine whose sync or apply stopped.
	Failing Health = "failing"
	// Silent is a machine that has not reported for three sync intervals.
	Silent Health = "silent"
	// Waiting is a machine that was added and has not reported yet.
	Waiting Health = "waiting"
)

// SilentAfter is how many sync intervals without a report make a machine silent.
const SilentAfter = 3

const defaultInterval = time.Hour

// Assessment is a machine's health and the reasons for it, worst first.
type Assessment struct {
	Health Health
	Issues []string
}

// Report is what the hub reads from a report body.
type Report struct {
	// Error is set when aqt-rig could not collect its status and sent why instead.
	Error  string
	Status status.Status
}

// ParseReport reads a report body: the output of status --json, or the error body aqt-rig
// sends when it cannot collect one.
func ParseReport(body []byte) (Report, error) {
	var wire struct {
		Error *string `json:"error"`
		status.Status
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		return Report{}, fmt.Errorf("the body is not aqt-rig status JSON: %w", err)
	}
	if wire.SchemaVersion == 0 {
		return Report{}, errors.New("the body has no schema_version")
	}
	r := Report{Status: wire.Status}
	if wire.Error != nil {
		r.Error = *wire.Error
	}
	return r, nil
}

// Interval is the sync interval the machine reports, or an hour when it reports none.
func (r Report) Interval() time.Duration {
	if r.Status.Sync.IntervalSeconds <= 0 {
		return defaultInterval
	}
	return time.Duration(r.Status.Sync.IntervalSeconds) * time.Second
}

// Assess judges a machine at a time: how its last report looks, and whether it is overdue.
func Assess(m Machine, now time.Time) Assessment {
	if m.Last == nil {
		if m.Install != nil && m.Install.FetchedAt != nil {
			return Assessment{Health: Waiting, Issues: []string{"the install script was fetched " + Ago(now, *m.Install.FetchedAt) + ", and no report arrived yet"}}
		}
		return Assessment{Health: Waiting, Issues: []string{"no report yet: run the install command on the machine"}}
	}
	r, err := ParseReport(m.Last.Body)
	if err != nil {
		return Assessment{Health: Failing, Issues: []string{err.Error()}}
	}
	a := assessFor(m.ID, r)
	if gap := now.Sub(m.Last.At); gap > SilentAfter*r.Interval() {
		a.Issues = append([]string{"no report for " + Duration(gap)}, a.Issues...)
		a.Health = Silent
	}
	return a
}

// assessFor judges a report a machine sent with its token. A report that names another machine
// means the token was copied, so both would report as one.
func assessFor(id string, r Report) Assessment {
	a := AssessReport(r)
	if sent := r.Status.Machine.ID; r.Error == "" && sent != id {
		if sent == "" {
			sent = "(none)"
		}
		a.Issues = append([]string{"the report names the machine " + sent + ", but its token is " + id + "'s: is the token on another machine?"}, a.Issues...)
		a.Health = Failing
	}
	return a
}

type finding struct {
	health Health
	text   string
}

// AssessReport judges one report on its own.
func AssessReport(r Report) Assessment {
	if r.Error != "" {
		return Assessment{Health: Failing, Issues: []string{"aqt-rig could not collect its status: " + r.Error}}
	}
	s := r.Status
	var found []finding
	found = append(found, syncFindings(s.Sync)...)
	found = append(found, applyFindings(s.Apply)...)
	found = append(found, upgradeFindings(s.Upgrade)...)
	found = append(found, timerFindings(s.Timer)...)
	found = append(found, fileFindings(s.Files)...)
	for _, f := range s.Extensions.Failed {
		found = append(found, finding{NeedsAttention, fmt.Sprintf("extension %s failed after %s: %s", f.Name, f.Event, f.Error)})
	}
	for _, part := range [][2]string{{"repo", s.Repo.Error}, {"waiting files", s.Waiting.Error}, {"skills", s.Skills.Error}} {
		if part[1] != "" {
			found = append(found, finding{NeedsAttention, part[0] + ": " + part[1]})
		}
	}
	a := Assessment{Health: Healthy}
	for _, h := range []Health{Failing, NeedsAttention} {
		for _, f := range found {
			if f.health == h {
				a.Issues = append(a.Issues, f.text)
				if a.Health == Healthy {
					a.Health = h
				}
			}
		}
	}
	return a
}

func reasonText(r *state.Reason) string {
	if r == nil || r.Message == "" {
		return ""
	}
	return ": " + r.Message
}

func syncFindings(s status.Sync) []finding {
	switch s.State {
	case state.SyncOK, state.SyncNever:
		return nil
	case state.SyncOffline:
		return []finding{{NeedsAttention, "sync could not reach the remote" + reasonText(s.Reason)}}
	case state.SyncConflict:
		return []finding{{Failing, "sync stopped on a conflict" + reasonText(s.Reason)}}
	case state.SyncBlocked:
		return []finding{{Failing, "sync is blocked" + reasonText(s.Reason)}}
	case state.SyncPushFailed:
		return []finding{{NeedsAttention, "pushing own skills fails" + reasonText(s.Reason)}}
	case state.SyncError:
		return []finding{{Failing, "sync failed" + reasonText(s.Reason)}}
	}
	return []finding{{NeedsAttention, "sync reports an unknown state " + string(s.State)}}
}

func applyFindings(a status.Apply) []finding {
	var out []finding
	switch a.State {
	case status.ApplyOK, status.ApplyNever:
	case status.ApplyFailed:
		out = append(out, finding{Failing, "apply failed: " + names.List(a.Failed)})
	case status.ApplyHeldBack:
		out = append(out, finding{NeedsAttention, "apply held back: " + names.List(a.HeldBack) + suffix(a.Stale)})
	case status.ApplyError:
		out = append(out, finding{Failing, "apply could not run" + suffix(a.Error)})
	default:
		out = append(out, finding{NeedsAttention, "apply reports an unknown state " + string(a.State)})
	}
	if len(a.InTheWay) > 0 {
		out = append(out, finding{NeedsAttention, "in the way, replace at a terminal with aqt-rig apply: " + names.List(a.InTheWay)})
	}
	return out
}

func upgradeFindings(u status.Upgrade) []finding {
	switch u.State {
	case status.UpgradeOK, status.UpgradeNever:
		return nil
	case status.UpgradeFailed:
		return []finding{{NeedsAttention, "upgrade failed: " + names.List(u.Failed) + suffix(u.Error)}}
	}
	return []finding{{NeedsAttention, "upgrade reports an unknown state " + string(u.State)}}
}

func timerFindings(t status.Timer) []finding {
	var out []finding
	switch t.State {
	case status.TimerOn:
	case status.TimerOutdated:
		out = append(out, finding{NeedsAttention, "the scheduled sync is outdated: run aqt-rig timer on"})
	case status.TimerOff:
		out = append(out, finding{NeedsAttention, "the scheduled sync is off: run aqt-rig timer on"})
	case status.TimerUnknown:
		out = append(out, finding{NeedsAttention, "the scheduled sync's state is unknown" + suffix(t.Error)})
	default:
		out = append(out, finding{NeedsAttention, "the timer reports an unknown state " + string(t.State)})
	}
	if t.Linger != nil && !*t.Linger {
		out = append(out, finding{NeedsAttention, "linger is off, so sync stops at logout: root runs loginctl enable-linger <user>"})
	}
	return out
}

func fileFindings(f status.Files) []finding {
	var out []finding
	if f.Error != "" {
		out = append(out, finding{NeedsAttention, "generated files: " + f.Error})
	}
	byKind := map[status.Difference][]string{}
	for _, d := range f.Differ {
		byKind[d.Difference] = append(byKind[d.Difference], d.Name)
	}
	for _, k := range []status.Difference{status.CannotRender, status.Unreadable, status.Obstructed, status.WaitsForValues, status.NotGenerated} {
		if len(byKind[k]) > 0 {
			out = append(out, finding{NeedsAttention, "generated files " + string(k) + ": " + names.List(byKind[k])})
		}
	}
	return out
}

func suffix(msg string) string {
	if msg == "" {
		return ""
	}
	return ": " + msg
}

// Summary is the first issue, or ok.
func (a Assessment) Summary() string {
	if len(a.Issues) == 0 {
		return string(Healthy)
	}
	return a.Issues[0]
}

// Ago says how long before now a time was, for people.
func Ago(now, t time.Time) string {
	d := now.Sub(t)
	if d < time.Minute {
		return "just now"
	}
	return Duration(d) + " ago"
}

// Duration rounds a span to the unit people read it in.
func Duration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "under a minute"
	case d < time.Hour:
		return plural(int(d/time.Minute), "minute")
	case d < 48*time.Hour:
		return plural(int(d/time.Hour), "hour")
	}
	return plural(int(d/(24*time.Hour)), "day")
}

func plural(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return fmt.Sprintf("%d %ss", n, unit)
}
