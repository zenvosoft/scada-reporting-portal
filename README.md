# SCADA Reporting Portal

Turns the exported data of a control system into shift reports. It calculates the figures, shows how
complete the data was, collects the notes of the shift, and takes the report through signature and approval.

**Status:** compiled with Go 1.27.5 and checked on Windows on 22 December 2026 by an automated run
through its pages, forms and API with test data. It was not tested with the exports of a real control
system, and it has not been used in production: compare its figures with your present reports first.

## Features

- **Import** of CSV files from a folder, by upload, by pasting, or through the API. Each source has its own
  column layout, separator, time format and number format. Importing a file twice does no harm.
- **Signals** are measured values, rates, meters or on/off states. The kind decides what can be calculated.
- **Report forms** made of lines with a formula, a unit, decimals and a target. Lines without a formula are
  entered by hand.
- **A report for every shift** appears by itself. Shifts can have any start times and can pass midnight.
- **Data gaps** are visible: each figure shows for which share of the shift there were usable readings.
- **Explanations are required** for figures outside the target, with gaps or without a value, and for each
  calculated value that somebody replaces.
- **Signature and approval** by two different people. A signature fixes the figures.
- **Later data** does not change a signed report. It marks the report and names the lines that would differ.
  A supervisor can open it again. The earlier signed version stays readable.
- **Notes** of the shift. Handover notes also appear in the next report.
- **Alarms**: how many came, which came most often, how long they were active, and alarm floods.
- **Period view** with all signed figures side by side, a chart, and CSV export.

<!-- included -->
## Included in the application

- Setup page that creates the first administrator with a one-time code from the console
- Users with four roles, password change and an administrator page to manage them
- API tokens with their own role, which can be revoked at any time
- Audit trail of changes, with who, when and what
- Download of a backup of all records from the browser
- Pages that adapt to phones, tablets and wide screens, and a print layout
- One program file with all pages inside: no database server, no Node.js, no Docker, no third-party packages
<!-- /included -->

## Run it

Needs Go 1.24 or later. There are no other dependencies.

    go run .

Open http://127.0.0.1:8027. On the first start, the console prints a setup code for creating the
administrator.

| Variable | Default | Purpose |
| --- | --- | --- |
| `ADDR` | `127.0.0.1:8027` | Address to listen on. Use `0.0.0.0:8027` to reach it from other computers |
| `DATA_DIR` | `data` | Folder for the database. Back it up, or use "Download backup" |
| `IMPORT_DIR` | `data/import` | Folder in which each source has its own folder for files |
| `TLS_CERT`, `TLS_KEY` | empty | Certificate files for HTTPS |
| `COOKIE_SECURE` | empty | Set to `true` behind an HTTPS proxy |

## Set up

1. Settings: enter the shifts, one per line, such as `06:00 Early`.
2. Add the signals with the names they have in the export. You can paste a list.
3. Add a source for each kind of export file.
4. Add a report form and its lines.
5. Let the control system write its export to the folder of the source. The portal reads the folder every
   30 seconds, waits until a file has not changed for 5 seconds, and moves it to `done` or `failed`.

A file can look like this. The quality column is optional:

    Time,Signal,Value,Quality
    2026-12-22 06:00:00,FT-101.PV,50.2,Good
    2026-12-22 06:00:00,P-101.RUN,on,Good

or like this:

    Time;FT-101.PV;TT-201.PV
    22.12.2026 06:00:00;50,2;81,4

An alarm log has the columns time, alarm, state, priority and text.

## Rules and formulas

A reading is valid until the next one, but at most for the longest gap that is set for its signal.

| Function | Result |
| --- | --- |
| `avg(X)` | Sum of value × time valid ÷ time with usable readings |
| `min(X)`, `max(X)`, `last(X)` | Lowest, highest and last value |
| `total(X)` | Rate: sum of value × time valid. Meter: sum of its steps |
| `hours(X)`, `starts(X)` | Hours on, and number of changes from off to on |
| `above(X, 80)`, `below(X, 20)` | Hours above or below a limit |
| `coverage(X)` | Time with usable readings ÷ length of the shift × 100 |
| `[CODE]` | Result of an earlier line |

- The value at the start of a shift is the last reading before it. For a meter, the first step in a shift
  is counted from that reading. The portal searches up to 48 hours back.
- If a meter goes down, it was set to 0 and its new reading is counted. If you entered its highest reading
  and it was in the last tenth before it, the meter is counted on from there.
- An average uses only the time with usable readings, so it says nothing about the gaps. A total does not
  fill gaps either: a rate counts as 0 there.
- A corrected value is also used by later lines that refer to it.
- The target is compared with the rounded value that the report shows.
- Changes to a form or a signal act on all reports that are not signed, also on older ones.
- Alarm flood: a period of 10 minutes, counted from the start of the shift, with at least as many new alarms
  as in the settings. The default of 10 is only a starting point: use the limit of your own alarm rules.
- Signed in time = reports signed within the hours in the settings ÷ ended shifts × 100. After a report was
  opened again, its new signature counts.

<!-- pages -->
## Pages

| Page | Address | Lowest role |
|---|---|---|
| Dashboard | `/dashboard` | Viewer |
| Reports | `/reports` | Viewer |
| Period | `/period` | Viewer |
| Alarms | `/alarms` | Viewer |
| Signals | `/signals` | Viewer |
| Imports | `/imports` | Viewer |
| Report forms | `/forms` | Viewer |
| Settings | `/settings` | Shift supervisor |
| Users | `/admin/users` | Administrator |
| API tokens | `/admin/tokens` | Administrator |
| Audit trail | `/admin/audit` | Administrator |
| Download backup | `/admin/backup` | Administrator |
| Public start page | `/` | none |
| Health check | `/healthz` | none |
<!-- /pages -->

