package domain

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"zenvosoft.com/scada-reporting-portal/internal/platform/audit"
	"zenvosoft.com/scada-reporting-portal/internal/platform/fault"
	"zenvosoft.com/scada-reporting-portal/internal/platform/store"
)

// Topics of the notes in a report. Handover notes also show in the next report.
var Topics = []string{"Production", "Disturbance", "Maintenance", "Quality", "Safety", "Handover"}

// Ensure creates the reports of every shift that has started. It can run again
// at any time. After a change of the shift pattern, a report that has already
// begun keeps its times and the next one starts where it ends.
func (s *Service) Ensure(now time.Time) error {
	return s.db.Update(func(tx *store.Tx) error {
		cfg := s.config(tx)
		floor := now.AddDate(0, 0, -int(cfg.KeepDays))
		for _, f := range s.forms.List(tx, func(f Form) bool { return f.Active }) {
			existing := s.reports.List(tx, func(r Report) bool { return r.FormID == f.ID })
			day := f.Since
			if day.Before(floor) {
				day = floor
			}
			for ; !day.After(now); day = day.AddDate(0, 0, 1) {
				for _, x := range cfg.shiftsOf(day) {
					if x.From.After(now) || !free(&x, existing) {
						continue
					}
					r := Report{FormID: f.ID, Day: x.Day, Shift: x.Name, From: x.From.UTC(), To: x.To.UTC(), Status: Draft, Revision: 1}
					if err := s.reports.Insert(tx, &r); err != nil {
						return err
					}
					existing = append(existing, r)
				}
			}
		}
		return nil
	})
}

// free moves the start of a shift behind the reports that already cover it. It
// returns false when nothing is left.
func free(x *Shift, existing []Report) bool {
	for _, r := range existing {
		if !r.From.Before(x.To) || !r.To.After(x.From) {
			continue
		}
		if r.From.After(x.From) || !r.To.Before(x.To) {
			return false
		}
		x.From = r.To
	}
	return true
}

// calculate works out all lines and the alarms of a report. A running shift is
// calculated up to now. A signed report uses the formulas it was signed with.
func (s *Service) calculate(tx *store.Tx, r Report) ([]Result, AlarmSummary, error) {
	lines := s.formLines(tx, r.FormID)
	if r.Status != Draft {
		lines = nil
		for _, x := range r.Results {
			l := Line{Section: x.Section, Code: x.Code, Label: x.Label, Formula: x.Formula, Unit: x.Unit, Decimals: x.Decimals}
			l.ID = x.LineID
			lines = append(lines, l)
		}
	}
	nodes, broken, bindErr := bindLines(lines, s.signalMap(tx, false))
	entries := map[int64]Entry{}
	for _, e := range s.entries.List(tx, func(e Entry) bool { return e.ReportID == r.ID }) {
		entries[e.LineID] = e
	}
	to := r.To
	if now := time.Now(); now.Before(to) {
		to = now
	}
	cache := map[int64][]stamped{}
	read := func(x Signal) []stamped {
		p, ok := cache[x.ID]
		if !ok {
			p = s.points(tx, x.ID, r.From, to)
			cache[x.ID] = p
		}
		return p
	}
	out, answers := make([]Result, 0, len(lines)), map[string]answer{}
	for _, l := range lines {
		e := entries[l.ID]
		x := Result{LineID: l.ID, Section: l.Section, Code: l.Code, Label: l.Label, Unit: l.Unit, Decimals: l.Decimals, Formula: l.Formula, Target: l.Target(), Remark: e.Remark, RemarkBy: e.By, Coverage: 100}
		a := answer{coverage: 100}
		switch n := nodes[l.ID]; {
		case l.Manual():
			if !e.HasValue {
				a.err = fmt.Errorf("not entered yet")
			}
		case n == nil:
			a.err = fmt.Errorf("the formula of line %s cannot be used: %v", broken.Label, bindErr)
			a.coverage = 0
		default:
			a = n.eval(read, r.From, to, answers)
			x.Coverage = round(a.coverage, 1)
			if a.err == nil {
				x.HasCalc, x.Calculated = true, a.v
			}
		}
		if e.HasValue {
			a.v, a.err = e.Value, nil
			x.Corrected = !l.Manual()
		}
		if a.err != nil {
			x.Problem = a.err.Error()
		} else {
			x.OK, x.Value = true, a.v
			shown := round(a.v, l.Decimals) // what people see decides
			x.Outside = l.HasLow && shown < l.Low || l.HasHigh && shown > l.High
		}
		if l.Code != "" {
			answers[l.Code] = a
		}
		out = append(out, x)
	}
	return out, s.alarmSummary(tx, r.From, to), nil
}

