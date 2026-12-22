package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"zenvosoft.com/scada-reporting-portal/internal/domain"
	"zenvosoft.com/scada-reporting-portal/internal/platform/fault"
	"zenvosoft.com/scada-reporting-portal/internal/platform/store"
	"zenvosoft.com/scada-reporting-portal/internal/platform/web"
)

var (
	kindOptions = []web.Option{{Value: domain.Analog, Label: "Measured value, such as °C"}, {Value: domain.Rate, Label: "Rate, such as m³/h"}, {Value: domain.Meter, Label: "Meter that only goes up"}, {Value: domain.State, Label: "On or off"}}
	perOptions  = []web.Option{{Value: "1", Label: "per second"}, {Value: "60", Label: "per minute"}, {Value: "3600", Label: "per hour"}, {Value: "86400", Label: "per day"}}
	contents    = []web.Option{{Value: domain.Readings, Label: "Readings"}, {Value: domain.Alarms, Label: "Alarms"}}
	layouts     = []web.Option{{Value: domain.List, Label: "One reading per row"}, {Value: domain.Table, Label: "One column per signal"}}
	commas      = []web.Option{{Value: "comma", Label: "Comma"}, {Value: "semicolon", Label: "Semicolon"}, {Value: "tab", Label: "Tab"}}
	decimals    = []web.Option{{Value: "point", Label: "1234.5"}, {Value: "comma", Label: "1.234,5"}}
	spans       = []web.Option{{Value: "8", Label: "8 hours"}, {Value: "24", Label: "24 hours"}, {Value: "72", Label: "3 days"}, {Value: "168", Label: "7 days"}}
)

func timeOptions() []web.Option {
	out := make([]web.Option, 0, len(domain.TimeFormats))
	for _, x := range domain.TimeFormats {
		out = append(out, web.Option{Value: x.Layout, Label: x.Example})
	}
	return out
}

type signalListPage struct {
	F     *web.Form
	Rows  []domain.SignalRow
	Pager web.Pager
}

func (s *server) signalList(c *web.Ctx) error {
	rows, err := s.svc.Signals(c.Query("q"))
	if err != nil {
		return err
	}
	d := signalListPage{F: filled(c, "q")}
	d.Rows, d.Pager = web.Paginate(c, rows, 50)
	return c.Render("signals", "Signals", d)
}

type signalForm struct {
	recordForm
	Kinds []web.Option
	Pers  []web.Option
}

func signalPage(id int64, f *web.Form) signalForm {
	d := signalForm{recordForm{F: f, Title: "Add signal", Action: "/signals/new", Back: "/signals"}, kindOptions, perOptions}
	if id != 0 {
		d.Title, d.Action, d.Back = "Edit signal", path("/signals/%d/edit", id), path("/signals/%d", id)
	}
	return d
}

func (s *server) signalNew(c *web.Ctx) error {
	return c.Render("signal_form", "Add signal", signalPage(0, web.NewForm(map[string]string{"name": c.Query("name"), "per": "3600", "max_gap": "60", "active": "on"})))
}

func (s *server) signalEdit(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	x, err := s.svc.SignalByID(id)
	if err != nil {
		return err
	}
	per := x.Per
	if per == 0 {
		per = 3600
	}
	return c.Render("signal_form", "Edit signal", signalPage(id, web.NewForm(map[string]string{
		"name": x.Name, "description": x.Description, "kind": x.Kind, "unit": x.Unit, "per": whole(per),
		"rollover": decimal(x.Rollover > 0, x.Rollover), "max_gap": whole(x.MaxGap), "active": web.Checked(x.Active),
	})))
}

// optionalID reads the {id} of a page that also exists without one.
func optionalID(c *web.Ctx) (int64, error) {
	if c.R.PathValue("id") == "" {
		return 0, nil
	}
	return c.PathID()
}

