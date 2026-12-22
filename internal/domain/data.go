package domain

import (
	"encoding/csv"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"zenvosoft.com/scada-reporting-portal/internal/platform/fault"
	"zenvosoft.com/scada-reporting-portal/internal/platform/store"
)

const hourMs = 3600 * 1000

// buildIndex finds all blocks after the start.
func (s *Service) buildIndex() error {
	return s.db.View(func(tx *store.Tx) error {
		index := map[hourKey]int64{}
		for _, b := range s.blocks.List(tx, nil) {
			index[hourKey{b.SignalID, b.Hour}] = b.ID
		}
		s.mu.Lock()
		s.index = index
		s.mu.Unlock()
		return nil
	})
}

func (s *Service) block(tx *store.Tx, signal, hour int64) (Block, bool) {
	s.mu.RLock()
	id, ok := s.index[hourKey{signal, hour}]
	s.mu.RUnlock()
	if !ok {
		return Block{}, false
	}
	b, err := s.blocks.Get(tx, id)
	return b, err == nil
}

// lookBack is how far before a shift the last reading is searched. A meter that
// was read before the shift gives the starting point.
const lookBack = 48

// points returns the readings of a signal in a period, with the last one before it.
func (s *Service) points(tx *store.Tx, signal int64, from, to time.Time) []stamped {
	first, last := from.UnixMilli()/hourMs, to.UnixMilli()/hourMs
	start := first
	for h := first; h >= first-lookBack; h-- {
		b, ok := s.block(tx, signal, h)
		if ok && slices.ContainsFunc(b.Points, func(p Point) bool { return !p.Bad && h*hourMs+p.Ms <= from.UnixMilli() }) {
			start = h
			break
		}
	}
	var out []stamped
	for h := start; h <= last; h++ {
		b, ok := s.block(tx, signal, h)
		if !ok {
			continue
		}
		for _, p := range b.Points {
			out = append(out, stamped{at: time.UnixMilli(h*hourMs + p.Ms), v: p.V, bad: p.Bad})
		}
	}
	return out
}

// Reading is one value of one signal.
type Reading struct {
	Signal string
	At     time.Time
	V      float64
	Bad    bool
}

// AlarmEvent is one line of an alarm log.
type AlarmEvent struct {
	At       time.Time
	Code     string
	State    string // on, off or ack
	Priority string
	Text     string
}

const maxErrors = 10

func (i *Import) wrong(row int, format string, args ...any) {
	i.Failed++
	if len(i.Errors) < maxErrors {
		i.Errors = append(i.Errors, fmt.Sprintf("Row %d: ", row)+fmt.Sprintf(format, args...))
	}
}

func (i *Import) span(t time.Time) {
	if i.From.IsZero() || t.Before(i.From) {
		i.From = t
	}
	if t.After(i.To) {
		i.To = t
	}
}

// tooNew refuses times that show a wrong clock or a wrong time zone.
func tooNew(t time.Time) bool { return t.After(time.Now().Add(10 * time.Minute)) }

