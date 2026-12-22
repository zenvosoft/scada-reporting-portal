package domain

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"zenvosoft.com/scada-reporting-portal/internal/platform/fault"
	"zenvosoft.com/scada-reporting-portal/internal/platform/store"
)

var (
	codePattern = regexp.MustCompile(`^[A-Z0-9][A-Z0-9_-]{0,29}$`) // also the name of a folder
	linePattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,19}$`)
	kinds       = []string{Analog, Rate, Meter, State}
)

func cleanCode(code string) (string, error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	if !codePattern.MatchString(code) {
		return "", fault.Invalid("code", "%q: use letters, digits, hyphens and underscores only.", code)
	}
	return code, nil
}

// Start prepares the index, creates due reports and begins the background work.
func (s *Service) Start(ctx context.Context) error {
	if err := s.buildIndex(); err != nil {
		return err
	}
	if err := s.Ensure(time.Now()); err != nil {
		return err
	}
	go func() {
		tick := time.NewTicker(30 * time.Second)
		defer tick.Stop()
		var pruned time.Time
		for {
			if time.Since(pruned) > 6*time.Hour {
				if err := s.prune(time.Now()); err != nil {
					log.Printf("deleting old readings: %v", err)
				}
				pruned = time.Now()
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			if err := s.Ensure(time.Now()); err != nil {
				log.Printf("creating reports: %v", err)
			}
			sources, err := s.Sources()
			if err != nil {
				log.Printf("reading sources: %v", err)
			}
			for _, x := range sources {
				if !x.Active || ctx.Err() != nil {
					continue
				}
				if _, err := s.ScanFolder(x.Code); err != nil {
					log.Printf("import folder %s: %v", x.Code, err)
				}
			}
		}
	}()
	return nil
}

// SignalRow is a signal with the time of its latest reading.
type SignalRow struct {
	Signal
	Last time.Time
	V    float64
	Bad  bool
}

// Silent reports whether the latest reading is no longer valid.
func (r SignalRow) Silent() bool {
	return r.Active && time.Since(r.Last) > time.Duration(r.MaxGap)*time.Minute
}

// Signals returns the signals whose name or description holds q, by name.
func (s *Service) Signals(q string) ([]SignalRow, error) {
	latest := map[int64]int64{}
	s.mu.RLock()
	for k := range s.index {
		if h, ok := latest[k.signal]; !ok || k.hour > h {
			latest[k.signal] = k.hour
		}
	}
	s.mu.RUnlock()
	var out []SignalRow
	err := s.db.View(func(tx *store.Tx) error {
		for _, x := range s.signals.List(tx, func(x Signal) bool { return has(x.Name+" "+x.Description, q) }) {
			r := SignalRow{Signal: x}
			if b, ok := s.block(tx, x.ID, latest[x.ID]); ok && len(b.Points) > 0 {
				p := b.Points[len(b.Points)-1]
				r.Last, r.V, r.Bad = time.UnixMilli(b.Hour*hourMs+p.Ms), p.V, p.Bad
			}
			out = append(out, r)
		}
		return nil
	})
	sort.Slice(out, func(a, b int) bool { return strings.ToLower(out[a].Name) < strings.ToLower(out[b].Name) })
	return out, err
}

// SignalByID returns one signal.
func (s *Service) SignalByID(id int64) (Signal, error) {
	var x Signal
	err := s.db.View(func(tx *store.Tx) (err error) { x, err = s.signals.Get(tx, id); return err })
	return x, err
}

// SaveSignal adds a signal, or changes it when id is not 0.
func (s *Service) SaveSignal(actor string, id int64, in Signal) (int64, error) {
	err := s.db.Update(func(tx *store.Tx) (err error) {
		id, err = s.saveSignal(tx, actor, id, in)
		return err
	})
	return id, err
}

func (s *Service) saveSignal(tx *store.Tx, actor string, id int64, in Signal) (int64, error) {
	in.Name = strings.TrimSpace(in.Name)
	switch {
	case in.Name == "" || strings.ContainsAny(in.Name, "\"\r\n\t"):
		return 0, fault.Invalid("name", "Enter the name as in the export, without quotation marks.")
	case !slices.Contains(kinds, in.Kind):
		return 0, fault.Invalid("kind", "%s: unknown kind %q. Use analog, rate, meter or state.", in.Name, in.Kind)
	case in.MaxGap < 1 || in.MaxGap > 1440:
		return 0, fault.Invalid("max_gap", "%s: a reading can stay valid for 1 to 1440 minutes.", in.Name)
	case in.Rollover < 0:
		return 0, fault.Invalid("rollover", "The highest meter reading cannot be negative.")
	}
	if in.Kind != Rate {
		in.Per = 0
	} else if in.Per != 1 && in.Per != 60 && in.Per != 3600 && in.Per != 86400 {
		return 0, fault.Invalid("per", "%s: choose the time unit of the rate.", in.Name)
	}
	if in.Kind != Meter {
		in.Rollover = 0
	}
	if _, taken := s.signals.First(tx, func(x Signal) bool { return x.ID != id && strings.EqualFold(x.Name, in.Name) }); taken {
		return 0, fault.Invalid("name", "Signal %s exists already.", in.Name)
	}
	verb := "added"
	if id == 0 {
		if err := s.signals.Insert(tx, &in); err != nil {
			return 0, err
		}
	} else {
		old, err := s.signals.Get(tx, id)
		if err != nil {
			return 0, err
		}
		if old.Name != in.Name && s.blocks.Count(tx, func(b Block) bool { return b.SignalID == id }) > 0 {
			return 0, fault.Invalid("name", "%s has readings already, so its name stays. Add a new signal instead.", old.Name)
		}
		in.Meta, verb = old.Meta, "changed"
		if err := s.signals.Update(tx, &in); err != nil {
			return 0, err
		}
		if err := s.checkForms(tx, "kind"); err != nil {
			return 0, err
		}
	}
	return in.ID, s.audit.Add(tx, actor, verb, "signal", in.ID, fmt.Sprintf("%s, %s", in.Name, in.Kind))
}

// ImportSignals adds signals from lines with name, kind, unit and description.
// Known names are changed. One wrong line stops the whole list.
func (s *Service) ImportSignals(actor, text string) (int, error) {
	per := map[string]int64{"s": 1, "min": 60, "h": 3600, "d": 86400}
	n := 0
	err := s.db.Update(func(tx *store.Tx) error {
		for i, l := range strings.Split(strings.ReplaceAll(text, "\r", ""), "\n") {
			if strings.TrimSpace(l) == "" {
				continue
			}
			sep := ","
			if strings.Contains(l, "\t") {
				sep = "\t"
			}
			p := append(strings.SplitN(l, sep, 4), "", "", "", "")
			name, unit := strings.TrimSpace(p[0]), strings.TrimSpace(p[2])
			old, known := s.signals.First(tx, func(x Signal) bool { return strings.EqualFold(x.Name, name) })
			in := Signal{Name: name, MaxGap: 60, Active: true}
			if known {
				in = old
			}
			in.Kind, in.Unit, in.Description = strings.ToLower(strings.TrimSpace(p[1])), unit, strings.TrimSpace(p[3])
			if in.Kind == Rate && (!known || old.Kind != Rate || old.Unit != unit) {
				in.Per = per[unit[strings.LastIndex(unit, "/")+1:]]
			}
			if _, err := s.saveSignal(tx, actor, old.ID, in); err != nil {
				if e, ok := fault.As(err); ok {
					return fault.Invalid("list", "Line %d: %s", i+1, e.Message)
				}
				return err
			}
			n++
		}
		if n == 0 {
			return fault.Invalid("list", "The list is empty.")
		}
		return nil
	})
	return n, err
}

// Sample is one reading for display.
type Sample struct {
	At  time.Time
	V   float64
	Bad bool
}

// Look is one signal in one period.
type Look struct {
	Signal
	From, To  time.Time
	Samples   []Sample // the first one can be before From
	Average   float64
	Low, High float64
	Total     float64
	Hours     float64
	Starts    int
	Coverage  float64
	Any       bool
	Pair      bool
	Forms     []Form
}

// Look returns the readings of a signal and what they add up to.
func (s *Service) Look(id int64, from, to time.Time) (Look, error) {
	var out Look
	err := s.db.View(func(tx *store.Tx) error {
		x, err := s.signals.Get(tx, id)
		if err != nil {
			return err
		}
		points := s.points(tx, id, from, to)
		f := work(x, points, from, to, 0)
		out = Look{Signal: x, From: from, To: to, Low: f.low, High: f.high, Total: f.total, Hours: f.on / 3600, Starts: f.starts, Any: f.any, Pair: f.pair}
		if f.valid > 0 {
			out.Average, out.Coverage = f.sum/f.valid, f.valid/to.Sub(from).Seconds()*100
		}
		for _, p := range points {
			if !p.at.After(to) {
				out.Samples = append(out.Samples, Sample{p.at, p.v, p.bad})
			}
		}
		used := map[int64]bool{}
		for _, l := range s.lines.List(tx, func(l Line) bool { return !l.Manual() }) {
			if n, err := parseFormula(l.Formula); err == nil && n.uses(x.Name) {
				used[l.FormID] = true
			}
		}
		out.Forms = s.forms.List(tx, func(f Form) bool { return used[f.ID] })
		return nil
	})
	return out, err
}

func (n *node) uses(signal string) bool {
	return n != nil && (n.op == 'f' && strings.EqualFold(n.name, signal) || n.args[0].uses(signal) || n.args[1].uses(signal))
}

// Sources returns all sources by code.
func (s *Service) Sources() ([]Source, error) {
	var out []Source
	err := s.db.View(func(tx *store.Tx) error { out = s.sources.List(tx, nil); return nil })
	sort.Slice(out, func(a, b int) bool { return out[a].Code < out[b].Code })
	return out, err
}

// SourceByID returns one source.
func (s *Service) SourceByID(id int64) (Source, error) {
	var x Source
	err := s.db.View(func(tx *store.Tx) (err error) { x, err = s.sources.Get(tx, id); return err })
	return x, err
}

// SaveSource adds a source, or changes it when id is not 0.
func (s *Service) SaveSource(actor string, id int64, in Source) (int64, error) {
	code, err := cleanCode(in.Code)
	if err != nil {
		return 0, err
	}
	in.Code = code
	if in.Decimal == "comma" && in.Comma == "comma" {
		return 0, fault.Invalid("decimal", "The comma cannot separate both the columns and the decimals.")
	}
	err = s.db.Update(func(tx *store.Tx) error {
		if _, taken := s.sources.First(tx, func(x Source) bool { return x.ID != id && x.Code == code }); taken {
			return fault.Invalid("code", "Code %s is already used.", code)
		}
		verb := "added"
		if id == 0 {
			if err := s.sources.Insert(tx, &in); err != nil {
				return err
			}
			id = in.ID
		} else {
			old, err := s.sources.Get(tx, id)
			if err != nil {
				return err
			}
			if old.Code != code {
				return fault.Invalid("code", "The code is also the name of the folder and cannot change.")
			}
			in.Meta, verb = old.Meta, "changed"
			if err := s.sources.Update(tx, &in); err != nil {
				return err
			}
		}
		return s.audit.Add(tx, actor, verb, "source", id, code)
	})
	return id, err
}

// Folder is where a source leaves its files.
func (s *Service) Folder() string { return s.folder }

// Imports returns the record of all imports, the latest first.
func (s *Service) Imports() ([]Import, error) {
	var out []Import
	err := s.db.View(func(tx *store.Tx) error { out = s.imports.List(tx, nil); return nil })
	slices.Reverse(out)
	return out, err
}

// ImportByID returns the record of one import.
func (s *Service) ImportByID(id int64) (Import, error) {
	var x Import
	err := s.db.View(func(tx *store.Tx) (err error) { x, err = s.imports.Get(tx, id); return err })
	return x, err
}

// Forms returns all report forms by code.
func (s *Service) Forms() ([]Form, error) {
	var out []Form
	err := s.db.View(func(tx *store.Tx) error { out = s.forms.List(tx, nil); return nil })
	sort.Slice(out, func(a, b int) bool { return out[a].Code < out[b].Code })
	return out, err
}

// FormPage is a form with its lines.
type FormPage struct {
	Form
	Lines   []Line
	Reports int
}

func (s *Service) formLines(tx *store.Tx, form int64) []Line {
	out := s.lines.List(tx, func(l Line) bool { return l.FormID == form })
	sort.SliceStable(out, func(a, b int) bool { return out[a].Position < out[b].Position })
	return out
}

// FormByID returns one form with its lines in their order.
func (s *Service) FormByID(id int64) (FormPage, error) {
	var out FormPage
	err := s.db.View(func(tx *store.Tx) (err error) {
		if out.Form, err = s.forms.Get(tx, id); err != nil {
			return err
		}
		out.Lines = s.formLines(tx, id)
		out.Reports = s.reports.Count(tx, func(r Report) bool { return r.FormID == id })
		return nil
	})
	return out, err
}

// SaveForm adds a form, or changes it when id is not 0, and creates its reports.
func (s *Service) SaveForm(actor string, id int64, in Form) (int64, error) {
	code, err := cleanCode(in.Code)
	if err != nil {
		return 0, err
	}
	in.Code = code
	err = s.db.Update(func(tx *store.Tx) error {
		if in.Since.Before(Today().AddDate(0, 0, -int(s.config(tx).KeepDays))) {
			return fault.Invalid("since", "Readings are kept for %d days, so reports cannot start earlier.", s.config(tx).KeepDays)
		}
		if _, taken := s.forms.First(tx, func(x Form) bool { return x.ID != id && x.Code == code }); taken {
			return fault.Invalid("code", "Code %s is already used.", code)
		}
		verb := "added"
		if id == 0 {
			if err := s.forms.Insert(tx, &in); err != nil {
				return err
			}
			id = in.ID
		} else {
			old, err := s.forms.Get(tx, id)
			if err != nil {
				return err
			}
			in.Meta, verb = old.Meta, "changed"
			if err := s.forms.Update(tx, &in); err != nil {
				return err
			}
			if err := s.checkForms(tx, "active"); err != nil {
				return err
			}
		}
		return s.audit.Add(tx, actor, verb, "form", id, code)
	})
	if err != nil {
		return 0, err
	}
	return id, s.Ensure(time.Now())
}

// LineByID returns one line with its form.
func (s *Service) LineByID(id int64) (Line, Form, error) {
	var l Line
	var f Form
	err := s.db.View(func(tx *store.Tx) (err error) {
		if l, err = s.lines.Get(tx, id); err != nil {
			return err
		}
		f, err = s.forms.Get(tx, l.FormID)
		return err
	})
	return l, f, err
}

// SaveLine adds a line to a form, or changes it when id is not 0. Position 0
// puts a new line at the end.
func (s *Service) SaveLine(actor string, id int64, in Line) error {
	in.Code = strings.ToUpper(strings.TrimSpace(in.Code))
	in.Formula = strings.TrimSpace(in.Formula)
	switch {
	case in.Label == "":
		return fault.Invalid("label", "Enter a text for the line.")
	case in.Code != "" && !linePattern.MatchString(in.Code):
		return fault.Invalid("code", "The code begins with a letter and has only letters, digits and underscores.")
	case in.HasLow && in.HasHigh && in.Low > in.High:
		return fault.Invalid("high", "The highest target is below the lowest.")
	}
	return s.db.Update(func(tx *store.Tx) error {
		verb := "changed line of"
		if id != 0 {
			old, err := s.lines.Get(tx, id)
			if err != nil {
				return err
			}
			in.Meta, in.FormID = old.Meta, old.FormID
		}
		f, err := s.forms.Get(tx, in.FormID)
		if err != nil {
			return err
		}
		lines := s.formLines(tx, f.ID)
		if in.Code != "" && slices.ContainsFunc(lines, func(l Line) bool { return l.ID != id && l.Code == in.Code }) {
			return fault.Invalid("code", "Another line of this form has the code %s.", in.Code)
		}
		if in.Position == 0 {
			for _, l := range lines {
				in.Position = max(in.Position, l.Position)
			}
			in.Position += 10
		}
		if id == 0 {
			if len(lines) >= 200 {
				return fault.Invalid("", "A form can have 200 lines.")
			}
			verb, err = "added line to", s.lines.Insert(tx, &in)
		} else {
			err = s.lines.Update(tx, &in)
		}
		if err != nil {
			return err
		}
		if err := s.checkForm(tx, f, "formula"); err != nil {
			return err
		}
		return s.audit.Add(tx, actor, verb, "form", f.ID, strings.TrimSpace(in.Label+" "+in.Formula))
	})
}

// DeleteLine removes a line. Signed reports keep their copy of it.
func (s *Service) DeleteLine(actor string, id int64) (int64, error) {
	var form int64
	err := s.db.Update(func(tx *store.Tx) error {
		l, err := s.lines.Get(tx, id)
		if err != nil {
			return err
		}
		f, err := s.forms.Get(tx, l.FormID)
		if err != nil {
			return err
		}
		form = f.ID
		if err := s.lines.Delete(tx, id); err != nil {
			return err
		}
		if err := s.checkForm(tx, f, ""); err != nil {
			return err
		}
		return s.audit.Add(tx, actor, "removed line of", "form", f.ID, l.Label)
	})
	return form, err
}

// checkForms makes sure that a change leaves no form in use with a broken formula.
func (s *Service) checkForms(tx *store.Tx, field string) error {
	for _, f := range s.forms.List(tx, func(f Form) bool { return f.Active }) {
		if err := s.checkForm(tx, f, field); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) checkForm(tx *store.Tx, f Form, field string) error {
	if _, l, err := bindLines(s.formLines(tx, f.ID), s.signalMap(tx, true)); err != nil {
		return fault.Invalid(field, "Form %s, line %s: %v.", f.Code, l.Label, err)
	}
	return nil
}

func (s *Service) signalMap(tx *store.Tx, active bool) map[string]Signal {
	out := map[string]Signal{}
	for _, x := range s.signals.List(tx, func(x Signal) bool { return x.Active || !active }) {
		out[strings.ToLower(x.Name)] = x
	}
	return out
}

// bindLines reads the formulas of all lines. A line can only use the lines
// before it, so there are no circles. It returns the line that is wrong.
func bindLines(lines []Line, signals map[string]Signal) (map[int64]*node, Line, error) {
	out, codes := map[int64]*node{}, map[string]bool{}
	for _, l := range lines {
		if !l.Manual() {
			n, err := parseFormula(l.Formula)
			if err == nil {
				err = n.bind(signals, codes)
			}
			if err != nil {
				return out, l, err
			}
			out[l.ID] = n
		}
		if l.Code != "" {
			codes[l.Code] = true
		}
	}
	return out, Line{}, nil
}
