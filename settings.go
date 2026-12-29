package texting

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// settingRow is one module setting as the core returns it, defaults included.
type settingRow struct {
	Key     string   `json:"key"`
	Label   string   `json:"label"`
	Type    string   `json:"type"`
	Default string   `json:"default"`
	Options []string `json:"options"`
	Value   string   `json:"value"`
	Help    string   `json:"help"`
}

// settingHelp is the admin page's help line for each setting.
var settingHelp = map[string]string{
	"texting_on":                "Nothing is sent and no reminder goes until this is on. Texts still come in.",
	"provider":                  "The linked provider module that sends. Texts come in from every linked provider.",
	"require_consent":           "Hold a staff text to a number with no consent on record until someone records how the client agreed. Automated texts aren't sent.",
	"inbound_counts_as_consent": "When a client texts the firm first, record that as consent so replies go at once.",
	"stop_reply":                "Sent once when a number texts STOP. {firm_name} is the firm's name.",
	"start_reply":               "Sent when a number texts START, UNSTOP or YES.",
	"help_reply":                "Sent when a number texts HELP.",
	"quiet_hours_start":         "Automated texts due after this time wait until quiet hours end. 24-hour time, like 20:00.",
	"quiet_hours_end":           "Quiet hours end at this time the next morning. 24-hour time, like 08:00.",
	"event_reminders_on":        "Text the matter's primary client before client meetings and court dates.",
	"reminder_event_kinds":      "Calendar event kinds that get reminders, separated by commas. List only kinds the client can see in the client portal, since each reminder texts the event to the client.",
	"event_reminder_offsets":    "How long before the event each reminder goes, like 1d,2h. d is days, h hours, m minutes.",
	"event_reminder_text":       "{event_label} is the event's client-facing title. {date}, {time} and {location_part} come from the event.",
	"invoice_sent_notice_on":    "Text the client when an invoice is sent. The invoice email already goes.",
	"invoice_sent_text":         "{number}, {balance}, {due_date} and the portal {link} come from the invoice.",
	"invoice_reminders_on":      "Text the client about an unpaid invoice at each offset while its balance is over zero. Off until you turn it on. Only a client who agreed to texts gets one.",
	"invoice_reminder_offsets":  "Days from the due date, like -3d,0d,7d. A minus sign means before the due date.",
	"invoice_reminder_text":     "{number}, {balance}, {due_date} and the portal {link} come from the invoice.",
	"plan_offered_notice_on":    "Text the client the review link when a payment plan is offered.",
	"plan_offered_text":         "{link} is the client portal's plan review address.",
	"plan_failed_notice_on":     "Text the client the update link when a plan payment fails.",
	"plan_failed_text":          "{link} is the client portal's payment method address.",
	"unmatched_media_days":      "Pictures on a conversation that isn't linked to a matter are deleted after this many days. Pictures on a matter are never deleted.",
	"unlinked_text_days":        "Texts and pictures still on no matter this many days after they arrived are deleted as spam. Texts on a matter are never deleted.",
	"outbound_file_hours":       "A sent text is filed on its matter when the provider reports it delivered or failed, or after this many hours if no final status comes. A later status is filed as an update.",
	"attach_only_shared_files":  "Only files shared with the client can be attached to a text.",
	"secure_warning_text":       "Shown above every compose box.",
	"inbox_keep_days":           "Raw provider deliveries are kept this many days after they're worked.",
}

type settingsKey struct{}

// settings reads the module's settings, once per request when ctx caches them.
func (s *Server) settings(ctx context.Context) (map[string]string, []settingRow, error) {
	if c, ok := ctx.Value(settingsKey{}).(*settingsCache); ok && c.rows != nil {
		return c.values, c.rows, nil
	}
	var rows []settingRow
	if err := s.call(ctx, http.MethodGet, "/api/v1/modules/"+ID+"/settings", "", nil, &rows); err != nil {
		return nil, nil, err
	}
	values := map[string]string{}
	for i := range rows {
		values[rows[i].Key] = rows[i].Value
		rows[i].Help = settingHelp[rows[i].Key]
	}
	if c, ok := ctx.Value(settingsKey{}).(*settingsCache); ok {
		c.values, c.rows = values, rows
	}
	return values, rows, nil
}

type settingsCache struct {
	values map[string]string
	rows   []settingRow
}

func withSettingsCache(ctx context.Context) context.Context {
	return context.WithValue(ctx, settingsKey{}, &settingsCache{})
}

func on(values map[string]string, key string) bool {
	v := strings.ToLower(strings.TrimSpace(values[key]))
	return v == "true" || v == "on" || v == "1" || v == "yes"
}

func intSetting(values map[string]string, key string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(values[key]))
	if err != nil || n < zero {
		return zero, unprocessable("The setting " + key + " isn't a whole number. Fix it on the Texting admin tab.")
	}
	return n, nil
}

