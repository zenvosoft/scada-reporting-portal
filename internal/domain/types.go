// Package domain turns exported control room data into shift reports: it stores
// readings and alarms, works out the figures of each shift and follows a report
// from the first draft to the approval. It knows nothing about HTTP.
package domain

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"sync"
	"time"

	"zenvosoft.com/scada-reporting-portal/internal/platform/audit"
	"zenvosoft.com/scada-reporting-portal/internal/platform/fault"
	"zenvosoft.com/scada-reporting-portal/internal/platform/store"
)

// Kinds of signals. They decide which calculations make sense.
const (
	Analog = "analog" // a measured value: average, lowest, highest
	Rate   = "rate"   // a value per time, such as m³/h: also a total
	Meter  = "meter"  // a totalizer that only goes up: total
	State  = "state"  // off = 0, on = anything else: hours and starts
)

// Report states.
const (
	Draft    = "draft"
	Signed   = "signed"
	Approved = "approved"
)

// Settings apply to the whole site. There is one record.
type Settings struct {
	store.Meta
	Site        string  `json:"site"`
	Shifts      string  `json:"shifts"`       // one per line: 06:00 Early
	SignHours   int64   `json:"sign_hours"`   // after the end of the shift
	MinCoverage float64 `json:"min_coverage"` // percent; less must be explained
	KeepDays    int64   `json:"keep_days"`    // readings and alarms
	Flood       int64   `json:"flood"`        // alarms in 10 minutes that count as a flood
}

func defaultSettings() Settings {
	return Settings{Site: "Our plant", Shifts: "06:00 Early\n14:00 Late\n22:00 Night", SignHours: 4, MinCoverage: 90, KeepDays: 100, Flood: 10}
}

// Signal is one tag of the control system.
type Signal struct {
	store.Meta
	Name        string  `json:"name"` // exactly as in the export
	Description string  `json:"description"`
	Kind        string  `json:"kind"`
	Unit        string  `json:"unit"`
	Per         int64   `json:"per"`      // rate: seconds of its time unit, 3600 for m³/h
	Rollover    float64 `json:"rollover"` // meter: highest reading before 0
	MaxGap      int64   `json:"max_gap"`  // minutes a reading stays valid
	Active      bool    `json:"active"`
}

// KindText is the kind in words.
func (s Signal) KindText() string {
	return map[string]string{Analog: "Measured value", Rate: "Rate", Meter: "Meter", State: "On or off"}[s.Kind]
}

// Point is one reading inside a block.
type Point struct {
	Ms  int64   `json:"m"` // after the start of the hour
	V   float64 `json:"v"`
	Bad bool    `json:"b,omitempty"`
}

// Block holds the readings of one signal in one hour (UTC). One record for each
// reading would need several times the memory.
type Block struct {
	store.Meta
	SignalID int64   `json:"signal_id"`
	Hour     int64   `json:"hour"` // hours since 1970
	Points   []Point `json:"points"`
}

// Alarm is one occurrence of an alarm.
type Alarm struct {
	store.Meta
	Code     string    `json:"code"`
	Text     string    `json:"text"`
	Priority string    `json:"priority"`
	From     time.Time `json:"from"`
	To       time.Time `json:"to"` // zero while it stands
	Ack      time.Time `json:"ack"`
}

// Source describes how one export of the control system looks.
type Source struct {
	store.Meta
	Code    string `json:"code"`
	Name    string `json:"name"`
	Content string `json:"content"` // readings or alarms
	Layout  string `json:"layout"`  // readings: list or table
	Comma   string `json:"comma"`   // comma, semicolon or tab
	Format  string `json:"format"`  // of the time, a Go layout
	Decimal string `json:"decimal"` // point or comma
	UTC     bool   `json:"utc"`
	Active  bool   `json:"active"`
}

// Contents and layouts of a source.
const (
	Readings = "readings"
	Alarms   = "alarms"
	List     = "list"  // time, signal, value, quality
	Table    = "table" // time, then one column for each signal
)