func (s *server) signalSave(c *web.Ctx) error {
	id, err := optionalID(c)
	if err != nil {
		return err
	}
	f := c.Form()
	in := domain.Signal{
		Name: f.Text("name", "Name", 120, true), Description: f.Text("description", "Description", 200, false),
		Kind: f.Choice("kind", "Kind", kindOptions, true), Unit: f.Text("unit", "Unit", 20, false),
		Rollover: f.Float("rollover", "Highest reading", 0, 1e15, false), MaxGap: f.Int("max_gap", "Longest gap", 1, 1440, true), Active: f.Bool("active"),
	}
	in.Per, _ = strconv.ParseInt(f.Choice("per", "Time unit", perOptions, false), 10, 64) // empty is refused for a rate
	if f.OK() {
		saved, err := s.svc.SaveSignal(c.Actor(), id, in)
		if err == nil {
			return c.Redirect(path("/signals/%d", saved), "ok", "Signal saved.")
		}
		if !f.Absorb(err) {
			return err
		}
	}
	return c.RenderInvalid("signal_form", "Signal", signalPage(id, f))
}

func (s *server) signalImportForm(c *web.Ctx) error {
	return c.Render("signal_import", "Add signals", web.NewForm(nil))
}

func (s *server) signalImport(c *web.Ctx) error {
	f := c.Form()
	text := f.Text("list", "List", 200000, true)
	if f.OK() {
		n, err := s.svc.ImportSignals(c.Actor(), text)
		if err == nil {
			return c.Redirect("/signals", "ok", fmt.Sprintf("%d signals saved.", n))
		}
		if !f.Absorb(err) {
			return err
		}
	}
	return c.RenderInvalid("signal_import", "Add signals", f)
}

type lookPage struct {
	domain.Look
	F      *web.Form
	Spans  []web.Option
	Rows   []domain.Sample
	Pager  web.Pager
	Lines  []string
	Export string
}

func (s *server) look(c *web.Ctx) (lookPage, error) {
	id, err := c.PathID()
	if err != nil {
		return lookPage{}, err
	}
	f := filled(c, "hours", "until")
	hours, err := strconv.Atoi(c.Query("hours"))
	if err != nil || hours < 1 || hours > 168 {
		hours = 24
	}
	f.Values.Set("hours", strconv.Itoa(hours))
	to := f.DateTime("until", "Until", false)
	if to.IsZero() {
		to = time.Now()
	}
	from := to.Add(-time.Duration(hours) * time.Hour)
	l, err := s.svc.Look(id, from, to)
	return lookPage{Look: l, F: f, Spans: spans, Export: exportLink(c, path("/signals/%d/readings.csv", id))}, err
}

func (s *server) signalView(c *web.Ctx) error {
	d, err := s.look(c)
	if err != nil {
		return err
	}
	d.Lines = curve(d.Look)
	latest := make([]domain.Sample, 0, len(d.Samples))
	for i := len(d.Samples) - 1; i >= 0; i-- {
		latest = append(latest, d.Samples[i])
	}
	d.Rows, d.Pager = web.Paginate(c, latest, 50)
	return c.Render("signal", d.Name, d)
}

// curve draws the readings as steps in a box of 1000 x 200. The line stops
// where a reading is bad or no longer valid.
func curve(l domain.Look) []string {
	span := l.To.Sub(l.From).Seconds()
	if !l.Any || span <= 0 {
		return nil
	}
	height := l.High - l.Low
	x := func(t time.Time) float64 { return min(1000, max(0, t.Sub(l.From).Seconds()/span*1000)) }
	y := func(v float64) float64 {
		if height <= 0 {
			return 100
		}
		return min(195, max(5, 195-(v-l.Low)/height*190))
	}
	var out []string
	var b strings.Builder
	flush := func() {
		if b.Len() > 0 {
			out = append(out, b.String())
			b.Reset()
		}
	}
	for i, p := range l.Samples {
		if p.Bad {
			flush()
			continue
		}
		end, broken := p.At.Add(time.Duration(l.MaxGap)*time.Minute), true
		if i+1 < len(l.Samples) && !l.Samples[i+1].At.After(end) {
			end, broken = l.Samples[i+1].At, l.Samples[i+1].Bad
		}
		if end.Before(l.From) {
			flush()
			continue
		}
		if b.Len() == 0 {
			fmt.Fprintf(&b, "M%.1f %.1f", x(p.At), y(p.V))
		} else {
			fmt.Fprintf(&b, "V%.1f", y(p.V))
		}
		fmt.Fprintf(&b, "H%.1f", x(end))
		if broken {
			flush()
		}
	}
	flush()
	return out
}