// StoreReadings books readings. A reading at a known time replaces the old one.
// Signed reports whose figures would change are marked, not changed.
func (s *Service) StoreReadings(actor string, imp Import, list []Reading) (Import, error) {
	imp.By = actor
	added := map[hourKey]int64{}
	err := s.db.Update(func(tx *store.Tx) error {
		signals := map[string]Signal{}
		for _, x := range s.signals.List(tx, func(x Signal) bool { return x.Active }) {
			signals[strings.ToLower(x.Name)] = x
		}
		fresh := map[hourKey]map[int64]Point{}
		unknown := map[string]bool{}
		for _, r := range list {
			sig, ok := signals[strings.ToLower(r.Signal)]
			if !ok {
				imp.Skipped++
				if !unknown[r.Signal] && len(unknown) < 200 {
					unknown[r.Signal] = true
				}
				continue
			}
			if r.V < 0 && sig.Kind == Meter {
				r.Bad = true
			}
			imp.span(r.At)
			ms := r.At.UnixMilli()
			key := hourKey{sig.ID, ms / hourMs}
			if fresh[key] == nil {
				fresh[key] = map[int64]Point{}
			}
			fresh[key][ms%hourMs] = Point{Ms: ms % hourMs, V: r.V, Bad: r.Bad}
		}
		imp.Unknown = make([]string, 0, len(unknown))
		for name := range unknown {
			imp.Unknown = append(imp.Unknown, name)
		}
		sort.Strings(imp.Unknown)
		keys := make([]hourKey, 0, len(fresh))
		for k := range fresh {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(a, b int) bool {
			return keys[a].signal < keys[b].signal || keys[a].signal == keys[b].signal && keys[a].hour < keys[b].hour
		})
		for _, k := range keys {
			b, known := s.block(tx, k.signal, k.hour)
			b.SignalID, b.Hour = k.signal, k.hour
			points := make([]Point, 0, len(b.Points)+len(fresh[k]))
			changed := 0
			for _, p := range b.Points {
				if n, again := fresh[k][p.Ms]; again {
					if n == p {
						imp.Same++
					} else {
						changed++
					}
					delete(fresh[k], p.Ms)
					p = n
				}
				points = append(points, p)
			}
			changed += len(fresh[k])
			for _, p := range fresh[k] {
				points = append(points, p)
			}
			if changed == 0 {
				continue
			}
			imp.Stored += changed
			sort.Slice(points, func(a, b int) bool { return points[a].Ms < points[b].Ms })
			b.Points = points
			var err error
			if known {
				err = s.blocks.Update(tx, &b)
			} else {
				err = s.blocks.Insert(tx, &b)
				added[k] = b.ID
			}
			if err != nil {
				return err
			}
		}
		return s.closeImport(tx, &imp)
	})
	if err != nil {
		return imp, err
	}
	s.mu.Lock()
	for k, id := range added {
		s.index[k] = id
	}
	s.mu.Unlock()
	if imp.Stored > 0 {
		return s.recheck(imp)
	}
	return imp, nil
}

func (s *Service) closeImport(tx *store.Tx, imp *Import) error {
	if err := s.imports.Insert(tx, imp); err != nil {
		return err
	}
	return s.audit.Add(tx, imp.By, "imported", "import", imp.ID, fmt.Sprintf("%s %s: %d stored, %d known, %d failed", imp.Source, imp.File, imp.Stored, imp.Same, imp.Failed))
}

// recheck compares signed reports with the data that has just arrived. It is a
// transaction of its own, because the index must know the new blocks first.
func (s *Service) recheck(imp Import) (Import, error) {
	err := s.db.Update(func(tx *store.Tx) error {
		imp.Affected = nil
		// Readings also act on the time after them: until the next reading for a
		// value, and into the next shift for a meter.
		until := imp.To.Add(lookBack * time.Hour)
		kept := time.Now().AddDate(0, 0, -int(s.config(tx).KeepDays)) // older shifts have lost readings
		for _, r := range s.reports.List(tx, func(r Report) bool {
			return r.Status != Draft && r.From.After(kept) && r.From.Before(until) && r.To.After(imp.From)
		}) {
			now, alarms, err := s.calculate(tx, r)
			if err != nil {
				return err
			}
			changed := changes(r, now, alarms)
			if slices.Equal(changed, r.Changed) {
				continue
			}
			r.Changed = changed
			if err := s.reports.Update(tx, &r); err != nil {
				return err
			}
			if len(changed) > 0 {
				imp.Affected = append(imp.Affected, r.ID)
				if err := s.audit.Add(tx, imp.By, "late data", "report", r.ID, "would change "+strings.Join(changed, ", ")); err != nil {
					return err
				}
			}
		}
		if len(imp.Affected) == 0 {
			return nil
		}
		cur, err := s.imports.Get(tx, imp.ID)
		if err != nil {
			return err
		}
		cur.Affected = imp.Affected
		return s.imports.Update(tx, &cur)
	})
	return imp, err
}

