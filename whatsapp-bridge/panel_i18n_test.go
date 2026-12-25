package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func getLang(mux http.Handler, target, accept, cookie, panelKey string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", target, nil)
	r.Host = "wa.example.test"
	if accept != "" {
		r.Header.Set("Accept-Language", accept)
	}
	if cookie != "" {
		r.AddCookie(&http.Cookie{Name: langCookie, Value: cookie})
	}
	if panelKey != "" {
		r.AddCookie(&http.Cookie{Name: panelCookie, Value: panelKey})
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}

// Every marked text and every literal given to tr has both translations, a translation keeps the
// template fields, tags and format verbs of the original, and no entry is left without a use.
func TestPanelTranslationsComplete(t *testing.T) {
	marked, literal := markedText, regexp.MustCompile(`\btr\([^"()]+(?:\(r\))?, "([^"]+)"\)`)
	used, source := map[string]bool{}, ""
	for _, f := range []string{"panel.go", "settings.go", "insights.go", "pair_code.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		source += string(b)
		for _, m := range append(marked.FindAllStringSubmatch(string(b), -1), literal.FindAllStringSubmatch(string(b), -1)...) {
			used[m[1]] = true
		}
	}
	if len(used) < 150 {
		t.Fatalf("found only %d texts in the sources", len(used))
	}
	for pt := range used {
		if _, ok := panelStrings[pt]; !ok {
			t.Errorf("no translation for %q", pt)
		}
	}
	parts := regexp.MustCompile(`\{\{.*?\}\}|<[^>]+>|%0?\d*[a-z]`)
	for pt, tl := range panelStrings {
		if !strings.Contains(source, pt) {
			t.Errorf("unused translation %q", pt)
		}
		want := parts.FindAllString(pt, -1)
		slices.Sort(want)
		for lang, s := range map[string]string{"en": tl.en, "ru": tl.ru} {
			got := parts.FindAllString(s, -1)
			slices.Sort(got)
			if s == "" || !slices.Equal(got, want) {
				t.Errorf("%s of %q = %q: fields %q, want %q", lang, pt, s, got, want)
			}
		}
	}
}

func TestPanelLanguageChoice(t *testing.T) {
	_, _, mux := testPanel("secret-token", statusInfo{})
	for _, c := range []struct{ accept, cookie, want string }{
		{"", "", "pt-BR"}, {"pt-BR,pt;q=0.9,en;q=0.8", "", "pt-BR"}, {"ru-RU,ru;q=0.9,en;q=0.8", "", "ru"},
		{"de-DE,de;q=0.9,ru;q=0.5", "", "ru"}, {"de-DE,de;q=0.9", "", "en"}, {"EN-us", "", "en"},
		{"ru", "en", "en"}, {"ru", "xx", "ru"},
	} {
		for _, path := range []string{"/status", "/status/settings", "/status/insights"} {
			if b := getLang(mux, path, c.accept, c.cookie, "").Body.String(); !strings.Contains(b, `<html lang="`+c.want+`">`) {
				t.Errorf("%s with Accept-Language %q and cookie %q is not in %s", path, c.accept, c.cookie, c.want)
			}
		}
	}
}

func TestPanelLanguageSwitch(t *testing.T) {
	_, _, mux := testPanel("secret-token", statusInfo{})
	w := getLang(mux, "/status/insights?d=7&hide=1&lang=ru", "", "", "")
	if loc := w.Header().Get("Location"); w.Code != 303 || loc != "/status/insights?d=7&hide=1" {
		t.Errorf("switch = %d to %q", w.Code, loc)
	}
	if cs := w.Result().Cookies(); len(cs) != 1 || cs[0].Name != langCookie || cs[0].Value != "ru" || cs[0].Path != "/status" {
		t.Errorf("cookies = %+v", cs)
	}
	if w := getLang(mux, `/status?lang="><script>`, "", "", ""); w.Code != 200 || len(w.Result().Cookies()) != 0 || strings.Contains(w.Body.String(), `"><script>"`) {
		t.Errorf("unknown language = %d with %d cookies", w.Code, len(w.Result().Cookies()))
	}
	b := getLang(mux, "/status/insights?d=7&m=saved", "", "ru", "").Body.String()
	if !strings.Contains(b, `href="/status/insights?d=7&amp;lang=en"`) || !strings.Contains(b, `lang="ru" title="Русский" aria-current="true"`) {
		t.Error("the switcher must keep the page's parameters and mark the current language")
	}
}

// Every page and state renders whole in every language, with no marker and no Portuguese left.
func TestPanelPagesTranslated(t *testing.T) {
	db := insightsDB(t)
	states := map[string]statusInfo{
		"ok":        {Connected: true, Paired: true, LastMsgAt: time.Now()},
		"stall":     {Connected: true, Paired: true, LastMsgAt: time.Now().Add(-7 * time.Hour)},
		"pairing":   {Connected: true, Pairing: true},
		"qr":        {QR: []byte("png")},
		"gap":       {QRGap: true},
		"loggedout": {LoggedOutAt: time.Now(), QRGap: true},
		"held":      {Held: time.Minute},
		"stopped":   {Stopped: true},
		"offline":   {Paired: true},
		"waiting":   {},
	}
	for lang, own := range map[string]string{"pt": "Seu WhatsApp", "en": "Your WhatsApp", "ru": "Ваш WhatsApp"} {
		for name, si := range states {
			p, _, mux := testPanel("secret-token", si)
			p.db, p.diag = db, &diagResult{Detail: "O endereço respondeu com erro %d. O servidor do conector pode estar parado atrás do túnel.", Status: 502}
			p.pairer = &fakePairer{}
			for _, path := range []string{"/status?m=wait9", "/status/settings?m=invalid", "/status/insights"} {
				for _, key := range []string{"", p.cookieValue()} {
					b := getLang(mux, path, "", lang, key).Body.String()
					if !strings.HasSuffix(strings.TrimSpace(b), "</html>") && !strings.Contains(b, "</html>") || !strings.Contains(b, own) || strings.Contains(b, "[[") || strings.Contains(b, "%!") {
						t.Errorf("%s %s (%s, signed in %v) is broken", lang, path, name, key != "")
					}
					if key != "" && si.Connected && !si.Pairing && strings.HasPrefix(path, "/status?") && !strings.Contains(b, "502") {
						t.Errorf("%s: the connector test result lacks the HTTP status", lang)
					}
					if lang == "pt" {
						continue
					}
					for pt := range panelStrings {
						if len(pt) > 9 && !strings.Contains(pt, "{{") && tr(lang, pt) != pt && strings.Contains(b, pt) && pt != "Português" {
							t.Errorf("%s %s (%s) still says %q", lang, path, name, pt)
						}
					}
				}
			}
		}
	}
}

func TestUnpairWordFollowsLanguage(t *testing.T) {
	p, rc, mux := testPanel("secret-token", statusInfo{Connected: true})
	post := func(word string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/status/settings/unpair", strings.NewReader("confirm="+word))
		r.Host = "wa.example.test"
		r.Header.Set("Origin", "https://wa.example.test")
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.AddCookie(&http.Cookie{Name: panelCookie, Value: p.cookieValue()})
		r.AddCookie(&http.Cookie{Name: langCookie, Value: "en"})
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	if w := post(unpairWord); w.Header().Get("Location") != "/status/settings?m=confirm" || rc.unpairs != 0 {
		t.Errorf("the Portuguese word on the English page = %d, unpairs %d", w.Code, rc.unpairs)
	}
	if w := post("DISCONNECT"); w.Code != 200 || rc.unpairs != 1 || !strings.Contains(w.Body.String(), "WhatsApp disconnected") {
		t.Errorf("DISCONNECT = %d, unpairs %d", w.Code, rc.unpairs)
	}
}
