package domain

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zenvosoft.com/scada-reporting-portal/internal/platform/audit"
	"zenvosoft.com/scada-reporting-portal/internal/platform/store"
)

func service(t *testing.T) *Service {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := New(db, audit.New(db), t.TempDir())
	if err := db.Load(); err != nil {
		t.Fatal(err)
	}
	return s
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestWork(t *testing.T) {
	from := time.Date(2026, 3, 2, 6, 0, 0, 0, time.UTC)
	to := from.Add(8 * time.Hour)
	at := func(h float64) time.Time { return from.Add(time.Duration(h * float64(time.Hour))) }

	// 10 for 2 h, 20 for 1 h, then bad, then 30 for the longest gap of 1 h.
	f := work(Signal{Kind: Analog, MaxGap: 60}, []stamped{{at: at(-0.5), v: 10}, {at: at(0.5), v: 10}, {at: at(1), v: 10}, {at: at(2), v: 20}, {at: at(3), bad: true}, {at: at(4), v: 30}}, from, to, 15)
	if !near(f.valid, 4*3600) || !near(f.sum/f.valid, 17.5) || f.low != 10 || f.high != 30 || !near(f.above, 2*3600) || !near(f.below, 2*3600) {
		t.Errorf("analog: %+v", f)
	}
	// 50 m³/h for 2 hours is 100 m³.
	if f = work(Signal{Kind: Rate, Per: 3600, MaxGap: 120}, []stamped{{at: from, v: 50}}, from, to, 0); !near(f.total, 100) {
		t.Errorf("rate total %v", f.total)
	}
	// 90 before the shift, 100 in it, set to 0 and up to 5: 10 + 5.
	if f = work(Signal{Kind: Meter, MaxGap: 60}, []stamped{{at: at(-1), v: 90}, {at: at(1), v: 100}, {at: at(2), v: 5}}, from, to, 0); !near(f.total, 15) {
		t.Errorf("meter total %v", f.total)
	}
	if f = work(Signal{Kind: Meter, MaxGap: 60, Rollover: 1000}, []stamped{{at: at(1), v: 990}, {at: at(2), v: 5}}, from, to, 0); !near(f.total, 15) {
		t.Errorf("meter with rollover %v", f.total)
	}
	// Already on at the start is no start. The reading at the end belongs to the next shift.
	f = work(Signal{Kind: State, MaxGap: 1440}, []stamped{{at: at(-1), v: 1}, {at: at(1), v: 0}, {at: at(2), v: 1}, {at: at(8), v: 0}}, from, to, 0)
	if f.starts != 1 || !near(f.on, 7*3600) || !near(f.valid, 8*3600) {
		t.Errorf("state: %+v", f)
	}
	if f = work(Signal{Kind: Analog, MaxGap: 60}, nil, from, to, 0); f.any || f.valid != 0 {
		t.Errorf("no readings: %+v", f)
	}
}

func TestFormula(t *testing.T) {
	signals := map[string]Signal{"flow": {Name: "FLOW", Kind: Rate}, "tic-101.pv": {Name: "TIC-101.PV", Kind: Analog}}
	lines := map[string]bool{"KWH": true, "ZERO": true}
	values := map[string]answer{"KWH": {v: 12, coverage: 80}, "ZERO": {coverage: 100}}
	for text, want := range map[string]float64{"1 + 2 * 3": 7, "(1+2)*3": 9, "-2 - -3": 1, "10/4/5": 0.5, "[kwh] * 2": 24, "2 - 3 - 4": -5} {
		n, err := parseFormula(text)
		if err != nil {
			t.Errorf("%s: %v", text, err)
			continue
		}
		check(t, n.bind(signals, lines))
		if a := n.eval(nil, time.Time{}, time.Time{}, values); a.err != nil || !near(a.v, want) {
			t.Errorf("%s = %v, %v", text, a.v, a.err)
		}
	}
	for _, good := range []string{`avg("TIC-101.PV")`, "total( flow ) / [KWH]", "above(flow, -5)"} {
		n, err := parseFormula(good)
		check(t, err)
		check(t, n.bind(signals, lines))
	}
	for _, bad := range []string{"", "1 +", "(1", "1 2", "avg()", "avg(FLOW", "above(FLOW)", "FLOW", "[", "NaN", "Inf", strings.Repeat("(", 5000), "avg(TIC-101.PV)"} {
		if _, err := parseFormula(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	for _, bad := range []string{"starts(FLOW)", "avg(OTHER)", "[LATER]", "sum(FLOW)"} {
		n, err := parseFormula(bad)
		check(t, err)
		if n.bind(signals, lines) == nil {
			t.Errorf("%q was bound", bad)
		}
	}
	n, err := parseFormula("[KWH] / [ZERO]")
	check(t, err)
	if a := n.eval(nil, time.Time{}, time.Time{}, values); a.err == nil {
		t.Error("division by zero gave a value")
	}
}

func TestShifts(t *testing.T) {
	c := defaultSettings()
	x := c.Now(time.Date(2026, 5, 5, 3, 0, 0, 0, time.Local))
	if x.Name != "Night" || x.Day.Day() != 4 || x.To.Hour() != 6 {
		t.Errorf("%+v", x)
	}
	for _, bad := range []string{"", "25:00 X", "06:00", "14:00 A\n06:00 B", "06:00 A\n14:00 A"} {
		if _, err := parseShifts(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	old := Report{From: x.From, To: x.To}
	y := Shift{From: x.From.Add(-time.Hour), To: x.To}
	if free(&y, []Report{old}) {
		t.Error("a second report for the same time")
	}
	y = Shift{From: x.To.Add(-2 * time.Hour), To: x.To.Add(6 * time.Hour)}
	if !free(&y, []Report{old}) || !y.From.Equal(x.To) {
		t.Errorf("the next report starts at %v", y.From)
	}
}

// TestReport follows one report through import, signature, late data and approval.
func TestReport(t *testing.T) {
	s := service(t)
	for _, x := range []Signal{{Name: "KWH", Kind: Meter, MaxGap: 60, Active: true}, {Name: "TEMP", Kind: Analog, MaxGap: 480, Active: true}} {
		_, err := s.SaveSignal("t", 0, x)
		check(t, err)
	}
	form, err := s.SaveForm("t", 0, Form{Code: "BOILER", Since: Today().AddDate(0, 0, -2), Active: true})
	check(t, err)
	check(t, s.SaveLine("t", 0, Line{FormID: form, Code: "E", Label: "Energy", Formula: "total(KWH)"}))
	check(t, s.SaveLine("t", 0, Line{FormID: form, Label: "Temperature", Formula: "avg(TEMP)", HasHigh: true, High: 80, Decimals: 1}))
	check(t, s.SaveLine("t", 0, Line{FormID: form, Label: "Per ton", Formula: "[E] / 4", Decimals: 1}))
	list, err := s.Reports(form, "", time.Time{}, time.Time{})
	check(t, err)
	r := list[len(list)-1] // the first shift, two days ago
	push := func(name string, after time.Duration, v float64) Import {
		t.Helper()
		imp, err := s.StoreReadings("api", Import{}, []Reading{{Signal: name, At: r.From.Add(after), V: v}})
		check(t, err)
		return imp
	}
	push("KWH", -30*time.Minute, 100)
	push("KWH", 7*time.Hour, 500)
	push("TEMP", 0, 90)
	push("TEMP", 4*time.Hour, 60)
	p, err := s.ReportByID(r.ID)
	check(t, err)
	if p.Results[0].Value != 400 || p.Results[1].Value != 75 || p.Results[2].Value != 100 {
		t.Fatalf("results %+v", p.Results)
	}
	if err := s.Sign("ann", r.ID); err == nil {
		t.Fatal("signed although the meter has gaps without a remark")
	}
	check(t, s.SaveEntries("ann", r.ID, p.Version, []Entry{{LineID: p.Results[0].LineID, Remark: "read twice"}, {LineID: p.Results[2].LineID, Remark: "same"}}))
	if err := s.SaveEntries("bob", r.ID, p.Version, []Entry{{LineID: p.Results[0].LineID, Remark: "other"}}); err == nil {
		t.Error("an old page overwrote newer entries")
	}
	check(t, s.Sign("ann", r.ID))
	if err := s.Approve("ann", r.ID); err == nil {
		t.Error("ann approved her own report")
	}
	if imp := push("KWH", 7*time.Hour, 500); imp.Same != 1 || imp.Stored != 0 {
		t.Errorf("the same reading again: %+v", imp)
	}
	if imp := push("KWH", 7*time.Hour+30*time.Minute, 520); len(imp.Affected) != 1 {
		t.Errorf("late data: %+v", imp)
	}
	p, err = s.ReportByID(r.ID)
	check(t, err)
	if p.Results[0].Value != 400 || strings.Join(p.Changed, ",") != "Energy,Per ton" {
		t.Errorf("signed value %v, changed %v", p.Results[0].Value, p.Changed)
	}
	if err := s.Approve("bob", r.ID); err == nil {
		t.Error("approved with outdated figures")
	}
	check(t, s.Reopen("bob", r.ID, "late meter reading"))
	check(t, s.Sign("ann", r.ID))
	check(t, s.Approve("bob", r.ID))
	if p, err = s.ReportByID(r.ID); err != nil || p.Results[0].Value != 420 || p.Revision != 2 || len(p.Versions) != 1 {
		t.Errorf("second revision: %+v, %v", p.Report, err)
	}
	c := defaultSettings()
	for hours, want := range map[int64]int{168: 1, 1: 0} {
		c.SignHours = hours
		check(t, s.SaveConfig("t", c))
		period, err := s.Period(form, r.Day, r.Day)
		check(t, err)
		if period.Ended != 3 || period.Signed != 1 || period.OnTime != want || period.Columns[0].Sum != 420 {
			t.Errorf("%d hours to sign: ended %d, signed %d, in time %d", hours, period.Ended, period.Signed, period.OnTime)
		}
	}
	// A restart finds the same readings and creates no second reports.
	check(t, s.buildIndex())
	check(t, s.Ensure(time.Now()))
	if again, err := s.Reports(form, "", time.Time{}, time.Time{}); err != nil || len(again) != len(list) {
		t.Errorf("%d reports instead of %d, %v", len(again), len(list), err)
	}
}

func TestImport(t *testing.T) {
	s := service(t)
	_, err := s.ImportSignals("t", "FLOW,rate,m³/h,Feed\nPUMP,state")
	check(t, err)
	_, err = s.SaveSource("t", 0, Source{Code: "PLANT", Content: Readings, Layout: Table, Comma: "semicolon", Format: "02.01.2006 15:04:05", Decimal: "comma", Active: true})
	check(t, err)
	_, err = s.SaveSource("t", 0, Source{Code: "ALM", Content: Alarms, Comma: "comma", Format: "2006-01-02 15:04:05", Decimal: "point", Active: true})
	check(t, err)
	imp, err := s.ImportCSV("t", "plant", "a.csv", "\ufeffTime;FLOW;PUMP;X\n01.03.2026 06:00:00;1.234,5;on;1\n01.03.2026 07:00:00;Bad;;\nnonsense;1;1;1\n")
	check(t, err)
	if imp.Stored != 3 || imp.Failed != 1 || imp.Skipped != 1 || strings.Join(imp.Unknown, "") != "X" {
		t.Errorf("%+v", imp)
	}
	from := time.Date(2026, 3, 1, 6, 0, 0, 0, time.Local)
	l, err := s.Look(1, from, from.Add(2*time.Hour))
	check(t, err)
	if !near(l.Total, 1234.5) || !near(l.Coverage, 50) {
		t.Errorf("total %v, coverage %v", l.Total, l.Coverage)
	}
	text := "2026-03-01 06:00:00,T1,ON,High,Too hot\n2026-03-01 06:10:00,T1,ON\n2026-03-01 06:30:00,T1,RTN\n2026-03-01 07:00:00,T1,alarm\n"
	for i, want := range []int{3, 0} {
		if imp, err = s.ImportCSV("t", "ALM", "", text); err != nil || imp.Stored != want {
			t.Errorf("alarm import %d: %+v, %v", i, imp, err)
		}
	}
	a, err := s.AlarmLog(from, from.Add(2*time.Hour), "")
	check(t, err)
	if a.Summary.Count != 2 || a.Summary.Standing != 1 || a.Summary.Top[0].Time != 90*time.Minute {
		t.Errorf("alarms %+v", a.Summary)
	}

	dir := filepath.Join(s.folder, "PLANT")
	check(t, os.MkdirAll(dir, 0o755))
	old := time.Now().Add(-time.Minute)
	for name, text := range map[string]string{"good.csv": "T;FLOW\n01.03.2026 08:00:00;5\n", "bad.csv": "x", "new.csv": "still being written"} {
		check(t, os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644))
		if name != "new.csv" {
			check(t, os.Chtimes(filepath.Join(dir, name), old, old))
		}
	}
	if n, err := s.ScanFolder("PLANT"); err != nil || n != 2 {
		t.Errorf("%d files, %v", n, err)
	}
	for sub, want := range map[string]int{"done": 1, "failed": 1} {
		if files, _ := os.ReadDir(filepath.Join(dir, sub)); len(files) != want {
			t.Errorf("%s holds %d files", sub, len(files))
		}
	}
	check(t, s.prune(time.Date(2027, 1, 1, 0, 0, 0, 0, time.Local)))
	if len(s.index) != 0 {
		t.Errorf("%d blocks left", len(s.index))
	}
}