// flood is the length of the windows in which alarms are counted.
const flood = 10 * time.Minute

func (s *Service) alarmSummary(tx *store.Tx, from, to time.Time) AlarmSummary {
	var out AlarmSummary
	windows, byCode := map[int64]int64{}, map[string]*AlarmCount{}
	for _, a := range s.alarms.List(tx, func(a Alarm) bool { return a.From.Before(to) && (a.To.IsZero() || a.To.After(from)) }) {
		end := a.To
		if end.IsZero() || !end.Before(to) {
			end = to
			out.Standing++
		}
		start := a.From
		if start.Before(from) {
			start = from
		} else {
			out.Count++
			windows[int64(a.From.Sub(from)/flood)]++
		}
		c := byCode[a.Code]
		if c == nil {
			c = &AlarmCount{Code: a.Code, Text: a.Text}
			byCode[a.Code] = c
		}
		if !a.From.Before(from) {
			c.Count++
		}
		c.Time += end.Sub(start)
		out.Longest = max(out.Longest, end.Sub(start))
	}
	limit := s.config(tx).Flood
	for _, n := range windows {
		if n >= limit {
			out.Floods++
		}
	}
	if h := to.Sub(from).Hours(); h > 0 {
		out.PerHour = round(float64(out.Count)/h, 1)
	}
	out.Top = make([]AlarmCount, 0, len(byCode))
	for _, c := range byCode {
		out.Top = append(out.Top, *c)
	}
	sort.Slice(out.Top, func(a, b int) bool {
		x, y := out.Top[a], out.Top[b]
		return x.Count > y.Count || x.Count == y.Count && (x.Time > y.Time || x.Time == y.Time && x.Code < y.Code)
	})
	if len(out.Top) > 10 {
		out.Top = out.Top[:10]
	}
	return out
}

// open lists what has to be done before a report can be signed.
func open(results []Result, coverage float64) []string {
	var out []string
	for _, x := range results {
		switch {
		case x.Formula == "" && !x.OK:
			out = append(out, x.Label+": enter the value.")
		case x.Remark != "":
		case !x.OK:
			out = append(out, x.Label+": there is no value. Enter one or explain why in the remark.")
		case x.Outside:
			out = append(out, x.Label+": outside the target, "+x.Target+". Add a remark.")
		case x.Coverage < coverage:
			out = append(out, fmt.Sprintf("%s: only %.1f %% of the shift has usable readings. Add a remark.", x.Label, x.Coverage))
		}
	}
	return out
}

// ReportRow is a report with its form.
type ReportRow struct {
	Report
	Form Form
	Due  time.Time
}

// Running reports whether the shift has not ended yet.
func (r ReportRow) Running() bool { return time.Now().Before(r.To) }

// Overdue reports whether the signature is late.
func (r ReportRow) Overdue() bool { return r.Status == Draft && time.Now().After(r.Due) }

// Late reports whether it was signed after its time.
func (r ReportRow) Late() bool { return r.Status != Draft && r.SignedAt.After(r.Due) }

func (s *Service) row(tx *store.Tx, r Report) (ReportRow, error) {
	f, err := s.forms.Get(tx, r.FormID)
	return ReportRow{Report: r, Form: f, Due: r.To.Add(time.Duration(s.config(tx).SignHours) * time.Hour)}, err
}

// Reports returns the reports that match, the latest first. Zero values match all.
func (s *Service) Reports(form int64, status string, from, to time.Time) ([]ReportRow, error) {
	var out []ReportRow
	err := s.db.View(func(tx *store.Tx) error {
		for _, r := range s.reports.List(tx, func(r Report) bool {
			return (form == 0 || r.FormID == form) && (status == "" || r.Status == status || status == "changed" && len(r.Changed) > 0) &&
				(from.IsZero() || !r.Day.Before(from)) && (to.IsZero() || !r.Day.After(to))
		}) {
			x, err := s.row(tx, r)
			if err != nil {
				return err
			}
			out = append(out, x)
		}
		return nil
	})
	sort.SliceStable(out, func(a, b int) bool { return out[a].From.After(out[b].From) })
	return out, err
}

// ReportPage is everything about one report.
type ReportPage struct {
	ReportRow
	Site     string
	Results  []Result
	Alarms   AlarmSummary
	Notes    []Note
	Handover []Note // of the report before
	Before   int64
	After    int64
	Open     []string
	Versions []Version
	History  []audit.Entry
}

