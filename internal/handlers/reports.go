package handlers

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"zenvosoft.com/scada-reporting-portal/internal/domain"
	"zenvosoft.com/scada-reporting-portal/internal/platform/auth"
	"zenvosoft.com/scada-reporting-portal/internal/platform/fault"
	"zenvosoft.com/scada-reporting-portal/internal/platform/web"
)

var statuses = []web.Option{{Value: domain.Draft, Label: "To sign"}, {Value: domain.Signed, Label: "To approve"}, {Value: domain.Approved, Label: "Approved"}, {Value: "changed", Label: "Later data"}}

func (s *server) formOptions() ([]web.Option, error) {
	forms, err := s.svc.Forms()
	out := make([]web.Option, 0, len(forms))
	for _, x := range forms {
		out = append(out, web.Option{Value: web.IDString(x.ID), Label: x.Code + " " + x.Name})
	}
	return out, err
}

type reportListPage struct {
	F        *web.Form
	Forms    []web.Option
	Statuses []web.Option
	Rows     []domain.ReportRow
	Pager    web.Pager
}

func (s *server) reportList(c *web.Ctx) error {
	f, from, to := days(c, 30, "form", "status")
	d := reportListPage{F: f, Statuses: statuses}
	var err error
	if d.Forms, err = s.formOptions(); err != nil {
		return err
	}
	rows, err := s.svc.Reports(queryID(c, "form"), c.Query("status"), from, to)
	if err != nil {
		return err
	}
	d.Rows, d.Pager = web.Paginate(c, rows, 30)
	return c.Render("reports", "Reports", d)
}

// lineRow is one line of a report with what is in its input fields.
type lineRow struct {
	domain.Result
	Head  bool // the first line of a section
	Entry string
	Note  string
}

type reportPage struct {
	domain.ReportPage
	F      *web.Form // values and remarks
	N      *web.Form // a new note
	Rows   []lineRow
	Topics []web.Option
	Edit   bool
}

func (s *server) reportData(c *web.Ctx, id int64) (reportPage, error) {
	p, err := s.svc.ReportByID(id)
	if err != nil {
		return reportPage{}, err
	}
	d := reportPage{ReportPage: p, F: web.NewForm(nil), Edit: p.Status == domain.Draft && c.User.Can(auth.Operator)}
	at := time.Now()
	if !p.Running() {
		at = p.To
	}
	d.N = web.NewForm(map[string]string{"at": web.FormatDateTime(at)})
	for _, t := range domain.Topics {
		d.Topics = append(d.Topics, web.Option{Value: t, Label: t})
	}
	section := ""
	for i, x := range p.Results {
		r := lineRow{Result: x, Head: x.Section != section || i == 0 && x.Section != "", Note: x.Remark}
		if x.OK && (x.Corrected || x.Formula == "") {
			r.Entry = web.FormatFloat(x.Value)
		}
		section = x.Section
		d.Rows = append(d.Rows, r)
	}
	return d, nil
}

func (d reportPage) title() string {
	return fmt.Sprintf("%s %s %s", d.Form.Code, web.FormatDate(d.Day), d.Shift)
}

func (s *server) reportView(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	d, err := s.reportData(c, id)
	if err != nil {
		return err
	}
	return c.Render("report", d.title(), d)
}

func (s *server) reportEntries(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	d, err := s.reportData(c, id)
	if err != nil {
		return err
	}
	f := c.Form()
	version := f.Int("version", "Version", 1, 1<<62, true)
	var in []domain.Entry
	for i := range d.Rows {
		x := &d.Rows[i]
		value, remark := "value-"+whole(x.LineID), "remark-"+whole(x.LineID)
		if !f.Values.Has(value) {
			continue // a line that was added after the page was loaded
		}
		e := domain.Entry{LineID: x.LineID, Value: f.Float(value, x.Label, -1e15, 1e15, false), Remark: f.Text(remark, "The remark of "+x.Label, 300, false)}
		e.HasValue = f.Get(value) != ""
		x.Entry, x.Note = f.Get(value), f.Get(remark)
		in = append(in, e)
	}
	if err := formFault(f); err != nil {
		f.Absorb(err)
	} else if err := s.svc.SaveEntries(c.Actor(), id, version, in); err == nil {
		return c.Redirect(path("/reports/%d", id), "ok", "Entries saved.")
	} else if !f.Absorb(err) {
		return err
	}
	d.F = f
	return c.RenderInvalid("report", d.title(), d)
}

