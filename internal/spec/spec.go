// Package spec parses and validates schedules.yaml. The scheduler and the
// in-container checker both use it, so they cannot disagree.
package spec

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/robfig/cron/v3"
	"go.yaml.in/yaml/v3"
)

const (
	MaxFileBytes   = 256 << 10
	MaxPromptBytes = 16 << 10
	// AtGrace lets an agent write "run in a moment" without racing the reload.
	AtGrace = time.Minute
)

// Dur is a duration that must carry a unit.
type Dur time.Duration

func (d Dur) D() time.Duration             { return time.Duration(d) }
func (d Dur) MarshalText() ([]byte, error) { return []byte(time.Duration(d).String()), nil }
func (d *Dur) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil || v <= 0 || string(b) == "0" {
		return errors.New("must be a positive duration with a unit, e.g. 30s, 5m, 1h")
	}
	*d = Dur(v)
	return nil
}

type Lane struct {
	Slots      int `yaml:"slots" json:"slots"`
	MaxTimeout Dur `yaml:"max_timeout" json:"max_timeout"`
}

// Limits are set by a human in agents.yaml, outside the agent's reach.
type Limits struct {
	MaxSchedules           int             `yaml:"max_schedules" json:"max_schedules"`
	MinInterval            Dur             `yaml:"min_interval" json:"min_interval"`
	MinEventGap            Dur             `yaml:"min_event_gap" json:"min_event_gap"`
	MaxRunsPerDay          int             `yaml:"max_runs_per_day" json:"max_runs_per_day"`
	MaxFailuresPerDay      int             `yaml:"max_failures_per_day" json:"max_failures_per_day"`
	MaxConsecutiveFailures int             `yaml:"max_consecutive_failures" json:"max_consecutive_failures"`
	DefaultTimeout         Dur             `yaml:"default_timeout" json:"default_timeout"`
	QueueTimeout           Dur             `yaml:"queue_timeout" json:"queue_timeout"`
	StallAfter             Dur             `yaml:"stall_after" json:"stall_after"`
	MaxOutputBytes         int64           `yaml:"max_output_bytes" json:"max_output_bytes"`
	Lanes                  map[string]Lane `yaml:"lanes" json:"lanes"`
	Timezone               string          `yaml:"-" json:"timezone"`
}

func DefaultLimits() Limits {
	return Limits{
		MaxSchedules: 30, MinInterval: Dur(5 * time.Minute), MinEventGap: Dur(10 * time.Second),
		MaxRunsPerDay: 48, MaxFailuresPerDay: 10, MaxConsecutiveFailures: 3,
		DefaultTimeout: Dur(10 * time.Minute), QueueTimeout: Dur(10 * time.Minute),
		StallAfter: Dur(15 * time.Minute), MaxOutputBytes: 10 << 20,
		Lanes: map[string]Lane{
			"default": {Slots: 1, MaxTimeout: Dur(30 * time.Minute)},
			"long":    {Slots: 1, MaxTimeout: Dur(12 * time.Hour)},
		},
		Timezone: "Asia/Taipei",
	}
}

type Guard struct {
	Command []string `json:"command"`
	Timeout Dur      `json:"timeout"`
}

type Schedule struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	Enabled       bool      `json:"enabled"`
	Cron          string    `json:"cron,omitempty"`
	Every         Dur       `json:"every,omitempty"`
	At            time.Time `json:"at,omitzero"`
	On            string    `json:"on,omitempty"`
	Debounce      Dur       `json:"debounce,omitempty"`
	Timezone      string    `json:"timezone,omitempty"`
	StartAt       time.Time `json:"start_at,omitzero"`
	StopAt        time.Time `json:"stop_at,omitzero"`
	Catchup       string    `json:"catchup"`
	CatchupWindow Dur       `json:"catchup_window"`
	Guard         *Guard    `json:"guard,omitempty"`
	Prompt        string    `json:"prompt"`
	Timeout       Dur       `json:"timeout,omitempty"` // zero: use the agent default
	Lane          string    `json:"lane"`
	Line          int       `json:"-"`

	cron cron.Schedule
}

type File struct {
	Schedules []*Schedule
}

func (f *File) Get(id string) *Schedule {
	if f != nil {
		for _, s := range f.Schedules {
			if s.ID == id {
				return s
			}
		}
	}
	return nil
}