// ReportByID returns a report with its figures.
func (s *Service) ReportByID(id int64) (ReportPage, error) {
	var out ReportPage
	err := s.db.View(func(tx *store.Tx) error {
		r, err := s.reports.Get(tx, id)
		if err != nil {
			return err
		}
		if out.ReportRow, err = s.row(tx, r); err != nil {
			return err
		}
		cfg := s.config(tx)
		out.Site, out.Results, out.Alarms = cfg.Site, r.Results, r.Alarms
		if r.Status == Draft {
			if out.Results, out.Alarms, err = s.calculate(tx, r); err != nil {
				return err
			}
			out.Open = open(out.Results, cfg.MinCoverage)
		}
		out.Notes = s.reportNotes(tx, id, "")
		var before, after Report
		for _, x := range s.reports.List(tx, func(x Report) bool { return x.FormID == r.FormID }) {
			if x.From.Before(r.From) && x.From.After(before.From) {
				before = x
			}
			if x.From.After(r.From) && (after.ID == 0 || x.From.Before(after.From)) {
				after = x
			}
		}
		out.Before, out.After = before.ID, after.ID
		if before.ID != 0 {
			out.Handover = s.reportNotes(tx, before.ID, "Handover")
		}
		out.Versions = s.versions.List(tx, func(v Version) bool { return v.ReportID == id })
		out.History = s.audit.For(tx, "report", id)
		return nil
	})
	return out, err
}

func (s *Service) reportNotes(tx *store.Tx, report int64, topic string) []Note {
	out := s.notes.List(tx, func(n Note) bool { return n.ReportID == report && (topic == "" || n.Topic == topic) })
	sort.SliceStable(out, func(a, b int) bool { return out[a].At.Before(out[b].At) })
	return out
}

func (s *Service) draft(tx *store.Tx, id int64) (Report, error) {
	r, err := s.reports.Get(tx, id)
	if err == nil && r.Status != Draft {
		err = fault.Invalid("", "This report is signed. A supervisor can open it again.")
	}
	return r, err
}

// SaveEntries stores the values and remarks of a draft. version is the one the
// person has seen, so that two people cannot overwrite each other.
func (s *Service) SaveEntries(actor string, id, version int64, in []Entry) error {
	return s.db.Update(func(tx *store.Tx) error {
		r, err := s.draft(tx, id)
		if err != nil {
			return err
		}
		if r.Version != version {
			return fault.Invalid("", "Someone else has changed this report in the meantime. Load the page again and repeat your entries.")
		}
		lines := map[int64]Line{}
		for _, l := range s.formLines(tx, r.FormID) {
			lines[l.ID] = l
		}
		old := map[int64]Entry{}
		for _, e := range s.entries.List(tx, func(e Entry) bool { return e.ReportID == id }) {
			old[e.LineID] = e
		}
		var changed []string
		for _, e := range in {
			l, ok := lines[e.LineID]
			if !ok {
				return fault.Invalid("", "The form has changed in the meantime. Load the page again.")
			}
			o := old[l.ID]
			if o.HasValue == e.HasValue && o.Value == e.Value && o.Remark == e.Remark {
				continue
			}
			if e.HasValue && !l.Manual() && e.Remark == "" {
				return fault.Invalid("", "%s: explain in the remark why the calculated value is replaced.", l.Label)
			}
			text := l.Label
			if e.HasValue {
				text += fmt.Sprintf(" = %g", e.Value)
			}
			if e.Remark != "" {
				text += " (" + e.Remark + ")"
			}
			changed = append(changed, text)
			o.ReportID, o.LineID, o.HasValue, o.Value, o.Remark, o.By = id, l.ID, e.HasValue, e.Value, e.Remark, actor
			if o.ID == 0 {
				err = s.entries.Insert(tx, &o)
			} else {
				err = s.entries.Update(tx, &o)
			}
			if err != nil {
				return err
			}
		}
		if len(changed) == 0 {
			return nil
		}
		if err := s.reports.Update(tx, &r); err != nil { // a new version
			return err
		}
		return s.audit.Add(tx, actor, "entered", "report", id, strings.Join(changed, "; "))
	})
}