// changes names the lines whose figures differ from the signed ones.
func changes(r Report, now []Result, alarms AlarmSummary) []string {
	var out []string
	fresh := map[int64]Result{}
	for _, x := range now {
		fresh[x.LineID] = x
	}
	for _, x := range r.Results {
		n, ok := fresh[x.LineID]
		if !ok || n.Formula != x.Formula || x.Formula == "" {
			continue // the form has changed since, which is not late data
		}
		if x.HasCalc != n.HasCalc || round(x.Calculated, x.Decimals) != round(n.Calculated, x.Decimals) {
			out = append(out, x.Label)
		}
	}
	if r.Alarms.Count != alarms.Count {
		out = append(out, "number of alarms")
	}
	return out
}

// StoreAlarms books alarm events. An alarm that is already standing does not
// come a second time, and an event that is already known changes nothing.
func (s *Service) StoreAlarms(actor string, imp Import, list []AlarmEvent) (Import, error) {
	imp.By = actor
	sort.SliceStable(list, func(a, b int) bool { return list[a].At.Before(list[b].At) })
	err := s.db.Update(func(tx *store.Tx) error {
		byCode := map[string][]Alarm{}
		for _, a := range s.alarms.List(tx, nil) {
			byCode[a.Code] = append(byCode[a.Code], a)
		}
		for _, e := range list {
			imp.span(e.At)
			known := byCode[e.Code]
			// The occurrence that this event belongs to is the last one that
			// began at or before it.
			at := -1
			for i, a := range known {
				if !a.From.After(e.At) && (at < 0 || a.From.After(known[at].From)) {
					at = i
				}
			}
			switch {
			case e.State == "on":
				if at >= 0 && (known[at].From.Equal(e.At) || known[at].To.IsZero() || known[at].To.After(e.At)) {
					imp.Same++
					continue
				}
				a := Alarm{Code: e.Code, Text: e.Text, Priority: e.Priority, From: e.At.UTC()}
				if err := s.alarms.Insert(tx, &a); err != nil {
					return err
				}
				byCode[e.Code] = append(known, a)
			case at < 0 || e.State == "off" && !known[at].To.IsZero() || e.State == "ack" && !known[at].Ack.IsZero():
				imp.Same++ // the beginning is not known, or it has already ended
				continue
			default:
				a := known[at]
				if e.State == "off" {
					a.To = e.At.UTC()
				} else {
					a.Ack = e.At.UTC()
				}
				if err := s.alarms.Update(tx, &a); err != nil {
					return err
				}
				known[at] = a
			}
			imp.Stored++
		}
		return s.closeImport(tx, &imp)
	})
	if err != nil || imp.Stored == 0 {
		return imp, err
	}
	return s.recheck(imp)
}

// TimeFormats are the time notations that sources can have.
var TimeFormats = []struct{ Layout, Example string }{
	{"2006-01-02T15:04:05Z07:00", "2026-12-22T14:05:30Z (RFC 3339)"},
	{"2006-01-02 15:04:05", "2026-12-22 14:05:30"},
	{"2006-01-02T15:04", "2026-12-22T14:05"},
	{"02.01.2006 15:04:05", "22.12.2026 14:05:30"},
	{"02/01/2006 15:04:05", "22/12/2026 14:05:30, day first"},
	{"01/02/2006 15:04:05", "12/22/2026 14:05:30, month first"},
	{"1/2/2006 3:04:05 PM", "12/22/2026 2:05:30 PM"},
	{"unix", "1798034730, seconds since 1970"},
}

func (x Source) time(text string) (time.Time, error) {
	if x.Format == "unix" {
		n, err := strconv.ParseFloat(text, 64)
		if err != nil || n < 0 || n > 1e11 {
			return time.Time{}, errors.New("not a time")
		}
		return time.UnixMilli(int64(n * 1000)), nil
	}
	zone := time.Local
	if x.UTC {
		zone = time.UTC
	}
	return time.ParseInLocation(x.Format, text, zone)
}

func (x Source) number(text string) (float64, error) {
	switch strings.ToLower(text) {
	case "true", "on":
		return 1, nil
	case "false", "off":
		return 0, nil
	}
	if x.Decimal == "comma" {
		text = strings.Replace(strings.ReplaceAll(text, ".", ""), ",", ".", 1)
	}
	v, err := strconv.ParseFloat(strings.ReplaceAll(text, " ", ""), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, errors.New("not a number")
	}
	return v, nil
}