type Issue struct {
	Code       string `json:"code"`
	ScheduleID string `json:"schedule_id,omitempty"`
	Line       int    `json:"line,omitempty"`
	Message    string `json:"message"`
}

func SHA(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// TimingKey changes only when the trigger changes, not when the prompt does.
func (s *Schedule) TimingKey() string {
	return fmt.Sprintf("%s|%s|%d|%s|%d", s.Cron, s.Timezone, s.Every, s.On, s.StartAt.Unix()) + "|" + s.At.UTC().Format(time.RFC3339)
}

func (s *Schedule) ContentHash() string { b, _ := json.Marshal(s); return SHA(b) }

func (s *Schedule) EffectiveTimeout(l Limits) time.Duration {
	if s.Timeout > 0 {
		return s.Timeout.D()
	}
	return min(l.DefaultTimeout.D(), l.Lanes[s.Lane].MaxTimeout.D())
}

// Next returns the first slot strictly after t, or zero if there is none.
func (s *Schedule) Next(t, anchor time.Time) time.Time {
	var n time.Time
	switch {
	case !s.At.IsZero():
		if s.At.After(t) {
			return s.At
		}
		return time.Time{}
	case s.Every > 0:
		base := anchor
		if !s.StartAt.IsZero() {
			base = s.StartAt.Add(-s.Every.D()) // start_at itself is a slot
		}
		k := int64(0)
		if t.After(base) {
			k = int64(t.Sub(base) / s.Every.D())
		}
		n = base.Add(time.Duration(k+1) * s.Every.D())
	case s.cron != nil:
		if !s.StartAt.IsZero() && t.Before(s.StartAt) {
			t = s.StartAt.Add(-time.Nanosecond)
		}
		n = s.cron.Next(t)
	}
	if n.IsZero() || (!s.StopAt.IsZero() && !n.Before(s.StopAt)) {
		return time.Time{}
	}
	return n
}

// LatestDue returns the newest slot in (after, now] and how many slots that span holds.
func (s *Schedule) LatestDue(after, now, anchor time.Time) (time.Time, int) {
	first := s.Next(after, anchor)
	if first.IsZero() || first.After(now) {
		return time.Time{}, 0
	}
	if s.Every > 0 {
		end := now
		if !s.StopAt.IsZero() && !end.Before(s.StopAt) {
			end = s.StopAt.Add(-time.Nanosecond)
		}
		k := int64(end.Sub(first) / s.Every.D())
		return first.Add(time.Duration(k) * s.Every.D()), int(k) + 1
	}
	last, n := first, 1
	for {
		x := s.Next(last, anchor)
		if x.IsZero() || x.After(now) {
			return last, n
		}
		last, n = x, n+1
	}
}

var idRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{2,63}$`)
var cronRe = regexp.MustCompile(`^[0-9A-Za-z*/, -]+$`)
var lineRe = regexp.MustCompile(`line (\d+)`)

type parser struct {
	issues []Issue
	id     string
	tz     string
}

func (p *parser) add(code string, n *yaml.Node, format string, a ...any) {
	line := 0
	if n != nil {
		line = n.Line
	}
	p.issues = append(p.issues, Issue{code, p.id, line, fmt.Sprintf(format, a...)})
}

// Parse validates the whole file. prev is the active version: an `at` that was
// already accepted may stay in the file after it has passed.
func Parse(data []byte, lim Limits, prev *File, now time.Time) (*File, []Issue) {
	f, issues := parse(data, lim, prev, now)
	if len(issues) > 0 {
		return f, issues
	}
	for i, s := range f.Schedules {
		issues = append(issues, CheckPolicy(s, i, lim, now)...)
	}
	return f, issues
}

// ParseStored reads a version that was valid when applied. Limits are checked
// separately so that tightening them blocks single schedules, not the file.
func ParseStored(data []byte, lim Limits) (*File, []Issue) {
	return parse(data, lim, nil, time.Time{})
}

func parse(data []byte, lim Limits, prev *File, now time.Time) (f *File, issues []Issue) {
	defer func() { // one agent's file must never take the scheduler down
		if recover() != nil {
			f, issues = nil, []Issue{{Code: "YAML_INVALID", Message: "the file could not be parsed"}}
		}
	}()
	p := &parser{tz: lim.Timezone}
	if len(data) > MaxFileBytes {
		p.add("FILE_TOO_LARGE", nil, "file exceeds %d bytes", MaxFileBytes)
		return nil, p.issues
	}
	if !utf8.Valid(data) {
		p.add("YAML_INVALID", nil, "file is not valid UTF-8")
		return nil, p.issues
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc, extra yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			p.add("FILE_EMPTY", nil, "file is empty; write `schedules: []` to clear all schedules")
			return nil, p.issues
		}
		line := 0
		if m := lineRe.FindStringSubmatch(err.Error()); m != nil {
			line, _ = strconv.Atoi(m[1])
		}
		p.issues = append(p.issues, Issue{Code: "YAML_INVALID", Line: line, Message: "YAML syntax error"})
		return nil, p.issues
	}
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		p.add("YAML_INVALID", nil, "only one YAML document is allowed")
		return nil, p.issues
	}
	if !p.plain(&doc) {
		return nil, p.issues
	}
	root := p.fields(doc.Content[0], "file", "version", "schedules")
	if root == nil {
		return nil, p.issues
	}
	if v := root["version"]; v == nil || v.Value != "2" {
		p.add("FIELD_INVALID", v, "version must be 2")
	}
	list := root["schedules"]
	if list == nil || list.Kind != yaml.SequenceNode {
		p.add("FIELD_INVALID", list, "schedules must be a list")
		return nil, p.issues
	}
	f = &File{}
	seen := map[string]bool{}
	for _, n := range list.Content {
		p.id = ""
		s := p.schedule(n, lim, prev, now)
		if s == nil {
			continue
		}
		if s.ID != "" && seen[s.ID] {
			p.add("ID_DUPLICATE", n, "id is used more than once")
		}
		seen[s.ID] = true
		f.Schedules = append(f.Schedules, s)
	}
	return f, p.issues
}

// plain rejects anchors, aliases and custom tags anywhere in the document.
func (p *parser) plain(n *yaml.Node) bool {
	if n.Kind == yaml.AliasNode || n.Anchor != "" {
		p.add("YAML_FORBIDDEN", n, "anchors and aliases are not allowed")
		return false
	}
	if n.Style&yaml.TaggedStyle != 0 {
		p.add("YAML_FORBIDDEN", n, "explicit tags are not allowed")
		return false
	}
	for _, c := range n.Content {
		if !p.plain(c) {
			return false
		}
	}
	return true
}

func (p *parser) fields(n *yaml.Node, what string, allowed ...string) map[string]*yaml.Node {
	if n.Kind != yaml.MappingNode {
		p.add("FIELD_INVALID", n, "%s must be a mapping", what)
		return nil
	}
	m := map[string]*yaml.Node{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		ok := false
		for _, a := range allowed {
			ok = ok || a == k.Value
		}
		if !ok {
			p.add("FIELD_UNKNOWN", k, "unknown field %q in %s", k.Value, what)
		} else if m[k.Value] != nil {
			p.add("FIELD_DUPLICATE", k, "field %q appears twice", k.Value)
		} else {
			m[k.Value] = v
		}
	}
	return m
}

func (p *parser) str(m map[string]*yaml.Node, k string, required bool) string {
	n := m[k]
	if n == nil || n.Kind != yaml.ScalarNode || n.Tag == "!!null" || n.Value == "" {
		if n != nil || required {
			p.add("FIELD_INVALID", n, "%s must be non-empty text", k)
		}
		return ""
	}
	return n.Value
}

const maxDur = 10 * 365 * 24 * time.Hour

func (p *parser) dur(m map[string]*yaml.Node, k string) Dur {
	var d Dur
	if s := p.str(m, k, false); s != "" {
		if err := d.UnmarshalText([]byte(s)); err != nil {
			p.add("DURATION_INVALID", m[k], "%s %v", k, err)
		} else if d.D() > maxDur { // larger values overflow when slots are computed
			p.add("DURATION_INVALID", m[k], "%s is limited to %s", k, maxDur)
			return 0
		}
	}
	return d
}

func (p *parser) time(m map[string]*yaml.Node, k string) time.Time {
	s := p.str(m, k, false)
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		p.add("TIME_INVALID", m[k], "%s must be RFC 3339 with an offset, e.g. 2026-12-30T10:00:00+08:00", k)
	} else if y := t.UTC().Year(); y < 1970 || y >= 2200 {
		p.add("TIME_INVALID", m[k], "%s must be between the years 1970 and 2200", k)
		return time.Time{}
	}
	return t.Truncate(time.Second) // slots, and the run IDs made from them, count in seconds
}

func (p *parser) schedule(n *yaml.Node, lim Limits, prev *File, now time.Time) *Schedule {
	m := p.fields(n, "schedule", "id", "name", "enabled", "schedule", "guard", "prompt", "timeout", "lane")
	if m == nil {
		return nil
	}
	s := &Schedule{Enabled: true, Catchup: "off", CatchupWindow: Dur(time.Hour), Lane: "default", Timezone: p.tz, Line: n.Line}
	s.ID = p.str(m, "id", true)
	if s.ID != "" && !idRe.MatchString(s.ID) {
		p.add("ID_INVALID", m["id"], "id must match %s", idRe)
		s.ID = ""
	}
	p.id = s.ID
	s.Name = p.str(m, "name", true)
	if utf8.RuneCountInString(s.Name) > 60 {
		p.add("FIELD_INVALID", m["name"], "name is limited to 60 characters")
	}
	if e := m["enabled"]; e != nil {
		if e.Tag != "!!bool" {
			p.add("FIELD_INVALID", e, "enabled must be true or false")
		}
		s.Enabled = e.Value == "true" || e.Value == "True" || e.Value == "TRUE"
	}
	s.Prompt = p.str(m, "prompt", true)
	if len(s.Prompt) > MaxPromptBytes {
		p.add("PROMPT_TOO_LARGE", m["prompt"], "prompt exceeds %d bytes", MaxPromptBytes)
	}
	s.Timeout = p.dur(m, "timeout")
	if l := p.str(m, "lane", false); l != "" {
		s.Lane = l
	}
	if g := m["guard"]; g != nil {
		if gm := p.fields(g, "guard", "command", "timeout"); gm != nil {
			s.Guard = &Guard{Timeout: Dur(15 * time.Second)}
			if d := p.dur(gm, "timeout"); d > 0 {
				s.Guard.Timeout = d
			}
			if s.Guard.Timeout.D() > 5*time.Minute {
				p.add("TIMEOUT_TOO_LONG", gm["timeout"], "guard timeout is limited to 5m")
			}
			c := gm["command"]
			if c == nil || c.Kind != yaml.SequenceNode || len(c.Content) == 0 {
				p.add("FIELD_INVALID", c, "guard.command must be a list, e.g. [\"/schedule/guard.sh\"]")
			} else {
				for _, a := range c.Content {
					if a.Kind != yaml.ScalarNode {
						p.add("FIELD_INVALID", a, "guard.command items must be text")
					}
					s.Guard.Command = append(s.Guard.Command, a.Value)
				}
			}
		}
	}
	if m["schedule"] == nil {
		p.add("FIELD_INVALID", n, "schedule is required")
		return s
	}
	p.trigger(m["schedule"], s, prev, now)
	return s
}

func (p *parser) trigger(n *yaml.Node, s *Schedule, prev *File, now time.Time) {
	t := p.fields(n, "schedule", "cron", "every", "at", "on", "debounce", "timezone", "start_at", "stop_at", "catchup", "catchup_window")
	if t == nil {
		return
	}
	kinds := 0
	for _, k := range []string{"cron", "every", "at", "on"} {
		if t[k] != nil {
			kinds++
		}
	}
	if kinds != 1 {
		p.add("TRIGGER_INVALID", n, "set exactly one of cron, every, at, on")
		return
	}
	before := len(p.issues)
	if z := p.str(t, "timezone", false); z != "" {
		s.Timezone = z
	}
	loc, err := time.LoadLocation(s.Timezone)
	if err != nil || s.Timezone == "Local" {
		p.add("TIMEZONE_INVALID", t["timezone"], "timezone must be an IANA name such as Asia/Taipei")
		return
	}
	s.StartAt, s.StopAt = p.time(t, "start_at"), p.time(t, "stop_at")
	if !s.StartAt.IsZero() && !s.StopAt.IsZero() && !s.StopAt.After(s.StartAt) {
		p.add("TIME_INVALID", t["stop_at"], "stop_at must be after start_at")
	}
	if c := p.str(t, "catchup", false); c != "" {
		if c != "off" && c != "latest" {
			p.add("FIELD_INVALID", t["catchup"], "catchup must be off or latest")
		}
		s.Catchup = c
	}
	if d := p.dur(t, "catchup_window"); d > 0 {
		s.CatchupWindow = d
	}
	s.Every, s.At, s.On, s.Debounce = p.dur(t, "every"), p.time(t, "at"), p.str(t, "on", false), p.dur(t, "debounce")
	if s.Debounce > 0 && t["on"] == nil {
		p.add("FIELD_INVALID", t["debounce"], "debounce only applies to on")
	}
	if (t["at"] != nil || t["on"] != nil) && (t["start_at"] != nil || t["stop_at"] != nil) {
		p.add("FIELD_INVALID", n, "start_at and stop_at only apply to cron and every")
	}
	if t["on"] != nil && s.On != "" && !idRe.MatchString(s.On) {
		p.add("FIELD_INVALID", t["on"], "event name must match %s", idRe)
	}
	if t["cron"] != nil {
		s.Cron = p.str(t, "cron", true)
		var sch cron.Schedule
		err := errors.New("bad characters")
		if cronRe.MatchString(s.Cron) { // the library panics on some TZ= prefixes
			sch, err = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow).Parse(s.Cron)
		}
		if err != nil {
			p.add("CRON_INVALID", t["cron"], "cron must have five valid fields: minute hour day month weekday")
			return
		}
		if ss, ok := sch.(*cron.SpecSchedule); ok {
			ss.Location = loc
		}
		s.cron = sch
	}
	if len(p.issues) > before || now.IsZero() {
		return
	}
	if !s.At.IsZero() {
		if old := prev.Get(s.ID); s.At.Before(now.Add(-AtGrace)) && (old == nil || !old.At.Equal(s.At)) {
			p.add("AT_IN_PAST", t["at"], "at is already in the past")
		}
	} else if s.On == "" && s.Next(now, now).IsZero() {
		if old := prev.Get(s.ID); old == nil || old.TimingKey() != s.TimingKey() || !old.StopAt.Equal(s.StopAt) {
			p.add("NEVER_FIRES", n, "this schedule has no future run time")
		}
	}
}

// CheckPolicy applies the human-set limits to one schedule.
func CheckPolicy(s *Schedule, index int, lim Limits, now time.Time) []Issue {
	var out []Issue
	add := func(code, format string, a ...any) {
		out = append(out, Issue{code, s.ID, s.Line, fmt.Sprintf(format, a...)})
	}
	if index >= lim.MaxSchedules {
		add("TOO_MANY_SCHEDULES", "only %d schedules are allowed", lim.MaxSchedules)
	}
	lane, ok := lim.Lanes[s.Lane]
	if !ok {
		add("LANE_UNKNOWN", "lane is not defined for this agent")
	} else if s.Timeout > lane.MaxTimeout {
		add("TIMEOUT_TOO_LONG", "timeout exceeds the lane limit of %s", lane.MaxTimeout.D())
	}
	minGap := lim.MinInterval.D()
	if s.Every > 0 && s.Every.D() < minGap {
		add("INTERVAL_TOO_SHORT", "every is below the limit of %s", minGap)
	}
	if s.cron != nil {
		loc, _ := time.LoadLocation(s.Timezone)
		t := s.cron.Next(now.In(loc))
		for i := 0; i < 200 && !t.IsZero(); i++ {
			n := s.cron.Next(t)
			_, before := t.Zone()
			_, after := n.Zone()
			// A clock change shortens one gap of a schedule that is otherwise fine.
			if !n.IsZero() && n.Sub(t) < minGap && before == after {
				add("INTERVAL_TOO_SHORT", "cron runs more often than the limit of %s", minGap)
				break
			}
			t = n
		}
	}
	return out
}

type Diff struct {
	Added   []string `json:"added"`
	Changed []string `json:"changed"`
	Removed []string `json:"removed"`
}

func Compare(old, new *File) Diff {
	d := Diff{Added: []string{}, Changed: []string{}, Removed: []string{}}
	for _, s := range new.Schedules {
		if o := old.Get(s.ID); o == nil {
			d.Added = append(d.Added, s.ID)
		} else if o.ContentHash() != s.ContentHash() {
			d.Changed = append(d.Changed, s.ID)
		}
	}
	if old != nil {
		for _, s := range old.Schedules {
			if new.Get(s.ID) == nil {
				d.Removed = append(d.Removed, s.ID)
			}
		}
	}
	return d
}
