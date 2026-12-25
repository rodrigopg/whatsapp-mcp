package main

import (
	"net/http"
	"regexp"
	"time"
	_ "time/tzdata" // zone names must resolve on hosts and containers without a zoneinfo directory
)

// A browser does not send its time zone, so a small script on every page keeps the IANA name in
// this cookie and reloads once when it changes. Without it (no JavaScript, cookies off, an unknown
// name) the panel shows BRT, as it always did.
const tzCookie = "panel_tz"

var tzName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+){0,2}$`)

func panelZone(r *http.Request) *time.Location {
	c, err := r.Cookie(tzCookie)
	if err != nil || len(c.Value) > 64 || c.Value == "Local" || !tzName.MatchString(c.Value) {
		return brt
	}
	loc, err := time.LoadLocation(c.Value)
	if err != nil {
		return brt
	}
	return loc
}

// zoneLabel is the zone as the footer names it, for example "Europe/Lisbon (UTC+1)".
func zoneLabel(t time.Time) string {
	offset := t.Format("-07:00")
	if offset[1] == '0' {
		offset = offset[:1] + offset[2:]
	}
	if len(offset) > 3 && offset[len(offset)-3:] == ":00" {
		offset = offset[:len(offset)-3]
	}
	return t.Location().String() + " (UTC" + offset + ")"
}

// tzHTML never loops: it reloads only right after a cookie it wrote reads back.
const tzHTML = `{{define "tz"}}<script>try{(function(){var z=Intl.DateTimeFormat().resolvedOptions().timeZone,c="panel_tz="+z,has=function(){return document.cookie.split("; ").indexOf(c)>=0};
if(!z||has())return;document.cookie=c+"; path=/status; max-age=31536000; samesite=lax"+(location.protocol=="https:"?"; secure":"");if(has())location.reload()})()}catch(e){}</script>{{end}}`