// Import is the record of one file or request.
type Import struct {
	store.Meta
	Source   string    `json:"source"`
	File     string    `json:"file"`
	Rows     int       `json:"rows"`
	Stored   int       `json:"stored"`
	Same     int       `json:"same"`    // already known
	Unknown  []string  `json:"unknown"` // signals that are not set up
	Skipped  int       `json:"skipped"` // values of unknown signals
	Errors   []string  `json:"errors"`  // the first ones
	Failed   int       `json:"failed"`  // rows that could not be read
	From     time.Time `json:"from"`
	To       time.Time `json:"to"`
	Affected []int64   `json:"affected"` // signed reports whose figures changed
	By       string    `json:"by"`
}

// Form is the layout of a report.
type Form struct {
	store.Meta
	Code   string    `json:"code"`
	Name   string    `json:"name"`
	Since  time.Time `json:"since"` // first day with reports
	Active bool      `json:"active"`
}

// Line is one figure of a report form.
type Line struct {
	store.Meta
	FormID   int64   `json:"form_id"`
	Position int64   `json:"position"`
	Section  string  `json:"section"`
	Code     string  `json:"code"` // for use in later lines: [CODE]
	Label    string  `json:"label"`
	Formula  string  `json:"formula"` // empty = entered by hand
	Unit     string  `json:"unit"`
	Decimals int64   `json:"decimals"`
	HasLow   bool    `json:"has_low"`
	Low      float64 `json:"low"`
	HasHigh  bool    `json:"has_high"`
	High     float64 `json:"high"`
}

// Manual reports whether the figure is entered by hand.
func (l Line) Manual() bool { return l.Formula == "" }

// Target prints the target range.
func (l Line) Target() string {
	switch {
	case l.HasLow && l.HasHigh:
		return fmt.Sprintf("%g to %g", l.Low, l.High)
	case l.HasLow:
		return fmt.Sprintf("at least %g", l.Low)
	case l.HasHigh:
		return fmt.Sprintf("at most %g", l.High)
	}
	return ""
}

// Result is a figure of a report together with everything needed to read it
// later, even if the form has changed since.
type Result struct {
	LineID     int64   `json:"line_id"`
	Section    string  `json:"section"`
	Code       string  `json:"code"`
	Label      string  `json:"label"`
	Unit       string  `json:"unit"`
	Decimals   int64   `json:"decimals"`
	Formula    string  `json:"formula"`
	Target     string  `json:"target"`
	OK         bool    `json:"ok"` // there is a value
	Value      float64 `json:"value"`
	Problem    string  `json:"problem"` // why there is no value
	Coverage   float64 `json:"coverage"`
	Outside    bool    `json:"outside"`   // of the target
	Corrected  bool    `json:"corrected"` // replaced by hand
	Calculated float64 `json:"calculated"`
	HasCalc    bool    `json:"has_calc"`
	Remark     string  `json:"remark"`
	RemarkBy   string  `json:"remark_by"`
}

// Text prints the value with its decimals.
func (r Result) Text() string {
	if !r.OK {
		return ""
	}
	return fmt.Sprintf("%.*f", int(r.Decimals), r.Value)
}

// CalcText prints the calculated value of a corrected line.
func (r Result) CalcText() string { return fmt.Sprintf("%.*f", int(r.Decimals), r.Calculated) }

// AlarmSummary is the alarm part of a report.
type AlarmSummary struct {
	Count    int           `json:"count"`
	Standing int           `json:"standing"` // at the end of the period
	Floods   int           `json:"floods"`   // 10 minute windows at or above the setting
	PerHour  float64       `json:"per_hour"`
	Top      []AlarmCount  `json:"top"`
	Longest  time.Duration `json:"longest"`
}

// AlarmCount is how often one alarm came.
type AlarmCount struct {
	Code  string        `json:"code"`
	Text  string        `json:"text"`
	Count int           `json:"count"`
	Time  time.Duration `json:"time"` // active within the period
}

