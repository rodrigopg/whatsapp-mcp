package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func getZone(mux http.Handler, target, zone, panelKey string) string {
	r := httptest.NewRequest("GET", target, nil)
	r.Host = "wa.example.test"
	r.Header.Set("Cookie", tzCookie+"="+zone+"; "+panelCookie+"="+panelKey)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w.Body.String()
}

func TestPanelZoneCookie(t *testing.T) {
	for zone, want := range map[string]string{
		"Europe/Moscow": "Europe/Moscow", "America/Argentina/Buenos_Aires": "America/Argentina/Buenos_Aires", "UTC": "UTC", "Etc/GMT+3": "Etc/GMT+3",
		"": "BRT", "Local": "BRT", "Mars/Base": "BRT", "../../etc/passwd": "BRT", "/etc/localtime": "BRT", "Europe/../UTC": "BRT", strings.Repeat("A", 65): "BRT",
	} {
		r := httptest.NewRequest("GET", "/status", nil)
		r.Header.Set("Cookie", tzCookie+"="+zone)
		if got := panelZone(r).String(); got != want {
			t.Errorf("zone cookie %q = %s, want %s", zone, got, want)
		}
	}
	winter := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	for zone, want := range map[string]string{"Europe/Moscow": "Europe/Moscow (UTC+3)", "Asia/Kolkata": "Asia/Kolkata (UTC+5:30)", "UTC": "UTC (UTC+0)", "Asia/Tokyo": "Asia/Tokyo (UTC+9)", "Pacific/Kiritimati": "Pacific/Kiritimati (UTC+14)"} {
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Fatal(err)
		}
		if got := zoneLabel(winter.In(loc)); got != want {
			t.Errorf("label = %q, want %q", got, want)
		}
	}
	if got := zoneLabel(winter.In(brt)); got != "BRT (UTC-3)" {
		t.Errorf("default label = %q", got)
	}
}

func TestPanelTimesInBrowserZone(t *testing.T) {
	at := time.Date(2026, 11, 21, 22, 30, 5, 0, time.UTC)
	p, _, mux := testPanel("secret-token", statusInfo{Connected: true, LastMsg: "x", LastMsgAt: at})
	p.diag = &diagResult{OK: true, At: at}
	lastAPIUnix.Store(at.Unix())
	defer lastAPIUnix.Store(0)
	b := getZone(mux, "/status", "Europe/Moscow", p.cookieValue())
	for _, want := range []string{"22/11 01:30:05", "<dd>22/11 01:30</dd>", "às 01:30.", "Europe/Moscow (UTC&#43;3)"} {
		if !strings.Contains(b, want) {
			t.Errorf("the page in Moscow time lacks %q", want)
		}
	}
	if b := getZone(mux, "/status", "nope!", p.cookieValue()); !strings.Contains(b, "21/11 19:30:05") || !strings.Contains(b, "BRT (UTC-3)") {
		t.Error("without a usable zone the page must stay in BRT")
	}
	_, _, mux = testPanel("secret-token", statusInfo{LoggedOutAt: at})
	if b := getZone(mux, "/status", "Asia/Kolkata", ""); !strings.Contains(b, "22/11 às 04:00") {
		t.Error("the unlink time is not in the browser's zone")
	}
}

// Days and hours follow the zone, including one with a 45-minute offset and a summer-time change.
func TestInsightsInBrowserZone(t *testing.T) {
	db := insightsDB(t)
	for i, ts := range []string{"2026-11-21T18:20:00Z", "2026-10-24T23:30:00Z", "2026-10-25T23:30:00Z"} {
		if _, err := db.Exec(`INSERT INTO messages (id, chat_jid, sender, content, timestamp, is_from_me) VALUES (?, '5511900003333@s.whatsapp.net', 'x', 'oi', ?, 0)`, string(rune('a'+i))+"-tz", ts); err != nil {
			t.Fatal(err)
		}
	}
	counts := func(zone string) (map[string]int, [7][24]int) {
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Fatal(err)
		}
		in, err := loadInsights(db, 90, insightsNow, "pt", loc)
		if err != nil {
			t.Fatal(err)
		}
		days := map[string]int{}
		for _, d := range in.Daily {
			days[d.Label] = d.Rec
		}
		return days, in.Heat
	}
	if days, heat := counts("Asia/Kathmandu"); days["22/11"] != 1 || heat[6][0] != 1 { // 18:20Z is 00:05 on Sunday
		t.Errorf("Kathmandu: 22/11 = %d, Sunday 00h = %d", days["22/11"], heat[6][0])
	}
	if days, heat := counts("Europe/Berlin"); days["25/10"] != 1 || days["26/10"] != 1 || heat[6][1] != 1 || heat[0][0] != 1 { // UTC+2, then UTC+1
		t.Errorf("Berlin: 25/10 = %d, 26/10 = %d, Sunday 01h = %d, Monday 00h = %d", days["25/10"], days["26/10"], heat[6][1], heat[0][0])
	}
}

// The page that shows a new key is a POST answer: reloading it would generate another key.
func TestZoneScriptOnEveryPageButTheNewKey(t *testing.T) {
	p, _, mux := testPanel("secret-token", statusInfo{})
	const mark = `c="panel_tz="+z`
	for _, path := range []string{"/status", "/status/settings", "/status/insights"} {
		if !strings.Contains(getZone(mux, path, "", p.cookieValue()), mark) {
			t.Errorf("%s does not report the browser's zone", path)
		}
	}
	w := httptest.NewRecorder()
	v := p.settingsView(httptest.NewRequest("GET", "/status/settings", nil))
	v.Authed, v.NewKey = true, "k"
	p.renderSettings(w, v)
	if strings.Contains(w.Body.String(), mark) {
		t.Error("the new key page must not reload itself")
	}
}