func (s *server) signalExport(c *web.Ctx) error {
	d, err := s.look(c)
	if err != nil {
		return err
	}
	rows := make([][]string, 0, len(d.Samples))
	for _, p := range d.Samples {
		quality := "good"
		if p.Bad {
			quality = "bad"
		}
		rows = append(rows, []string{local(p.At), d.Name, web.FormatFloat(p.V), quality})
	}
	return c.CSV("readings.csv", []string{"time", "signal", "value", "quality"}, rows)
}

type importPage struct {
	Sources []domain.Source
	Folder  string
	Rows    []domain.Import
	Pager   web.Pager
}

func (s *server) importList(c *web.Ctx) error {
	var d importPage
	var err error
	if d.Sources, err = s.svc.Sources(); err != nil {
		return err
	}
	rows, err := s.svc.Imports()
	if err != nil {
		return err
	}
	d.Folder = s.svc.Folder()
	d.Rows, d.Pager = web.Paginate(c, rows, 30)
	return c.Render("imports", "Imports", d)
}

func (s *server) importView(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	d, err := s.svc.ImportByID(id)
	if err != nil {
		return err
	}
	return c.Render("import", "Import", d)
}

type importForm struct {
	F       *web.Form
	Sources []web.Option
}

func (s *server) importData(f *web.Form) (importForm, error) {
	d := importForm{F: f}
	list, err := s.svc.Sources()
	for _, x := range list {
		if x.Active {
			d.Sources = append(d.Sources, web.Option{Value: x.Code, Label: x.Code + " " + x.Name})
		}
	}
	return d, err
}

func (s *server) importForm(c *web.Ctx) error {
	d, err := s.importData(filled(c, "source"))
	if err != nil {
		return err
	}
	return c.Render("import_form", "Import a file", d)
}

func (s *server) importRun(c *web.Ctx) error {
	f := c.Form()
	d, err := s.importData(f)
	if err != nil {
		return err
	}
	source := f.Choice("source", "Source", d.Sources, true)
	raw, err := c.Upload("file")
	if _, missing := fault.As(err); err != nil && !missing {
		return err
	}
	text, name := string(raw), "uploaded file"
	if text == "" {
		text, name = c.R.PostForm.Get("text"), "pasted text"
	}
	if strings.TrimSpace(text) == "" {
		f.Fail("text", "Choose a file or paste its text.")
	}
	if f.OK() {
		imp, err := s.svc.ImportCSV(c.Actor(), source, name, text)
		if err == nil {
			return c.Redirect(path("/imports/%d", imp.ID), "ok", fmt.Sprintf("%d values stored.", imp.Stored))
		}
		if !f.Absorb(err) {
			return err
		}
	}
	return c.RenderInvalid("import_form", "Import a file", d)
}

type sourceForm struct {
	recordForm
	Contents, Layouts, Commas, Times, Decimals []web.Option
}

func sourcePage(id int64, f *web.Form) sourceForm {
	d := sourceForm{recordForm{F: f, Title: "Add source", Action: "/sources/new", Back: "/imports"}, contents, layouts, commas, timeOptions(), decimals}
	if id != 0 {
		d.Title, d.Action = "Edit source", path("/sources/%d/edit", id)
	}
	return d
}