// Report is one report form for one shift.
type Report struct {
	store.Meta
	FormID     int64        `json:"form_id"`
	Day        time.Time    `json:"day"` // production day: the date of its first shift
	Shift      string       `json:"shift"`
	From       time.Time    `json:"from"`
	To         time.Time    `json:"to"`
	Status     string       `json:"status"`
	Revision   int64        `json:"revision"`
	Results    []Result     `json:"results"` // fixed when signed
	Alarms     AlarmSummary `json:"alarms"`
	SignedBy   string       `json:"signed_by"`
	SignedAt   time.Time    `json:"signed_at"`
	ApprovedBy string       `json:"approved_by"`
	ApprovedAt time.Time    `json:"approved_at"`
	Changed    []string     `json:"changed"` // lines that late data would change
}

// StatusText is the status in words.
func (r Report) StatusText() string {
	return map[string]string{Draft: "To sign", Signed: "To approve", Approved: "Approved"}[r.Status]
}

// StatusKind is the badge colour.
func (r Report) StatusKind() string {
	return map[string]string{Draft: "warn", Signed: "info", Approved: "good"}[r.Status]
}

// Entry is what people add to one line of a report.
type Entry struct {
	store.Meta
	ReportID int64   `json:"report_id"`
	LineID   int64   `json:"line_id"`
	HasValue bool    `json:"has_value"` // entered or corrected
	Value    float64 `json:"value"`
	Remark   string  `json:"remark"`
	By       string  `json:"by"`
}

// Note is an event of the shift.
type Note struct {
	store.Meta
	ReportID int64     `json:"report_id"`
	At       time.Time `json:"at"`
	Topic    string    `json:"topic"`
	Text     string    `json:"text"`
	By       string    `json:"by"`
}

// Version keeps a signed report that was opened again.
type Version struct {
	store.Meta
	ReportID   int64     `json:"report_id"`
	Revision   int64     `json:"revision"`
	Results    []Result  `json:"results"`
	SignedBy   string    `json:"signed_by"`
	SignedAt   time.Time `json:"signed_at"`
	ApprovedBy string    `json:"approved_by"`
	Reason     string    `json:"reason"`
	By         string    `json:"by"`
}

type hourKey struct{ signal, hour int64 }

// Service holds the tables and applies the rules.
type Service struct {
	db     *store.DB
	audit  *audit.Log
	folder string // below which sources leave their files

	mu    sync.RWMutex // guards index; never call the database while holding it
	index map[hourKey]int64
	scan  sync.Mutex // one folder scan at a time

	settings *store.Table[Settings, *Settings]
	signals  *store.Table[Signal, *Signal]
	blocks   *store.Table[Block, *Block]
	alarms   *store.Table[Alarm, *Alarm]
	sources  *store.Table[Source, *Source]
	imports  *store.Table[Import, *Import]
	forms    *store.Table[Form, *Form]
	lines    *store.Table[Line, *Line]
	reports  *store.Table[Report, *Report]
	entries  *store.Table[Entry, *Entry]
	notes    *store.Table[Note, *Note]
	versions *store.Table[Version, *Version]
}

// New registers the tables. Call it before the application runs. folder is
// where the control system drops its files, with one folder for each source.
func New(db *store.DB, log *audit.Log, folder string) *Service {
	return &Service{
		db: db, audit: log, folder: folder, index: map[hourKey]int64{},
		settings: store.NewTable[Settings](db, "settings"),
		signals:  store.NewTable[Signal](db, "signals"),
		blocks:   store.NewTable[Block](db, "blocks"),
		alarms:   store.NewTable[Alarm](db, "alarms"),
		sources:  store.NewTable[Source](db, "sources"),
		imports:  store.NewTable[Import](db, "imports"),
		forms:    store.NewTable[Form](db, "forms"),
		lines:    store.NewTable[Line](db, "lines"),
		reports:  store.NewTable[Report](db, "reports"),
		entries:  store.NewTable[Entry](db, "entries"),
		notes:    store.NewTable[Note](db, "notes"),
		versions: store.NewTable[Version](db, "versions"),
	}
}

func (s *Service) config(tx *store.Tx) Settings {
	if c, ok := s.settings.First(tx, nil); ok {
		return c
	}
	return defaultSettings()
}

// Config returns the settings.
func (s *Service) Config() (Settings, error) {
	var c Settings
	err := s.db.View(func(tx *store.Tx) error { c = s.config(tx); return nil })
	return c, err
}

