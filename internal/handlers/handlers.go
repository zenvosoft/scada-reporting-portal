// Package handlers connects the web pages and the API to the domain.
package handlers

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"zenvosoft.com/scada-reporting-portal/internal/domain"
	"zenvosoft.com/scada-reporting-portal/internal/platform/auth"
	"zenvosoft.com/scada-reporting-portal/internal/platform/fault"
	"zenvosoft.com/scada-reporting-portal/internal/platform/web"
)

type server struct{ svc *domain.Service }

// Register adds every route of the application.
func Register(app *web.App, svc *domain.Service) {
	s := &server{svc: svc}

	app.Page("GET /dashboard", auth.Viewer, s.dashboard)

	app.Page("GET /reports", auth.Viewer, s.reportList)
	app.Page("GET /reports/{id}", auth.Viewer, s.reportView)
	app.Page("GET /reports/{id}/export.csv", auth.Viewer, s.reportExport)
	app.Page("POST /reports/{id}/entries", auth.Operator, s.reportEntries)
	app.Page("POST /reports/{id}/notes", auth.Operator, s.noteAdd)
	app.Page("POST /reports/{id}/sign", auth.Operator, s.reportSign)
	app.Page("POST /reports/{id}/approve", auth.Supervisor, s.reportApprove)
	app.Page("POST /reports/{id}/reopen", auth.Supervisor, s.reportReopen)
	app.Page("POST /notes/{id}/delete", auth.Operator, s.noteDelete)
	app.Page("GET /versions/{id}", auth.Viewer, s.versionView)

	app.Page("GET /period", auth.Viewer, s.period)
	app.Page("GET /period/export.csv", auth.Viewer, s.periodExport)
	app.Page("GET /alarms", auth.Viewer, s.alarmList)
	app.Page("GET /alarms/export.csv", auth.Viewer, s.alarmExport)

	app.Page("GET /signals", auth.Viewer, s.signalList)
	app.Page("GET /signals/new", auth.Supervisor, s.signalNew)
	app.Page("POST /signals/new", auth.Supervisor, s.signalSave)
	app.Page("GET /signals/import", auth.Supervisor, s.signalImportForm)
	app.Page("POST /signals/import", auth.Supervisor, s.signalImport)
	app.Page("GET /signals/{id}", auth.Viewer, s.signalView)
	app.Page("GET /signals/{id}/readings.csv", auth.Viewer, s.signalExport)
	app.Page("GET /signals/{id}/edit", auth.Supervisor, s.signalEdit)
	app.Page("POST /signals/{id}/edit", auth.Supervisor, s.signalSave)

	app.Page("GET /imports", auth.Viewer, s.importList)
	app.Page("GET /imports/new", auth.Operator, s.importForm)
	app.Page("POST /imports/new", auth.Operator, s.importRun)
	app.Page("GET /imports/{id}", auth.Viewer, s.importView)
	app.Page("GET /sources/new", auth.Supervisor, s.sourceNew)
	app.Page("POST /sources/new", auth.Supervisor, s.sourceSave)
	app.Page("GET /sources/{id}/edit", auth.Supervisor, s.sourceEdit)
	app.Page("POST /sources/{id}/edit", auth.Supervisor, s.sourceSave)
	app.Page("POST /sources/{id}/scan", auth.Operator, s.sourceScan)

	app.Page("GET /forms", auth.Viewer, s.formList)
	app.Page("GET /forms/new", auth.Supervisor, s.formNew)
	app.Page("POST /forms/new", auth.Supervisor, s.formSave)
	app.Page("GET /forms/{id}", auth.Viewer, s.formView)
	app.Page("GET /forms/{id}/edit", auth.Supervisor, s.formEdit)
	app.Page("POST /forms/{id}/edit", auth.Supervisor, s.formSave)
	app.Page("GET /forms/{id}/lines/new", auth.Supervisor, s.lineNew)
	app.Page("POST /forms/{id}/lines/new", auth.Supervisor, s.lineCreate)
	app.Page("GET /lines/{id}/edit", auth.Supervisor, s.lineEdit)
	app.Page("POST /lines/{id}/edit", auth.Supervisor, s.lineUpdate)
	app.Page("POST /lines/{id}/delete", auth.Supervisor, s.lineDelete)

	app.Page("GET /settings", auth.Supervisor, s.settingsForm)
	app.Page("POST /settings", auth.Supervisor, s.settingsSave)

	app.API("POST /api/v1/readings", auth.Operator, s.apiReadings)
	app.API("POST /api/v1/alarms", auth.Operator, s.apiAlarms)
	app.API("POST /api/v1/import", auth.Operator, s.apiImport)
	app.API("GET /api/v1/reports", auth.Viewer, s.apiReports)
}

// recordForm is the data of an add or edit page.
type recordForm struct {
	F      *web.Form
	Title  string
	Action string
	Back   string
}