func (s *server) sourceNew(c *web.Ctx) error {
	return c.Render("source_form", "Add source", sourcePage(0, web.NewForm(map[string]string{
		"content": domain.Readings, "layout": domain.List, "comma": "comma", "format": domain.TimeFormats[1].Layout, "decimal": "point", "active": "on",
	})))
}

func (s *server) sourceEdit(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	x, err := s.svc.SourceByID(id)
	if err != nil {
		return err
	}
	return c.Render("source_form", "Edit source", sourcePage(id, web.NewForm(map[string]string{
		"code": x.Code, "name": x.Name, "content": x.Content, "layout": x.Layout, "comma": x.Comma, "format": x.Format,
		"decimal": x.Decimal, "utc": web.Checked(x.UTC), "active": web.Checked(x.Active),
	})))
}

func (s *server) sourceSave(c *web.Ctx) error {
	id, err := optionalID(c)
	if err != nil {
		return err
	}
	f := c.Form()
	in := domain.Source{
		Code: f.Text("code", "Code", 30, true), Name: f.Text("name", "Name", 100, false), Content: f.Choice("content", "Content", contents, true),
		Layout: f.Choice("layout", "Layout", layouts, true), Comma: f.Choice("comma", "Separator", commas, true),
		Format: f.Choice("format", "Time", timeOptions(), true), Decimal: f.Choice("decimal", "Numbers", decimals, true),
		UTC: f.Bool("utc"), Active: f.Bool("active"),
	}
	if f.OK() {
		_, err := s.svc.SaveSource(c.Actor(), id, in)
		if err == nil {
			return c.Redirect("/imports", "ok", "Source saved.")
		}
		if !f.Absorb(err) {
			return err
		}
	}
	return c.RenderInvalid("source_form", "Source", sourcePage(id, f))
}

func (s *server) sourceScan(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	x, err := s.svc.SourceByID(id)
	if err != nil {
		return err
	}
	if !x.Active {
		return fault.Invalid("", "%s is not in use.", x.Code)
	}
	n, err := s.svc.ScanFolder(x.Code)
	if err != nil {
		return fault.Invalid("", "The folder cannot be read: %v", err)
	}
	return c.Redirect("/imports", "ok", fmt.Sprintf("%d files read from the folder of %s.", n, x.Code))
}

func (s *server) formList(c *web.Ctx) error {
	d, err := s.svc.Forms()
	if err != nil {
		return err
	}
	return c.Render("forms", "Report forms", d)
}

func (s *server) formView(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	d, err := s.svc.FormByID(id)
	if err != nil {
		return err
	}
	return c.Render("form", d.Code, d)
}

func formPage(id int64, f *web.Form) recordForm {
	if id == 0 {
		return recordForm{F: f, Title: "Add report form", Action: "/forms/new", Back: "/forms"}
	}
	return recordForm{F: f, Title: "Edit report form", Action: path("/forms/%d/edit", id), Back: path("/forms/%d", id)}
}

func (s *server) formNew(c *web.Ctx) error {
	return c.Render("form_form", "Add report form", formPage(0, web.NewForm(map[string]string{"since": web.FormatDate(domain.Today()), "active": "on"})))
}

func (s *server) formEdit(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	x, err := s.svc.FormByID(id)
	if err != nil {
		return err
	}
	return c.Render("form_form", "Edit report form", formPage(id, web.NewForm(map[string]string{"code": x.Code, "name": x.Name, "since": web.FormatDate(x.Since), "active": web.Checked(x.Active)})))
}

func (s *server) formSave(c *web.Ctx) error {
	id, err := optionalID(c)
	if err != nil {
		return err
	}
	f := c.Form()
	in := domain.Form{Code: f.Text("code", "Code", 30, true), Name: f.Text("name", "Name", 100, false), Since: f.Date("since", "First day", true), Active: f.Bool("active")}
	if f.OK() {
		saved, err := s.svc.SaveForm(c.Actor(), id, in)
		if err == nil {
			return c.Redirect(path("/forms/%d", saved), "ok", "Report form saved.")
		}
		if !f.Absorb(err) {
			return err
		}
	}
	return c.RenderInvalid("form_form", "Report form", formPage(id, f))
}