## Roles

| Role | Can do |
| --- | --- |
| Viewer | Read everything |
| Control room operator | Also import, enter values and notes, sign, and use the writing API |
| Shift supervisor | Also approve, open reports again, and manage signals, sources, forms and settings |
| Administrator | Also manage users, API tokens, the audit trail and backups |

## API

An administrator creates tokens under "API tokens". A program that sends data needs an operator token.

    curl -X POST http://127.0.0.1:8027/api/v1/readings -H "Authorization: Bearer TOKEN" \
      -d '{"readings":[{"signal":"FT-101.PV","at":"2026-12-22T06:00:00Z","value":50.2}]}'

    curl -X POST http://127.0.0.1:8027/api/v1/alarms -H "Authorization: Bearer TOKEN" \
      -d '{"alarms":[{"alarm":"P-TRIP","at":"2026-12-22T06:10:00Z","state":"on","priority":"High","text":"Pump tripped"}]}'

    curl -X POST http://127.0.0.1:8027/api/v1/import -H "Authorization: Bearer TOKEN" \
      -d '{"source":"EXPORT","file":"early.csv","text":"2026-12-22 06:00:00,FT-101.PV,50.2\n"}'

    curl -H "Authorization: Bearer TOKEN" "http://127.0.0.1:8027/api/v1/reports?form=BOILER&from=2026-12-01&to=2026-12-22"

Values are numbers, `true`, `false`, or `null` for a bad reading; `"bad":true` also marks a reading as bad.
Alarm states are `on`, `off` and `ack`. The answer names unknown signals and signed reports that would
change. Reports have results only after the signature.

<!-- endpoints -->
### All API endpoints

| Method | Address | Lowest role |
|---|---|---|
| POST | `/api/v1/readings` | Control room operator |
| POST | `/api/v1/alarms` | Control room operator |
| POST | `/api/v1/import` | Control room operator |
| GET | `/api/v1/reports` | Viewer |
<!-- /endpoints -->

## Limits

- There is no direct connection to a control system: no OPC UA, OPC HDA, Modbus or database driver. The
  data comes as files or through the API.
- This is a reporting tool. It does not show live process states, does not replace the alarm display, and
  must not be used for control or safety decisions.
- The signature is the action of a signed-in user, recorded with name and time. It is not a qualified
  electronic signature, and no compliance with a regulation is claimed.
- Reports are printed from the browser. There is no PDF file and no sending by email.
- Readings, alarms and import records are deleted after the days in the settings. Signed reports stay, but
  a report whose readings are gone cannot be opened again or calculated.
- The database, with all readings, is held in memory. It is meant for minute or hourly values of some
  hundred signals, not for raw data every second. One server process per data folder.

<!-- zenvosoft -->
## Data and security

- Data is stored in the data folder. Every change is written to disk before it is confirmed, and replayed after a crash.
- Passwords are stored as salted PBKDF2-SHA256 hashes with 600,000 rounds. API tokens are stored as hashes only.
- Sign-in is blocked for a few minutes after repeated wrong passwords, and sessions end after 12 hours.
- Forms are protected against cross-site requests, and pages are sent with a content security policy.
- The server listens on this computer only until you change `ADDR`. Turn on HTTPS before you use it over a network.
- To restore the records, save the backup as `snapshot.json` in an empty data folder and start the application. Files that the application keeps outside its records, where it has any, must be copied separately.

## Project layout

    main.go                 settings and start
    internal/domain/        records, business rules and calculations
    internal/handlers/      pages, forms, CSV exports and JSON API
    internal/platform/      storage, sign-in, audit trail and web server
    ui/templates/           HTML pages
    ui/static/              styles

Build one program file with `go build -trimpath -o bin/ .`

## About Zenvosoft

[Zenvosoft](https://www.zenvosoft.com) provides engineering and technology services for small and medium
businesses, with 20+ years of experience in software, automation and IT projects. We start with the work
your team does today, agree on a measurable result, and hand over code and documentation your team can maintain.

**What we do**

- [AI engineering](https://www.zenvosoft.com/services/ai-solutions)
- [Factory automation](https://www.zenvosoft.com/services/factory-automation)
- [Custom software](https://www.zenvosoft.com/services/custom-software-development)
- [Business automation](https://www.zenvosoft.com/services/business-process-automation)
- [Cloud and DevOps](https://www.zenvosoft.com/services/cloud-devops)
- [Data and analytics](https://www.zenvosoft.com/services/data-engineering-analytics)
- [Managed IT and security](https://www.zenvosoft.com/services/managed-it-cybersecurity)
- [Digital platforms](https://www.zenvosoft.com/services/commerce-digital-platforms)
- [SEO, technical SEO and AEO](https://www.zenvosoft.com/services/seo-technical-seo-aeo)

## Contact

Do you want this application adapted to your site, connected to your machines or ERP, or installed for you?

- Contact page: https://www.zenvosoft.com/contact
- Email: [hello@zenvosoft.com](mailto:hello@zenvosoft.com)
- Website: https://www.zenvosoft.com

## Contributors

Designed, written and maintained by **Zenvosoft**.

Copyright 2026 Zenvosoft.
<!-- /zenvosoft -->