// AddNote writes down an event of the shift.
func (s *Service) AddNote(actor string, id int64, n Note) error {
	if !slices.Contains(Topics, n.Topic) {
		return fault.Invalid("topic", "Choose a topic.")
	}
	return s.db.Update(func(tx *store.Tx) error {
		r, err := s.draft(tx, id)
		if err != nil {
			return err
		}
		if n.At.Before(r.From.Truncate(time.Minute)) || n.At.After(r.To) || tooNew(n.At) {
			return fault.Invalid("at", "The time is not within this shift, or it is in the future.")
		}
		n.ReportID, n.By, n.At = id, actor, n.At.UTC()
		if err := s.notes.Insert(tx, &n); err != nil {
			return err
		}
		return s.audit.Add(tx, actor, "noted", "report", id, n.Topic+": "+n.Text)
	})
}

// DeleteNote removes a note from a draft. all allows removing the notes of others.
func (s *Service) DeleteNote(actor string, id int64, all bool) (int64, error) {
	var report int64
	err := s.db.Update(func(tx *store.Tx) error {
		n, err := s.notes.Get(tx, id)
		if err != nil {
			return err
		}
		report = n.ReportID
		if _, err := s.draft(tx, report); err != nil {
			return err
		}
		if n.By != actor && !all {
			return fault.Invalid("", "Only %s or a supervisor can remove this note.", n.By)
		}
		if err := s.notes.Delete(tx, id); err != nil {
			return err
		}
		return s.audit.Add(tx, actor, "removed note", "report", report, n.Topic+": "+n.Text)
	})
	return report, err
}

// Sign fixes the figures of a report.
func (s *Service) Sign(actor string, id int64) error {
	return s.db.Update(func(tx *store.Tx) error {
		r, err := s.draft(tx, id)
		if err != nil {
			return err
		}
		now := time.Now()
		if now.Before(r.To) {
			return fault.Invalid("", "The shift is still running until %s.", r.To.Local().Format("15:04"))
		}
		results, alarms, err := s.calculate(tx, r)
		if err != nil {
			return err
		}
		if len(results) == 0 {
			return fault.Invalid("", "The form of this report has no lines yet.")
		}
		if left := open(results, s.config(tx).MinCoverage); len(left) > 0 {
			return fault.Invalid("", "%s", strings.Join(left, " "))
		}
		r.Status, r.Results, r.Alarms, r.Changed = Signed, results, alarms, nil
		r.SignedBy, r.SignedAt = actor, now.UTC()
		if err := s.reports.Update(tx, &r); err != nil {
			return err
		}
		return s.audit.Add(tx, actor, "signed", "report", id, fmt.Sprintf("revision %d", r.Revision))
	})
}

// Approve accepts a signed report. Nobody approves their own signature.
func (s *Service) Approve(actor string, id int64) error {
	return s.db.Update(func(tx *store.Tx) error {
		r, err := s.reports.Get(tx, id)
		if err != nil {
			return err
		}
		switch {
		case r.Status != Signed:
			return fault.Invalid("", "Only a signed report can be approved.")
		case r.SignedBy == actor:
			return fault.Invalid("", "You signed this report, so somebody else has to approve it.")
		case len(r.Changed) > 0:
			return fault.Invalid("", "Later data would change this report. Open it again, so that it can be signed with the new figures.")
		}
		r.Status, r.ApprovedBy, r.ApprovedAt = Approved, actor, time.Now().UTC()
		if err := s.reports.Update(tx, &r); err != nil {
			return err
		}
		return s.audit.Add(tx, actor, "approved", "report", id, fmt.Sprintf("revision %d", r.Revision))
	})
}

// Reopen makes a signed report a draft again and keeps the signed version.
func (s *Service) Reopen(actor string, id int64, reason string) error {
	if reason == "" {
		return fault.Invalid("reason", "Enter a reason.")
	}
	return s.db.Update(func(tx *store.Tx) error {
		r, err := s.reports.Get(tx, id)
		if err != nil {
			return err
		}
		if r.Status == Draft {
			return fault.Invalid("", "This report is not signed.")
		}
		if r.From.Before(time.Now().AddDate(0, 0, -int(s.config(tx).KeepDays))) {
			return fault.Invalid("", "The readings of this shift have been deleted, so its figures cannot be calculated again.")
		}
		v := Version{ReportID: id, Revision: r.Revision, Results: r.Results, SignedBy: r.SignedBy, SignedAt: r.SignedAt, ApprovedBy: r.ApprovedBy, Reason: reason, By: actor}
		if err := s.versions.Insert(tx, &v); err != nil {
			return err
		}
		r.Status, r.Results, r.Alarms, r.Changed = Draft, nil, AlarmSummary{}, nil
		r.SignedBy, r.SignedAt, r.ApprovedBy, r.ApprovedAt = "", time.Time{}, "", time.Time{}
		r.Revision++
		if err := s.reports.Update(tx, &r); err != nil {
			return err
		}
		return s.audit.Add(tx, actor, "opened again", "report", id, reason)
	})
}