type lineForm struct {
	recordForm
	Signals []domain.SignalRow
}

func (s *server) lineData(form, id int64, f *web.Form) (lineForm, error) {
	d := lineForm{recordForm: recordForm{F: f, Title: "Add line", Action: path("/forms/%d/lines/new", form), Back: path("/forms/%d", form)}}
	if id != 0 {
		d.Title, d.Action = "Edit line", path("/lines/%d/edit", id)
	}
	rows, err := s.svc.Signals("")
	for _, x := range rows {
		if x.Active {
			d.Signals = append(d.Signals, x)
		}
	}
	return d, err
}

// Functions lists the calculations for the help text.
func (lineForm) Functions() any { return domain.Functions }

func (s *server) lineNew(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	x, err := s.svc.FormByID(id)
	if err != nil {
		return err
	}
	v := map[string]string{"decimals": "1"}
	if n := len(x.Lines); n > 0 {
		v["section"] = x.Lines[n-1].Section
	}
	d, err := s.lineData(id, 0, web.NewForm(v))
	if err != nil {
		return err
	}
	return c.Render("line_form", "Add line", d)
}

func (s *server) lineEdit(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	l, form, err := s.svc.LineByID(id)
	if err != nil {
		return err
	}
	d, err := s.lineData(form.ID, id, web.NewForm(map[string]string{
		"position": whole(l.Position), "section": l.Section, "code": l.Code, "label": l.Label, "formula": l.Formula, "unit": l.Unit,
		"decimals": whole(l.Decimals), "low": decimal(l.HasLow, l.Low), "high": decimal(l.HasHigh, l.High),
	}))
	if err != nil {
		return err
	}
	return c.Render("line_form", "Edit line", d)
}

func (s *server) lineCreate(c *web.Ctx) error {
	form, err := c.PathID()
	if err != nil {
		return err
	}
	return s.lineSave(c, form, 0)
}

func (s *server) lineUpdate(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	_, form, err := s.svc.LineByID(id)
	if err != nil {
		return err
	}
	return s.lineSave(c, form.ID, id)
}

func (s *server) lineSave(c *web.Ctx, form, id int64) error {
	f := c.Form()
	in := domain.Line{
		FormID: form, Position: f.Int("position", "Position", 0, 100000, false), Section: f.Text("section", "Section", 60, false),
		Code: f.Text("code", "Code", 20, false), Label: f.Text("label", "Text", 100, true), Formula: f.Text("formula", "Formula", 500, false),
		Unit: f.Text("unit", "Unit", 20, false), Decimals: f.Int("decimals", "Decimals", 0, 6, false),
		HasLow: f.Get("low") != "", Low: f.Float("low", "Lowest target", -1e15, 1e15, false),
		HasHigh: f.Get("high") != "", High: f.Float("high", "Highest target", -1e15, 1e15, false),
	}
	if f.OK() {
		err := s.svc.SaveLine(c.Actor(), id, in)
		if err == nil {
			return c.Redirect(path("/forms/%d", form), "ok", "Line saved.")
		}
		if !f.Absorb(err) {
			return err
		}
	}
	d, err := s.lineData(form, id, f)
	if err != nil {
		return err
	}
	return c.RenderInvalid("line_form", "Line", d)
}

func (s *server) lineDelete(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	form, err := s.svc.DeleteLine(c.Actor(), id)
	if err != nil {
		return err
	}
	return c.Redirect(path("/forms/%d", form), "ok", "Line removed.")
}