// good reports whether a quality text means usable. 192 to 219 are the good codes of OPC.
func good(q string) bool {
	switch q = strings.ToLower(strings.TrimSpace(q)); q {
	case "", "good", "ok", "valid":
		return true
	}
	n, err := strconv.Atoi(q)
	return err == nil && n >= 192 && n <= 219
}

var alarmStates = map[string]string{
	"on": "on", "active": "on", "alarm": "on", "alm": "on", "raised": "on", "in": "on", "came": "on", "1": "on", "true": "on",
	"off": "off", "inactive": "off", "cleared": "off", "normal": "off", "rtn": "off", "ok": "off", "out": "off", "gone": "off", "0": "off", "false": "off",
	"ack": "ack", "acknowledged": "ack", "acked": "ack",
}

// ImportCSV reads an export in the format of its source. Rows that cannot be
// read are counted and named, and the others are stored.
func (s *Service) ImportCSV(actor, source, file, text string) (Import, error) {
	var src Source
	err := s.db.View(func(tx *store.Tx) error {
		var ok bool
		if src, ok = s.sources.First(tx, func(x Source) bool { return x.Code == strings.ToUpper(strings.TrimSpace(source)) }); !ok {
			return store.ErrNotFound
		}
		return nil
	})
	if err != nil {
		return Import{}, err
	}
	if !src.Active {
		return Import{}, fault.Invalid("source", "%s is not in use.", src.Code)
	}
	r := csv.NewReader(strings.NewReader(strings.TrimPrefix(text, "\ufeff")))
	r.Comma = map[string]rune{"comma": ',', "semicolon": ';', "tab": '\t'}[src.Comma]
	r.FieldsPerRecord, r.LazyQuotes, r.TrimLeadingSpace = -1, true, src.Comma != "tab"
	rows, err := r.ReadAll()
	if err != nil {
		return Import{}, fault.Invalid("text", "This is not a readable CSV: %v", err)
	}
	for i := range rows {
		for k := range rows[i] {
			rows[i][k] = strings.TrimSpace(rows[i][k])
		}
	}
	imp := Import{Source: src.Code, File: file, Errors: []string{}}
	if len(rows) == 0 {
		return imp, fault.Invalid("text", "The file is empty.")
	}
	first := 0
	if _, err := src.time(rows[0][0]); err != nil && len(rows) > 1 {
		first = 1 // a heading
	}
	imp.Rows = len(rows) - first
	if src.Content == Alarms {
		events := src.alarms(&imp, rows, first)
		if len(events) == 0 {
			return imp, unreadable(imp)
		}
		return s.StoreAlarms(actor, imp, events)
	}
	var list []Reading
	if src.Layout == Table {
		if first == 0 {
			return imp, fault.Invalid("text", "The first row must hold the names of the signals.")
		}
		list = src.table(&imp, rows)
	} else {
		list = src.list(&imp, rows, first)
	}
	if len(list) == 0 {
		return imp, unreadable(imp)
	}
	return s.StoreReadings(actor, imp, list)
}

func unreadable(imp Import) error {
	if len(imp.Errors) == 0 {
		return fault.Invalid("text", "The file has no values.")
	}
	return fault.Invalid("text", "No row could be read. %s", imp.Errors[0])
}

func (x Source) list(imp *Import, rows [][]string, first int) []Reading {
	var out []Reading
	for i, r := range rows[first:] {
		n := i + first + 1
		if len(r) < 3 {
			imp.wrong(n, "it has %d columns instead of time, signal and value.", len(r))
			continue
		}
		at, err := x.time(r[0])
		if err != nil || tooNew(at) {
			imp.wrong(n, "%q is not a time in the format of the source, or it is in the future.", r[0])
			continue
		}
		v, err := x.number(r[2])
		bad := len(r) > 3 && !good(r[3])
		if err != nil && !bad {
			imp.wrong(n, "%q is not a number.", r[2])
			continue
		}
		out = append(out, Reading{Signal: r[1], At: at, V: v, Bad: bad})
	}
	return out
}