// SaveConfig changes the settings. Existing reports keep their times.
func (s *Service) SaveConfig(actor string, in Settings) error {
	if _, err := parseShifts(in.Shifts); err != nil {
		return err
	}
	return s.db.Update(func(tx *store.Tx) error {
		old, found := s.settings.First(tx, nil)
		in.Meta = old.Meta
		var err error
		if found {
			err = s.settings.Update(tx, &in)
		} else {
			err = s.settings.Insert(tx, &in)
		}
		if err != nil {
			return err
		}
		return s.audit.Add(tx, actor, "changed", "settings", in.ID, "shifts "+strings.ReplaceAll(in.Shifts, "\n", ", "))
	})
}

// Shift is one shift of one day.
type Shift struct {
	Day      time.Time
	Name     string
	From, To time.Time
}

type shiftStart struct {
	hour, minute int
	name         string
}

var shiftPattern = regexp.MustCompile(`^([01]?\d|2[0-3]):([0-5]\d)\s+(.{1,40})$`)

// parseShifts reads the shift pattern. Lines are in the order of time, and the
// first one begins the production day.
func parseShifts(text string) ([]shiftStart, error) {
	var out []shiftStart
	names := map[string]bool{}
	for _, l := range strings.FieldsFunc(text, func(r rune) bool { return r == '\n' || r == '\r' || r == ',' }) {
		if l = strings.TrimSpace(l); l == "" {
			continue
		}
		m := shiftPattern.FindStringSubmatch(l)
		if m == nil {
			return nil, fault.Invalid("shifts", "%q: write the start and the name, such as 06:00 Early.", l)
		}
		var x shiftStart
		_, _ = fmt.Sscan(m[1], &x.hour) // the pattern allows digits only
		_, _ = fmt.Sscan(m[2], &x.minute)
		x.name = strings.TrimSpace(m[3])
		if n := len(out); n > 0 && x.hour*60+x.minute <= out[n-1].hour*60+out[n-1].minute {
			return nil, fault.Invalid("shifts", "%s does not start after the shift before it. The last shift may pass midnight, the starts may not.", x.name)
		}
		if names[x.name] {
			return nil, fault.Invalid("shifts", "The name %s is used twice.", x.name)
		}
		names[x.name] = true
		out = append(out, x)
	}
	if len(out) == 0 || len(out) > 12 {
		return nil, fault.Invalid("shifts", "Enter 1 to 12 shifts.")
	}
	return out, nil
}

// shiftsOf returns the shifts of a production day. Each lasts until the next one
// begins, and the last until the first of the next day. Clock changes are
// respected, so a night shift can have 7 or 9 hours.
func (c Settings) shiftsOf(day time.Time) []Shift {
	starts, err := parseShifts(c.Shifts)
	if err != nil {
		return nil // SaveConfig refuses such a pattern
	}
	y, m, d := day.Local().Date()
	out := make([]Shift, len(starts))
	for i, x := range starts {
		out[i] = Shift{Day: time.Date(y, m, d, 0, 0, 0, 0, time.Local), Name: x.name, From: time.Date(y, m, d, x.hour, x.minute, 0, 0, time.Local)}
		if i > 0 {
			out[i-1].To = out[i].From
		}
	}
	out[len(out)-1].To = time.Date(y, m, d+1, starts[0].hour, starts[0].minute, 0, 0, time.Local)
	return out
}

// Now returns the running shift.
func (c Settings) Now(t time.Time) Shift {
	for _, back := range []int{-1, 0} {
		for _, x := range c.shiftsOf(t.AddDate(0, 0, back)) {
			if !t.Before(x.From) && t.Before(x.To) {
				return x
			}
		}
	}
	return Shift{}
}

// Today is local midnight at the start of the current day.
func Today() time.Time {
	y, m, d := time.Now().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.Local)
}

func round(v float64, decimals int64) float64 {
	f := math.Pow(10, float64(decimals))
	if r := math.Round(v*f) / f; !math.IsNaN(r) && !math.IsInf(r, 0) {
		return r
	}
	return v
}

func has(text, q string) bool {
	return q == "" || strings.Contains(strings.ToLower(text), strings.ToLower(q))
}