// clockTime parses HH:MM into minutes after midnight.
func clockTime(raw string) (int, bool) {
	h, m, ok := strings.Cut(strings.TrimSpace(raw), ":")
	if !ok {
		return zero, false
	}
	hh, err1 := strconv.Atoi(h)
	mm, err2 := strconv.Atoi(m)
	if err1 != nil || err2 != nil || hh < zero || hh >= hoursPerDay || mm < zero || mm >= minutesPerHour {
		return zero, false
	}
	return hh*minutesPerHour + mm, true
}

// quietUntil reports whether t falls in quiet hours in loc and, if so, when they end.
func quietUntil(values map[string]string, t time.Time, loc *time.Location) (time.Time, bool, error) {
	start, ok1 := clockTime(values["quiet_hours_start"])
	end, ok2 := clockTime(values["quiet_hours_end"])
	if !ok1 || !ok2 {
		return time.Time{}, false, unprocessable("Quiet hours aren't set as HH:MM. Fix them on the Texting admin tab.")
	}
	if start == end {
		return time.Time{}, false, nil
	}
	local := t.In(loc)
	mins := local.Hour()*minutesPerHour + local.Minute()
	day := time.Date(local.Year(), local.Month(), local.Day(), zero, zero, zero, zero, loc)
	at := func(d time.Time, m int) time.Time {
		return time.Date(d.Year(), d.Month(), d.Day(), m/minutesPerHour, m%minutesPerHour, zero, zero, loc)
	}
	if start < end {
		if mins >= start && mins < end {
			return at(day, end), true, nil
		}
		return time.Time{}, false, nil
	}
	// Quiet hours cross midnight.
	if mins >= start {
		return at(day.AddDate(zero, zero, one), end), true, nil
	}
	if mins < end {
		return at(day, end), true, nil
	}
	return time.Time{}, false, nil
}

// offset is one reminder offset: a signed duration and the key it is stored under.
type offset struct {
	Key string
	D   time.Duration
}

// parseOffsets reads "1d,2h" or "-3d,0d,7d": a sign, a whole number and d, h or m.
func parseOffsets(raw string) ([]offset, error) {
	out := []offset{}
	for _, part := range strings.Split(raw, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		if p == "" {
			continue
		}
		sign := time.Duration(one)
		body := p
		if strings.HasPrefix(body, "-") {
			sign, body = -sign, body[one:]
		} else if strings.HasPrefix(body, "+") {
			body = body[one:]
		}
		if len(body) < two {
			return nil, unprocessable("The offset " + part + " isn't a number and a unit like 1d or 2h.")
		}
		n, err := strconv.Atoi(body[:len(body)-one])
		if err != nil || n < zero {
			return nil, unprocessable("The offset " + part + " isn't a number and a unit like 1d or 2h.")
		}
		var unit time.Duration
		switch body[len(body)-one] {
		case 'd':
			unit = oneDay
		case 'h':
			unit = oneHour
		case 'm':
			unit = oneMinute
		default:
			return nil, unprocessable("The offset " + part + " needs the unit d, h or m.")
		}
		key := body
		if sign < time.Duration(zero) {
			key = "-" + body
		}
		out = append(out, offset{Key: key, D: sign * time.Duration(n) * unit})
	}
	return out, nil
}

// checkSettings refuses values the module can't use, with a sentence for the admin.
func checkSettings(in map[string]string) error {
	for _, k := range []string{"quiet_hours_start", "quiet_hours_end"} {
		if v, ok := in[k]; ok {
			if _, good := clockTime(v); !good {
				return unprocessable("Quiet hours need 24-hour time like 20:00.")
			}
		}
	}
	for _, k := range []string{"event_reminder_offsets", "invoice_reminder_offsets"} {
		if v, ok := in[k]; ok {
			if _, err := parseOffsets(v); err != nil {
				return err
			}
		}
	}
	for _, k := range []string{"unmatched_media_days", "unlinked_text_days", "inbox_keep_days"} {
		if v, ok := in[k]; ok {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err != nil || n < one {
				return unprocessable("Days must be a whole number of at least 1.")
			}
		}
	}
	if v, ok := in["outbound_file_hours"]; ok {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err != nil || n < one {
			return unprocessable("Hours before a sent text is filed must be a whole number of at least 1.")
		}
	}
	for _, k := range []string{"plan_offered_text", "plan_failed_text", "invoice_sent_text", "invoice_reminder_text"} {
		if v, ok := in[k]; ok && !strings.Contains(v, "{link}") {
			return unprocessable("The " + strings.ReplaceAll(k, "_", " ") + " needs {link} where the client portal address goes.")
		}
	}
	return nil
}

// fill replaces {name} placeholders.
func fill(tmpl string, vars map[string]string) string {
	for k, v := range vars {
		tmpl = strings.ReplaceAll(tmpl, "{"+k+"}", v)
	}
	return tmpl
}

func listSetting(raw string) []string {
	out := []string{}
	for _, p := range strings.Split(raw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
