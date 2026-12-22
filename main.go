// Command scada-reporting-portal turns exported control room data into shift reports.
package main

import (
	"log"
	"os"
	"path/filepath"

	"zenvosoft.com/scada-reporting-portal/internal/domain"
	"zenvosoft.com/scada-reporting-portal/internal/handlers"
	"zenvosoft.com/scada-reporting-portal/internal/platform/auth"
	"zenvosoft.com/scada-reporting-portal/internal/platform/web"
	"zenvosoft.com/scada-reporting-portal/ui"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	app, err := web.New(web.Config{
		Name:      "SCADA Reporting Portal",
		Tagline:   "Turns control room data into shift reports that people explain, sign and approve.",
		Accent:    "#0e7490",
		Port:      8027,
		RoleNames: map[string]string{auth.Operator: "Control room operator", auth.Supervisor: "Shift supervisor"},
		Nav: []web.NavItem{
			{Label: "Dashboard", Path: "/dashboard", Role: auth.Viewer},
			{Label: "Reports", Path: "/reports", Role: auth.Viewer},
			{Label: "Period", Path: "/period", Role: auth.Viewer},
			{Label: "Alarms", Path: "/alarms", Role: auth.Viewer},
			{Label: "Signals", Path: "/signals", Role: auth.Viewer},
			{Label: "Imports", Path: "/imports", Role: auth.Viewer},
			{Label: "Report forms", Path: "/forms", Role: auth.Viewer},
			{Label: "Settings", Path: "/settings", Role: auth.Supervisor},
		},
		Templates: ui.Templates,
		Static:    ui.Static,
	})
	if err != nil {
		return err
	}
	folder := os.Getenv("IMPORT_DIR")
	if folder == "" {
		data := os.Getenv("DATA_DIR")
		if data == "" {
			data = "data"
		}
		folder = filepath.Join(data, "import")
	}
	svc := domain.New(app.DB, app.Audit, folder)
	handlers.Register(app, svc)
	app.OnStart(svc.Start)
	return app.Run()
}