func (s *server) noteAdd(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	f := c.Form()
	n := domain.Note{At: f.DateTime("at", "Time", true), Topic: f.Text("topic", "Topic", 30, true), Text: f.Text("text", "Text", 1000, true)}
	if f.OK() {
		err := s.svc.AddNote(c.Actor(), id, n)
		if err == nil {
			return c.Redirect(path("/reports/%d", id), "ok", "Note added.")
		}
		if !f.Absorb(err) {
			return err
		}
	}
	d, err := s.reportData(c, id)
	if err != nil {
		return err
	}
	d.N = f
	return c.RenderInvalid("report", d.title(), d)
}

func (s *server) noteDelete(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	report, err := s.svc.DeleteNote(c.Actor(), id, c.User.Can(auth.Supervisor))
	if err != nil {
		return err
	}
	return c.Redirect(path("/reports/%d", report), "ok", "Note removed.")
}

func (s *server) reportSign(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	if err := s.svc.Sign(c.Actor(), id); err != nil {
		return err
	}
	return c.Redirect(path("/reports/%d", id), "ok", "Report signed. Its figures are fixed now.")
}

func (s *server) reportApprove(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	if err := s.svc.Approve(c.Actor(), id); err != nil {
		return err
	}
	return c.Redirect(path("/reports/%d", id), "ok", "Report approved.")
}

func (s *server) reportReopen(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	f := c.Form()
	reason := f.Text("reason", "Reason", 300, true)
	if err := formFault(f); err != nil {
		return err
	}
	if err := s.svc.Reopen(c.Actor(), id, reason); err != nil {
		return err
	}
	return c.Redirect(path("/reports/%d", id), "ok", "The report is a draft again. The signed version is kept.")
}

func (s *server) reportExport(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	p, err := s.svc.ReportByID(id)
	if err != nil {
		return err
	}
	rows := make([][]string, 0, len(p.Results))
	for _, x := range p.Results {
		rows = append(rows, []string{x.Section, x.Label, x.Text(), x.Unit, x.Target, web.FormatFloat(x.Coverage), strconv.FormatBool(x.Corrected), x.Problem, x.Remark})
	}
	name := fmt.Sprintf("%s-%s-%s.csv", p.Form.Code, web.FormatDate(p.Day), strings.ReplaceAll(p.Status, " ", "-"))
	return c.CSV(name, []string{"section", "line", "value", "unit", "target", "coverage_percent", "corrected", "problem", "remark"}, rows)
}

func (s *server) versionView(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	d, err := s.svc.VersionByID(id)
	if err != nil {
		return err
	}
	return c.Render("version", fmt.Sprintf("Revision %d", d.Revision), d)
}

type periodPage struct {
	domain.Period
	F      *web.Form
	Forms  []web.Option
	Export string
	Line   *domain.Column // drawn as a chart
	Points []web.Point
}

func (s *server) periodData(c *web.Ctx) (periodPage, error) {
	f, from, to := days(c, 6, "form", "line")
	d := periodPage{F: f, Export: exportLink(c, "/period/export.csv")}
	var err error
	if d.Forms, err = s.formOptions(); err != nil || len(d.Forms) == 0 {
		return d, err
	}
	id := queryID(c, "form")
	if id == 0 {
		id, _ = strconv.ParseInt(d.Forms[0].Value, 10, 64) // made from a number just above
		f.Values.Set("form", d.Forms[0].Value)
	}
	if to.Sub(from) > 367*24*time.Hour {
		f.Fail("to", "Choose at most one year.")
		return d, nil
	}
	if d.Period, err = s.svc.Period(id, from, to); err != nil {
		return d, err
	}
	for i := range d.Columns {
		if d.Columns[i].ID != queryID(c, "line") {
			continue
		}
		d.Line = &d.Columns[i]
		for _, r := range d.Rows {
			if v := r.Cells[i]; v.OK {
				d.Points = append(d.Points, web.Point{Label: r.Day.Local().Format("02 Jan") + " " + r.Shift, Value: v.Value, Text: v.Text()})
			}
		}
	}
	return d, nil
}