func (x Source) table(imp *Import, rows [][]string) []Reading {
	var out []Reading
	for i, r := range rows[1:] {
		at, err := x.time(r[0])
		if err != nil || tooNew(at) {
			imp.wrong(i+2, "%q is not a time in the format of the source, or it is in the future.", r[0])
			continue
		}
		for k := 1; k < len(r) && k < len(rows[0]); k++ {
			if r[k] == "" || rows[0][k] == "" {
				continue // no reading at this time
			}
			v, err := x.number(r[k])
			out = append(out, Reading{Signal: rows[0][k], At: at, V: v, Bad: err != nil}) // such as "Bad" or "#N/A"
		}
	}
	return out
}

func (x Source) alarms(imp *Import, rows [][]string, first int) []AlarmEvent {
	var out []AlarmEvent
	for i, r := range rows[first:] {
		n := i + first + 1
		if len(r) < 3 {
			imp.wrong(n, "it has %d columns instead of time, alarm and state.", len(r))
			continue
		}
		at, err := x.time(r[0])
		if err != nil || tooNew(at) {
			imp.wrong(n, "%q is not a time in the format of the source, or it is in the future.", r[0])
			continue
		}
		state := alarmStates[strings.ToLower(r[2])]
		if state == "" || r[1] == "" {
			imp.wrong(n, "%q is not a known alarm state.", r[2])
			continue
		}
		e := AlarmEvent{At: at, Code: r[1], State: state}
		if len(r) > 3 {
			e.Priority = r[3]
		}
		if len(r) > 4 {
			e.Text = r[4]
		}
		out = append(out, e)
	}
	return out
}

// ScanFolder imports the files that a source has left in its folder. Files
// younger than 5 seconds may still be written, so they wait. Read files are
// moved to the folder "done", unreadable ones to "failed".
func (s *Service) ScanFolder(source string) (int, error) {
	s.scan.Lock()
	defer s.scan.Unlock()
	dir := filepath.Join(s.folder, source)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, f := range files {
		info, err := f.Info()
		ext := strings.ToLower(filepath.Ext(f.Name()))
		if err != nil || !info.Mode().IsRegular() || ext != ".csv" && ext != ".txt" || time.Since(info.ModTime()) < 5*time.Second {
			continue
		}
		from, where := filepath.Join(dir, f.Name()), "done"
		var raw []byte
		if info.Size() > 50<<20 {
			err = fault.Invalid("", "The file is larger than 50 MB.")
		} else if raw, err = os.ReadFile(from); err != nil {
			return n, err // perhaps still locked; the next scan tries again
		} else {
			_, err = s.ImportCSV("folder", source, f.Name(), string(raw))
		}
		if err != nil {
			e, ok := fault.As(err)
			if !ok {
				return n, err
			}
			where = "failed"
			if err := s.db.Update(func(tx *store.Tx) error {
				return s.closeImport(tx, &Import{Source: source, File: f.Name(), Failed: 1, Errors: []string{e.Message}, By: "folder"})
			}); err != nil {
				return n, err
			}
		}
		to := filepath.Join(dir, where)
		if err := os.MkdirAll(to, 0o755); err != nil {
			return n, err
		}
		if err := os.Rename(from, filepath.Join(to, time.Now().Format("20060102-150405-")+f.Name())); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// prune deletes readings and alarms that are older than the settings allow.
// Signed reports keep their figures.
func (s *Service) prune(now time.Time) error {
	var gone []hourKey
	err := s.db.Update(func(tx *store.Tx) error {
		limit := now.AddDate(0, 0, -int(s.config(tx).KeepDays))
		for _, b := range s.blocks.List(tx, func(b Block) bool { return b.Hour < limit.UnixMilli()/hourMs }) {
			if err := s.blocks.Delete(tx, b.ID); err != nil {
				return err
			}
			gone = append(gone, hourKey{b.SignalID, b.Hour})
		}
		for _, a := range s.alarms.List(tx, func(a Alarm) bool { return !a.To.IsZero() && a.To.Before(limit) }) {
			if err := s.alarms.Delete(tx, a.ID); err != nil {
				return err
			}
		}
		for _, i := range s.imports.List(tx, func(i Import) bool { return i.CreatedAt.Before(limit) }) {
			if err := s.imports.Delete(tx, i.ID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range gone {
		delete(s.index, k)
	}
	return nil
}