func formFault(f *web.Form) error {
	if f.OK() {
		return nil
	}
	msgs := make([]string, 0, len(f.Errors))
	for _, m := range f.Errors {
		msgs = append(msgs, m)
	}
	sort.Strings(msgs)
	return fault.Invalid("", "%s", strings.Join(msgs, " "))
}

func path(format string, id int64) string { return fmt.Sprintf(format, id) }

func queryID(c *web.Ctx, name string) int64 {
	id, err := strconv.ParseInt(c.Query(name), 10, 64)
	if err != nil || id < 1 {
		return 0
	}
	return id
}

func exportLink(c *web.Ctx, path string) string {
	if c.R.URL.RawQuery == "" {
		return path
	}
	return path + "?" + c.R.URL.RawQuery
}

func whole(n int64) string { return strconv.FormatInt(n, 10) }

// decimal is for optional numbers whose 0 has a meaning.
func decimal(has bool, v float64) string {
	if !has {
		return ""
	}
	return web.FormatFloat(v)
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func local(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Local().Format("2006-01-02 15:04:05")
}

func filled(c *web.Ctx, names ...string) *web.Form {
	v := map[string]string{}
	for _, n := range names {
		v[n] = c.Query(n)
	}
	return web.NewForm(v)
}

// days reads from and to, both included. The default ends today.
func days(c *web.Ctx, back int, extra ...string) (f *web.Form, from, to time.Time) {
	f = filled(c, append(extra, "from", "to")...)
	from, to = f.Date("from", "From", false), f.Date("to", "To", false)
	if to.IsZero() {
		to = domain.Today()
	}
	if from.IsZero() {
		from = to.AddDate(0, 0, -back)
	}
	if to.Before(from) {
		f.Fail("to", "The end date is before the start date.")
	}
	f.Values.Set("from", web.FormatDate(from))
	f.Values.Set("to", web.FormatDate(to))
	return f, from, to
}

type dashboardPage struct {
	Shift   domain.Shift
	Running []domain.ReportRow
	Sign    []domain.ReportRow
	Approve []domain.ReportRow
	Changed []domain.ReportRow
	Overdue int
	Signals int
	Silent  []domain.SignalRow
	Alarms  domain.AlarmSummary
	Failed  []domain.Import
	NoStart bool // nothing is set up yet
}

func (s *server) dashboard(c *web.Ctx) error {
	var d dashboardPage
	cfg, err := s.svc.Config()
	if err != nil {
		return err
	}
	d.Shift = cfg.Now(time.Now())
	reports, err := s.svc.Reports(0, "", time.Time{}, time.Time{})
	if err != nil {
		return err
	}
	for _, r := range reports {
		switch {
		case r.Running():
			d.Running = append(d.Running, r)
		case r.Status == domain.Draft:
			d.Sign = append(d.Sign, r)
			if r.Overdue() {
				d.Overdue++
			}
		case r.Status == domain.Signed:
			d.Approve = append(d.Approve, r)
		}
		if len(r.Changed) > 0 {
			d.Changed = append(d.Changed, r)
		}
	}
	signals, err := s.svc.Signals("")
	if err != nil {
		return err
	}
	for _, x := range signals {
		if x.Active {
			d.Signals++
		}
		if x.Silent() {
			d.Silent = append(d.Silent, x)
		}
	}
	a, err := s.svc.AlarmLog(d.Shift.From, d.Shift.To, "")
	if err != nil {
		return err
	}
	d.Alarms = a.Summary
	imports, err := s.svc.Imports()
	if err != nil {
		return err
	}
	for _, x := range imports {
		if x.Failed > 0 && time.Since(x.CreatedAt) < 24*time.Hour && len(d.Failed) < 5 {
			d.Failed = append(d.Failed, x)
		}
	}
	d.NoStart = len(reports) == 0
	return c.Render("dashboard", "Dashboard", d)
}

func (s *server) settingsForm(c *web.Ctx) error {
	x, err := s.svc.Config()
	if err != nil {
		return err
	}
	return c.Render("settings", "Settings", web.NewForm(map[string]string{
		"site": x.Site, "shifts": x.Shifts, "sign_hours": whole(x.SignHours), "min_coverage": web.FormatFloat(x.MinCoverage),
		"keep_days": whole(x.KeepDays), "flood": whole(x.Flood),
	}))
}

func (s *server) settingsSave(c *web.Ctx) error {
	f := c.Form()
	in := domain.Settings{
		Site: f.Text("site", "Site", 100, true), Shifts: f.Text("shifts", "Shifts", 600, true),
		SignHours: f.Int("sign_hours", "Hours to sign", 1, 168, true), MinCoverage: f.Float("min_coverage", "Coverage", 0, 100, true),
		KeepDays: f.Int("keep_days", "Days to keep", 14, 1100, true), Flood: f.Int("flood", "Alarm flood", 2, 1000, true),
	}
	if f.OK() {
		err := s.svc.SaveConfig(c.Actor(), in)
		if err == nil {
			return c.Redirect("/settings", "ok", "Settings saved.")
		}
		if !f.Absorb(err) {
			return err
		}
	}
	return c.RenderInvalid("settings", "Settings", f)
}