func (s *server) period(c *web.Ctx) error {
	d, err := s.periodData(c)
	if err != nil {
		return err
	}
	return c.Render("period", "Period", d)
}

func (s *server) periodExport(c *web.Ctx) error {
	d, err := s.periodData(c)
	if err != nil {
		return err
	}
	head := []string{"day", "shift", "status"}
	for _, x := range d.Columns {
		head = append(head, strings.TrimSpace(x.Label+" "+x.Unit))
	}
	rows := make([][]string, 0, len(d.Rows))
	for _, r := range d.Rows {
		row := []string{web.FormatDate(r.Day), r.Shift, r.Status}
		for _, v := range r.Cells {
			row = append(row, v.Text())
		}
		rows = append(rows, row)
	}
	return c.CSV("period.csv", head, rows)
}

type alarmPage struct {
	F       *web.Form
	Summary domain.AlarmSummary
	Rows    []domain.Alarm
	Pager   web.Pager
	Export  string
}

func (s *server) alarmList(c *web.Ctx) error {
	f, from, to := days(c, 1, "q")
	a, err := s.svc.AlarmLog(from, to.AddDate(0, 0, 1), c.Query("q"))
	if err != nil {
		return err
	}
	d := alarmPage{F: f, Summary: a.Summary, Export: exportLink(c, "/alarms/export.csv")}
	d.Rows, d.Pager = web.Paginate(c, a.Rows, 50)
	return c.Render("alarms", "Alarms", d)
}

func (s *server) alarmExport(c *web.Ctx) error {
	_, from, to := days(c, 1)
	a, err := s.svc.AlarmLog(from, to.AddDate(0, 0, 1), c.Query("q"))
	if err != nil {
		return err
	}
	rows := make([][]string, 0, len(a.Rows))
	for _, x := range a.Rows {
		rows = append(rows, []string{x.Code, x.Text, x.Priority, local(x.From), local(x.Ack), local(x.To)})
	}
	return c.CSV("alarms.csv", []string{"alarm", "text", "priority", "came", "acknowledged", "went"}, rows)
}

func (s *server) apiReports(c *web.Ctx) error {
	f, from, to := days(c, 6)
	if err := formFault(f); err != nil {
		return err
	}
	if to.Sub(from) > 367*24*time.Hour {
		return fault.Invalid("to", "Ask for at most one year.")
	}
	var form int64
	if code := c.Query("form"); code != "" {
		forms, err := s.svc.Forms()
		if err != nil {
			return err
		}
		for _, x := range forms {
			if strings.EqualFold(x.Code, code) {
				form = x.ID
			}
		}
		if form == 0 {
			return fault.Invalid("form", "There is no form %s.", code)
		}
	}
	rows, err := s.svc.Reports(form, c.Query("status"), from, to)
	if err != nil {
		return err
	}
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		results := make([]map[string]any, 0, len(r.Results)) // empty until signed
		for _, x := range r.Results {
			m := map[string]any{"code": x.Code, "line": x.Label, "unit": x.Unit, "coverage": x.Coverage, "corrected": x.Corrected, "outside_target": x.Outside, "remark": x.Remark, "value": nil}
			if x.OK {
				m["value"] = x.Value
			}
			results = append(results, m)
		}
		out = append(out, map[string]any{
			"id": r.ID, "form": r.Form.Code, "day": web.FormatDate(r.Day), "shift": r.Shift, "from": stamp(r.From), "to": stamp(r.To),
			"status": r.Status, "revision": r.Revision, "signed_by": r.SignedBy, "approved_by": r.ApprovedBy, "later_data": len(r.Changed) > 0, "results": results,
		})
	}
	return c.JSON(200, map[string]any{"reports": out})
}