// moment reads the time of an API record.
func moment(row int, text string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return t, fault.Invalid("at", "Record %d: write the time as in 2026-12-22T06:00:00Z.", row)
	}
	if t.After(time.Now().Add(10*time.Minute)) || t.Year() < 2000 {
		return t, fault.Invalid("at", "Record %d: the time %s is in the future or before 2000.", row, text)
	}
	return t, nil
}

func reply(c *web.Ctx, imp domain.Import, err error) error {
	if err != nil {
		return err
	}
	return c.JSON(200, map[string]any{
		"import": imp.ID, "stored": imp.Stored, "known": imp.Same, "failed": imp.Failed, "errors": append([]string{}, imp.Errors...),
		"unknown_signals": append([]string{}, imp.Unknown...), "affected_reports": append([]int64{}, imp.Affected...),
	})
}

const maxRecords = 20000

func (s *server) apiReadings(c *web.Ctx) error {
	var in struct {
		Readings []struct {
			Signal string          `json:"signal"`
			At     string          `json:"at"`
			Value  json.RawMessage `json:"value"`
			Bad    bool            `json:"bad"`
		} `json:"readings"`
	}
	if err := c.ReadJSON(&in); err != nil {
		return err
	}
	if len(in.Readings) == 0 || len(in.Readings) > maxRecords {
		return fault.Invalid("readings", "Send 1 to %d readings.", maxRecords)
	}
	list := make([]domain.Reading, 0, len(in.Readings))
	for i, x := range in.Readings {
		at, err := moment(i+1, x.At)
		if err != nil {
			return err
		}
		r := domain.Reading{Signal: x.Signal, At: at, Bad: x.Bad}
		switch string(x.Value) {
		case "true":
			r.V = 1
		case "false":
		case "", "null":
			r.Bad = true
		default:
			if err := json.Unmarshal(x.Value, &r.V); err != nil {
				return fault.Invalid("value", "Record %d: the value must be a number, true, false or null.", i+1)
			}
		}
		list = append(list, r)
	}
	imp, err := s.svc.StoreReadings(c.Actor(), domain.Import{Source: "API", Rows: len(list)}, list)
	return reply(c, imp, err)
}

func (s *server) apiAlarms(c *web.Ctx) error {
	var in struct {
		Alarms []struct {
			Alarm    string `json:"alarm"`
			At       string `json:"at"`
			State    string `json:"state"`
			Priority string `json:"priority"`
			Text     string `json:"text"`
		} `json:"alarms"`
	}
	if err := c.ReadJSON(&in); err != nil {
		return err
	}
	if len(in.Alarms) == 0 || len(in.Alarms) > maxRecords {
		return fault.Invalid("alarms", "Send 1 to %d alarm events.", maxRecords)
	}
	list := make([]domain.AlarmEvent, 0, len(in.Alarms))
	for i, x := range in.Alarms {
		at, err := moment(i+1, x.At)
		if err != nil {
			return err
		}
		if x.Alarm == "" || x.State != "on" && x.State != "off" && x.State != "ack" {
			return fault.Invalid("state", "Record %d: send the alarm and the state on, off or ack.", i+1)
		}
		list = append(list, domain.AlarmEvent{At: at, Code: x.Alarm, State: x.State, Priority: x.Priority, Text: x.Text})
	}
	imp, err := s.svc.StoreAlarms(c.Actor(), domain.Import{Source: "API", Rows: len(list)}, list)
	return reply(c, imp, err)
}

func (s *server) apiImport(c *web.Ctx) error {
	var in struct {
		Source string `json:"source"`
		File   string `json:"file"`
		Text   string `json:"text"`
	}
	if err := c.ReadJSON(&in); err != nil {
		return err
	}
	imp, err := s.svc.ImportCSV(c.Actor(), in.Source, in.File, in.Text)
	if errors.Is(err, store.ErrNotFound) {
		return fault.Invalid("source", "There is no source %s.", in.Source)
	}
	return reply(c, imp, err)
}