// VersionPage is an earlier signed version of a report.
type VersionPage struct {
	Version
	Report ReportRow
}

// VersionByID returns an earlier version.
func (s *Service) VersionByID(id int64) (VersionPage, error) {
	var out VersionPage
	err := s.db.View(func(tx *store.Tx) (err error) {
		if out.Version, err = s.versions.Get(tx, id); err != nil {
			return err
		}
		r, err := s.reports.Get(tx, out.ReportID)
		if err != nil {
			return err
		}
		out.Report, err = s.row(tx, r)
		return err
	})
	return out, err
}

// Column is one line of a form over a period.
type Column struct {
	Line
	Count                   int
	Sum, Average, Low, High float64
}

// PeriodRow is one report in the period table. Cells follow the columns.
type PeriodRow struct {
	ReportRow
	Cells []Result
}

// Period is a form over several days.
type Period struct {
	Form    Form
	Columns []Column
	Rows    []PeriodRow
	Signed  int
	OnTime  int // of the signed ones
	Ended   int
}

// Percent is the share of ended shifts whose report was signed in time.
func (p Period) Percent() float64 {
	if p.Ended == 0 {
		return 0
	}
	return float64(p.OnTime) / float64(p.Ended) * 100
}

// Period puts the signed figures of a form side by side. Drafts are listed, but
// their figures are not final and do not count.
func (s *Service) Period(form int64, from, to time.Time) (Period, error) {
	var out Period
	err := s.db.View(func(tx *store.Tx) (err error) {
		if out.Form, err = s.forms.Get(tx, form); err != nil {
			return err
		}
		for _, l := range s.formLines(tx, form) {
			out.Columns = append(out.Columns, Column{Line: l})
		}
		for _, r := range s.reports.List(tx, func(r Report) bool { return r.FormID == form && !r.Day.Before(from) && !r.Day.After(to) }) {
			x, err := s.row(tx, r)
			if err != nil {
				return err
			}
			if !x.Running() {
				out.Ended++
			}
			row := PeriodRow{ReportRow: x, Cells: make([]Result, len(out.Columns))}
			if r.Status != Draft {
				out.Signed++
				if !x.Late() {
					out.OnTime++
				}
				byLine := map[int64]Result{}
				for _, v := range r.Results {
					byLine[v.LineID] = v
				}
				for i := range out.Columns {
					c, v := &out.Columns[i], byLine[out.Columns[i].ID]
					row.Cells[i] = v
					if !v.OK {
						continue
					}
					if c.Count == 0 {
						c.Low, c.High = v.Value, v.Value
					}
					c.Count++
					c.Sum += v.Value
					c.Low, c.High = math.Min(c.Low, v.Value), math.Max(c.High, v.Value)
				}
			}
			out.Rows = append(out.Rows, row)
		}
		for i := range out.Columns {
			c := &out.Columns[i]
			if c.Count > 0 {
				c.Average = round(c.Sum/float64(c.Count), c.Decimals)
			}
			c.Sum, c.Low, c.High = round(c.Sum, c.Decimals), round(c.Low, c.Decimals), round(c.High, c.Decimals)
		}
		return nil
	})
	sort.SliceStable(out.Rows, func(a, b int) bool { return out.Rows[a].From.Before(out.Rows[b].From) })
	return out, err
}

// AlarmPage is the alarm log of a period with its summary.
type AlarmPage struct {
	Summary AlarmSummary
	Rows    []Alarm
}

// AlarmLog returns the alarms that were active in a period, the latest first.
// The summary always covers all alarms, the list only those that contain q.
func (s *Service) AlarmLog(from, to time.Time, q string) (AlarmPage, error) {
	var out AlarmPage
	if now := time.Now(); now.Before(to) && now.After(from) {
		to = now
	}
	err := s.db.View(func(tx *store.Tx) error {
		out.Summary = s.alarmSummary(tx, from, to)
		out.Rows = s.alarms.List(tx, func(a Alarm) bool {
			return a.From.Before(to) && (a.To.IsZero() || a.To.After(from)) && has(a.Code+" "+a.Text+" "+a.Priority, q)
		})
		return nil
	})
	sort.SliceStable(out.Rows, func(a, b int) bool { return out.Rows[a].From.After(out.Rows[b].From) })
	return out, err
}
